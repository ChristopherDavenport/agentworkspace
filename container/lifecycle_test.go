package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// rule answers a docker call whose arguments, joined by spaces, start with
// prefix. Its outputs are given in order, the last one repeating; err is
// the call's error; block holds the call until its context ends, and started
// hears of each call the rule answers.
type rule struct {
	prefix string
	outs   []string
	// err is the call's error when it could not run, or an exitStatus for
	// a call that ran and exited with its code.
	err error
	// stderr is what the call writes to its standard error.
	stderr  string
	block   bool
	started chan struct{}
	// ctxErr, when set, is sent the context's error as the call begins.
	ctxErr chan error
	// replies, when set, answer the calls in order, the last one repeating,
	// in place of outs, err and stderr.
	replies []reply
	seen    int
}

// reply is one answer of a rule with replies: what the call prints, what it
// writes to its standard error, and its error.
type reply struct {
	out, stderr string
	err         error
}

// fakeDocker records the docker calls it is given and answers them from its
// rules, the first whose prefix matches. A call no rule matches answers
// nothing, with exit 0 and no error, except docker context inspect, which
// answers this machine's socket: the endpoint a fake is assumed to have.
type fakeDocker struct {
	mu    sync.Mutex
	rules []*rule
	calls [][]string
	stdin string
}

func (f *fakeDocker) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	var in string
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		in = string(b)
	}
	joined := strings.Join(args, " ")
	f.mu.Lock()
	f.calls = append(f.calls, slices.Clone(args))
	f.stdin = in
	var out, errOut string
	var err error
	var block bool
	matched := false
	for _, r := range f.rules {
		if !strings.HasPrefix(joined, r.prefix) {
			continue
		}
		matched = true
		if len(r.replies) > 0 {
			rp := r.replies[min(r.seen, len(r.replies)-1)]
			out, errOut, err = rp.out, rp.stderr, rp.err
		} else {
			if len(r.outs) > 0 {
				out = r.outs[min(r.seen, len(r.outs)-1)]
			}
			err, errOut = r.err, r.stderr
		}
		block = r.block
		r.seen++
		if r.started != nil {
			select {
			case r.started <- struct{}{}:
			default:
			}
		}
		if r.ctxErr != nil {
			r.ctxErr <- ctx.Err()
		}
		break
	}
	if !matched && strings.HasPrefix(joined, "context inspect") {
		out = unixEndpoint + "\n"
	}
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return -1, ctx.Err()
	}
	if stdout != nil {
		io.WriteString(stdout, out)
	}
	if stderr != nil {
		io.WriteString(stderr, errOut)
	}
	switch e := err.(type) {
	case nil:
		return 0, nil
	case exitStatus:
		return int(e), nil
	default:
		return -1, err
	}
}

// callsWith is the calls whose arguments start with prefix, joined by spaces.
func (f *fakeDocker) callsWith(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var got []string
	for _, c := range f.calls {
		if j := strings.Join(c, " "); strings.HasPrefix(j, prefix) {
			got = append(got, j)
		}
	}
	return got
}

// exitStatus is a docker command that exited with its code.
type exitStatus int

func (e exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitStatus) ExitCode() int { return int(e) }

// fastPolls shortens New's waits for a test, and restores them after.
func fastPolls(t *testing.T) {
	t.Helper()
	oldStart, oldPoll, oldRemove := startWait, pollEvery, removeWait
	startWait, pollEvery = 2*time.Second, time.Millisecond
	t.Cleanup(func() { startWait, pollEvery, removeWait = oldStart, oldPoll, oldRemove })
}

// testOpts is the options a test gives: the fake, and a lock directory of
// its own, which it returns.
func testOpts(t *testing.T, f *fakeDocker) (string, []Option) {
	t.Helper()
	dir := t.TempDir()
	return dir, []Option{WithDocker(f), WithLockDir(dir)}
}

// lockFree reports whether no open file holds the lock of name in dir.
func lockFree(t *testing.T, dir, name string) bool {
	t.Helper()
	f, err := tryLock(lockPath(dir, name), true)
	if err != nil {
		return false
	}
	unlock(f)
	return true
}

// mustJSON is v as JSON text.
func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// testConfig is typical with the name the tests use.
func testConfig() Config {
	c := typical()
	c.Name = "aw-test"
	return c
}

// unixEndpoint is the docker endpoint the fakes report: this machine's socket.
const unixEndpoint = "unix:///var/run/docker.sock"

// endpointRule answers docker context inspect with endpoint.
func endpointRule(endpoint string) *rule {
	return &rule{prefix: "context inspect", outs: []string{endpoint + "\n"}}
}

// startRules are the answers to a New that makes a container on this machine's
// socket and sees it run at its second poll.
func startRules() []*rule { return startRulesAt(unixEndpoint) }

// startRulesAt is startRules with the docker endpoint given.
func startRulesAt(endpoint string) []*rule {
	return []*rule{
		endpointRule(endpoint),
		{prefix: "ps -a --no-trunc --filter name=", outs: []string{""}},
		{prefix: "run -d", outs: []string{"abc123\n"}},
		{prefix: "inspect -f", outs: []string{"false created", "true running"}},
		{prefix: "inspect --format {{.Image}} abc123", outs: []string{testImageID + "\n"}},
	}
}

