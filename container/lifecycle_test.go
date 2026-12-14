package container

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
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
	seen   int
}

// fakeDocker records the docker calls it is given and answers them from its
// rules, the first whose prefix matches. A call no rule matches answers
// nothing, with exit 0 and no error.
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
	for _, r := range f.rules {
		if !strings.HasPrefix(joined, r.prefix) {
			continue
		}
		if len(r.outs) > 0 {
			out = r.outs[min(r.seen, len(r.outs)-1)]
		}
		r.seen++
		err, block, errOut = r.err, r.block, r.stderr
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

// testConfig is typical with the name the tests use.
func testConfig() Config {
	c := typical()
	c.Name = "aw-test"
	return c
}

// startRules are the answers to a New that makes a container and sees it run
// at its second poll.
func startRules() []*rule {
	return []*rule{
		{prefix: "ps -a --no-trunc --filter name=", outs: []string{""}},
		{prefix: "run -d", outs: []string{"abc123\n"}},
		{prefix: "inspect -f", outs: []string{"false created", "true running"}},
	}
}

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
	if n := len(f.callsWith("inspect -f")); n != 2 {
		t.Fatalf("waited with %d inspections, want 2", n)
	}
	if got := f.callsWith("run -d --init --name aw-test"); len(got) != 1 {
		t.Fatalf("run calls %q", got)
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
	if got := f.callsWith("rm -f -v aw-test"); len(got) != 1 {
		t.Fatalf("rm calls %q, want one", got)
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

func TestNewReuse(t *testing.T) {
	fastPolls(t)
	cfg := testConfig()
	hash := cfg.configHash()
	tests := []struct {
		name    string
		line    string
		reuse   bool
		wantErr string
	}{
		{"running, same configuration", "aw-test\tid9\trunning\t1\t" + hash, true, ""},
		{"running, not asked to reuse", "aw-test\tid9\trunning\t1\t" + hash, false, "give WithReuse"},
		{"running, another configuration", "aw-test\tid9\trunning\t1\tother", true, "another configuration"},
		{"exited, same configuration", "aw-test\tid9\texited\t1\t" + hash, true, "not running"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDocker{rules: []*rule{
				{prefix: "ps -a --no-trunc --filter name=", outs: []string{tt.line + "\n"}},
			}}
			_, opts := testOpts(t, f)
			if tt.reuse {
				opts = append(opts, WithReuse())
			}
			c, err := New(context.Background(), cfg, opts...)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("New: %v, want %q", err, tt.wantErr)
				}
				if got := f.callsWith("run"); len(got) != 0 {
					t.Fatalf("ran %q", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.ID() != "id9" {
				t.Fatalf("reused ID %q", c.ID())
			}
			if got := f.callsWith("run"); len(got) != 0 {
				t.Fatalf("reuse ran %q", got)
			}
			c.Close(context.Background())
		})
	}
}

func TestNewRemovesAContainerThatStopsOnStart(t *testing.T) {
	fastPolls(t)
	f := &fakeDocker{rules: []*rule{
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
			c := &Container{cfg: cfg, docker: f}
			out, _, exit, err := c.Exec(context.Background(), []string{"sh", "-c", "exit"}, []string{"A=1"}, "", strings.NewReader("data"))
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if exit != tt.wantExit || string(out) != tt.out {
				t.Fatalf("exit %d out %q, want %d %q", exit, out, tt.wantExit, tt.out)
			}
			want := "exec -i --user 1000:1000 -w /work -e A=1 aw-test sh -c exit"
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
		rm := &rule{prefix: "rm -f -v aw-test", err: errors.New("docker is down")}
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
		rm := &rule{prefix: "rm -f -v aw-test", err: errors.New("Error response from daemon: No such container: aw-test")}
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
		rm := &rule{prefix: "rm -f -v aw-test", err: exitStatus(1), stderr: "Error response from daemon: No such container: aw-test\n"}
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
		rm := &rule{prefix: "rm -f -v aw-test", err: exitStatus(1), stderr: "Error: device busy\n"}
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
	f := &fakeDocker{rules: []*rule{{prefix: "run --rm", outs: []string{"hi\n"}, err: exitStatus(2)}}}
	_, opts := testOpts(t, f)
	out, _, exit, err := Run(context.Background(), testConfig(), []string{"echo", "hi"}, nil, opts...)
	if err != nil || exit != 2 || string(out) != "hi\n" {
		t.Fatalf("out %q exit %d err %v", out, exit, err)
	}
	runs := f.callsWith("run --rm")
	if len(runs) != 1 || strings.Contains(runs[0], "aw-test") || !strings.Contains(runs[0], "--name agentworkspace-run-") {
		t.Fatalf("run calls %q: the config's name must give way to a run's own", runs)
	}
	if removes := f.callsWith("rm"); len(removes) != 0 {
		t.Fatalf("removal without a cancel: %q", removes)
	}
}

func TestListRemoveAndSweep(t *testing.T) {
	t.Run("list", func(t *testing.T) {
		f := &fakeDocker{rules: []*rule{
			{prefix: "ps -a --no-trunc --filter label=", outs: []string{"id1\nid2\n"}},
			{prefix: "inspect --type container", outs: []string{"/aw-a\tid1\ttrue\t{\"k\":\"v\"}\n/aw-b\tid2\tfalse\tnull\n"}},
		}}
		infos, err := List(context.Background(), f)
		if err != nil {
			t.Fatal(err)
		}
		if len(infos) != 2 || infos[0].Name != "aw-a" || infos[0].ID != "id1" || !infos[0].Running || infos[0].Labels["k"] != "v" {
			t.Fatalf("infos %+v", infos)
		}
		if infos[1].Name != "aw-b" || infos[1].Running || infos[1].Labels != nil {
			t.Fatalf("infos %+v", infos)
		}
	})
	t.Run("remove", func(t *testing.T) {
		f := &fakeDocker{rules: []*rule{
			{prefix: "ps -a --no-trunc --filter name=^aw-a$", outs: []string{"aw-a\tid1\trunning\t1\t\n"}},
			{prefix: "ps -a --no-trunc --filter name=^aw-u$", outs: []string{"aw-u\tid5\trunning\t\t\n"}},
			{prefix: "ps -a --no-trunc --filter name=^aw-gone$"},
		}}
		if err := Remove(context.Background(), f, "aw-a"); err != nil {
			t.Fatal(err)
		}
		if got := f.callsWith("rm -f -v id1"); len(got) != 1 {
			t.Fatalf("rm calls %q", got)
		}
		if err := Remove(context.Background(), f, "aw-u"); err == nil {
			t.Fatal("Remove of an unlabelled container: no refusal")
		}
		if err := Remove(context.Background(), f, "aw-gone"); err != nil {
			t.Fatalf("Remove of nothing: %v", err)
		}
		if got := f.callsWith("rm"); len(got) != 1 {
			t.Fatalf("rm calls %q, want only aw-a's", got)
		}
	})
	t.Run("sweep", func(t *testing.T) {
		f := &fakeDocker{rules: []*rule{
			{prefix: "ps -a --no-trunc --filter label=", outs: []string{"idh\nidf\nidn\n"}},
			{prefix: "inspect --type container", outs: []string{"/aw-held\tidh\ttrue\tnull\n/aw-free\tidf\ttrue\tnull\n/aw-nolock\tidn\ttrue\tnull\n"}},
			{prefix: "rm -f", outs: []string{""}},
		}}
		dir := t.TempDir()
		held, err := tryLock(lockPath(dir, "aw-held"), true)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock(held)
		free, err := tryLock(lockPath(dir, "aw-free"), true)
		if err != nil {
			t.Fatal(err)
		}
		unlock(free)
		removed, err := Sweep(context.Background(), f, dir)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(removed, []string{"aw-free"}) {
			t.Fatalf("removed %q, want only aw-free", removed)
		}
		if got := f.callsWith("rm -f"); !slices.Equal(got, []string{"rm -f -v idf"}) {
			t.Fatalf("rm calls %q", got)
		}
	})
}
