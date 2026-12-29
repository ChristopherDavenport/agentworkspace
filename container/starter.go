package container

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// Starter is a workspace whose every process runs in a container of its own,
// made from one Config. It is an agentworkspace.Starter: Start makes a
// container, runs the command in it with pipes to its standard input and
// output, and removes the container when the command ends; Exec does the same
// for a command that runs to its end.
//
// A container lives exactly as long as its process, so ending the process (its
// Close, its context, its Timeout, or the Starter's Close) ends everything the
// process started, whatever group or session it moved to, with docker's init as
// the container's first process; the image needs no shell, and nothing is
// signalled from inside. The consequence is that two processes share only what
// is mounted, never a tmpfs, a process table, a network or a file the image
// holds: a file one writes outside a mount is not there for the next.
//
// A Starter's files are the host directory its WorkDir mounts, when WorkDir is
// exactly the target of a bind mount (FS, WriteFile and Remove act on that
// directory on this machine, and Root is WorkDir). A Starter whose WorkDir is a
// volume, a tmpfs or the image's own has no files this side can read: FS,
// WriteFile and Remove return errors that are errors.ErrUnsupported.
//
// A bind source is held to what NewStarter saw: before each create, again right
// before docker start, and once more when the container runs, the starter
// compares it with a fresh Lstat, and a source gone, or replaced (a directory
// renamed away and another put at its path, or a link), refuses the start with
// an error naming the path, any container made for it removed. Docker resolves a
// mount's path at docker start, not only at create, so a window remains from the
// last check before the start to docker's resolve: a replacement seen after the
// start is refused, but the program may have run for that moment (a short
// command may have run to its end, its effects kept, while Exec returns only the
// error), and a source swapped and swapped back between two checks is not seen.
// A source that someone else can swap is not safe to mount.
//
// It is safe for concurrent use.
type Starter struct {
	cfg      Config // validated, with Name unused: each process names its own
	docker   Docker
	image    string // the content id of the image every container is made from
	host     string // the remote docker endpoint's host name, or ""
	lockDir  string
	owner    string
	instance string            // names this starter: 16 random hex digits, made once
	labels   map[string]string // cfg.Labels and the owner label
	files    *workspace.Local  // the WorkDir's bind source, never used to run anything; nil without files
	readOnly bool              // the bind mount of the files is read-only
	binds    []bindSource      // each bind source as NewStarter saw it, checked again before every create

	// shell is whether the image has a /bin/sh for JoinOutput, once a launch has
	// looked in a container it made: the image and the mounts are fixed.
	shell atomic.Int32 // shellUnknown, shellThere or shellMissing

	// mu guards closed and procs. It is never held across a docker call.
	mu     sync.Mutex
	closed bool
	procs  map[*containerProcess]struct{} // registered and not yet closed
	// inflight counts the launches that passed the closed check and have not
	// returned, which Close waits for before it ends the registered processes,
	// so none is left running past it.
	inflight sync.WaitGroup
	// base is the context every launch's docker commands also end with: Close
	// cancels it, so a launch stuck in a hung docker command is ended, not
	// waited for.
	base   context.Context
	stop   context.CancelFunc
	closer sync.Once // the first Close does the work, and a later one waits for it
	// shutErr is the first Close's result.
	shutErr error
}

// What a Starter knows of its image's /bin/sh.
const (
	shellUnknown int32 = iota
	shellThere
	shellMissing
)

var (
	_ workspace.Workspace = (*Starter)(nil)
	_ workspace.Starter   = (*Starter)(nil)
)