// testImageID is the content id the fake says a started container runs.
const testImageID = "sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestNewMakesAndWaits(t *testing.T) {
	fastPolls(t)
	f := &fakeDocker{rules: startRules()}
	dir, opts := testOpts(t, f)
	c, err := New(context.Background(), testConfig(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	if c.ID() != "abc123" || c.Name() != "aw-test" {
		t.Fatalf("ID %q, Name %q", c.ID(), c.Name())
	}
	want := workspace.Descriptor{Kind: workspace.KindContainer, Ref: testImageID, Instance: "abc123", Root: testConfig().WorkDir}
	if d := c.Descriptor(); d != want {
		t.Fatalf("Descriptor() = %+v, want %+v", d, want)
	}
	if n := len(f.callsWith("inspect -f")); n != 2 {
		t.Fatalf("waited with %d inspections, want 2", n)
	}
	if n := len(f.callsWith("context inspect")); n != 1 {
		t.Fatalf("New read the docker endpoint %d times, want once", n)
	}
	owner, err := ownerOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := f.callsWith("run -d --init --name aw-test")
	if len(got) != 1 {
		t.Fatalf("run calls %q", got)
	}
	if !strings.Contains(got[0], "--label "+OwnerLabel+"="+owner) {
		t.Fatalf("run call %q carries no owner label %s", got[0], owner)
	}
	if _, err := os.Stat(lockPath(dir, "aw-test")); err != nil {
		t.Fatalf("no lock file: %v", err)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if got := f.callsWith("rm -f -v abc123"); len(got) != 1 {
		t.Fatalf("rm calls %q, want one, by id", got)
	}
}

func TestNewRefusesAHeldLock(t *testing.T) {
	fastPolls(t)
	f := &fakeDocker{rules: startRules()}
	dir, opts := testOpts(t, f)
	c1, err := New(context.Background(), testConfig(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(context.Background(), testConfig(), opts...); !errors.Is(err, ErrLocked) {
		t.Fatalf("second New: %v, want ErrLocked", err)
	}
	if err := c1.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !lockFree(t, dir, "aw-test") {
		t.Fatal("Close kept the lock")
	}
	c3, err := New(context.Background(), testConfig(), opts...)
	if err != nil {
		t.Fatalf("New after Close: %v", err)
	}
	c3.Close(context.Background())
}

func TestNewRefusesAContainerItDidNotMake(t *testing.T) {
	fastPolls(t)
	f := &fakeDocker{rules: []*rule{
		endpointRule(unixEndpoint),
		{prefix: "ps -a --no-trunc --filter name=", outs: []string{"aw-test\tid9\trunning\t\t\n"}},
	}}
	dir, opts := testOpts(t, f)
	_, err := New(context.Background(), testConfig(), opts...)
	if err == nil || !strings.Contains(err.Error(), "did not make") {
		t.Fatalf("New: %v, want a refusal for an unlabelled container", err)
	}
	if got := f.callsWith("run"); len(got) != 0 {
		t.Fatalf("ran %q beside the refused container", got)
	}
	if !lockFree(t, dir, "aw-test") {
		t.Fatal("a refused New kept the lock")
	}
}

func TestNewRefusesAnExistingContainer(t *testing.T) {
	fastPolls(t)
	tests := []struct {
		name    string
		ours    bool   // the container's owner is this lock directory's
		wantErr string // a fragment of the refusal
	}{
		{"made by this package, by this owner", true, "is a container this package made"},
		{"made by this package, by another owner", false, "another owner"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDocker{}
			dir, opts := testOpts(t, f)
			owner := "feedfacefeedface"
			if tt.ours {
				owner, _ = ownerOf(dir)
			}
			f.rules = []*rule{
				endpointRule(unixEndpoint),
				{prefix: "ps -a --no-trunc --filter name=", outs: []string{"aw-test\tid9\trunning\t1\t" + owner + "\n"}},
			}
			_, err := New(context.Background(), testConfig(), opts...)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("New: %v, want %q", err, tt.wantErr)
			}
			if got := f.callsWith("run"); len(got) != 0 {
				t.Fatalf("ran %q beside the existing container", got)
			}
			if !lockFree(t, dir, "aw-test") {
				t.Fatal("a refused New kept the lock")
			}
		})
	}
}

func TestNewRefusesTheOwnerLabelAsAConfigLabel(t *testing.T) {
	fastPolls(t)
	f := &fakeDocker{rules: startRules()}
	dir, opts := testOpts(t, f)
	cfg := testConfig()
	cfg.Labels = map[string]string{OwnerLabel: "mine"}
	_, err := New(context.Background(), cfg, opts...)
	if err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("New: %v, want the owner label refused", err)
	}
	if got := f.callsWith("run"); len(got) != 0 {
		t.Fatalf("ran %q with the owner label refused", got)
	}
	if !lockFree(t, dir, "aw-test") {
		t.Fatal("a refused New kept the lock")
	}
}

// TestCheckBinds: a writable bind that holds the lock directory, lies in it, or
// holds the proxy's program is refused, the error naming the paths. A read-only
// bind, a volume and a writable bind beside the lock directory are allowed.
func TestCheckBinds(t *testing.T) {
	base := resolvedTempDir(t)
	lock := filepath.Join(base, "locks")
	inside := filepath.Join(lock, "box")
	beside := filepath.Join(base, "beside")
	for _, d := range []string{inside, beside} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name  string
		mount *Mount   // added to the configuration, when not nil
		want  []string // fragments of the error; none means the bind is allowed
	}{
		{"a writable bind of the lock directory's parent", &Mount{Source: base, Target: "/up"}, []string{base, lock}},
		{"a writable bind of the lock directory", &Mount{Source: lock, Target: "/lock"}, []string{lock}},
		{"a writable bind inside the lock directory", &Mount{Source: inside, Target: "/in"}, []string{inside, lock}},
		{"a writable bind holding the proxy's program", &Mount{Source: fixture.root, Target: "/root"}, []string{fixture.root, fixture.binary}},
		{"a read-only bind of the lock directory's parent", &Mount{Source: base, Target: "/up", ReadOnly: true}, nil},
		{"a read-only bind holding the proxy's program", &Mount{Source: fixture.root, Target: "/root", ReadOnly: true}, nil},
		{"a writable bind beside the lock directory", &Mount{Source: beside, Target: "/beside"}, nil},
		{"a volume", &Mount{Source: "gocache", Target: "/cache", Volume: true}, nil},
		{"the configuration's own mounts", nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := allowed()
			if tt.mount != nil {
				cfg.Mounts = append(cfg.Mounts, *tt.mount)
			}
			err := checkBinds(cfg, lock)
			if len(tt.want) == 0 {
				if err != nil {
					t.Fatalf("checkBinds = %v, want nil", err)
				}
				return
			}
			for _, w := range tt.want {
				if err == nil || !strings.Contains(err.Error(), w) {
					t.Fatalf("checkBinds = %v, want an error naming %q", err, w)
				}
			}
		})
	}
}

// TestNewAndRunRefuseAWritableBindOfTheLockDir: New and Run refuse the bind
// before any container is made or run.
func TestNewAndRunRefuseAWritableBindOfTheLockDir(t *testing.T) {
	fastPolls(t)
	base := resolvedTempDir(t)
	lock := filepath.Join(base, "locks")
	cfg := testConfig()
	cfg.Mounts = append(cfg.Mounts, Mount{Source: base, Target: "/up"})
	f := &fakeDocker{rules: startRules()}
	opts := []Option{WithDocker(f), WithLockDir(lock)}
	if _, err := New(context.Background(), cfg, opts...); err == nil || !strings.Contains(err.Error(), "overlaps the lock directory") {
		t.Fatalf("New = %v, want the bind refused", err)
	}
	if _, _, exit, err := Run(context.Background(), cfg, []string{"true"}, nil, opts...); err == nil || exit != -1 || !strings.Contains(err.Error(), "overlaps the lock directory") {
		t.Fatalf("Run = exit %d, %v, want the bind refused", exit, err)
	}
	if got := f.callsWith("run"); len(got) != 0 {
		t.Fatalf("ran %q with the bind refused", got)
	}
	if !lockFree(t, lock, "aw-test") {
		t.Fatal("a refused New kept the lock")
	}
}

// TestNewAndRunRefuseTheReservedLabelPrefix: a label key that begins with the
// package's label prefix is refused, the owner label and the sidecar's included,
// before docker is asked anything.
func TestNewAndRunRefuseTheReservedLabelPrefix(t *testing.T) {
	fastPolls(t)
	for _, key := range []string{OwnerLabel, proxyLabel, label + ".other"} {
		t.Run(key, func(t *testing.T) {
			f := &fakeDocker{rules: startRules()}
			_, opts := testOpts(t, f)
			cfg := testConfig()
			cfg.Labels = map[string]string{key: "x"}
			if _, err := New(context.Background(), cfg, opts...); err == nil || !strings.Contains(err.Error(), "reserved") {
				t.Fatalf("New = %v, want the label refused", err)
			}
			if _, _, exit, err := Run(context.Background(), cfg, []string{"true"}, nil, opts...); err == nil || exit != -1 || !strings.Contains(err.Error(), "reserved") {
				t.Fatalf("Run = exit %d, %v, want the label refused", exit, err)
			}
			if got := f.callsWith(""); len(got) != 0 {
				t.Fatalf("docker was asked %q with the label refused", got)
			}
		})
	}
}

