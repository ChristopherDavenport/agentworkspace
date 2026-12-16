package container

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// holdNext holds the next call of subcommand sub until the test releases it or
// the call's context ends.
func (h *hostDocker) holdNext(sub string) *hostHold {
	hd := &hostHold{reached: make(chan struct{}), release: make(chan struct{})}
	h.mu.Lock()
	h.holds[sub] = hd
	h.mu.Unlock()
	return hd
}

// boundedly fails the test if f takes longer than d.
func boundedly(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s took longer than %v", what, d)
	}
}

// reached waits for a held call to arrive.
func (hd *hostHold) arrived(t *testing.T) {
	t.Helper()
	select {
	case <-hd.reached:
	case <-time.After(20 * time.Second):
		t.Fatal("the held docker call never came")
	}
}

// noTrace fails the test when a failed start left a container or a lock file.
func noTrace(t *testing.T, h *hostDocker, lockDir string) {
	t.Helper()
	if n := h.boxCount(); n != 0 {
		t.Errorf("%d containers left", n)
	}
	if names := lockFiles(t, lockDir); len(names) != 0 {
		t.Errorf("lock files left: %v", names)
	}
}

// hostPath is this machine's PATH as the starter's environment, so the programs
// the tests run are found where they are.
func hostPath() []string { return []string{"PATH=" + os.Getenv("PATH")} }

// TestStarterSecrets: a secret's value is in no docker command line, for Start
// and for Exec, from Config.Env and from Command.Env, and only docker create is
// given it in its environment. The process sees it.
func TestStarterSecrets(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name     string
		cfgEnv   []string
		cmdEnv   []string
		viaStart bool
	}{
		{"Exec with Config.Env", []string{"PLAIN=1", "TOKEN=" + secretValue}, nil, false},
		{"Exec with Command.Env", []string{"PLAIN=1"}, []string{"TOKEN=" + secretValue}, false},
		{"Exec with both and the command value over the config value", []string{"TOKEN=old-" + secretValue}, []string{"TOKEN=" + secretValue}, false},
		{"Start with Config.Env", []string{"PLAIN=1", "TOKEN=" + secretValue}, nil, true},
		{"Start with Command.Env", []string{"PLAIN=1"}, []string{"TOKEN=" + secretValue}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := resolvedTempDir(t)
			h := newHostDocker(t)
			cfg := starterConfig(dir, slices.Concat(hostPath(), tt.cfgEnv))
			cfg.SecretEnv = []string{"TOKEN"}
			s, lockDir := openStarter(t, h, cfg)
			cmd := workspace.Command{Args: []string{"sh", "-c", "echo $TOKEN"}, Env: tt.cmdEnv}
			var got string
			if tt.viaStart {
				p, err := s.Start(ctx, cmd)
				if err != nil {
					t.Fatal(err)
				}
				defer p.Close()
				boundedly(t, 20*time.Second, "the output", func() {
					b, _ := io.ReadAll(p.Stdout())
					got = string(b)
				})
				if status, err := p.Wait(); status != 0 || err != nil {
					t.Fatalf("Wait = %d, %v", status, err)
				}
			} else {
				out, err := s.Exec(ctx, cmd)
				if err != nil {
					t.Fatal(err)
				}
				got = string(out.Stdout)
			}
			if got != secretValue+"\n" {
				t.Errorf("the process saw %q, want the secret", got)
			}
			for _, c := range h.recorded() {
				if j := c.joined(); strings.Contains(j, secretValue) || strings.Contains(j, "hunter2") {
					t.Errorf("a docker command line holds the secret's value: %q", j)
				}
			}
			var withEnv []hostCall
			for _, c := range h.recorded() {
				if len(c.env) > 0 {
					withEnv = append(withEnv, c)
				}
			}
			if len(withEnv) != 1 || withEnv[0].args[0] != "create" || !slices.Equal(withEnv[0].env, []string{"TOKEN=" + secretValue}) {
				t.Errorf("calls given an environment = %+v, want docker create alone, with the secret only", withEnv)
			}
			if j := withEnv[0].joined(); !strings.Contains(j, "-e TOKEN ") || strings.Contains(j, "-e TOKEN=") {
				t.Errorf("create %q does not name TOKEN alone as -e TOKEN", j)
			}
			noTrace(t, h, lockDir)
		})
	}
}