// NewStarter makes the Starter of cfg. cfg.Name is ignored, as Run ignores it:
// each container is named agentworkspace-proc- and random digits, a name New
// refuses and Sweep removes as a one-shot's, so a program that crashed leaves
// nothing a Sweep does not find. It checks cfg (Validate), its labels, the
// docker endpoint (a bind mount needs a local docker) and its bind mounts
// before anything is made, and resolves the image to its content id, which
// every container is made from, with no pull: an image that is not on the
// docker host is an error that says to pull it. A variable of cfg.Env named by
// cfg.SecretEnv needs a Docker that is an EnvDocker, and is refused before
// anything is made otherwise. A mount or tmpfs under WorkDir is refused when
// WorkDir is the target of a bind mount, as it would make the files this side
// reads differ from the ones the process sees.
//
// A network allow starts the egress sidecar for each process, before its
// container, and ends it after.
func NewStarter(ctx context.Context, cfg Config, opts ...Option) (*Starter, error) {
	cfg = cfg.clone()
	name, err := randomName(procPrefix)
	if err != nil {
		return nil, err
	}
	cfg.Name = name
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.Group != nil {
		return nil, errors.New("container: a starter's process joins no group")
	}
	o := newOptions(opts)
	if err := cfg.checkEnvDocker(o.docker, cfg.Env); err != nil {
		return nil, err
	}
	dir, owner, err := o.scope()
	if err != nil {
		return nil, err
	}
	labels, err := withOwner(cfg.Labels, owner)
	if err != nil {
		return nil, err
	}
	endpoint, err := dockerEndpoint(ctx, o.docker)
	if err != nil {
		return nil, err
	}
	if err := checkEndpoint(cfg, endpoint); err != nil {
		return nil, err
	}
	if err := checkBinds(cfg, dir); err != nil {
		return nil, err
	}
	if err := cfg.checkFilesLayout(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("container: lock directory: %w", err)
	}
	image, err := ImageDigest(ctx, o.docker, cfg.Image)
	if err != nil {
		if strings.Contains(err.Error(), "No such image") || strings.Contains(err.Error(), "No such object") {
			return nil, fmt.Errorf("container: image %q is not on the docker host, and a starter never pulls: docker pull it first: %w", cfg.Image, err)
		}
		return nil, err
	}
	instance, err := newHexID()
	if err != nil {
		return nil, err
	}
	binds, err := cfg.bindSources()
	if err != nil {
		return nil, err
	}
	base, stop := context.WithCancel(context.Background())
	s := &Starter{
		cfg: cfg, docker: o.docker, image: image, host: dockerHostName(endpoint),
		lockDir: dir, owner: owner, instance: instance, labels: labels, binds: binds,
		procs: map[*containerProcess]struct{}{},
		base:  base, stop: stop,
	}
	if m, ok := cfg.workDirBind(); ok {
		src, err := m.source()
		if err != nil {
			closeBinds(binds)
			return nil, err
		}
		if s.files, err = workspace.NewLocal(src, nil); err != nil {
			closeBinds(binds)
			return nil, fmt.Errorf("container: the files of %s: %w", cfg.WorkDir, err)
		}
		s.readOnly = m.ReadOnly
	}
	return s, nil
}

// bindSource is a bind mount's resolved source and what NewStarter saw there:
// the directory (or file) itself, so a later start can tell it was replaced.
// The starter holds the source open, when it can be opened (a socket cannot),
// so its inode is not freed and cannot be given to the object that replaces it:
// without that, a directory removed and another made could take the same inode
// number, and os.SameFile would call them one.
type bindSource struct {
	path string
	info os.FileInfo
	held *os.File
}

// bindSources reads each bind mount's resolved source, with the Lstat of it (the
// source is no link, so it is the object itself).
func (c Config) bindSources() ([]bindSource, error) {
	var out []bindSource
	for _, m := range c.Mounts {
		if m.Volume {
			continue
		}
		src, err := m.source()
		if err != nil {
			closeBinds(out)
			return nil, err
		}
		fi, err := os.Lstat(src)
		if err != nil {
			closeBinds(out)
			return nil, fmt.Errorf("container: bind source %s: %w", src, err)
		}
		// Only a directory or a regular file is opened (a FIFO would block, a
		// socket cannot be); one that is not, or cannot be, is checked by its
		// Lstat alone. What was opened must be what Lstat saw.
		var held *os.File
		if t := fi.Mode().Type(); t == 0 || t == fs.ModeDir {
			if f, err := os.Open(src); err == nil {
				if hi, err := f.Stat(); err == nil && os.SameFile(fi, hi) {
					held = f
				} else {
					f.Close()
				}
			}
		}
		out = append(out, bindSource{src, fi, held})
	}
	return out, nil
}

// closeBinds releases the sources a starter held open.
func closeBinds(bs []bindSource) {
	for _, b := range bs {
		if b.held != nil {
			b.held.Close()
		}
	}
}

// checkBindsUnchanged refuses a start when a bind source is no longer what
// NewStarter saw: gone, or another file or directory at the path (one renamed
// away and another put in its place, or a link). The starter's files are the
// first directory, held by its descriptor, while docker resolves each source's
// path again at every create and every start, so a replaced source would split
// the two views. launch checks before each create, right before docker start and
// once the container runs. A window remains from the check before the start to
// docker's resolve: the check after refuses a source replaced in it, when the
// program may already have run, and does not see one swapped and swapped back.
// The checks narrow the window, they do not close it, and a source a person or a
// box can swap at will is not a safe one.
func (s *Starter) checkBindsUnchanged() error {
	for _, b := range s.binds {
		fi, err := os.Lstat(b.path)
		if err != nil {
			return fmt.Errorf("container: bind source %s is not there now (%v): it was replaced since the starter was made; make a new starter", b.path, err)
		}
		if !os.SameFile(b.info, fi) || b.info.Mode().Type() != fi.Mode().Type() {
			return fmt.Errorf("container: bind source %s was replaced since the starter was made (it is another file or directory now); make a new starter", b.path)
		}
	}
	return nil
}

// workDirBind is the bind mount whose target is exactly WorkDir, if there is
// one: the starter's files are its source.
func (c Config) workDirBind() (Mount, bool) {
	for _, m := range c.Mounts {
		if !m.Volume && m.Target == c.WorkDir {
			return m, true
		}
	}
	return Mount{}, false
}