// TestRemoveChecksTheName: Remove refuses a name docker would not take before it
// looks the name up or locks anything, so a name with a path in it makes no lock.
func TestRemoveChecksTheName(t *testing.T) {
	for _, name := range []string{"", "a", "../x", "x/y", "-x"} {
		t.Run(name, func(t *testing.T) {
			f := &fakeDocker{}
			dir, opts := testOpts(t, f)
			if err := Remove(context.Background(), name, opts...); err == nil || !strings.Contains(err.Error(), "container") {
				t.Fatalf("Remove(%q) = %v, want the name refused", name, err)
			}
			if got := f.callsWith(""); len(got) != 0 {
				t.Fatalf("docker was asked %q for a refused name", got)
			}
			if names := lockFiles(t, dir); len(names) != 0 {
				t.Fatalf("a refused name made lock files: %v", names)
			}
		})
	}
}

func TestNewRemovesAFailedStart(t *testing.T) {
	fastPolls(t)
	// A pull's progress comes first and the real error last: the error keeps
	// the end, which is the last five lines.
	pull := "Unable to find image 'example.com/tools:1.2' locally\n"
	for i := 1; i <= 9; i++ {
		pull += fmt.Sprintf("Pulling fs layer %d\n", i)
	}
	tests := []struct {
		name   string
		stderr string
		// after is the container the name holds once the run failed: "" none,
		// "ours" one this owner made, "other" another owner's.
		after   string
		wantRm  bool
		wantErr string
	}{
		{"docker fails to start the container", "docker: Error response from daemon: failed to start\n", "ours", true, "failed to start"},
		{"pull progress before the real error: the real error is kept", pull + "Error response from daemon: manifest unknown\n", "ours", true, "manifest unknown"},
		{"the name is in use by another owner's container", "Conflict. The container name is already in use\n", "other", false, "already in use"},
		{"the failed run left no container", "docker: Error response from daemon: failed\n", "", false, "failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDocker{}
			dir, opts := testOpts(t, f)
			owner, err := ownerOf(dir)
			if err != nil {
				t.Fatal(err)
			}
			// The first look at the name is New's, which finds nothing; the
			// second is the cleanup's, which sees what the failed run left.
			var row string
			switch tt.after {
			case "ours":
				row = "aw-test\tid9\trunning\t1\t" + owner + "\n"
			case "other":
				row = "aw-test\tid9\trunning\t1\tfeedfacefeedface\n"
			}
			f.rules = []*rule{
				endpointRule(unixEndpoint),
				{prefix: "ps -a --no-trunc --filter name=", replies: []reply{{}, {out: row}}},
				{prefix: "run -d", err: exitStatus(125), stderr: tt.stderr},
			}
			_, err = New(context.Background(), testConfig(), opts...)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("New = %v, want an error containing %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), "Unable to find image") {
				t.Fatalf("New kept the pull's progress instead of the error: %v", err)
			}
			wantRm := []string(nil)
			if tt.wantRm {
				wantRm = []string{"rm -f -v id9"}
			}
			if got := f.callsWith("rm"); !slices.Equal(got, wantRm) {
				t.Fatalf("rm calls %q, want %q: by id, and only the owner's", got, wantRm)
			}
			if !lockFree(t, dir, "aw-test") {
				t.Fatal("a failed New kept the lock")
			}
		})
	}
}

// TestNewFailedStartLockFile: a fetch's lock file goes with its failed start
// when the cleanup removed the container, and stays for Sweep when the removal
// failed. A named box's lock file stays either way.
func TestNewFailedStartLockFile(t *testing.T) {
	fastPolls(t)
	tests := []struct {
		name     string
		rmErr    bool // docker rm of the failed run's container fails
		wantFile bool // the lock file is still there after the failed start
	}{
		{name: fetchPrefix + "ab", rmErr: false, wantFile: false},
		{name: fetchPrefix + "cd", rmErr: true, wantFile: true},
		{name: "aw-test", rmErr: false, wantFile: true},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s rm fails=%v", tt.name, tt.rmErr), func(t *testing.T) {
			f := &fakeDocker{}
			dir, opts := testOpts(t, f)
			owner, err := ownerOf(dir)
			if err != nil {
				t.Fatal(err)
			}
			// The first look at the name is New's, which finds nothing; the
			// second is the cleanup's, which sees the container the failed run
			// left, of this owner.
			f.rules = []*rule{
				endpointRule(unixEndpoint),
				{prefix: "ps -a --no-trunc --filter name=", replies: []reply{{}, {out: tt.name + "\tid9\trunning\t1\t" + owner + "\n"}}},
				{prefix: "run -d", err: exitStatus(125), stderr: "docker: Error response from daemon: failed to start\n"},
			}
			if tt.rmErr {
				f.rules = append(f.rules, &rule{prefix: "rm -f -v id9", err: exitStatus(1), stderr: "device busy\n"})
			}
			_, err = newContainer(context.Background(), testConfigNamed(tt.name), opts, true)
			if err == nil {
				t.Fatal("New succeeded with a failed start")
			}
			_, serr := os.Stat(lockPath(dir, tt.name))
			switch {
			case tt.wantFile && serr != nil:
				t.Fatalf("the lock file of %s is gone after a failed start that kept its container: %v", tt.name, serr)
			case !tt.wantFile && !errors.Is(serr, fs.ErrNotExist):
				t.Fatalf("the lock file of %s is still there after a failed start that removed its container: %v", tt.name, serr)
			}
			if !lockFree(t, dir, tt.name) {
				t.Fatal("a failed New kept the lock")
			}
		})
	}
}

// testConfigNamed is testConfig with the name given.
func testConfigNamed(name string) Config {
	c := testConfig()
	c.Name = name
	return c
}

func TestDockerOutputKeepsTheLastLines(t *testing.T) {
	var eight string
	for i := 1; i <= 8; i++ {
		eight += fmt.Sprintf("line %d\n", i)
	}
	tests := []struct {
		name    string
		stderr  string
		want    []string // fragments the error holds
		notWant []string // fragments it must not hold
	}{
		{"the last five lines", eight, []string{"line 4", "line 8"}, []string{"line 3"}},
		{"a long message keeps its end", strings.Repeat("x", 3000) + "\nthe end\n", []string{"the end"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDocker{rules: []*rule{{prefix: "ps", err: exitStatus(1), stderr: tt.stderr}}}
			_, err := dockerOutput(context.Background(), f, []string{"ps"}, nil)
			if err == nil {
				t.Fatal("no error for a failed command")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
			for _, w := range tt.notWant {
				if strings.Contains(err.Error(), w) {
					t.Errorf("error %q holds %q", err, w)
				}
			}
		})
	}
}

// TestDescriptorHostFromTheEndpoint: the descriptor's host is the name of the
// endpoint docker reports, not DOCKER_HOST, which is set here to another host
// to show it is not read.
func TestDescriptorHostFromTheEndpoint(t *testing.T) {
	fastPolls(t)
	tests := []struct {
		name     string
		endpoint string
		host     string
	}{
		{"a local socket", unixEndpoint, ""},
		{"an ssh endpoint", "ssh://me@build.example:22", "build.example"},
		{"a tcp endpoint", "tcp://10.0.0.5:2376", "10.0.0.5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DOCKER_HOST", "ssh://other@elsewhere.example")
			f := &fakeDocker{rules: startRulesAt(tt.endpoint)}
			_, opts := testOpts(t, f)
			cfg := testConfig()
			// Volumes alone: a remote endpoint refuses binds.
			cfg.Mounts = []Mount{{Source: "gocache", Target: "/home/box/.cache", Volume: true}}
			c, err := New(context.Background(), cfg, opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close(context.Background())
			if got := c.Descriptor().Host; got != tt.host {
				t.Fatalf("Descriptor().Host = %q, want %q", got, tt.host)
			}
		})
	}
}