// TestStarterFailureLeavesNothing: each way a Start or an Exec can fail before
// the program runs removes the container and its lock file, and says why.
func TestStarterFailureLeavesNothing(t *testing.T) {
	tests := []struct {
		name  string
		knob  func(k *hostKnobs)
		cmd   workspace.Command
		want  string // a fragment of the error
		wantE error  // an error it is
	}{
		{name: "create fails", knob: func(k *hostKnobs) { k.failCreate = "Error response from daemon: no space left" },
			cmd: workspace.Command{Args: []string{"sh"}}, want: "no space left"},
		{name: "create fails and leaves its container", knob: func(k *hostKnobs) { k.failCreate, k.createLeaves = "Error response from daemon: boom", true },
			cmd: workspace.Command{Args: []string{"sh"}}, want: "boom"},
		{name: "a bare name that is not there",
			cmd: workspace.Command{Args: []string{"agentworkspace-missing-program"}}, want: "agentworkspace-missing-program", wantE: fs.ErrNotExist},
		{name: "a path that is not there",
			cmd: workspace.Command{Args: []string{"./agentworkspace-missing-program"}}, want: "agentworkspace-missing-program", wantE: fs.ErrNotExist},
		{name: "a program that is a directory",
			cmd: workspace.Command{Args: []string{"./sub"}}, want: "sub", wantE: fs.ErrInvalid},
		{name: "a file with no execute bit",
			cmd: workspace.Command{Args: []string{"./plain"}}, want: "plain", wantE: fs.ErrPermission},
		{name: "docker cp fails for another reason", knob: func(k *hostKnobs) { k.cpFail = "Error response from daemon: permission denied" },
			cmd: workspace.Command{Args: []string{"sh"}}, want: "permission denied"},
		{name: "docker start fails and nothing ran", knob: func(k *hostKnobs) { k.startFail = "OCI runtime create failed: no such file" },
			cmd: workspace.Command{Args: []string{"sh"}}, want: "did not start: OCI runtime create failed"},
	}
	for _, tt := range tests {
		for _, via := range []string{"Start", "Exec"} {
			t.Run(tt.name+" via "+via, func(t *testing.T) {
				dir := resolvedTempDir(t)
				os.Mkdir(filepath.Join(dir, "sub"), 0o755)
				os.WriteFile(filepath.Join(dir, "plain"), []byte("x"), 0o644)
				h := newHostDocker(t)
				s, lockDir := openStarter(t, h, starterConfig(dir, hostPath()))
				if tt.knob != nil {
					h.set(tt.knob)
				}
				var err error
				if via == "Start" {
					var p workspace.Process
					if p, err = s.Start(context.Background(), tt.cmd); err == nil {
						p.Close()
					}
				} else {
					_, err = s.Exec(context.Background(), tt.cmd)
				}
				if err == nil {
					t.Fatal("the command ran")
				}
				if !strings.Contains(err.Error(), tt.want) {
					t.Errorf("error %q lacks %q", err, tt.want)
				}
				if tt.wantE != nil && !errors.Is(err, tt.wantE) {
					t.Errorf("error %v is not %v", err, tt.wantE)
				}
				noTrace(t, h, lockDir)
				// "Could not find" is the only cp failure that means not there.
				if tt.name == "docker cp fails for another reason" && errors.Is(err, fs.ErrNotExist) {
					t.Errorf("a cp failure that does not say missing is %v", fs.ErrNotExist)
				}
			})
		}
	}
}

