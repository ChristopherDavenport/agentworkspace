package agentworkspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Local is a directory on this machine. Every file operation goes
// through an os.Root, which the kernel-facing layer of the standard
// library keeps from following a name out of the directory, so a link
// inside it that points outside is refused rather than followed. A
// process it runs is not confined: a shell reaches whatever the user
// does, and the policy is what stands in front of it.
//
// The one exception is WithFollowLinks's dirs. A name the root refuses
// as leaving is walked element by element through the roots, each
// link's target read through the root of the dir it is in; a link
// that leads, absolute or relative, into a followed dir is followed,
// and the rest of the name acted on through an os.Root opened on that
// dir. Inside a followed dir the same holds: a link, or a "..", that
// leads out of it is followed only into the workspace or another
// followed dir, and is ErrOutside anywhere else; a name goes through
// at most 40 links. Every act is through some root, the workspace's or
// a followed dir's, never the plain path, so a link changed between
// the walk and the act leads it nowhere else. Reads, listings, stats,
// lstats, readlinks, writes (with the directories above them),
// removes and a command's Dir are followed alike; Exec and Start are
// not confined either way. A followed dir is Local's alone: remote,
// tunnel and mcpworkspace serve whatever the workspace they carry
// does, and have no option of their own.
//
// WithReadRoots's dirs are another matter: they are not followed for
// being read roots, and a name that reaches one through the workspace is
// ErrOutside as any other way out, unless a followed dir holds what it
// reaches. They are read through ReadRootFS alone, each through an
// os.Root of its own, and never written (see ReadRooted).
//
// Local runs on Unix: its processes run in process groups of their
// own, and its files are opened without blocking. Ending a process
// ends its group and, on Linux, the descendants that left it (Reach).
type Local struct {
	root   *os.Root
	dir    string  // as given, absolute and cleaned
	real   string  // dir with its links resolved
	spaces []space // the root's, then WithFollowLinks's dirs'
	read   []space // WithReadRoots's dirs, read through ReadRootFS alone
	env    []string
	host   string

	mu     sync.Mutex
	closed bool
	procs  map[*localProcess]struct{} // started and not yet closed
	conns  map[*localConn]struct{}    // connected and not yet closed
	left   []*group                   // Execs' groups whose command exited by itself and left something running
	watch  bool                       // watchLeft runs
	sys    procOS                     // the process table watchLeft reads: the system's, but in a test
}

var (
	_ Workspace = (*Local)(nil)
	_ Starter   = (*Local)(nil)
	_ Connector = (*Local)(nil)
)

// NewLocal opens dir as a workspace whose processes start with env and
// nothing else: nil is an empty environment, not this process's. A
// product passes this process's environment without its credentials.
func NewLocal(dir string, env []string, opts ...LocalOption) (*Local, error) {
	var cfg localConfig
	for _, o := range opts {
		o(&cfg)
	}
	host := cfg.host
	if cfg.hostSet && host == "" {
		return nil, errors.New("agentworkspace: WithHost needs a name: a local Descriptor always names its host")
	}
	if !cfg.hostSet {
		name, _ := os.Hostname()
		host = hostOr(name)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		real = abs
	}
	follow, err := openSpaces(cfg.follow)
	if err != nil {
		root.Close()
		return nil, err
	}
	spaces := append([]space{{root: root, dir: abs, real: real}}, follow...)
	read, err := openReadRoots(cfg.read, spaces[0])
	if err != nil {
		closeSpaces(spaces)
		return nil, err
	}
	return &Local{root: root, dir: abs, real: real, spaces: spaces, read: read, env: env, host: host, procs: map[*localProcess]struct{}{}, conns: map[*localConn]struct{}{}}, nil
}

// A LocalOption changes how NewLocal opens a workspace.
type LocalOption func(*localConfig)

type localConfig struct {
	host    string
	hostSet bool
	follow  []string
	read    []string
}

// WithHost names this machine in the Descriptor, in place of the
// system's host name, which two machines a session may move between can
// share. NewLocal refuses an empty name.
func WithHost(name string) LocalOption {
	return func(c *localConfig) { c.host, c.hostSet = name, true }
}

// hostOr is name, the system's host name, or, when that is empty, a
// stable name for this machine: "machine-" and 16 hex digits of a
// SHA-256 of a label and the machine ID (/etc/machine-id, then
// /run/machine-id, then D-Bus's, the first that is not empty),
// never the ID itself, which is meant to be kept private; "localhost"
// where there is no machine ID either.
func hostOr(name string) string {
	if name != "" {
		return name
	}
	for _, f := range []string{"/etc/machine-id", "/run/machine-id", "/var/lib/dbus/machine-id"} {
		if id, err := os.ReadFile(f); err == nil && len(bytes.TrimSpace(id)) > 0 {
			sum := sha256.Sum256(append([]byte("agentworkspace host\n"), bytes.TrimSpace(id)...))
			return "machine-" + hex.EncodeToString(sum[:8])
		}
	}
	return "localhost"
}