// TestRemoteEndpointRefusesBinds: a bind source is checked on this machine, so
// a configuration with a bind is refused on a remote endpoint, before anything
// is run or locked; volumes are fine there.
func TestRemoteEndpointRefusesBinds(t *testing.T) {
	fastPolls(t)
	tests := []struct {
		name     string
		endpoint string
		volumes  bool // the configuration mounts a volume alone, no bind
		refused  bool
	}{
		{"a local socket with binds", unixEndpoint, false, false},
		{"a tcp endpoint with binds", "tcp://10.0.0.5:2376", false, true},
		{"an ssh endpoint with binds", "ssh://me@build.example", false, true},
		{"a tcp endpoint with volumes alone", "tcp://10.0.0.5:2376", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := typical()
			if tt.volumes {
				cfg.Mounts = []Mount{{Source: "gocache", Target: "/home/box/.cache", Volume: true}}
			}
			f := &fakeDocker{rules: startRulesAt(tt.endpoint)}
			dir, opts := testOpts(t, f)
			c, err := New(context.Background(), cfg, opts...)
			if !tt.refused {
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				c.Close(context.Background())
				return
			}
			if err == nil || !strings.Contains(err.Error(), "bind sources are checked on this machine") {
				t.Fatalf("New = %v, want the binds refused", err)
			}
			if got := f.callsWith("run"); len(got) != 0 {
				t.Fatalf("ran %q beside the refusal", got)
			}
			if names := lockFiles(t, dir); len(names) != 0 {
				t.Fatalf("a refused New made lock files: %v", names)
			}
		})
	}
}

func TestRunRefusesBindsOnARemoteDocker(t *testing.T) {
	f := &fakeDocker{rules: []*rule{endpointRule("tcp://10.0.0.5:2376")}}
	_, opts := testOpts(t, f)
	_, _, exit, err := Run(context.Background(), typical(), []string{"true"}, nil, opts...)
	if err == nil || !strings.Contains(err.Error(), "bind sources are checked on this machine") || exit != -1 {
		t.Fatalf("Run = exit %d, err %v; want -1 and the binds refused", exit, err)
	}
	if got := f.callsWith("run"); len(got) != 0 {
		t.Fatalf("ran %q beside the refusal", got)
	}
}

func TestNewRefusesARunName(t *testing.T) {
	fastPolls(t)
	tests := []struct {
		name string
		want string // a fragment of the refusal
	}{
		{runPrefix + "x", "reserved for one-shot runs"},
		{runPrefix, "reserved for one-shot runs"},
		{fetchPrefix + "x", "reserved for one-shot runs"},
		{fetchPrefix, "reserved for one-shot runs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDocker{rules: startRules()}
			dir, opts := testOpts(t, f)
			cfg := testConfig()
			cfg.Name = tt.name
			_, err := New(context.Background(), cfg, opts...)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("New = %v, want a refusal containing %q", err, tt.want)
			}
			if len(f.calls) != 0 {
				t.Fatalf("docker was called for a refused name: %q", f.calls)
			}
			if names := lockFiles(t, dir); len(names) != 0 {
				t.Fatalf("a refused name left lock files: %v", names)
			}
		})
	}
}

// TestNewReservesTheFetchPrefix: a name with the fetch prefix is refused by New,
// and let through only by newContainer's allowFetch, which FetchRunner passes; a
// name with the one-shot run prefix is refused either way. A refused name makes
// no docker call.
func TestNewReservesTheFetchPrefix(t *testing.T) {
	fastPolls(t)
	tests := []struct {
		name       string
		allowFetch bool
		wantErr    bool
	}{
		{runPrefix + "x", false, true},
		{runPrefix + "x", true, true},
		{fetchPrefix + "x", false, true},
		{fetchPrefix + "x", true, false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s allowFetch=%v", tt.name, tt.allowFetch), func(t *testing.T) {
			f := &fakeDocker{rules: startRules()}
			_, opts := testOpts(t, f)
			cfg := testConfig()
			cfg.Name = tt.name
			c, err := newContainer(context.Background(), cfg, opts, tt.allowFetch)
			if (err != nil) != tt.wantErr {
				t.Fatalf("newContainer = %v, want an error: %v", err, tt.wantErr)
			}
			if err != nil {
				if got := f.callsWith(""); len(got) != 0 {
					t.Fatalf("docker was asked %q for a refused name", got)
				}
				return
			}
			if err := c.Close(context.Background()); err != nil {
				t.Fatalf("Close: %v", err)
			}
		})
	}
}

// TestCheckBindsRefusesTheDefaultLockDir: a writable bind that holds the default
// lock directory, is it, or lies in it is refused beside a lock directory in use
// elsewhere; a writable bind beside the default one is allowed.
func TestCheckBindsRefusesTheDefaultLockDir(t *testing.T) {
	base := resolvedTempDir(t)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	def := filepath.Join(base, "cache", "agentworkspace", "containers")
	inside := filepath.Join(def, "box")
	beside := filepath.Join(base, "cache", "other")
	lock := filepath.Join(base, "locks")
	for _, d := range []string{inside, beside, lock} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name string
		src  string
		want string // a fragment of the error; empty means the bind is allowed
	}{
		{"a writable bind holding the default lock directory", filepath.Join(base, "cache", "agentworkspace"), def},
		{"a writable bind of the default lock directory", def, def},
		{"a writable bind inside the default lock directory", inside, def},
		{"a writable bind beside the default lock directory", beside, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := allowed()
			cfg.Mounts = append(cfg.Mounts, Mount{Source: tt.src, Target: "/x"})
			err := checkBinds(cfg, lock)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("checkBinds = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("checkBinds = %v, want an error naming %q", err, tt.want)
			}
		})
	}
}

func TestNewRemovesAContainerThatStopsOnStart(t *testing.T) {
	fastPolls(t)
	f := &fakeDocker{rules: []*rule{
		endpointRule(unixEndpoint),
		{prefix: "ps -a --no-trunc --filter name=", outs: []string{""}},
		{prefix: "run -d", outs: []string{"abc123\n"}},
		{prefix: "inspect -f", outs: []string{"false exited"}},
	}}
	dir, opts := testOpts(t, f)
	_, err := New(context.Background(), testConfig(), opts...)
	if err == nil || !strings.Contains(err.Error(), "stopped on start") {
		t.Fatalf("New: %v", err)
	}
	if got := f.callsWith("rm -f -v aw-test"); len(got) != 1 {
		t.Fatalf("rm calls %q, want the stopped container removed", got)
	}
	if !lockFree(t, dir, "aw-test") {
		t.Fatal("a failed New kept the lock")
	}
}

func TestNewTimesOutWaitingForARun(t *testing.T) {
	fastPolls(t)
	startWait = 20 * time.Millisecond
	f := &fakeDocker{rules: []*rule{
		endpointRule(unixEndpoint),
		{prefix: "ps -a --no-trunc --filter name=", outs: []string{""}},
		{prefix: "run -d", outs: []string{"abc123\n"}},
		{prefix: "inspect -f", outs: []string{"false created"}},
	}}
	_, opts := testOpts(t, f)
	_, err := New(context.Background(), testConfig(), opts...)
	if err == nil || !strings.Contains(err.Error(), "did not run within") {
		t.Fatalf("New: %v", err)
	}
	if got := f.callsWith("rm -f -v aw-test"); len(got) != 1 {
		t.Fatalf("rm calls %q, want one", got)
	}
}