// checkFilesLayout refuses a mount or tmpfs under WorkDir when WorkDir is the
// target of a bind mount: the files this side reads are the bind's source, which
// would not be what the process sees under the other mount.
func (c Config) checkFilesLayout() error {
	if _, ok := c.workDirBind(); !ok {
		return nil
	}
	for _, t := range slices.Concat(mountTargets(c.Mounts), tmpfsPaths(c.Tmpfs)) {
		if t != c.WorkDir && within(t, c.WorkDir) {
			return fmt.Errorf("container: %q is mounted under the work directory %q, which is a bind mount whose files this side reads: the two views would differ; mount it elsewhere", t, c.WorkDir)
		}
	}
	return nil
}

func mountTargets(ms []Mount) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.Target
	}
	return out
}

func tmpfsPaths(ts []Tmpfs) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.Path
	}
	return out
}

// Root is the work directory, where a process starts: absolute, as the
// container sees it.
func (s *Starter) Root() string { return s.cfg.WorkDir }

// Env is the environment every process starts with, as cfg gave it: a copy.
// A name in cfg.SecretEnv is part of it; its value is passed to docker as the
// container is made, never in a command line.
func (s *Starter) Env() []string { return slices.Clone(s.cfg.Env) }

// Descriptor is kind container, the image's content id as its ref, the work
// directory as its root, the host name of a remote docker endpoint as its host,
// and as its instance 16 random hex digits made once, when NewStarter made the
// Starter. The instance names the starter, not a container: every process's
// container is gone with its process, and what lasts is what is mounted. A new
// Starter is a new instance, even over the same Config.
func (s *Starter) Descriptor() workspace.Descriptor {
	return workspace.Descriptor{Kind: workspace.KindContainer, Ref: s.image, Root: s.cfg.WorkDir, Host: s.host, Instance: s.instance}
}

// Reach is ReachAll: a process's container ends with it, and every process in
// the container with it.
func (s *Starter) Reach() workspace.Reach { return workspace.ReachAll }

// FS is the starter's files, the bind mount of its work directory read on this
// machine; see Starter. Without files, every Open is an error that is
// errors.ErrUnsupported.
func (s *Starter) FS() fs.FS {
	if s.files == nil {
		return noFiles{}
	}
	return s.files.FS()
}

// WriteFile writes into the starter's files. A read-only mount refuses it with
// fs.ErrPermission; without files it is errors.ErrUnsupported.
func (s *Starter) WriteFile(ctx context.Context, name string, data []byte, perm fs.FileMode) error {
	if err := s.writable("write", name); err != nil {
		return err
	}
	return s.files.WriteFile(ctx, name, data, perm)
}

// Remove deletes from the starter's files. A read-only mount refuses it with
// fs.ErrPermission; without files it is errors.ErrUnsupported.
func (s *Starter) Remove(ctx context.Context, name string) error {
	if err := s.writable("remove", name); err != nil {
		return err
	}
	return s.files.Remove(ctx, name)
}

func (s *Starter) writable(op, name string) error {
	switch {
	case s.files == nil:
		return &fs.PathError{Op: op, Path: name, Err: errNoFiles}
	case s.readOnly:
		return &fs.PathError{Op: op, Path: name, Err: fs.ErrPermission}
	}
	return nil
}

// errNoFiles is what a starter with no files says; it is errors.ErrUnsupported.
var errNoFiles = fmt.Errorf("container: the work directory is not a bind mount, so this side has no files to reach: %w", errors.ErrUnsupported)

// noFiles is the FS of a starter with no files.
type noFiles struct{}

func (noFiles) Open(name string) (fs.File, error) {
	return nil, &fs.PathError{Op: "open", Path: name, Err: errNoFiles}
}