// Root is the directory, absolute and cleaned.
func (l *Local) Root() string { return l.dir }

// Real is the directory with its links resolved, in which an absolute
// path the model wrote may be spelled.
func (l *Local) Real() string { return l.real }

// Env is the environment its processes start with, a copy: a caller
// that changes it changes nothing a later process starts with.
func (l *Local) Env() []string { return slices.Clone(l.env) }

// Reach is ReachDescendants on Linux while /proc is this process's,
// where Local walks it for the descendants that left a process's group
// before it signals, and ReachGroup otherwise (no /proc, an empty one,
// another PID namespace's, or macOS), where it signals the group alone.
// It is asked of /proc at each call. On either, a descendant whose
// parent exited before the end began is not found.
func (l *Local) Reach() Reach { return reachNow() }

// Descriptor names the local machine: KindLocal, no Ref, Host the
// system's host name as NewLocal found it (or WithHost's, or hostOr's
// fallback when the system gives none), and the root.
func (l *Local) Descriptor() Descriptor {
	return Descriptor{Kind: KindLocal, Host: l.host, Root: l.dir}
}

// Close ends every process Start started that is not closed yet, as
// Process.Close does, and what every Exec's command left running when
// it exited, by the same ladder and as far as Reach goes, and releases
// the directory handle. It returns once they have ended, so it waits
// through the ladder for a leftover that ignores a step: a background
// job of a shell (`cmd &`) ignores SIGINT, so Close takes at least a
// grace (two seconds) after one. What Exec left is ended only where
// Local reads a process table (Linux, while /proc is its own): without
// one it cannot tell the group's ID from one another group has taken
// since, and leaves it running. An Exec still running when Close is
// called ends what it left as it returns, which may be after Close.
func (l *Local) Close() error {
	l.mu.Lock()
	l.closed = true
	procs := make([]*localProcess, 0, len(l.procs))
	for p := range l.procs {
		procs = append(procs, p)
	}
	conns := make([]*localConn, 0, len(l.conns))
	for c := range l.conns {
		conns = append(conns, c)
	}
	left := l.left
	l.left = nil
	l.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
	var wg sync.WaitGroup
	for _, p := range procs {
		wg.Go(func() { p.Close() })
	}
	for _, g := range left {
		wg.Go(g.endLeft)
	}
	wg.Wait()
	return errors.Join(l.root.Close(), closeSpaces(l.spaces[1:]), closeSpaces(l.read))
}

// keepLeft keeps g, an Exec's group whose command exited by itself, for
// Close to end, while anything it left runs, and has watchLeft look at
// it; a workspace already closing ends it now, before the Exec returns,
// which may be after Close has.
func (l *Local) keepLeft(g *group) {
	if !g.leftRunning() {
		return
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		g.endLeft()
		return
	}
	l.left = append(l.left, g)
	if !l.watch {
		l.watch = true
		go l.watchLeft()
	}
	l.mu.Unlock()
}

// leftLook is how often watchLeft looks at what Execs left.
const leftLook = 250 * time.Millisecond

// watchLeft looks at the kept groups every leftLook, so a member one
// starts is remembered while the group's ID is still its own, and lets
// go of a group that two looks in a row found nothing left running in,
// or could not read the table for. It ends at Close, or as soon as no
// group is kept; keepLeft starts it again. A Local never closed whose
// Exec left something that never exits keeps it, and the Local, alive.
func (l *Local) watchLeft() {
	t := time.NewTicker(leftLook)
	defer t.Stop()
	for range t.C {
		if !l.lookLeft() {
			return
		}
	}
}