func TestOwnerOf(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	t.Chdir(a)
	tests := []struct {
		name       string
		dir, other string
		wantSame   bool
	}{
		{"the same directory", a, a, true},
		{"another directory", a, b, false},
		{"a relative name is its absolute path", ".", a, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			x, err := ownerOf(tt.dir)
			if err != nil {
				t.Fatal(err)
			}
			y, err := ownerOf(tt.other)
			if err != nil {
				t.Fatal(err)
			}
			if !ownerIDPattern.MatchString(x) {
				t.Fatalf("owner %q is not 16 lowercase hex digits", x)
			}
			if (x == y) != tt.wantSame {
				t.Fatalf("owners %q and %q: same = %v, want %v", x, y, x == y, tt.wantSame)
			}
		})
	}
}

// TestOwnerFile pins the owner file: made once with a random ID, read back
// after, and an existing file that holds no owner ID is refused, not
// overwritten.
func TestOwnerFile(t *testing.T) {
	const good = "0123456789abcdef"
	tests := []struct {
		name    string
		content *string // the file's content before ownerOf; nil for no file
		wantErr bool
	}{
		{"no file: one is made", nil, false},
		{"a file with an owner ID is read", ptr(good + "\n"), false},
		{"a file with an owner ID and no newline is read", ptr(good), false},
		{"an empty file", ptr(""), true},
		{"uppercase hex", ptr("0123456789ABCDEF\n"), true},
		{"15 digits", ptr("0123456789abcde\n"), true},
		{"17 digits", ptr("0123456789abcdef0\n"), true},
		{"a non-hex digit", ptr("0123456789abcdeg\n"), true},
		{"a second line", ptr(good + "\nx\n"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "locks")
			file := filepath.Join(dir, ownerFile)
			if tt.content != nil {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(*tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			id, err := ownerOf(dir)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ownerOf = %q, %v; want an error: %v", id, err, tt.wantErr)
			}
			if tt.wantErr {
				if b, _ := os.ReadFile(file); string(b) != *tt.content {
					t.Fatalf("the owner file was overwritten: %q", b)
				}
				return
			}
			if !ownerIDPattern.MatchString(id) {
				t.Fatalf("owner %q is not 16 lowercase hex digits", id)
			}
			if tt.content != nil && id != good {
				t.Fatalf("owner %q, want the one the file holds, %q", id, good)
			}
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(string(b)) != id {
				t.Fatalf("the file holds %q, not the owner %q", b, id)
			}
			again, err := ownerOf(dir)
			if err != nil || again != id {
				t.Fatalf("ownerOf again = %q, %v; want %q kept", again, err, id)
			}
		})
	}
}

// ptr is a pointer to s, for a table's optional string.
func ptr(s string) *string { return &s }

func TestExecExitCodes(t *testing.T) {
	cfg := testConfig()
	tests := []struct {
		name     string
		err      error
		out      string
		wantExit int
		wantErr  bool
	}{
		{"exit 0", nil, "ok\n", 0, false},
		{"exit 3 is not an error", exitStatus(3), "", 3, false},
		{"docker could not run", errors.New("docker: not found"), "", -1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDocker{rules: []*rule{{prefix: "exec -i", outs: []string{tt.out}, err: tt.err}}}
			c := &Container{cfg: cfg, docker: f, id: "abc123"}
			out, _, exit, err := c.Exec(context.Background(), []string{"sh", "-c", "exit"}, []string{"A=1"}, "", strings.NewReader("data"))
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if exit != tt.wantExit || string(out) != tt.out {
				t.Fatalf("exit %d out %q, want %d %q", exit, out, tt.wantExit, tt.out)
			}
			// Addressed by id: after a Remove the name may be another container's.
			want := "exec -i --user 1000:1000 -w /work -e A=1 abc123 sh -c exit"
			if got := f.callsWith("exec"); len(got) != 1 || got[0] != want {
				t.Fatalf("calls %q, want %q", got, want)
			}
			if f.stdin != "data" {
				t.Fatalf("stdin %q", f.stdin)
			}
		})
	}
}

func TestExecOnAClosedContainerFails(t *testing.T) {
	f := &fakeDocker{}
	c := &Container{cfg: testConfig(), docker: f, closed: true}
	if _, _, _, err := c.Exec(context.Background(), []string{"true"}, nil, "", nil); err == nil {
		t.Fatal("Exec on a closed container ran")
	}
	if len(f.calls) != 0 {
		t.Fatalf("docker was called: %q", f.calls)
	}
}