// TestStarterTheContextEndsInTheMiddleOfAStart: whichever docker call it is
// stopped at, a Start whose context ends returns the context's error, and the
// container, the lock file and the processes are gone.
func TestStarterTheContextEndsInTheMiddleOfAStart(t *testing.T) {
	for _, sub := range []string{"create", "cp", "start"} {
		t.Run(sub, func(t *testing.T) {
			dir := resolvedTempDir(t)
			h := newHostDocker(t)
			s, lockDir := openStarter(t, h, starterConfig(dir, hostPath()))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			hd := h.holdNext(sub)
			errc := make(chan error, 1)
			go func() {
				p, err := s.Start(ctx, workspace.Command{Args: []string{"sleep", "30"}})
				if err == nil {
					p.Close()
				}
				errc <- err
			}()
			hd.arrived(t)
			cancel()
			select {
			case err := <-errc:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("Start = %v, want context.Canceled", err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("Start did not return")
			}
			noTrace(t, h, lockDir)
		})
	}
}

// TestStarterCloseRacesStart: a Start that races Close is refused with
// fs.ErrClosed, or ended by Close; when both have returned nothing runs and no
// container or lock file is left.
func TestStarterCloseRacesStart(t *testing.T) {
	for _, sub := range []string{"create", "cp", "start", "inspect"} {
		t.Run("held at "+sub, func(t *testing.T) {
			dir := resolvedTempDir(t)
			h := newHostDocker(t)
			s, lockDir := openStarter(t, h, starterConfig(dir, hostPath()))
			hd := h.holdNext(sub)
			type result struct {
				p   workspace.Process
				err error
			}
			started := make(chan result, 1)
			go func() {
				p, err := s.Start(context.Background(), workspace.Command{Args: []string{"sleep", "30"}})
				started <- result{p, err}
			}()
			hd.arrived(t)
			closed := make(chan error, 1)
			go func() { closed <- s.Close() }()
			// Close waits for the launch; let the held call go on.
			time.Sleep(50 * time.Millisecond)
			close(hd.release)
			var r result
			select {
			case r = <-started:
			case <-time.After(30 * time.Second):
				t.Fatal("Start did not return")
			}
			select {
			case err := <-closed:
				if err != nil {
					t.Errorf("Close: %v", err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("Close did not return")
			}
			if r.err == nil {
				// Ended by Close: the process is over.
				status, err := waitFor(t, r.p)
				if status != -1 || err != nil {
					t.Errorf("a process Close ended: Wait = %d, %v", status, err)
				}
				r.p.Close()
			} else if !errors.Is(r.err, fs.ErrClosed) {
				t.Errorf("Start = %v, want fs.ErrClosed", r.err)
			}
			noTrace(t, h, lockDir)
		})
	}
}

// TestStarterAFailedRemovalKeepsTheLockFile: a container that cannot be removed
// keeps its lock file, free, for Sweep; Close returns the error; Sweep removes
// the container and the file.
func TestStarterAFailedRemovalKeepsTheLockFile(t *testing.T) {
	ctx := context.Background()
	dir := resolvedTempDir(t)
	h := newHostDocker(t)
	s, lockDir := openStarter(t, h, starterConfig(dir, hostPath()))
	p, err := s.Start(ctx, workspace.Command{Args: []string{"cat"}})
	if err != nil {
		t.Fatal(err)
	}
	h.set(func(k *hostKnobs) { k.rmFail = "Error response from daemon: removal failed" })
	var cerr error
	boundedly(t, 30*time.Second, "Close", func() { cerr = p.Close() })
	if cerr == nil || !strings.Contains(cerr.Error(), "removal failed") {
		t.Fatalf("Close = %v, want the removal's error", cerr)
	}
	// A starter's Close ends a process the same way, and says the same.
	q, err := s.Start(ctx, workspace.Command{Args: []string{"cat"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = q
	var serr error
	boundedly(t, 30*time.Second, "the starter's Close", func() { serr = s.Close() })
	if serr == nil || !strings.Contains(serr.Error(), "removal failed") {
		t.Errorf("the starter's Close = %v, want the removal's error", serr)
	}
	names := lockFiles(t, lockDir)
	if len(names) != 2 {
		t.Fatalf("lock files = %v, want the two processes'", names)
	}
	for _, n := range names {
		if !strings.HasPrefix(n, procPrefix) || !lockFree(t, lockDir, n) {
			t.Errorf("lock file %q is not a free one of a process", n)
		}
	}
	if h.boxCount() != 2 {
		t.Fatalf("%d containers, want the two that could not be removed", h.boxCount())
	}
	h.set(func(k *hostKnobs) { k.rmFail = "" })
	removed, err := Sweep(ctx, map[string]string{"test": "starter"}, nil, WithDocker(h), WithLockDir(lockDir))
	slices.Sort(removed)
	if err != nil || !slices.Equal(removed, names) {
		t.Fatalf("Sweep = %v, %v; want it to remove %v", removed, err, names)
	}
	noTrace(t, h, lockDir)
}

// TestStarterTheDockerClientDies: the client of docker start ends while the
// container still runs. The container is removed, Wait is -1 with an error that
// says so, and the lock file goes.
func TestStarterTheDockerClientDies(t *testing.T) {
	dir := resolvedTempDir(t)
	h := newHostDocker(t)
	s, lockDir := openStarter(t, h, starterConfig(dir, hostPath()))
	h.set(func(k *hostKnobs) { k.clientDies = true })
	p, err := s.Start(context.Background(), workspace.Command{Args: []string{"sleep", "30"}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	status, err := waitFor(t, p)
	if status != -1 || err == nil || !strings.Contains(err.Error(), "docker start ended while") {
		t.Errorf("Wait = %d, %v; want -1 and an error that the client ended", status, err)
	}
	if err := p.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	noTrace(t, h, lockDir)
}

// TestStarterTheProgramsPath: a bare name is passed to the container as given,
// unless the PATH holds an empty or relative entry, when the container is made
// again with the absolute path found as its entrypoint.
func TestStarterTheProgramsPath(t *testing.T) {
	tests := []struct {
		name     string
		path     string // %s is the work directory
		cmd      workspace.Command
		creates  int
		entrypts []string // the entrypoint of each create, with %s the work directory
	}{
		{"absolute entries", "%s/bin", workspace.Command{Args: []string{"hello"}}, 1, []string{"hello"}},
		{"an empty entry", ":%s/bin", workspace.Command{Args: []string{"hello"}}, 2, []string{"hello", "%s/bin/hello"}},
		{"a relative entry", "bin:%s/bin", workspace.Command{Args: []string{"hello"}}, 2, []string{"hello", "%s/bin/hello"}},
		{"a name with a slash is as it is", ":%s/bin", workspace.Command{Args: []string{"./hello"}, Dir: "bin"}, 1, []string{"./hello"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := resolvedTempDir(t)
			os.MkdirAll(filepath.Join(dir, "bin"), 0o755)
			os.WriteFile(filepath.Join(dir, "bin", "hello"), []byte("#!/bin/sh\necho hello\n"), 0o755)
			// A file of the same name in the work directory, which a lookup on
			// the empty entry would take.
			os.WriteFile(filepath.Join(dir, "hello"), []byte("#!/bin/sh\necho wrong\n"), 0o755)
			h := newHostDocker(t)
			s, lockDir := openStarter(t, h, starterConfig(dir, []string{"PATH=" + strings.ReplaceAll(tt.path, "%s", dir)}))
			out, err := s.Exec(context.Background(), tt.cmd)
			if err != nil || string(out.Stdout) != "hello\n" {
				t.Fatalf("Exec = %+v, %v", out, err)
			}
			creates := h.callsOf("create")
			if len(creates) != tt.creates {
				t.Fatalf("%d creates, want %d", len(creates), tt.creates)
			}
			for i, c := range creates {
				want := "--entrypoint " + strings.ReplaceAll(tt.entrypts[i], "%s", dir) + " "
				if !strings.Contains(c.joined(), want) {
					t.Errorf("create %d = %q, lacks %q", i, c.joined(), want)
				}
			}
			noTrace(t, h, lockDir)
		})
	}
}

// failingWriter is a Stream whose writes fail.
type failingWriter struct {
	mu sync.Mutex
	n  int
}

func (f *failingWriter) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	return 0, errors.New("the stream is broken")
}

// TestStarterAStreamThatFailsDoesNotBlockTheProcess: standard error larger than
// a pipe, to a Stream whose Write fails, is drained, and the process ends.
func TestStarterAStreamThatFailsDoesNotBlockTheProcess(t *testing.T) {
	dir := resolvedTempDir(t)
	h := newHostDocker(t)
	s, lockDir := openStarter(t, h, starterConfig(dir, hostPath()))
	fw := &failingWriter{}
	p, err := s.Start(context.Background(), workspace.Command{
		Args:   []string{"sh", "-c", "head -c 300000 /dev/zero >&2; echo done"},
		Stream: fw,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var out []byte
	boundedly(t, 20*time.Second, "the process", func() { out, _ = io.ReadAll(p.Stdout()) })
	if string(out) != "done\n" {
		t.Errorf("output = %q", out)
	}
	if status, err := waitFor(t, p); status != 0 || err != nil {
		t.Errorf("Wait = %d, %v", status, err)
	}
	fw.mu.Lock()
	if fw.n != 1 {
		t.Errorf("the failing stream was written %d times, want once", fw.n)
	}
	fw.mu.Unlock()
	p.Close()
	noTrace(t, h, lockDir)
}

// tarOf is the one-entry tar docker cp writes for a file.
func tarOf(name string, mode int64) string {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Typeflag: tar.TypeReg})
	tw.Close()
	return b.String()
}

// TestStarterNetworkAllow: an allow network's sidecar is made before the
// container and ended after it, the container joins its network and reaches the
// proxy, and nothing is left, as a run's is.
func TestStarterNetworkAllow(t *testing.T) {
	fastPolls(t)
	rules := []*rule{
		endpointRule(unixEndpoint),
		{prefix: "image inspect --format {{.Id}}", outs: []string{testImageID + "\n"}},
	}
	rules = append(rules, egressRules(procPrefix)...)
	rules = append(rules,
		&rule{prefix: "create", outs: []string{"boxid\n"}},
		&rule{prefix: "cp -L boxid:/usr/bin/sh -", outs: []string{tarOf("sh", 0o755)}},
		&rule{prefix: "cp -L boxid:", err: exitStatus(1), stderr: "Error response from daemon: Could not find the file"},
		&rule{prefix: "start -a", outs: []string{"hi\n"}},
		&rule{prefix: "inspect -f {{json .State}}", outs: []string{`{"Running":false,"ExitCode":0,"StartedAt":"2026-01-01T00:00:00Z"}` + "\n"}},
	)
	f := &fakeDocker{rules: rules}
	lockDir := t.TempDir()
	s, err := NewStarter(context.Background(), allowConfig(), WithDocker(f), WithLockDir(lockDir))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	out, err := s.Exec(context.Background(), workspace.Command{Args: []string{"sh"}, Env: []string{"PATH=/usr/bin"}})
	if err != nil || string(out.Stdout) != "hi\n" || out.ExitCode != 0 {
		t.Fatalf("Exec = %+v, %v", out, err)
	}
	calls := f.callsWith("")
	at := func(prefix string) int {
		t.Helper()
		i := indexPrefix(calls, prefix)
		if i < 0 {
			t.Fatalf("no call begins %q in\n%s", prefix, strings.Join(calls, "\n"))
		}
		return i
	}
	sidecar, create, start := at("run -d --init --name "+procPrefix), at("create"), at("start -a")
	rmBox, rmProxy, netRm := at("rm -f -v boxid"), at("rm -f -v "+procPrefix), at("network rm "+procPrefix)
	if !(sidecar < create && create < start && start < rmBox && rmBox < rmProxy && rmProxy < netRm) {
		t.Errorf("order: sidecar %d, create %d, start %d, rm box %d, rm sidecar %d, network rm %d; want that order\n%s",
			sidecar, create, start, rmBox, rmProxy, netRm, strings.Join(calls, "\n"))
	}
	for _, want := range []string{"-e HTTP_PROXY=http://172.18.0.5:3128", "--network " + procPrefix, "-net "} {
		if !strings.Contains(calls[create], want) {
			t.Errorf("create %q lacks %q", calls[create], want)
		}
	}
	if names := lockFiles(t, lockDir); len(names) != 0 {
		t.Errorf("lock files left: %v", names)
	}
	if entries, _ := os.ReadDir(lockDir); slices.ContainsFunc(entries, func(e os.DirEntry) bool { return strings.HasSuffix(e.Name(), ".proxy") }) {
		t.Errorf("a rules directory is left in %v", entries)
	}
	// A command whose env sets a variable the proxy sets is refused.
	if _, err := s.Exec(context.Background(), workspace.Command{Args: []string{"sh"}, Env: []string{"HTTP_PROXY=http://elsewhere"}}); err == nil || !strings.Contains(err.Error(), "HTTP_PROXY") {
		t.Errorf("Exec setting HTTP_PROXY = %v, want it refused", err)
	}
}

// hungRun is a Docker whose first docker run does not answer until its context
// ends, as a hung daemon's does not.
type hungRun struct {
	Docker
	reached chan struct{}
	once    *sync.Once
}

func (h hungRun) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	held := false
	if len(args) > 0 && args[0] == "run" {
		h.once.Do(func() { held = true })
	}
	if held {
		close(h.reached)
		<-ctx.Done()
		return -1, ctx.Err()
	}
	return h.Docker.Run(ctx, args, stdin, stdout, stderr)
}

// TestStarterNetworkAllowClosedWhileStarting: the starter's Close while an allow
// network's sidecar is being made is fs.ErrClosed, as it is at any other step of
// a launch.
func TestStarterNetworkAllowClosedWhileStarting(t *testing.T) {
	fastPolls(t)
	rules := []*rule{
		endpointRule(unixEndpoint),
		{prefix: "image inspect --format {{.Id}}", outs: []string{testImageID + "\n"}},
	}
	rules = append(rules, egressRules(procPrefix)...)
	d := hungRun{Docker: &fakeDocker{rules: rules}, reached: make(chan struct{}), once: &sync.Once{}}
	lockDir := t.TempDir()
	s, err := NewStarter(context.Background(), allowConfig(), WithDocker(d), WithLockDir(lockDir))
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() {
		_, err := s.Start(context.Background(), workspace.Command{Args: []string{"sh"}, Env: []string{"PATH=/usr/bin"}})
		errc <- err
	}()
	select {
	case <-d.reached:
	case <-time.After(20 * time.Second):
		t.Fatal("the sidecar was never run")
	}
	boundedly(t, 20*time.Second, "Close", func() { s.Close() })
	if err := <-errc; !errors.Is(err, fs.ErrClosed) {
		t.Errorf("Start = %v, want fs.ErrClosed", err)
	}
}

// TestBindSourcesClosesWhatItOpenedOnAnError: a source that does not resolve
// leaves none of the sources before it held open.
func TestBindSourcesClosesWhatItOpenedOnAnError(t *testing.T) {
	dir := resolvedTempDir(t)
	cfg := Config{Mounts: []Mount{
		{Source: dir, Target: "/a"},
		{Source: filepath.Join(dir, "missing"), Target: "/b"},
	}}
	if _, err := cfg.bindSources(); err == nil {
		t.Fatal("bindSources took a source that is not there")
	}
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("no /proc: %v", err)
	}
	for _, fd := range fds {
		if to, _ := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); to == dir {
			t.Errorf("descriptor %s still holds %s", fd.Name(), dir)
		}
	}
}