// Start makes a container of the starter's configuration and runs cmd in it
// with pipes to its standard input and output, and returns when the process
// runs. Its standard error goes to cmd.Stream, or nowhere; a Stream whose Write
// fails is not written again, and the process is not held up. While the process
// runs a slow Stream slows it. Once its end begins, or docker start has
// returned, the Stream has a few seconds in all to be written in (time it is
// idle does not count), and what it has not taken by then is discarded; a Write
// that has not returned may still be running after Wait or Close has returned.
// A Stream whose Write blocks past that wait at the end misses the rest, and
// Wait does not report it, as Local's does not. The starter notices an exit when
// docker start returns: a program that exited while its Stream's Write is
// blocked with more output to copy is waited for until the context, the timeout
// or Close.
//
// The container's environment is the starter's Env with cmd.Env over it, name
// by name, and its work directory is cmd.Dir below the root. The program is
// looked up inside the created container before anything runs (docker cp), on
// the PATH of that environment, skipping empty and relative entries: one that
// is not found is an error that is fs.ErrNotExist, and nothing runs. A program
// in a tmpfs is not seen by the lookup, as docker cp does not see tmpfs mounts.
// A bare name is passed to the container as given, except when that PATH holds
// an empty or relative entry, which the container's own lookup would take
// another file from: the process then gets the absolute path found as argv[0].
//
// The process's environment also holds what docker and the image add, none of
// which Env reports: the variables docker sets (HOSTNAME, HOME), the image's own
// ENV under the starter's, the proxy variables of a network allow, and
// TINI_KILL_PROCESS_GROUP=1, which has docker's init pass a signal to the whole
// group.
//
// The process is not seen to exit until its output has been read: docker's
// client holds the container until it has written all of it, so a program that
// ends while its output is unread is still running to Wait until the reader
// has taken the output, or Close is called, which ends the output nobody reads.
//
// The process, and everything it started, is ended by Process.Close, the end of
// ctx, cmd.Timeout and the starter's Close, each by the ladder: the input is
// closed (one closed a grace ago or more is not waited on again), then SIGINT, SIGTERM and SIGKILL a grace apart, each sent with docker
// kill, and docker rm -f -v ends it if docker kill does not. The timeout counts
// from the moment the process runs, not from the start of the call, as making a
// container takes longer than a short timeout. Wait is -1 when a
// signal this starter sent ended it (or 137, a runtime's SIGKILL, once one was
// sent: kata ends a process asked to terminate that way); a program that exits
// 143 by itself, with no signal sent, is 143.
// Command.Terminal is errors.ErrUnsupported; a container is never reused for a
// second process.
func (s *Starter) Start(ctx context.Context, cmd workspace.Command) (workspace.Process, error) {
	switch {
	case cmd.Stdin != nil:
		return nil, errors.New("container: Start takes no Command.Stdin; write to Process.Stdin")
	case cmd.Terminal != nil:
		return nil, fmt.Errorf("container: a starter that makes a container for each process has no terminal: %w", errors.ErrUnsupported)
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	st := streams{
		input: true, stdin: inR, stdout: outW,
		inW: inW, outR: outR,
		// The starter's ends are closed once docker start has returned, so the
		// reader of the output sees its end then and a write to the input fails.
		after: []io.Closer{inR, outW},
	}
	if cmd.Stream != nil {
		pm, err := newPump(cmd.Stream)
		if err != nil {
			for _, c := range []io.Closer{inR, inW, outR, outW} {
				c.Close()
			}
			return nil, err
		}
		st.stderr, st.pumps = pm.w, []*pump{pm}
	}
	p, err := s.launch(ctx, cmd, st)
	if err != nil {
		for _, c := range []io.Closer{inR, inW, outR, outW} {
			c.Close()
		}
		st.drop()
		return nil, err
	}
	return p, nil
}

// Exec runs cmd in a container of its own, as Start does, to its end, with its
// input from cmd.Stdin and its output kept (cmd.Stream, when set, gets standard
// output and standard error interleaved instead and the Output holds neither).
// Its output is not bounded, as Local's is not. A timeout is an Output with
// ExitCode -1 and TimedOut and no error; the end of ctx is an Output with
// ExitCode -1 and Interrupted beside ctx.Err(); the starter's Close is an Output
// with ExitCode -1 and neither flag beside an error that is fs.ErrClosed. Of
// two causes the first is the one.
//
// A Stream gets the two outputs in the order the command wrote them: the
// command runs as JoinOutput has it, one pipe for both made inside the
// container, once its program has been looked up as Start looks it up, so one
// that is not found is the same error. JoinOutput says what a shell in front
// can change. In an image with no /bin/sh the command runs without it, and the
// Stream gets the two outputs as docker reads them, apart, in an order that may
// not be the one written, inside a line too. A program named with a leading "-"
// is run by the path found.
//
// Whatever the command left running ended with its container, so what can cut
// the output short is a Stream: once the command's end begins, or docker start
// has returned, the Stream has a few seconds in all to be written in (time it is
// idle does not count), and what it has not taken by then is discarded. Exec
// does report it, unlike a started process's Wait: a command that ended by
// itself is then its Output, with its status, beside an error that is
// workspace.ErrCutShort; a timeout, a context and a Close keep what they return.
// A Write that has not returned may still be running after Exec has returned.
// The starter notices an exit when docker start returns: a command that exited
// while the Stream's Write is blocked with more output to copy is waited for
// until the context, the timeout or Close.
func (s *Starter) Exec(ctx context.Context, cmd workspace.Command) (*workspace.Output, error) {
	if cmd.Terminal != nil {
		return nil, fmt.Errorf("container: Exec gives standard output and standard error apart; a terminal is Start's, and this starter has none: %w", errors.ErrUnsupported)
	}
	var so, se bytes.Buffer
	st := streams{stdout: &so, stderr: &se}
	if cmd.Stream != nil {
		// One pipe for both at this end. Docker fills it from two pipes of the
		// container's, so launch also joins them inside the container.
		pm, err := newPump(cmd.Stream)
		if err != nil {
			return nil, err
		}
		st.stdout, st.stderr, st.pumps = pm.w, pm.w, []*pump{pm}
		st.join = true
	}
	if cmd.Stdin != nil {
		st.input, st.stdin = true, bytes.NewReader(cmd.Stdin)
	}
	p, err := s.launch(ctx, cmd, st)
	if err != nil {
		st.drop()
		return nil, err
	}
	status, werr := p.Wait()
	cerr := p.Close()
	out := &workspace.Output{ExitCode: status}
	if cmd.Stream == nil {
		out.Stdout, out.Stderr = so.Bytes(), se.Bytes()
	}
	// What ended the command is what its process recorded first: a timeout and
	// the caller's context may both have passed by the time it is over, and the
	// first one is the cause.
	kind, cause := p.endedBy()
	switch kind {
	case endTimeout:
		out.ExitCode, out.TimedOut = -1, true
		return out, cerr
	case endCtx:
		out.ExitCode, out.Interrupted = -1, true
		return out, errors.Join(cause, cerr)
	case endClosed:
		// The starter's Close ended it: neither a timeout nor an interruption.
		out.ExitCode = -1
		return out, errors.Join(errStarterClosed, cerr)
	case endNone:
		if werr != nil {
			return nil, errors.Join(werr, cerr)
		}
		if short := p.cutShortErr(); short != nil {
			return out, joinErr(short, cerr)
		}
	}
	return out, cerr
}

// cutOutput is the error of an Exec whose command ended by itself and whose
// Stream was not given all of its output in time: it is workspace.ErrCutShort.
type cutOutput struct{ prog string }

func (e cutOutput) Error() string {
	return fmt.Sprintf("container: %s: Command.Stream did not take all the output in time, and the rest was discarded", e.prog)
}

func (cutOutput) Unwrap() error { return workspace.ErrCutShort }

// errStarterClosed is what an Exec the starter's Close ended returns: it is
// fs.ErrClosed, as a Start or an Exec after the Close is.
var errStarterClosed = fmt.Errorf("container: the starter was closed while the command ran: %w", fs.ErrClosed)

// Close ends every process at once, not one after another, then closes the
// files. A launch that began before it is ended, its docker commands cancelled,
// and refused with fs.ErrClosed, or its process ended here; Start and Exec after
// it are fs.ErrClosed. A process whose container could not be removed makes
// Close return its error, its lock file kept for Sweep. Close more than once
// waits for the first and returns what it did.
func (s *Starter) Close() error {
	s.closer.Do(func() { s.shutErr = s.shutdown() })
	return s.shutErr
}

func (s *Starter) shutdown() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	// A launch under way registers its process, or is refused, now that the
	// starter is closed; its docker commands are cancelled, so none is held up
	// by a hung one, and none is left once they have returned.
	s.stop()
	s.inflight.Wait()
	s.mu.Lock()
	procs := make([]*containerProcess, 0, len(s.procs))
	for p := range s.procs {
		procs = append(procs, p)
	}
	s.mu.Unlock()
	errs := make([]error, len(procs))
	var wg sync.WaitGroup
	for i, p := range procs {
		wg.Go(func() { errs[i] = p.Close() })
	}
	wg.Wait()
	closeBinds(s.binds)
	if s.files != nil {
		errs = append(errs, s.files.Close())
	}
	return errors.Join(errs...)
}

