package container

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// The paths a fetch's container sees its input and staging directories at.
const (
	fetchInput   = "/fetch/input"
	fetchStaging = "/fetch/staging"
)

// fetchCloseWait bounds the Close that ends a fetch's container when the
// fetch's context is already done. It runs on a context of its own.
const fetchCloseWait = 30 * time.Second

// fetchName is the name of a fetch's container: fetchPrefix and 12 random hex
// digits. A variable, so a test can name the container its fake answers.
var fetchName = func() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("container: a fetch's name: %w", err)
	}
	return fetchPrefix + hex.EncodeToString(b[:]), nil
}

// FetchRunner runs a fetch's commands in a fresh container: a fetch.Runner.
type FetchRunner struct {
	// Config is the container's template: Image, Runtime, RuntimeName, User,
	// Limits, Labels, Tmpfs, Env and Proxy are used. Name, WorkDir, Mounts and
	// Network are the runner's own, set per job, so a template that sets
	// Mounts, Name, WorkDir, or a Network mode or hosts is refused.
	Config Config
	// Options are New's options (the lock directory, the docker seam).
	Options []Option
}

// Run runs job's commands in a fresh container made from the template, and
// ends the container when the job ends. The job's input and staging
// directories are bound read-write at /fetch/input and /fetch/staging; a link
// among them is followed first, since the bind takes the directory it names.
// The commands start in /fetch/input joined with job.Dir, which must be a
// directory under the input (an absolute one, one that leaves it, or one the
// input does not hold, is refused before docker is asked anything). A job with
// no hosts runs with no network and no proxy; a job with hosts runs on an
// allow network through the template's Proxy, which is then required. Its
// environment is the template's Env, then the job's variables with {staging}
// expanded to /fetch/staging; a name given twice keeps the later value.
//
// The commands run in order, each with no shell, as the template's user, in a
// container whose root is read-only. HOME comes from the template's Env and
// should be a Tmpfs path. Docker applies the image's own ENV (its PATH, say) to
// the container; the template's Env adds to it, and a name Env sets takes Env's
// value. ImageEnv reads the image's variables for a caller that wants to see
// them.
//
// The first command that exits non-zero ends the job: Result names it, its
// exit status and the last bytes of output so far, and the commands after it
// do not run. A Run that cannot run the job at all (the template or the job
// refused, docker failed, or the context ended) is an error. The container and
// its lock file are removed when the job ends. When that removal fails, the
// job's error is the removal's only if every command ran; the container and
// its lock file are then left for Sweep to find, which takes them as a one-shot
// run's.
func (r FetchRunner) Run(ctx context.Context, job fetch.Job) (fetch.Result, error) {
	cfg, err := r.jobConfig(job)
	if err != nil {
		return fetch.Result{}, err
	}
	if len(job.Commands) == 0 {
		return fetch.Result{}, nil
	}
	c, err := newContainer(ctx, cfg, r.Options, true)
	if err != nil {
		return fetch.Result{}, fmt.Errorf("fetch runner: %w", err)
	}
	res, err := runFetchCommands(ctx, c, job.Commands)
	cerr := closeFetch(ctx, c)
	if err != nil {
		return fetch.Result{}, err
	}
	if res.Failed != "" {
		return res, nil
	}
	if cerr != nil {
		return fetch.Result{}, fmt.Errorf("fetch runner: closing the container: %w", cerr)
	}
	return res, nil
}

// jobConfig is the configuration of job's container: the template with the
// runner's own parts set for the job. It refuses, before any docker call, a
// template that sets a part the runner owns, a Dir that is not a directory under
// the input, and hosts with no proxy in the template.
func (r FetchRunner) jobConfig(job fetch.Job) (Config, error) {
	t := r.Config
	switch {
	case len(t.Mounts) > 0:
		return Config{}, errors.New("container: a fetch runner's template sets Mounts; the runner mounts the job's input and staging itself")
	case t.Name != "":
		return Config{}, fmt.Errorf("container: a fetch runner's template sets Name %q; the runner names its containers itself", t.Name)
	case t.WorkDir != "":
		return Config{}, fmt.Errorf("container: a fetch runner's template sets WorkDir %q; the runner starts the commands in the job's directory", t.WorkDir)
	case t.Network.Mode != "":
		return Config{}, fmt.Errorf("container: a fetch runner's template sets the network mode %q; the job's hosts set it", t.Network.Mode)
	case len(t.Network.Hosts) > 0:
		return Config{}, fmt.Errorf("container: a fetch runner's template sets network hosts %q; the job's hosts set them", t.Network.Hosts)
	}
	dir, err := fetchDir(job.Dir)
	if err != nil {
		return Config{}, err
	}
	input, err := resolvedDir("input", job.Input)
	if err != nil {
		return Config{}, err
	}
	staging, err := resolvedDir("staging", job.Staging)
	if err != nil {
		return Config{}, err
	}
	if err := checkFetchDir(input, dir); err != nil {
		return Config{}, err
	}
	name, err := fetchName()
	if err != nil {
		return Config{}, err
	}
	cfg := t.clone()
	cfg.Name = name
	cfg.WorkDir = path.Join(fetchInput, dir)
	cfg.Mounts = []Mount{
		{Source: input, Target: fetchInput, Role: workspace.RoleProject},
		{Source: staging, Target: fetchStaging, Role: workspace.RoleCache},
	}
	cfg.Env = fetchEnv(t.Env, fetch.ExpandStaging(job.Env, fetchStaging))
	if len(job.Hosts) == 0 {
		cfg.Network = Network{Mode: NetworkNone}
		cfg.Proxy = nil
		return cfg, nil
	}
	if t.Proxy == nil {
		return Config{}, errors.New("container: a fetch with hosts needs the fetch runner's template to set Proxy: the commands reach their hosts only through the egress proxy")
	}
	cfg.Network = Network{Mode: NetworkAllow, Hosts: slices.Clone(job.Hosts)}
	return cfg, nil
}