func TestCloseReleasesAndRetries(t *testing.T) {
	fastPolls(t)
	t.Run("docker fails: the lock is kept, a retry succeeds", func(t *testing.T) {
		rm := &rule{prefix: "rm -f -v abc123", err: errors.New("docker is down")}
		f := &fakeDocker{rules: append(startRules(), rm)}
		dir, opts := testOpts(t, f)
		c, err := New(context.Background(), testConfig(), opts...)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Close(context.Background()); err == nil {
			t.Fatal("Close with docker down: no error")
		}
		if _, err := New(context.Background(), testConfig(), opts...); !errors.Is(err, ErrLocked) {
			t.Fatalf("New while Close failed: %v, want ErrLocked", err)
		}
		rm.err = nil
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("retry: %v", err)
		}
		if !lockFree(t, dir, "aw-test") {
			t.Fatal("retried Close kept the lock")
		}
	})
	t.Run("a container already gone counts as ended", func(t *testing.T) {
		rm := &rule{prefix: "rm -f -v abc123", err: errors.New("Error response from daemon: No such container: abc123")}
		f := &fakeDocker{rules: append(startRules(), rm)}
		_, opts := testOpts(t, f)
		c, err := New(context.Background(), testConfig(), opts...)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
	t.Run("docker exits with its no-such-container message", func(t *testing.T) {
		// The shape docker's CLI gives: a non-zero exit, the message on
		// standard error.
		rm := &rule{prefix: "rm -f -v abc123", err: exitStatus(1), stderr: "Error response from daemon: No such container: abc123\n"}
		f := &fakeDocker{rules: append(startRules(), rm)}
		_, opts := testOpts(t, f)
		c, err := New(context.Background(), testConfig(), opts...)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
	t.Run("a non-zero exit that is not that message is an error", func(t *testing.T) {
		rm := &rule{prefix: "rm -f -v abc123", err: exitStatus(1), stderr: "Error: device busy\n"}
		f := &fakeDocker{rules: append(startRules(), rm)}
		_, opts := testOpts(t, f)
		c, err := New(context.Background(), testConfig(), opts...)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Close(context.Background()); err == nil || !strings.Contains(err.Error(), "device busy") {
			t.Fatalf("Close = %v, want the stderr named", err)
		}
	})
}

func TestRunKillsOnCancel(t *testing.T) {
	started := make(chan struct{}, 1)
	removeCtx := make(chan error, 1)
	f := &fakeDocker{rules: []*rule{
		endpointRule(unixEndpoint),
		{prefix: "run --rm", block: true, started: started},
		{prefix: "rm -f -v agentworkspace-run-", ctxErr: removeCtx},
	}}
	_, opts := testOpts(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	type result struct {
		exit int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		_, _, exit, err := Run(ctx, testConfig(), []string{"sleep", "9"}, nil, opts...)
		done <- result{exit, err}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the run never started")
	}
	cancel()
	var r result
	select {
	case r = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context ended")
	}
	if !errors.Is(r.err, context.Canceled) || r.exit != -1 {
		t.Fatalf("exit %d, err %v; want -1 and context.Canceled", r.exit, r.err)
	}
	runs := f.callsWith("run --rm")
	if len(runs) != 1 {
		t.Fatalf("run calls %q", runs)
	}
	name := strings.Fields(strings.TrimPrefix(runs[0], "run --rm -i --init --name "))[0]
	if removes := f.callsWith("rm -f -v " + name); len(removes) != 1 {
		t.Fatalf("rm calls %q, want one for %s", removes, name)
	}
	// The removal runs after the run's context ended, so it must have its
	// own context, which is still live.
	if err := <-removeCtx; err != nil {
		t.Fatalf("the removal's context was already over: %v", err)
	}
}

func TestRunReturnsOutputAndExit(t *testing.T) {
	f := &fakeDocker{rules: []*rule{endpointRule(unixEndpoint), {prefix: "run --rm", outs: []string{"hi\n"}, err: exitStatus(2)}}}
	dir, opts := testOpts(t, f)
	out, _, exit, err := Run(context.Background(), testConfig(), []string{"echo", "hi"}, nil, opts...)
	if err != nil || exit != 2 || string(out) != "hi\n" {
		t.Fatalf("out %q exit %d err %v", out, exit, err)
	}
	if n := len(f.callsWith("context inspect")); n != 1 {
		t.Fatalf("Run read the docker endpoint %d times, want once", n)
	}
	runs := f.callsWith("run --rm")
	if len(runs) != 1 || strings.Contains(runs[0], "aw-test") || !strings.Contains(runs[0], "--name agentworkspace-run-") {
		t.Fatalf("run calls %q: the config's name must give way to a run's own", runs)
	}
	owner, err := ownerOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(runs[0], "--label "+OwnerLabel+"="+owner) {
		t.Fatalf("run call %q carries no owner label %s", runs[0], owner)
	}
	// The command exited with a code, so the run's container is removed by
	// its name, though --rm may have removed it already.
	if removes := f.callsWith("rm -f -v agentworkspace-run-"); len(removes) != 1 {
		t.Fatalf("removals of a run that exited 2: %q, want one", removes)
	}
}

func TestList(t *testing.T) {
	f := &fakeDocker{}
	dir, opts := testOpts(t, f)
	owner, err := ownerOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	// aw-a is ours and its lock is held; aw-b is another owner's with no lock
	// file; id3 is gone before docker inspects it; aw-c is ours with a free lock;
	// id5 is a sidecar, which List skips.
	held, err := tryLock(lockPath(dir, "aw-a"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock(held)
	free, err := tryLock(lockPath(dir, "aw-c"), true)
	if err != nil {
		t.Fatal(err)
	}
	unlock(free)
	f.rules = []*rule{
		{prefix: "ps -a --no-trunc --filter label=", outs: []string{"id1\nid2\nid3\nid4\nid5\n"}},
		{prefix: "inspect --type container", replies: []reply{
			{out: "/aw-a\tid1\ttrue\t" + mustJSON(t, map[string]string{"k": "v", OwnerLabel: owner}) + "\n"},
			{out: "/aw-b\tid2\tfalse\t" + mustJSON(t, map[string]string{"x": "y", OwnerLabel: "feedfacefeedface"}) + "\n"},
			{err: exitStatus(1), stderr: "Error: No such object: id3\n"},
			{out: "/aw-c\tid4\tfalse\t" + mustJSON(t, map[string]string{OwnerLabel: owner}) + "\n"},
			{out: "/aw-c-proxy\tid5\ttrue\t" + mustJSON(t, map[string]string{label + ".proxy": "aw-c", OwnerLabel: owner}) + "\n"},
		}},
	}
	infos, err := List(context.Background(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 3 {
		t.Fatalf("infos %+v, want three (id3 skipped, and the sidecar id5 too)", infos)
	}
	a, b, c := infos[0], infos[1], infos[2]
	if a.Name != "aw-a" || a.ID != "id1" || !a.Running || a.Labels["k"] != "v" || a.Owner != owner || !a.Locked {
		t.Errorf("aw-a: %+v", a)
	}
	if b.Name != "aw-b" || b.Running || b.Owner != "feedfacefeedface" || b.Locked {
		t.Errorf("aw-b: %+v", b)
	}
	if c.Name != "aw-c" || c.Running || c.Owner != owner || c.Locked {
		t.Errorf("aw-c: %+v", c)
	}
}

func TestRemove(t *testing.T) {
	// {ours} and {other} in a row stand for this lock directory's owner and
	// another owner's.
	tests := []struct {
		name       string
		row        string // docker's row for the name, empty for none
		held       bool   // another open file holds the container's lock
		wantErr    string
		wantLocked bool
		wantRm     []string
	}{
		{name: "aw-a", row: "aw-a\tid1\trunning\t1\t{ours}\n", wantRm: []string{"rm -f -v id1"}},
		{name: "aw-a", row: "aw-a\tid1\trunning\t1\t{ours}\n", held: true, wantLocked: true},
		{name: "aw-u", row: "aw-u\tid5\trunning\t\t\n", wantErr: "did not make"},
		{name: "aw-o", row: "aw-o\tid6\trunning\t1\t{other}\n", wantErr: "another owner"},
		{name: "aw-gone"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDocker{}
			dir, opts := testOpts(t, f)
			owner, err := ownerOf(dir)
			if err != nil {
				t.Fatal(err)
			}
			row := strings.NewReplacer("{ours}", owner, "{other}", "feedfacefeedface").Replace(tt.row)
			f.rules = []*rule{{prefix: "ps -a --no-trunc --filter name=^" + tt.name + "$", outs: []string{row}}}
			if tt.held {
				h, err := tryLock(lockPath(dir, tt.name), true)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock(h)
			}
			err = Remove(context.Background(), tt.name, opts...)
			switch {
			case tt.wantLocked:
				if !errors.Is(err, ErrLocked) {
					t.Fatalf("Remove = %v, want ErrLocked", err)
				}
			case tt.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Remove = %v, want %q", err, tt.wantErr)
				}
			case err != nil:
				t.Fatalf("Remove: %v", err)
			}
			if got := f.callsWith("rm"); !slices.Equal(got, tt.wantRm) {
				t.Fatalf("rm calls %q, want %q", got, tt.wantRm)
			}
		})
	}
}

// TestRemoveLockFiles: Remove takes a one-shot run's or fetch's lock file away
// with its container and egress, under the lock, and leaves a named box's.
func TestRemoveLockFiles(t *testing.T) {
	tests := []struct {
		name     string
		ours     bool // docker lists a container of this owner under the name
		wantFile bool // the lock file is still there after Remove
	}{
		{name: fetchPrefix + "ab", ours: false, wantFile: false}, // a crashed fetch: no container left
		{name: fetchPrefix + "cd", ours: true, wantFile: false},
		{name: runPrefix + "ef", ours: true, wantFile: false},
		{name: procPrefix + "gh", ours: true, wantFile: false}, // a starter's process
		{name: "aw-box", ours: false, wantFile: true},          // a named box with no container
		{name: "aw-boxed", ours: true, wantFile: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDocker{}
			dir, opts := testOpts(t, f)
			owner, err := ownerOf(dir)
			if err != nil {
				t.Fatal(err)
			}
			var row string
			if tt.ours {
				row = tt.name + "\tid1\trunning\t1\t" + owner + "\n"
			}
			f.rules = []*rule{{prefix: "ps -a --no-trunc --filter name=^" + tt.name + "$", outs: []string{row}}}
			lf, err := tryLock(lockPath(dir, tt.name), true)
			if err != nil {
				t.Fatal(err)
			}
			unlock(lf)
			if err := Remove(context.Background(), tt.name, opts...); err != nil {
				t.Fatalf("Remove: %v", err)
			}
			_, serr := os.Stat(lockPath(dir, tt.name))
			switch {
			case tt.wantFile && serr != nil:
				t.Fatalf("the lock file of %s is gone after Remove: %v", tt.name, serr)
			case !tt.wantFile && !errors.Is(serr, fs.ErrNotExist):
				t.Fatalf("the lock file of %s is still there after Remove: %v", tt.name, serr)
			}
		})
	}
}

// sweepBox is a container a sweep test lists: its name, whether this lock
// directory's owner made it, its labels beside the owner's, and its lock
// file: "none", "free" (a file no open file holds) or "held".
type sweepBox struct {
	name  string
	ours  bool
	extra map[string]string
	lock  string
}

func TestSweep(t *testing.T) {
	both := map[string]string{"test": "docker"}
	tests := []struct {
		name          string
		boxes         []sweepBox
		recoverErr    error
		wantRemoved   []string
		wantRecovered []string
		wantErr       bool
		// nameNow is what the name holds when the sweep has taken the lock: ""
		// the listed container still, "gone" nothing, "another" a container of
		// the same name with another id.
		nameNow string
		// goneLocks are names whose lock file must be gone after the sweep.
		goneLocks []string
	}{
		{
			name:          "a free lock of this owner's is swept",
			boxes:         []sweepBox{{name: "aw-free", ours: true, extra: both, lock: "free"}},
			wantRemoved:   []string{"aw-free"},
			wantRecovered: []string{"aw-free"},
		},
		{
			name:  "a held lock is left",
			boxes: []sweepBox{{name: "aw-held", ours: true, extra: both, lock: "held"}},
		},
		{
			name:  "no lock file is left",
			boxes: []sweepBox{{name: "aw-nolock", ours: true, extra: both, lock: "none"}},
		},
		{
			name:  "another owner's is left, even with a free lock",
			boxes: []sweepBox{{name: "aw-other", ours: false, extra: both, lock: "free"}},
		},
		{
			name:  "a container without every label is left",
			boxes: []sweepBox{{name: "aw-unlab", ours: true, extra: map[string]string{"test": "other"}, lock: "free"}},
		},
		{
			name:          "a recover error leaves the container",
			boxes:         []sweepBox{{name: "aw-free", ours: true, extra: both, lock: "free"}},
			recoverErr:    errors.New("could not keep the output"),
			wantRecovered: []string{"aw-free"},
			wantErr:       true,
		},
		{
			// recover has nothing to take back from a run, so it is not run.
			name:        "a one-shot run's lock goes with its container, without recover",
			boxes:       []sweepBox{{name: "agentworkspace-run-ab", ours: true, extra: both, lock: "free"}},
			wantRemoved: []string{"agentworkspace-run-ab"},
			goneLocks:   []string{"agentworkspace-run-ab"},
		},
		{
			// A starter's process's container is one-shot too: a program that
			// crashed leaves nothing a Sweep does not find.
			name:        "a starter's process is swept without recover, its lock gone",
			boxes:       []sweepBox{{name: procPrefix + "ab", ours: true, extra: both, lock: "free"}},
			wantRemoved: []string{procPrefix + "ab"},
			goneLocks:   []string{procPrefix + "ab"},
		},
		{
			// A fetch's container is one-shot too: no recover, and its lock goes.
			name:        "a fetch's lock goes with its container, without recover",
			boxes:       []sweepBox{{name: fetchPrefix + "ab", ours: true, extra: both, lock: "free"}},
			wantRemoved: []string{fetchPrefix + "ab"},
			goneLocks:   []string{fetchPrefix + "ab"},
		},
		{
			name:  "a name that holds nothing now is left, without recover",
			boxes: []sweepBox{{name: "aw-gone", ours: true, extra: both, lock: "free"}},
			// the listed container is gone when the lock is taken
			nameNow: "gone",
		},
		{
			name:    "a name that moved to another container is left, without recover",
			boxes:   []sweepBox{{name: "aw-moved", ours: true, extra: both, lock: "free"}},
			nameNow: "another",
		},
		{
			name: "several: only the eligible are removed",
			boxes: []sweepBox{
				{name: "aw-a", ours: true, extra: both, lock: "free"},
				{name: "aw-b", ours: true, extra: both, lock: "held"},
				{name: "aw-c", ours: false, extra: both, lock: "free"},
				{name: "aw-d", ours: true, extra: both, lock: "free"},
				{name: "aw-e", ours: true, extra: both, lock: "none"},
			},
			wantRemoved:   []string{"aw-a", "aw-d"},
			wantRecovered: []string{"aw-a", "aw-d"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDocker{}
			dir := t.TempDir()
			owner, err := ownerOf(dir)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			var replies []reply
			// nameRules answer the sweep's look at each name once its lock is
			// taken: the listed container, nothing, or another id.
			var nameRules []*rule
			for _, b := range tt.boxes {
				id := "id-" + b.name
				ids = append(ids, id)
				o := "feedfacefeedface"
				if b.ours {
					o = owner
				}
				labels := map[string]string{OwnerLabel: o}
				for k, v := range b.extra {
					labels[k] = v
				}
				replies = append(replies, reply{out: "/" + b.name + "\t" + id + "\ttrue\t" + mustJSON(t, labels) + "\n"})
				now := b.name + "\t" + id + "\trunning\t1\t" + o + "\n"
				switch tt.nameNow {
				case "gone":
					now = ""
				case "another":
					now = b.name + "\tid-other\trunning\t1\t" + o + "\n"
				}
				nameRules = append(nameRules, &rule{prefix: "ps -a --no-trunc --filter name=^" + b.name + "$", outs: []string{now}})
				switch b.lock {
				case "free":
					lf, err := tryLock(lockPath(dir, b.name), true)
					if err != nil {
						t.Fatal(err)
					}
					unlock(lf)
				case "held":
					h, err := tryLock(lockPath(dir, b.name), true)
					if err != nil {
						t.Fatal(err)
					}
					defer unlock(h)
				}
			}
			f.rules = append([]*rule{
				{prefix: "ps -a --no-trunc --filter label=", outs: []string{strings.Join(ids, "\n") + "\n"}},
				{prefix: "inspect --type container", replies: replies},
				{prefix: "rm -f -v", outs: []string{""}},
			}, nameRules...)
			var recovered []string
			recoverFn := func(_ context.Context, name string) error {
				recovered = append(recovered, name)
				return tt.recoverErr
			}
			removed, err := Sweep(context.Background(), both, recoverFn, WithDocker(f), WithLockDir(dir))
			if (err != nil) != tt.wantErr {
				t.Fatalf("Sweep: %v, want an error: %v", err, tt.wantErr)
			}
			if !slices.Equal(removed, tt.wantRemoved) {
				t.Fatalf("removed %q, want %q", removed, tt.wantRemoved)
			}
			if !slices.Equal(recovered, tt.wantRecovered) {
				t.Fatalf("recovered %q, want %q", recovered, tt.wantRecovered)
			}
			var wantRm []string
			for _, n := range tt.wantRemoved {
				wantRm = append(wantRm, "rm -f -v id-"+n)
			}
			if got := f.callsWith("rm -f"); !slices.Equal(got, wantRm) {
				t.Fatalf("rm calls %q, want %q", got, wantRm)
			}
			for _, n := range tt.goneLocks {
				if _, err := os.Stat(lockPath(dir, n)); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("the lock of %s is still there: %v", n, err)
				}
			}
		})
	}
}

// lockFiles is the names of the lock files in dir, without their .lock suffix.
func lockFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".lock") {
			names = append(names, strings.TrimSuffix(e.Name(), ".lock"))
		}
	}
	return names
}

func TestRunLockFile(t *testing.T) {
	t.Run("a run that ends on its own with exit 0 leaves no lock file", func(t *testing.T) {
		f := &fakeDocker{rules: []*rule{endpointRule(unixEndpoint), {prefix: "run --rm", outs: []string{"hi\n"}}}}
		dir, opts := testOpts(t, f)
		if _, _, _, err := Run(context.Background(), testConfig(), []string{"echo", "hi"}, nil, opts...); err != nil {
			t.Fatal(err)
		}
		if names := lockFiles(t, dir); len(names) != 0 {
			t.Fatalf("lock files left after a run: %v", names)
		}
		if removes := f.callsWith("rm"); len(removes) != 0 {
			t.Fatalf("removal of a run that exited 0: %q", removes)
		}
	})
	t.Run("a run that exits with a code is removed by name, and its lock file goes", func(t *testing.T) {
		f := &fakeDocker{rules: []*rule{endpointRule(unixEndpoint), {prefix: "run --rm", err: exitStatus(1)}}}
		dir, opts := testOpts(t, f)
		_, _, exit, err := Run(context.Background(), testConfig(), []string{"false"}, nil, opts...)
		if err != nil || exit != 1 {
			t.Fatalf("Run = exit %d, err %v; want exit 1 and no error", exit, err)
		}
		names := lockFiles(t, dir)
		if len(names) != 0 {
			t.Fatalf("lock files left after a removed run: %v", names)
		}
		removes := f.callsWith("rm -f -v agentworkspace-run-")
		if len(removes) != 1 {
			t.Fatalf("removals %q, want one by name", removes)
		}
	})
	t.Run("a run that exits with a code whose container cannot be removed keeps its lock file, free", func(t *testing.T) {
		f := &fakeDocker{rules: []*rule{
			endpointRule(unixEndpoint),
			{prefix: "run --rm", err: exitStatus(1)},
			{prefix: "rm -f -v agentworkspace-run-", err: errors.New("docker is down")},
		}}
		dir, opts := testOpts(t, f)
		_, _, exit, err := Run(context.Background(), testConfig(), []string{"false"}, nil, opts...)
		if err == nil || !strings.Contains(err.Error(), "removing") || exit != -1 {
			t.Fatalf("Run = exit %d, err %v; want -1 and the removal named", exit, err)
		}
		names := lockFiles(t, dir)
		if len(names) != 1 {
			t.Fatalf("lock files %v; want the run's one lock file", names)
		}
		if !lockFree(t, dir, names[0]) {
			t.Fatal("the run's lock is still held after Run returned")
		}
	})
	t.Run("a cut-short run whose container cannot be removed keeps its lock file, free", func(t *testing.T) {
		f := &fakeDocker{rules: []*rule{
			endpointRule(unixEndpoint),
			{prefix: "run --rm", block: true},
			{prefix: "rm -f -v agentworkspace-run-", err: errors.New("docker is down")},
		}}
		dir, opts := testOpts(t, f)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, exit, err := Run(ctx, testConfig(), []string{"sleep", "9"}, nil, opts...)
		if err == nil || !strings.Contains(err.Error(), "removing") || exit != -1 {
			t.Fatalf("Run = exit %d, err %v; want -1 and the removal named", exit, err)
		}
		names := lockFiles(t, dir)
		if len(names) != 1 {
			t.Fatalf("lock files %v; want the run's one lock file", names)
		}
		if !lockFree(t, dir, names[0]) {
			t.Fatal("the run's lock is still held after Run returned")
		}
	})
}

func TestConfigIsACopy(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Config)
	}{
		{"env", func(c *Config) { c.Env[0] = "X=changed" }},
		{"mounts", func(c *Config) { c.Mounts[0].Target = "/changed" }},
		{"tmpfs", func(c *Config) { c.Tmpfs[0].Path = "/changed" }},
		{"labels", func(c *Config) { c.Labels["a"] = "changed" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Container{cfg: testConfig()}
			got := c.Config()
			tt.change(&got)
			if !reflect.DeepEqual(c.cfg, testConfig()) {
				t.Fatal("changing the returned Config changed the container's")
			}
		})
	}
}