// begin counts a launch in, or refuses it when the starter is closed.
func (s *Starter) begin() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fs.ErrClosed
	}
	s.inflight.Add(1)
	return nil
}

func (s *Starter) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// register keeps p for Close, unless the starter is closed already.
func (s *Starter) register(p *containerProcess) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fs.ErrClosed
	}
	s.procs[p] = struct{}{}
	return nil
}

func (s *Starter) forget(p *containerProcess) {
	s.mu.Lock()
	delete(s.procs, p)
	s.mu.Unlock()
}

// streams is where a process's input and output go.
type streams struct {
	input  bool      // the process reads standard input (create and start with -i)
	stdin  io.Reader // docker's standard input, nil for none
	stdout io.Writer
	stderr io.Writer // nil discards
	// inW and outR are the ends Process.Stdin and Process.Stdout give, nil for
	// Exec.
	inW  io.WriteCloser
	outR io.ReadCloser
	// after are closed when docker start returns.
	after []io.Closer
	// pumps are the copies of a pipe into a Stream that docker's output goes
	// through: docker is given the pipe's write end, an *os.File, so os/exec
	// copies nothing and a Stream whose Write blocks cannot hold docker's
	// command, and so the process's end, up.
	pumps []*pump
	// join asks for one pipe for both outputs inside the container (JoinOutput):
	// Exec with a Stream, never Start, whose Stream is standard error alone.
	join bool
}

// drop closes the pipes of the pumps, when the launch failed before docker
// start was run.
func (st streams) drop() {
	for _, pm := range st.pumps {
		pm.drop()
	}
}

// copyWait is how long a process's end waits for a Stream. Once the end has
// begun (the timeout, the context, a Close) or docker start has returned, the
// Stream has copyWait in all to be written in: the time its Write takes counts,
// the time it is idle does not. Once docker start has returned, the rest of the
// output is also waited for a copyWait at most. A variable for the tests.
var copyWait = waitDelay