// resolvedDir is the host directory p names, with its links followed. A bind
// mount takes a resolved path (Mount.source refuses a link), so a job whose
// input or staging is a link is bound at the directory it names. field names
// the part in the error.
func resolvedDir(field, p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("container: a fetch's %s is empty", field)
	}
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", fmt.Errorf("container: a fetch's %s %q: %w", field, p, err)
	}
	return r, nil
}

// checkFetchDir refuses dir, a directory under input (see fetchDir), unless it
// is a directory the input holds. The check goes through an os.Root on input,
// so a link that leaves the input is refused as a missing directory is. A
// missing one is refused here, since docker would create it, as root, when it
// starts the commands in it.
func checkFetchDir(input, dir string) error {
	root, err := os.OpenRoot(input)
	if err != nil {
		return fmt.Errorf("container: a fetch's input %q: %w", input, err)
	}
	defer root.Close()
	fi, err := root.Stat(dir)
	if err != nil {
		return fmt.Errorf("container: a fetch's directory %q is not under the input: %w", dir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("container: a fetch's directory %q under the input is not a directory", dir)
	}
	return nil
}

// fetchDir is a job's Dir as a directory under the input, slash-separated:
// "." for "" and ".". An absolute Dir, or one that leaves the input, is an
// error.
func fetchDir(dir string) (string, error) {
	if dir == "" {
		return ".", nil
	}
	if path.IsAbs(dir) || filepath.IsAbs(filepath.FromSlash(dir)) {
		return "", fmt.Errorf("container: a fetch's directory %q is absolute; it must be under the input", dir)
	}
	if !filepath.IsLocal(filepath.FromSlash(dir)) {
		return "", fmt.Errorf("container: a fetch's directory %q leaves the input", dir)
	}
	return path.Clean(dir), nil
}

// fetchEnv is the template's variables then the job's, as NAME=value entries,
// each name once: a name given again later takes the later value, and keeps
// the place of its first entry.
func fetchEnv(template, job []string) []string {
	var out []string
	at := make(map[string]int)
	for _, kv := range append(slices.Clone(template), job...) {
		name, _, _ := strings.Cut(kv, "=")
		if i, ok := at[name]; ok {
			out[i] = kv
			continue
		}
		at[name] = len(out)
		out = append(out, kv)
	}
	return out
}

// runFetchCommands runs commands in c, in order, and stops at the first that
// exits non-zero. Its output is the last fetch.MaxOutput bytes the commands
// wrote, each command's standard output and standard error as docker reads
// them, apart, so not always in the order they were written: the runner needs
// no shell in its image, so they are not joined (JoinOutput). An error is a
// command that did not run to an exit (docker failed or the context ended).
func runFetchCommands(ctx context.Context, c *Container, commands [][]string) (fetch.Result, error) {
	out := newTail(fetch.MaxOutput)
	for i, argv := range commands {
		exit, err := c.ExecStream(ctx, argv, nil, "", nil, out, out)
		if err != nil {
			return fetch.Result{}, fmt.Errorf("fetch runner: command %q: %w", strings.Join(argv, " "), err)
		}
		if exit != 0 {
			return fetch.Result{Ran: i, Failed: strings.Join(argv, " "), Exit: exit, Output: out.text()}, nil
		}
	}
	return fetch.Result{Ran: len(commands), Output: out.text()}, nil
}

// tail keeps the last limit bytes written to it. A command's standard output
// and standard error are written to it from two goroutines, so it is guarded
// by a mutex. It holds at most twice limit before it drops the older bytes,
// so a long output costs little memory.
type tail struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

// newTail is a tail that keeps the last limit bytes.
func newTail(limit int) *tail {
	return &tail{limit: limit}
}

// Write keeps p, then the last limit bytes of all it was given.
func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > 2*t.limit {
		t.buf = slices.Clone(t.buf[len(t.buf)-t.limit:])
	}
	return len(p), nil
}

// text is the last limit bytes written, as a string.
func (t *tail) text() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf[max(0, len(t.buf)-t.limit):])
}

// closeFetch ends c. It runs on ctx when ctx is live, and on a context of its
// own, fetchCloseWait long, when ctx is done, so a cancelled fetch still
// removes its container. A clean end removes the lock file too. A failed end
// releases the lock and keeps the container and its file for Sweep.
func closeFetch(ctx context.Context, c *Container) error {
	cctx := ctx
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		cctx, cancel = context.WithTimeout(context.Background(), fetchCloseWait)
		defer cancel()
	}
	err := c.closeWith(cctx, true)
	if err != nil {
		c.abandon()
	}
	return err
}
