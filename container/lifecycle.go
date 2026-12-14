package container

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ErrLocked is what New returns when another open file holds the lock of
// the container's name, in this process or another.
var ErrLocked = errors.New("container: the lock is held")

// Timings of the start and of Run's removal, vars so a test can shorten them.
var (
	// startWait is how long New waits for a started container to run.
	startWait = 30 * time.Second
	// pollEvery is how often New asks whether the container runs yet.
	pollEvery = 100 * time.Millisecond
	// removeWait bounds the docker rm that ends a cancelled Run's container.
	// It runs on a context of its own, so a cancelled context cannot stop it.
	removeWait = 5 * time.Second
)

// Option configures New, Run, Remove, List or Sweep. Each takes the ones
// it uses and ignores the rest.
type Option func(*options)

type options struct {
	docker  Docker
	lockDir string
	reuse   bool
}

// WithDocker runs the docker commands through d instead of the CLI. A test
// gives a fake.
func WithDocker(d Docker) Option {
	return func(o *options) { o.docker = d }
}

// WithLockDir keeps the lock files in dir, made when missing. The default is
// os.UserCacheDir()/agentworkspace/containers.
func WithLockDir(dir string) Option {
	return func(o *options) { o.lockDir = dir }
}

// WithReuse lets New use a container of the configuration's name that is
// running and was made from the same configuration, instead of refusing it.
func WithReuse() Option {
	return func(o *options) { o.reuse = true }
}

func newOptions(opts []Option) options {
	o := options{docker: CLI{}}
	for _, f := range opts {
		f(&o)
	}
	return o
}

// lockDirectory is o's lock directory, the default when none was given.
func (o options) lockDirectory() (string, error) {
	if o.lockDir != "" {
		return o.lockDir, nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("container: no lock directory: %w; give WithLockDir", err)
	}
	return filepath.Join(cache, "agentworkspace", "containers"), nil
}

// Container is a container this process holds: made, or reused, by New, and
// ended by Close. It holds the container's lock until Close, so no other
// process can use the name meanwhile.
type Container struct {
	cfg    Config
	docker Docker
	id     string

	mu     sync.Mutex
	lock   *os.File // nil once released
	closed bool
}

// New makes the container cfg describes and waits until it runs, or, with
// WithReuse, uses the running one of its name made from the same
// configuration. It takes the container's lock first, and refuses with
// ErrLocked when another open file holds it. It refuses a container of the
// name that this package did not make, one it made from another
// configuration, one not running, and, without WithReuse, one it made. A
// container New makes is removed again when it does not start. The lock is
// released by Close, or when New fails.
func New(ctx context.Context, cfg Config, opts ...Option) (*Container, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	o := newOptions(opts)
	dir, err := o.lockDirectory()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("container: lock directory: %w", err)
	}
	f, err := tryLock(lockPath(dir, cfg.Name), true)
	if err != nil {
		if errors.Is(err, ErrLocked) {
			return nil, fmt.Errorf("container: %q is held by another process (its lock is %s): %w", cfg.Name, lockPath(dir, cfg.Name), ErrLocked)
		}
		return nil, fmt.Errorf("container: lock %q: %w", cfg.Name, err)
	}
	c := &Container{cfg: cfg, docker: o.docker, lock: f}
	if err := c.start(ctx, o.reuse); err != nil {
		c.release()
		return nil, err
	}
	return c, nil
}