// pump copies a pipe into a Stream, in two goroutines of its own: read takes
// from the pipe and hands each piece to write, which calls the Stream's Write.
// docker is given w, a file, so os/exec has nothing to wait for. While the
// process runs, read waits for write, so a slow Stream slows the process. Once
// the end has begun and the Stream has used its copyWait, the output is cut:
// read discards what it reads, so docker's client is never blocked by the
// Stream, and a Write that has not returned keeps write's goroutine alone.
type pump struct {
	r, w    *os.File
	s       io.Writer
	pieces  chan []byte   // from read to write
	cut     chan struct{} // closed when the Stream is given nothing more
	cutOnce sync.Once
	written chan struct{} // closed when write has ended: every piece read was written or discarded

	failed  atomic.Bool // a Write failed: the Stream is not written again
	dropped atomic.Bool // output was discarded because the Stream was out of time

	// mu guards the fields below.
	mu      sync.Mutex
	ending  bool          // the process's end has begun
	writing bool          // a Write is under way
	left    time.Duration // what the Stream has left, once ending
	since   time.Time     // when the Write under way began to count
	timer   *time.Timer   // cuts the output when left is used up, while a Write counts
}

// newPump starts the copy of a new pipe into the Stream w.
func newPump(w io.Writer) (*pump, error) {
	r, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	pm := &pump{r: r, w: pw, s: w, pieces: make(chan []byte), cut: make(chan struct{}), written: make(chan struct{})}
	go pm.read()
	go pm.write()
	return pm, nil
}

// read reads the pipe to its end, or until it is closed, handing what it reads
// to write. It has two buffers: the one write was last given is not read into.
func (pm *pump) read() {
	defer close(pm.pieces)
	bufs := [2][]byte{make([]byte, 32<<10), make([]byte, 32<<10)}
	for i := 0; ; {
		n, err := pm.r.Read(bufs[i])
		if n > 0 && pm.hand(bufs[i][:n]) {
			i = 1 - i
		}
		if err != nil {
			return
		}
	}
}

// hand gives piece to write, waiting until it takes it, unless the output is
// cut, and reports whether it was taken.
func (pm *pump) hand(piece []byte) bool {
	if !pm.isCut() {
		select {
		case pm.pieces <- piece:
			return true
		case <-pm.cut:
		}
	}
	pm.dropped.Store(true)
	return false
}

// write gives the Stream each piece, until a Write fails.
func (pm *pump) write() {
	defer close(pm.written)
	for piece := range pm.pieces {
		if pm.failed.Load() {
			continue
		}
		if !pm.enter() {
			pm.dropped.Store(true)
			continue
		}
		if _, err := pm.s.Write(piece); err != nil {
			pm.failed.Store(true)
		}
		pm.leave()
	}
}

// enter begins a Write, unless the output is cut.
func (pm *pump) enter() bool {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if pm.isCut() {
		return false
	}
	pm.writing = true
	if pm.ending {
		pm.count()
	}
	return true
}

// leave ends a Write, taking the time it counted from what the Stream has left.
func (pm *pump) leave() {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.writing = false
	if !pm.ending {
		return
	}
	pm.timer.Stop()
	if pm.left -= time.Since(pm.since); pm.left <= 0 {
		pm.stop()
	}
}

// count starts counting the Write under way. mu is held.
func (pm *pump) count() {
	pm.since = time.Now()
	pm.timer = time.AfterFunc(pm.left, pm.stop)
}

// end says the process's end has begun: from here the Stream has copyWait of
// writing left. Only the first call counts.
func (pm *pump) end() {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if pm.ending {
		return
	}
	pm.ending, pm.left = true, copyWait
	if pm.writing {
		pm.count()
	}
}

// stop cuts the output.
func (pm *pump) stop() { pm.cutOnce.Do(func() { close(pm.cut) }) }

func (pm *pump) isCut() bool {
	select {
	case <-pm.cut:
		return true
	default:
		return false
	}
}

func (pm *pump) inWrite() bool {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return pm.writing
}

// finish ends the pump once docker start has returned: its write end is closed,
// so read sees the end of the output, and what is left is waited for a copyWait
// at most, and no longer than the Stream has time. It reports whether the output
// was cut short: the Stream was not given all of it, and no failed Write is why.
// A Write still under way then keeps its goroutine, which ends when it returns.
func (pm *pump) finish() (short bool) {
	pm.end()
	pm.w.Close()
	t := time.NewTimer(copyWait)
	defer t.Stop()
	select {
	case <-pm.written:
	case <-pm.cut:
		// The Stream is out of time, and read is not held up by it: unless write
		// is held in a Write, it is about to end.
		if !pm.inWrite() {
			select {
			case <-pm.written:
			case <-t.C:
			}
		}
	case <-t.C:
	}
	select {
	case <-pm.written:
	default:
		short = true
	}
	pm.stop()
	pm.r.Close()
	return !pm.failed.Load() && (short || pm.dropped.Load())
}

// closeWrite closes the pipe's write end, as docker start has returned and
// nothing more is written to it.
func (pm *pump) closeWrite() { pm.w.Close() }

// drop ends a pump nothing was run with, or whose output no one wants.
func (pm *pump) drop() {
	pm.stop()
	pm.w.Close()
	pm.r.Close()
}