func TestSweepRefusesNoLabels(t *testing.T) {
	f := &fakeDocker{}
	dir := t.TempDir()
	for _, labels := range []map[string]string{nil, {}} {
		if _, err := Sweep(context.Background(), labels, nil, WithDocker(f), WithLockDir(dir)); err == nil {
			t.Fatalf("Sweep with labels %v ran", labels)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("docker was called: %q", f.calls)
	}
}

// TestCheckEndpointRefusesItsSocket: a local endpoint whose socket is a bind
// source, or lies inside one, is refused; a socket elsewhere is not.
func TestCheckEndpointRefusesItsSocket(t *testing.T) {
	cfg := typical()
	src := cfg.Mounts[0].Source
	tests := []struct {
		name     string
		endpoint string
		refused  bool
	}{
		{"socket inside a bind", "unix://" + src + "/docker.sock", true},
		{"socket is the bind", "unix://" + src, true},
		{"socket elsewhere", "unix:///var/run/docker.sock", false},
		{"a named pipe", "npipe:////./pipe/docker_engine", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkEndpoint(cfg, tt.endpoint)
			if (err != nil) != tt.refused {
				t.Fatalf("checkEndpoint(%q) = %v, want refused %v", tt.endpoint, err, tt.refused)
			}
		})
	}
}