// start makes the container, or finds the one of its name it may reuse.
func (c *Container) start(ctx context.Context, reuse bool) error {
	name := c.cfg.Name
	have, err := findNamed(ctx, c.docker, name)
	if err != nil {
		return err
	}
	if have != nil {
		switch {
		case !have.labelled:
			return fmt.Errorf("container: %q is a container this package did not make; choose another name", name)
		case !reuse:
			return fmt.Errorf("container: %q is a container this package made; remove it with Remove, or give WithReuse to use it", name)
		case have.config != c.cfg.configHash():
			return fmt.Errorf("container: %q was made from another configuration; remove it with Remove and start again", name)
		case have.state != "running":
			return fmt.Errorf("container: %q is %s, not running; remove it with Remove and start again", name, have.state)
		}
		c.id = have.id
		return nil
	}
	runArgs, err := c.cfg.RunArgs()
	if err != nil {
		return err
	}
	out, err := dockerOutput(ctx, c.docker, runArgs, nil)
	if err != nil {
		return err
	}
	c.id = strings.TrimSpace(string(out))
	if err := waitRunning(ctx, c.docker, name); err != nil {
		// Best effort: the container is ours, and the error is the start.
		c.docker.Run(context.WithoutCancel(ctx), []string{"rm", "-f", "-v", name}, nil, nil, nil)
		return err
	}
	return nil
}