// launch makes the container of cmd, runs the command in it and returns its
// process once it runs. In order: the refusals of Start; the environment; the
// name's lock; an allow network's sidecar; docker create (the only command
// given a secret's value); the program's lookup in the created container (and
// /bin/sh's, the first time the outputs are to be joined), with a second create
// when its spelling or the joining must change; docker start in a goroutine;
// a wait until the container runs or docker start has returned. Whatever it
// made is removed again when a step fails, a lock file whose container or
// sidecar could not be removed kept, free, for Sweep.
func (s *Starter) launch(ctx context.Context, cmd workspace.Command, st streams) (p *containerProcess, err error) {
	if len(cmd.Args) == 0 || cmd.Args[0] == "" {
		return nil, errors.New("container: no command")
	}
	// A replaced bind source is refused first, before the lock, a sidecar or any
	// container is made, and again before each create, as the path is resolved
	// once more by every docker command that takes it.
	if err := s.checkBindsUnchanged(); err != nil {
		return nil, err
	}
	dir, err := s.commandDir(cmd.Dir)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	env := processEnv(s.cfg.Env, cmd.Env)
	if err := s.checkEnv(env); err != nil {
		return nil, err
	}
	if err := s.begin(); err != nil {
		return nil, err
	}
	defer s.inflight.Done()
	// The launch's docker commands end with the caller's context and with the
	// starter's Close, which cancels base. The process itself is not ended by
	// them once it runs: its lifetime is ctx's, and Close ends it by its ladder.
	lctx, cancelLaunch := context.WithCancel(ctx)
	defer cancelLaunch()
	defer context.AfterFunc(s.base, cancelLaunch)()

	name, err := randomName(procPrefix)
	if err != nil {
		return nil, err
	}
	f, err := tryLock(lockPath(s.lockDir, name), true)
	if err != nil {
		return nil, fmt.Errorf("container: lock %q: %w", name, err)
	}
	run := s.cfg
	run.Name, run.Env, run.WorkDir = name, env, dir
	var eg *egress
	if run.Network.Mode == NetworkAllow {
		// The sidecar takes the configuration without the owner label, which it
		// adds itself.
		if eg, err = startEgress(lctx, s.docker, run, s.owner, s.lockDir); err != nil {
			kept := errors.Is(err, errEgressKept)
			cause := s.launchCause(ctx, err)
			// What could not be removed is said beside what ended the launch.
			if kept && !errors.Is(cause, errEgressKept) {
				cause = errors.Join(cause, err)
			}
			return nil, joinErr(cause, endRun(s.lockDir, name, f, !kept))
		}
	}
	run.Labels = s.labels
	var id string // the container's, once made; "" while only its name is known
	cleanup := func(cause error) error {
		cause = s.launchCause(ctx, cause)
		var rerr error
		if id != "" {
			rerr = removeNamed(s.docker, id)
		} else {
			rerr = removeOwnNamed(s.docker, name, s.owner)
		}
		serr := eg.stop()
		return joinErr(cause, rerr, serr, endRun(s.lockDir, name, f, rerr == nil && serr == nil))
	}
	var via netip.AddrPort
	if eg != nil {
		via = eg.addr
	}
	if err := run.checkFor(via); err != nil {
		return nil, cleanup(err)
	}
	shared, denv, err := run.specArgs(via)
	if err != nil {
		return nil, cleanup(err)
	}
	create := func(entry string, join bool) error {
		if err := s.checkBindsUnchanged(); err != nil {
			return err
		}
		args := []string{"create"}
		if st.input {
			args = append(args, "-i")
		}
		args = append(args, "--init", "--pull", "never", "--name", name)
		args = append(args, shared...)
		argv := append([]string{entry}, cmd.Args[1:]...)
		if join {
			argv = JoinOutput(argv)
		}
		// docker's init passes a signal to the process's whole group.
		args = append(args, "-e", "TINI_KILL_PROCESS_GROUP=1", "--entrypoint", argv[0], s.image)
		args = append(args, argv[1:]...)
		out, err := dockerOutputEnv(lctx, s.docker, denv, args, nil)
		if err != nil {
			return err
		}
		if id = strings.TrimSpace(string(out)); id == "" {
			return errors.New("container: docker create gave no container id")
		}
		return nil
	}
	// Every shell hands on a variable of a name checkEnv let through.
	join := st.join && s.shell.Load() != shellMissing
	if err := create(cmd.Args[0], join); err != nil {
		id = ""
		return nil, cleanup(err)
	}
	// The command's own program is looked up, not the shell in front of it, so
	// one that is not there is the same error with a Stream as without.
	abs, pin, err := s.findProgram(lctx, id, cmd.Args[0], dir, env)
	if err != nil {
		return nil, cleanup(err)
	}
	entry, again := cmd.Args[0], false
	if join {
		there, err := s.hasShell(lctx, id)
		if err != nil {
			return nil, cleanup(err)
		}
		switch {
		case !there:
			join, again = false, true
		case strings.HasPrefix(entry, "-"):
			// JoinOutput leaves a leading "-" alone, which the path has not.
			pin = true
		}
	}
	if pin {
		entry, again = abs, true
	}
	if again {
		old := id
		if err := removeNamed(s.docker, old); err != nil {
			return nil, cleanup(err)
		}
		id = ""
		if err := create(entry, join); err != nil {
			id = ""
			return nil, cleanup(err)
		}
	}
	if s.isClosed() {
		return nil, cleanup(fs.ErrClosed)
	}
	// Docker resolves the mounts' paths at the start.
	if err := s.checkBindsUnchanged(); err != nil {
		return nil, cleanup(err)
	}

	p = newProcess(s, id, name, f, eg, st)
	p.prog = cmd.Args[0]
	args := []string{"start", "-a"}
	if st.input {
		args = append(args, "-i")
	}
	go p.runStart(append(args, id), st)
	go p.finish()
	if err := p.awaitRunning(lctx); err != nil {
		return nil, p.abort(s.launchCause(ctx, err))
	}
	// A source replaced between the check above and docker's resolve is what
	// the container has mounted.
	if err := s.checkBindsUnchanged(); err != nil {
		return nil, p.abort(err)
	}
	if err := s.register(p); err != nil {
		return nil, p.abort(s.launchCause(ctx, err))
	}
	// The timeout counts from the moment the process runs: making a container
	// takes longer than a short timeout, and is not the process's time.
	wctx, cancel := ctx, context.CancelFunc(func() {})
	if cmd.Timeout > 0 {
		wctx, cancel = context.WithTimeoutCause(ctx, cmd.Timeout, errTimeout)
	}
	go p.watch(wctx, cancel)
	return p, nil
}