// TestOwnerOfConcurrently: processes making a lock directory's owner file at
// once all read one ID, never a half-written file.
func TestOwnerOfConcurrently(t *testing.T) {
	for range 20 {
		dir := filepath.Join(t.TempDir(), "locks")
		var wg sync.WaitGroup
		ids := make([]string, 8)
		errs := make([]error, 8)
		for i := range ids {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ids[i], errs[i] = ownerOf(dir)
			}()
		}
		wg.Wait()
		for i := range ids {
			if errs[i] != nil {
				t.Fatalf("ownerOf: %v", errs[i])
			}
			if ids[i] != ids[0] {
				t.Fatalf("owners %q and %q for one directory", ids[0], ids[i])
			}
		}
		left, _ := filepath.Glob(filepath.Join(dir, ownerFile+".*"))
		if len(left) != 0 {
			t.Fatalf("temporary owner files left: %v", left)
		}
	}
}

// TestCheckBindsRefusesADefaultLockDirNotMadeYet: a writable bind of the
// default lock directory's future parent is refused before the directory
// exists, since it would hold it once made.
func TestCheckBindsRefusesADefaultLockDirNotMadeYet(t *testing.T) {
	base := resolvedTempDir(t)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	lock := filepath.Join(base, "locks")
	if err := os.MkdirAll(filepath.Join(base, "cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(lock, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := allowed()
	cfg.Mounts = append(cfg.Mounts, Mount{Source: filepath.Join(base, "cache"), Target: "/x"})
	if err := checkBinds(cfg, lock); err == nil || !strings.Contains(err.Error(), "agentworkspace") {
		t.Fatalf("checkBinds = %v, want the future default lock directory refused", err)
	}
}

func TestResolvedAncestor(t *testing.T) {
	base := resolvedTempDir(t)
	link := filepath.Join(base, "link")
	if err := os.Symlink(base, link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ in, want string }{
		{filepath.Join(link, "a", "b"), filepath.Join(base, "a", "b")},
		{base, base},
		{"relative", ""},
	} {
		if got := resolvedAncestor(tc.in); got != tc.want {
			t.Errorf("resolvedAncestor(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