// lookLeft is one of watchLeft's looks: one read of the process table,
// which every kept group is looked at on, since a read walks every
// process on the host. A group is let go after two looks in a row, not
// one, so a member whose entry a single read could not open (out of
// file descriptors, say) does not drop its group. It reports whether
// any group is still kept; watch is false once none is.
func (l *Local) lookLeft() bool {
	l.mu.Lock()
	if l.closed || len(l.left) == 0 {
		l.watch = false
		l.mu.Unlock()
		return false
	}
	kept := slices.Clone(l.left)
	l.mu.Unlock()
	ps, read := l.sys.procs()
	var gone []*group
	for _, g := range kept {
		if g.look(ps, read) {
			g.misses = 0
		} else if g.misses++; g.misses >= 2 {
			gone = append(gone, g)
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.left = slices.DeleteFunc(l.left, func(g *group) bool { return slices.Contains(gone, g) })
	if l.closed || len(l.left) == 0 {
		l.watch = false
		return false
	}
	return true
}

// FS reads through the root, opening without blocking.
func (l *Local) FS() fs.FS { return localFS{l} }

// WriteFile creates or replaces a regular file under the root.
func (l *Local) WriteFile(_ context.Context, name string, data []byte, perm fs.FileMode) error {
	if err := valid("write", name); err != nil {
		return err
	}
	return l.at(name, true, func(r *os.Root, name string) error { return writeFile(r, name, data, perm) })
}

// writeFile is WriteFile in r.
func writeFile(r *os.Root, name string, data []byte, perm fs.FileMode) error {
	if dir := path.Dir(name); dir != "." {
		if err := r.MkdirAll(dir, 0o755); err != nil {
			// A link in the way reads as "file exists"; the Stat says
			// where it leads.
			if _, serr := r.Stat(dir); serr != nil {
				err = serr
			}
			return err
		}
	}
	// Opened without blocking and checked before it is cut short: a
	// FIFO with no reader would otherwise hang the write, and a device
	// is nothing a tool should write.
	f, err := r.OpenFile(name, os.O_WRONLY|os.O_CREATE|syscall.O_NONBLOCK, perm)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", name)
	}
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	return f.Close()
}

// Remove deletes a file or an empty directory under the root.
func (l *Local) Remove(_ context.Context, name string) error {
	if err := valid("remove", name); err != nil {
		return err
	}
	return l.at(name, false, func(r *os.Root, name string) error { return r.Remove(name) })
}

// Exec runs a command in its own process group. When ctx ends, or
// Command.Timeout, before the command exits, Exec ends it and what it
// started with Local's ladder (SIGINT, then SIGTERM, then SIGKILL, a
// grace apart; see Process) and returns the output so far, with
// ExitCode -1 and Interrupted or TimedOut; one that ends after the
// command exited leaves its status as it was. It waits at most two
// seconds past the command's exit for output its children still hold
// open, and when they hold it past that, returns the output so far and
// the command's status beside ErrCutShort. What a command that exited by
// itself left running is ended by the workspace's Close at the latest
// where Local reads a process table (Linux, while /proc is its own);
// without one it outlives Close, as Close says. A Local that ran an Exec
// is to be closed: until then it watches what the Exec left, while that
// runs.
func (l *Local) Exec(ctx context.Context, c Command) (*Output, error) {
	if c.Terminal != nil {
		return nil, fmt.Errorf("agentworkspace: Exec gives standard output and standard error apart; a terminal is Start's: %w", errors.ErrUnsupported)
	}
	dir, env, prog, err := l.prepare(c)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	run := ctx // the caller's, bounded by the timeout
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		run, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	cmd := exec.Command(prog, c.Args[1:]...)
	cmd.Args[0] = c.Args[0]
	cmd.Dir, cmd.Env = dir, env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Pipes of its own, not exec's, so that the wait returns as the
	// command exits, whatever still holds its output open: its status
	// is known then, and an end that comes after it does not take it
	// for an interrupt. The output is read on for a waitDelay at most.
	var stdout, stderr bytes.Buffer
	var copies []copier
	var mine, theirs []*os.File // the ends this process keeps, and the child's
	fail := func(err error) (*Output, error) {
		closeFiles(mine)
		closeFiles(theirs)
		return nil, err
	}
	var inW *os.File
	if c.Stdin != nil {
		r, w, err := os.Pipe()
		if err != nil {
			return fail(err)
		}
		cmd.Stdin, inW = r, w
		mine, theirs = append(mine, w), append(theirs, r)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return fail(err)
	}
	mine, theirs = append(mine, outR), append(theirs, outW)
	cmd.Stdout = outW
	if c.Stream != nil {
		// One pipe for both, so the stream gets them in their order.
		cmd.Stderr = outW
		copies = append(copies, copier{outR, c.Stream})
	} else {
		errR, errW, err := os.Pipe()
		if err != nil {
			return fail(err)
		}
		mine, theirs = append(mine, errR), append(theirs, errW)
		cmd.Stderr = errW
		copies = append(copies, copier{outR, &stdout}, copier{errR, &stderr})
	}
	if err := cmd.Start(); err != nil {
		return fail(err)
	}
	closeFiles(theirs)
	defer closeFiles(mine)
	g := newGroup(cmd.Process.Pid)
	copied, copyErr := copyAll(copies)
	if inW != nil {
		go func() {
			inW.Write(c.Stdin)
			inW.Close()
		}()
	}
	// The watch ends the command when run ends first. mu orders its
	// start against the command's exit, so the outcome says which came
	// first.
	var (
		mu     sync.Mutex
		exited bool
		cause  error // the caller's error, or the timeout's when it is nil
		ending bool
	)
	reaped := make(chan struct{})
	go func() {
		select {
		case <-reaped:
			return
		case <-run.Done():
		}
		mu.Lock()
		if exited {
			mu.Unlock()
			return
		}
		ending, cause = true, ctx.Err()
		mu.Unlock()
		g.end(func(d time.Duration) bool { return closedWithin(reaped, d) })
	}()
	err = cmd.Wait()
	mu.Lock()
	exited = true
	mu.Unlock()
	close(reaped)
	// Ended, what is left of the group goes; a command that exited by
	// itself keeps what it left running until the workspace's Close
	// (RFC 0001 §6).
	g.reap(ending)
	if !ending {
		l.keepLeft(g)
	}
	cut := !closedWithin(copied, waitDelay)
	if cut {
		for _, cp := range copies {
			cp.r.Close()
		}
		<-copied
	}
	out := &Output{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	switch {
	case ending && cause != nil:
		out.ExitCode, out.Interrupted = -1, true
		return out, cause
	case ending:
		out.ExitCode, out.TimedOut = -1, true
		return out, nil
	case *copyErr != nil:
		return nil, *copyErr
	}
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		return nil, err
	}
	out.ExitCode = cmd.ProcessState.ExitCode()
	if cut {
		// The output so far, its status, and the kind that says the
		// rest was held by what the command left (RFC 0001 §6).
		return out, fmt.Errorf("agentworkspace: exec %s: %w", c.Args[0], ErrCutShort)
	}
	return out, nil
}

// copier copies a pipe's read end to a writer.
type copier struct {
	r *os.File
	w io.Writer
}

// copyAll copies each pipe until its end, and closes the channel it
// returns once all have ended. A writer that fails is not written
// again, but its pipe is still drained, so the process does not block
// on a full one; the first failure is in *err once the channel closes.
func copyAll(copies []copier) (<-chan struct{}, *error) {
	done := make(chan struct{})
	var first error
	var once sync.Once
	var wg sync.WaitGroup
	for _, cp := range copies {
		wg.Go(func() {
			_, err := io.Copy(cp.w, cp.r)
			if err != nil && !errors.Is(err, os.ErrClosed) { // closed is Exec cutting the read short
				once.Do(func() { first = err })
				io.Copy(io.Discard, cp.r)
			}
		})
	}
	go func() {
		wg.Wait()
		close(done)
	}()
	return done, &first
}

// closeFiles closes each file.
func closeFiles(fs []*os.File) {
	for _, f := range fs {
		f.Close()
	}
}

// waitDelay is how long a process's end waits for output that its
// children, killed or not, still hold open.
const waitDelay = 2 * time.Second

// prepare checks a command and returns the directory it runs in, its
// whole environment and the program it runs.
func (l *Local) prepare(c Command) (dir string, env []string, prog string, err error) {
	if len(c.Args) == 0 {
		return "", nil, "", errors.New("agentworkspace: no command")
	}
	dir = l.dir
	if c.Dir != "" {
		if !filepath.IsLocal(c.Dir) {
			return "", nil, "", fmt.Errorf("%w: %s", ErrOutside, c.Dir)
		}
		// Through the root, so a link that leads out is refused as a
		// name that does.
		fi, err := localFS{l}.Stat(c.Dir)
		if err != nil {
			return "", nil, "", err
		}
		if !fi.IsDir() {
			// The kind every wire carries (RFC 0001 §5).
			return "", nil, "", fmt.Errorf("%s is not a directory: %w", c.Dir, fs.ErrInvalid)
		}
		dir = filepath.Join(l.dir, c.Dir)
	}
	env = processEnv(l.env, c.Env)
	if prog, err = lookPath(c.Args[0], env); err != nil {
		return "", nil, "", err
	}
	return dir, env, prog, nil
}

// processEnv is the environment a process starts with: the
// workspace's, with the command's over it name by name. Each name is
// there once, where it first appears, with the last value given it, so
// what the process sees is this rule's and not os/exec's. It is never
// nil, which exec takes as this process's whole environment, the
// credentials the workspace's was built without included.
func processEnv(ws, cmd []string) []string {
	env := make([]string, 0, len(ws)+len(cmd))
	at := make(map[string]int, len(ws)+len(cmd))
	for _, kv := range slices.Concat(ws, cmd) {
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

// lookPath finds the program a command runs as execvp(3) does, but on
// the PATH of env, the environment the process starts with, rather
// than this process's, which is what exec.LookPath reads. A name with
// a slash is used as it is, relative to the command's Dir. A bare name
// is looked for in each absolute entry of PATH in turn; a relative
// entry, the empty one included, is skipped, so a file written into
// the workspace cannot stand in for a program (exec.ErrDot's hazard).
// With no PATH a bare name is not found: there is no default, since a
// container's would differ from this machine's. A name not found is
// fs.ErrNotExist, the kind RFC 0001 §2 gives it, and still
// exec.ErrNotFound, as os/exec says it.
func lookPath(name string, env []string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	var pathList string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			pathList = v
		}
	}
	if name != "" {
		for _, d := range filepath.SplitList(pathList) {
			if !filepath.IsAbs(d) {
				continue
			}
			if p := filepath.Join(d, name); executable(p) {
				return p, nil
			}
		}
	}
	return "", &notFound{&exec.Error{Name: name, Err: exec.ErrNotFound}}
}

// notFound is a program lookPath did not find: os/exec's *exec.Error,
// which says it as exec.ErrNotFound, and fs.ErrNotExist too, so the
// kind crosses every wire.
type notFound struct{ err *exec.Error }

func (e *notFound) Error() string      { return e.err.Error() }
func (e *notFound) Unwrap() error      { return e.err }
func (*notFound) Is(target error) bool { return target == fs.ErrNotExist }

// executable reports whether p is a file this process may execute.
func executable(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir() && syscall.Access(p, 1 /* X_OK */) == nil
}

// localFS is the workspace's files, opened without blocking, through
// the root and the followed dirs' (Local.at).
type localFS struct{ l *Local }

var (
	_ fs.StatFS     = localFS{}
	_ fs.ReadDirFS  = localFS{}
	_ fs.ReadLinkFS = localFS{}
)

func (f localFS) Open(name string) (fs.File, error) {
	if err := valid("open", name); err != nil {
		return nil, err
	}
	var file *os.File
	err := f.l.at(name, true, func(r *os.Root, name string) (err error) {
		file, err = r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		return err
	})
	if err != nil {
		return nil, err
	}
	return file, nil
}

func (f localFS) Stat(name string) (fs.FileInfo, error) {
	if err := valid("stat", name); err != nil {
		return nil, err
	}
	var fi fs.FileInfo
	err := f.l.at(name, true, func(r *os.Root, name string) (err error) {
		fi, err = r.Stat(name)
		return err
	})
	return fi, err
}

func (f localFS) Lstat(name string) (fs.FileInfo, error) {
	if err := valid("lstat", name); err != nil {
		return nil, err
	}
	var fi fs.FileInfo
	err := f.l.at(name, false, func(r *os.Root, name string) (err error) {
		fi, err = r.Lstat(name)
		return err
	})
	return fi, err
}

func (f localFS) ReadLink(name string) (string, error) {
	if err := valid("readlink", name); err != nil {
		return "", err
	}
	var s string
	err := f.l.at(name, false, func(r *os.Root, name string) (err error) {
		s, err = r.Readlink(name)
		return err
	})
	return s, err
}

// ReadDir lists a directory, opened as one and without blocking, so a
// FIFO or a device in its place is an error at once.
func (f localFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if err := valid("readdir", name); err != nil {
		return nil, err
	}
	var file *os.File
	err := f.l.at(name, true, func(r *os.Root, name string) (err error) {
		file, err = r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_DIRECTORY, 0)
		return err
	})
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return file.ReadDir(-1)
}

// valid refuses a name that is not fs.ValidPath: one that is absolute
// or climbs out with ".." leaves, and is ErrOutside as a link out is;
// any other ("a/../b", "a/") is fs.ErrInvalid.
func valid(op, name string) error {
	if fs.ValidPath(name) {
		return nil
	}
	if c := path.Clean(name); path.IsAbs(c) || c == ".." || strings.HasPrefix(c, "../") {
		return fmt.Errorf("%w: %s", ErrOutside, name)
	}
	return &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
}

// outside names the path in an error the root raised for a name that
// leaves, so every way out reads the same and errors.Is ErrOutside.
func outside(name string, err error) error {
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "path escapes from parent") {
		return fmt.Errorf("%w: %s", ErrOutside, name)
	}
	return err
}