// hasShell is whether the image has the /bin/sh JoinOutput runs, looked up in
// the created container id as a program is, the first time; the answer is kept.
func (s *Starter) hasShell(ctx context.Context, id string) (bool, error) {
	if known := s.shell.Load(); known != shellUnknown {
		return known == shellThere, nil
	}
	ok, _, err := s.programAt(ctx, id, joinShell)
	if err != nil {
		return false, err
	}
	if ok {
		s.shell.Store(shellThere)
	} else {
		s.shell.Store(shellMissing)
	}
	return ok, nil
}

// launchCause is the error a launch that failed with cause returns: the caller's
// context's error when it ended, fs.ErrClosed when the starter's Close cancelled
// the launch's docker commands, and cause otherwise.
func (s *Starter) launchCause(ctx context.Context, cause error) error {
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case s.base.Err() != nil && errors.Is(cause, context.Canceled):
		return fs.ErrClosed
	}
	return cause
}

// checkEnv refuses an entry that is not NAME=value, one that sets a variable
// the proxy of an allow network sets, and a secret the Docker cannot carry. Its
// errors name a variable, never its value.
func (s *Starter) checkEnv(env []string) error {
	for i, e := range env {
		if !envEntryValid(e) {
			return errors.New("container: " + envEntryError(i, e))
		}
		if name, _, _ := strings.Cut(e, "="); s.cfg.Network.Mode == NetworkAllow && proxyEnvName[name] {
			return fmt.Errorf("container: an environment entry sets %s, which the proxy sets for a network allow", name)
		}
	}
	return s.cfg.checkEnvDocker(s.docker, env)
}

// commandDir is the container path a command with the directory dir (relative
// to the root) runs in. With files it is checked there, as Local's is: a name
// that leaves is ErrOutside, a missing one fs.ErrNotExist, one that is not a
// directory fs.ErrInvalid. Without files only "" and "." are known.
func (s *Starter) commandDir(dir string) (string, error) {
	if dir == "" {
		return s.cfg.WorkDir, nil
	}
	if !filepath.IsLocal(dir) {
		return "", fmt.Errorf("%w: %s", workspace.ErrOutside, dir)
	}
	if s.files == nil {
		if dir == "." {
			return s.cfg.WorkDir, nil
		}
		return "", fmt.Errorf("container: the directory %q cannot be checked: %w", dir, errNoFiles)
	}
	fi, err := fs.Stat(s.files.FS(), dir)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%s is not a directory: %w", dir, fs.ErrInvalid)
	}
	return path.Join(s.cfg.WorkDir, dir), nil
}

// processEnv is the environment a process starts with: the starter's, with the
// command's over it name by name, each name once, where it first appears, with
// the last value given it (Local's rule).
func processEnv(base, over []string) []string {
	env := make([]string, 0, len(base)+len(over))
	at := make(map[string]int, len(base)+len(over))
	for _, kv := range slices.Concat(base, over) {
		name, _, _ := strings.Cut(kv, "=")
		if i, ok := at[name]; ok {
			env[i] = kv
			continue
		}
		at[name] = len(env)
		env = append(env, kv)
	}
	return env
}

// joinErr is cause when none of the others is an error, and all of them joined
// otherwise.
func joinErr(cause error, others ...error) error {
	if rest := errors.Join(others...); rest != nil {
		return errors.Join(cause, rest)
	}
	return cause
}