// waitRunning polls docker until the container name runs, for up to startWait.
// A container that exits on the way is an error at once.
func waitRunning(ctx context.Context, d Docker, name string) error {
	deadline := time.Now().Add(startWait)
	for {
		out, err := dockerOutput(ctx, d, []string{"inspect", "-f", "{{.State.Running}} {{.State.Status}}", name}, nil)
		if err != nil {
			return err
		}
		switch f := strings.Fields(string(out)); {
		case len(f) == 2 && f[0] == "true":
			return nil
		case len(f) == 2 && (f[1] == "exited" || f[1] == "dead"):
			return fmt.Errorf("container: %q stopped on start (%s)", name, f[1])
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("container: %q did not run within %s", name, startWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// ID is the container's full id, as docker gives it.
func (c *Container) ID() string { return c.id }

// Name is the container's name.
func (c *Container) Name() string { return c.cfg.Name }

// Config is the configuration the container was made from. Its slices are
// shared with the container's, so a caller does not change them.
func (c *Container) Config() Config { return c.cfg }

// ExecArgv is the command line Config.ExecArgv gives, and its error.
func (c *Container) ExecArgv(argv, env []string, dir string) ([]string, error) {
	return c.cfg.ExecArgv(argv, env, dir)
}

// Exec runs argv in the container as one process, with env added to its
// environment and dir as its directory (the work directory when empty),
// feeding it stdin when stdin is not nil. It returns what the command wrote
// to standard output and standard error (each bounded at MaxOutput, with a
// marker line when cut) and the command's exit code, which is docker's: an exit code
// is not an error. The error is for a command that did not run to an exit
// (docker failed, the context ended, or the container is closed). A command a
// caller starts that keeps running after argv exits is ended at Close.
func (c *Container) Exec(ctx context.Context, argv, env []string, dir string, stdin io.Reader) (stdout, stderr []byte, exit int, err error) {
	var so, se capture
	exit, err = c.ExecStream(ctx, argv, env, dir, stdin, &so, &se)
	return so.bytes(), se.bytes(), exit, err
}

// ExecStream is Exec with the command's standard output and standard error
// written to stdout and stderr as it prints them, nothing kept, so a caller
// may stream a large output. The exit code and the error are Exec's.
func (c *Container) ExecStream(ctx context.Context, argv, env []string, dir string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if err := c.checkOpen(); err != nil {
		return -1, err
	}
	// ExecArgv starts with "docker", which the Docker seam does not take.
	full, err := c.ExecArgv(argv, env, dir)
	if err != nil {
		return -1, err
	}
	return c.docker.Run(ctx, full[1:], stdin, stdout, stderr)
}

// Close ends the container with docker rm -f -v and releases the lock. A
// container that is already gone counts as ended. When docker fails, Close
// keeps the container's lock and returns the error, so a later Close can
// try again. Close after a successful Close does nothing.
func (c *Container) Close(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	if _, err := dockerOutput(ctx, c.docker, []string{"rm", "-f", "-v", c.cfg.Name}, nil); err != nil && !noSuchContainer(err) {
		return err
	}
	c.closed = true
	return c.releaseLocked()
}

// checkOpen is an error once Close has ended the container.
func (c *Container) checkOpen() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return fmt.Errorf("container: %q is closed", c.cfg.Name)
	}
	return nil
}

// release gives back the lock, for a New that failed.
func (c *Container) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.releaseLocked()
}

func (c *Container) releaseLocked() error {
	if c.lock == nil {
		return nil
	}
	err := unlock(c.lock)
	c.lock = nil
	return err
}

// Run runs argv once in a fresh container of cfg's image and configuration,
// removed when argv ends, and returns what it wrote (bounded, as Exec's is)
// and its exit code. The container gets a random name of its own (cfg.Name
// is ignored), so runs do not collide. Its lock is not taken; it is not a
// container New keeps. See RunStream for a run whose output is streamed.
func Run(ctx context.Context, cfg Config, argv []string, stdin io.Reader, opts ...Option) (stdout, stderr []byte, exit int, err error) {
	var so, se capture
	exit, err = RunStream(ctx, cfg, argv, stdin, &so, &se, opts...)
	return so.bytes(), se.bytes(), exit, err
}

// RunStream is Run with the command's standard output and standard error
// written to stdout and stderr as it prints them, nothing kept. When ctx ends
// first, the docker run ends with it, and the container it made is removed by
// its name with docker rm -f -v, on a context of its own (removeWait): the
// docker run alone would leave the container running.
func RunStream(ctx context.Context, cfg Config, argv []string, stdin io.Reader, stdout, stderr io.Writer, opts ...Option) (int, error) {
	name, err := randomName()
	if err != nil {
		return -1, err
	}
	cfg.Name = name
	oneShot, err := cfg.OneShotArgs(argv)
	if err != nil {
		return -1, err
	}
	d := newOptions(opts).docker

	done := make(chan struct{})
	removed := make(chan error, 1)
	go func() {
		// Either event ends the wait; when both are ready, the context's
		// end still means the container must be removed.
		select {
		case <-ctx.Done():
		case <-done:
		}
		if ctx.Err() == nil {
			removed <- nil
			return
		}
		rctx, cancel := context.WithTimeout(context.Background(), removeWait)
		defer cancel()
		_, err := dockerOutput(rctx, d, []string{"rm", "-f", "-v", name}, nil)
		if err != nil && !noSuchContainer(err) {
			removed <- err
			return
		}
		removed <- nil
	}()
	exit, err := d.Run(ctx, oneShot, stdin, stdout, stderr)
	close(done)
	removeErr := <-removed
	if err != nil && ctx.Err() != nil {
		exit, err = -1, ctx.Err()
	}
	if removeErr != nil {
		exit = -1
		err = errors.Join(err, fmt.Errorf("container: removing %q: %w", name, removeErr))
	}
	return exit, err
}

// Info is a container of this package's, as List finds it.
type Info struct {
	Name    string
	ID      string
	Running bool
	Labels  map[string]string
}

// List is the containers carrying this package's label, running or not.
func List(ctx context.Context, d Docker) ([]Info, error) {
	out, err := dockerOutput(ctx, d, []string{"ps", "-a", "--no-trunc", "--filter", "label=" + label + "=1", "--format", "{{.ID}}"}, nil)
	if err != nil {
		return nil, err
	}
	ids := lines(out)
	if len(ids) == 0 {
		return nil, nil
	}
	args := append([]string{"inspect", "--type", "container", "-f", `{{.Name}}` + "\t" + `{{.Id}}` + "\t" + `{{.State.Running}}` + "\t" + `{{json .Config.Labels}}`}, ids...)
	out, err = dockerOutput(ctx, d, args, nil)
	if err != nil {
		return nil, err
	}
	var infos []Info
	for _, line := range rows(out) {
		f := strings.SplitN(line, "\t", 4)
		if len(f) != 4 {
			return nil, fmt.Errorf("container: docker inspect gave %q", line)
		}
		var labels map[string]string
		if err := json.Unmarshal([]byte(f[3]), &labels); err != nil {
			return nil, fmt.Errorf("container: labels of %s: %w", f[0], err)
		}
		infos = append(infos, Info{Name: strings.TrimPrefix(f[0], "/"), ID: f[1], Running: f[2] == "true", Labels: labels})
	}
	return infos, nil
}

// Remove ends and removes the container of name with docker rm -f. It
// refuses a container of that name this package did not make, and does
// nothing when there is none. It takes no lock: a container another process
// holds is removed too, as Remove is asked for by name.
func Remove(ctx context.Context, d Docker, name string) error {
	have, err := findNamed(ctx, d, name)
	if err != nil || have == nil {
		return err
	}
	if !have.labelled {
		return fmt.Errorf("container: %q is a container this package did not make; not removed", name)
	}
	_, err = dockerOutput(ctx, d, []string{"rm", "-f", "-v", have.id}, nil)
	return err
}

// Sweep removes the containers this package made whose owner is gone: those
// with a lock file in lockDir that no open file holds. A container with no
// lock file was not made by New and is left alone; one whose lock is held
// belongs to a live process. It holds each lock while it removes its
// container, so a New of the same name cannot start between. It returns the
// names it removed.
func Sweep(ctx context.Context, d Docker, lockDir string) ([]string, error) {
	infos, err := List(ctx, d)
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, in := range infos {
		f, err := tryLock(lockPath(lockDir, in.Name), false)
		if errors.Is(err, ErrLocked) {
			continue
		}
		if err != nil {
			return removed, err
		}
		if f == nil {
			continue
		}
		// By id, the one listed: a container of the name made since is not it.
		_, err = dockerOutput(ctx, d, []string{"rm", "-f", "-v", in.ID}, nil)
		if uerr := unlock(f); err == nil {
			err = uerr
		}
		if err != nil {
			return removed, err
		}
		removed = append(removed, in.Name)
	}
	return removed, nil
}

// named is the container of a name docker lists, as findNamed reports it.
type named struct {
	id, state, config string
	labelled          bool
}

// findNamed is the container docker lists under name, or nil when there is
// none. Its names are matched exactly, not by docker's pattern.
func findNamed(ctx context.Context, d Docker, name string) (*named, error) {
	format := `{{.Names}}` + "\t" + `{{.ID}}` + "\t" + `{{.State}}` + "\t" + `{{.Label "` + label + `"}}` + "\t" + `{{.Label "` + configLabel + `"}}`
	out, err := dockerOutput(ctx, d, []string{"ps", "-a", "--no-trunc", "--filter", "name=^" + name + "$", "--format", format}, nil)
	if err != nil {
		return nil, err
	}
	for _, line := range rows(out) {
		f := strings.Split(line, "\t")
		if len(f) == 5 && f[0] == name {
			return &named{id: f[1], state: f[2], labelled: f[3] == "1", config: f[4]}, nil
		}
	}
	return nil, nil
}

// dockerOutput runs docker through d and returns its standard output, kept
// bounded. A command that could not run, or that exited with a non-zero code,
// is an error: a dockerFailure for the code, which carries the first lines of
// its standard error.
func dockerOutput(ctx context.Context, d Docker, args []string, stdin io.Reader) ([]byte, error) {
	var so, se capture
	exit, err := d.Run(ctx, args, stdin, &so, &se)
	switch {
	case err != nil:
		return so.bytes(), err
	case exit != 0:
		return so.bytes(), &dockerFailure{sub: subcommand(args), exit: exit, msg: firstLines(se.text(), 3)}
	}
	return so.bytes(), nil
}

// noSuchContainer reports whether docker said the container is not there.
func noSuchContainer(err error) bool {
	return err != nil && strings.Contains(err.Error(), "No such container")
}

// lines is the non-blank lines of out, trimmed.
func lines(out []byte) []string {
	var ls []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			ls = append(ls, line)
		}
	}
	return ls
}

// rows is the non-empty lines of out, each as it is: a row of tab-separated
// fields may end in an empty one, which trimming would drop.
func rows(out []byte) []string {
	var rs []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if line = strings.TrimSuffix(line, "\r"); line != "" {
			rs = append(rs, line)
		}
	}
	return rs
}

// randomName is a fresh name for a one-shot run.
func randomName() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("container: a run's name: %w", err)
	}
	return "agentworkspace-run-" + hex.EncodeToString(b[:]), nil
}
