package container

import (
	"bufio"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/workspacetest"
)

// starterConfig is a configuration for a Starter over the fake: dir is
// bind-mounted at its own path and is the work directory, so a program sees the
// files this side reads where the tables expect them.
func starterConfig(dir string, env []string) Config {
	return Config{
		Image:   "example.com/tools:1",
		Runtime: RuntimeRunc,
		User:    "1000:1000",
		WorkDir: dir,
		Env:     env,
		Mounts:  []Mount{{Source: dir, Target: dir}},
		Network: Network{Mode: NetworkNone},
		Limits:  Limits{CPUs: 1, MemoryBytes: 256 << 20, PIDs: 128},
		Labels:  map[string]string{"test": "starter"},
	}
}

// openStarter makes a Starter of cfg over d with a lock directory of its own,
// which it returns, and closes it when the test ends.
func openStarter(t *testing.T, d Docker, cfg Config) (*Starter, string) {
	t.Helper()
	fastPolls(t)
	lockDir := t.TempDir()
	s, err := NewStarter(context.Background(), cfg, WithDocker(d), WithLockDir(lockDir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, lockDir
}

// waitFor waits for a process's status within a bound.
func waitFor(t *testing.T, p workspace.Process) (int, error) {
	t.Helper()
	type result struct {
		status int
		err    error
	}
	ch := make(chan result, 1)
	go func() {
		s, err := p.Wait()
		ch <- result{s, err}
	}()
	select {
	case r := <-ch:
		return r.status, r.err
	case <-time.After(20 * time.Second):
		t.Fatal("Wait did not return")
		return 0, nil
	}
}

// TestStarterConformance runs the tables every Starter keeps over the starter
// and a fake docker whose containers are processes of this machine.
func TestStarterConformance(t *testing.T) {
	workspacetest.RunStarter(t, workspacetest.Starter{
		Name: "container over a fake docker",
		Open: func(t *testing.T, dir string, env []string) workspace.Starter {
			s, _ := openStarter(t, newHostDocker(t), starterConfig(dir, env))
			return s
		},
	})
}

// TestStarterIsAWorkspaceConformance runs the tables every Workspace keeps over
// the starter and the fake: its descriptor's members for a container, its
// confinement, its Exec.
func TestStarterIsAWorkspaceConformance(t *testing.T) {
	workspacetest.Run(t, workspacetest.Backend{
		Name:  "container starter over a fake docker",
		Links: true,
		Open: func(t *testing.T, dir string) workspace.Workspace {
			dir, err := filepath.EvalSymlinks(dir)
			if err != nil {
				t.Fatal(err)
			}
			s, _ := openStarter(t, newHostDocker(t), starterConfig(dir, []string{"PATH=" + os.Getenv("PATH")}))
			return s
		},
	})
}

// TestStarterInstance: a starter's instance is made once, 16 hex digits, the
// same for every answer, and another starter over the same Config has another.
func TestStarterInstance(t *testing.T) {
	dir := resolvedTempDir(t)
	cfg := starterConfig(dir, nil)
	a, _ := openStarter(t, newHostDocker(t), cfg)
	b, _ := openStarter(t, newHostDocker(t), cfg)
	ia := a.Descriptor().Instance
	if !ownerIDPattern.MatchString(ia) {
		t.Errorf("Instance = %q, want 16 lowercase hex digits", ia)
	}
	if again := a.Descriptor().Instance; again != ia {
		t.Errorf("Instance changed: %q then %q", ia, again)
	}
	if ib := b.Descriptor().Instance; ib == ia {
		t.Errorf("two starters share the instance %q", ia)
	}
}

// TestStarterCloseWithOutputNobodyReads: a program that wrote more than the
// client's pipe holds (but little enough that it could exit) leaves docker's
// client blocked writing it. Close, which
// says the caller is done with the output, ends that at once instead of
// climbing the whole ladder, and the exit status is the program's own.
func TestStarterCloseWithOutputNobodyReads(t *testing.T) {
	dir := resolvedTempDir(t)
	h := newHostDocker(t)
	s, lockDir := openStarter(t, h, starterConfig(dir, []string{"PATH=" + os.Getenv("PATH")}))
	p, err := s.Start(context.Background(), workspace.Command{Args: []string{"sh", "-c", "sleep 0.3; head -c 100000 /dev/zero; exit 7"}})
	if err != nil {
		t.Fatal(err)
	}
	// The program has ended by now; nobody has read its output.
	time.Sleep(time.Second)
	start := time.Now()
	if err := p.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if took := time.Since(start); took > grace*3/2 {
		t.Errorf("Close took %v, want about one grace (%v) after the program's end, not the ladder", took, grace)
	}
	if status, err := waitFor(t, p); status != 7 || err != nil {
		t.Errorf("Wait = %d, %v; want the program's own 7", status, err)
	}
	if n := h.boxCount(); n != 0 {
		t.Errorf("%d containers left", n)
	}
	if names := lockFiles(t, lockDir); len(names) != 0 {
		t.Errorf("lock files left: %v", names)
	}
}

// TestStarterAnExitLikeASignalsThatNoSignalCaused: a program that ended by itself
// with 128 plus a signal's number (130, 143, 137), whose Close finds docker
// saying it is not running, keeps its own status: the signal the starter tried
// to send was not delivered, so it is not recorded as sent.
func TestStarterAnExitLikeASignalsThatNoSignalCaused(t *testing.T) {
	for _, code := range []int{130, 143, 137} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			shortGrace(t)
			dir := resolvedTempDir(t)
			h := newHostDocker(t)
			s, lockDir := openStarter(t, h, starterConfig(dir, hostPath()))
			p, err := s.Start(context.Background(), workspace.Command{Args: []string{"sh", "-c", "sleep 0.2; head -c 100000 /dev/zero; exit " + strconv.Itoa(code)}})
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(700 * time.Millisecond)
			boundedly(t, 30*time.Second, "Close", func() { p.Close() })
			if status, err := waitFor(t, p); status != code || err != nil {
				t.Errorf("Wait = %d, %v; want the program's own %d", status, err, code)
			}
			noTrace(t, h, lockDir)
		})
	}
}

// TestStarterAnUndeliveredKillKeepsADeliveredOne: a signal docker delivered
// stays counted as sent when a later kill of the same signal is one docker says
// it did not deliver, so the exit the first one caused is a signal's end.
func TestStarterAnUndeliveredKillKeepsADeliveredOne(t *testing.T) {
	h := newHostDocker(t)
	s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
	const script = "trap 'echo got' INT; echo ready; while [ ! -e go ]; do sleep 0.05; done; exit 130"
	p, err := s.Start(context.Background(), workspace.Command{Args: []string{"sh", "-c", script}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	out := bufio.NewReader(p.Stdout())
	line := func(want string) {
		t.Helper()
		var got string
		var err error
		boundedly(t, 20*time.Second, "the output", func() { got, err = out.ReadString('\n') })
		if got != want+"\n" || err != nil {
			t.Fatalf("read %q, %v; want %q", got, err, want)
		}
	}
	line("ready")
	if err := p.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("the first Signal = %v", err)
	}
	line("got")
	h.set(func(k *hostKnobs) {
		k.killFail = "Error response from daemon: Cannot kill container: x: container x is not running"
	})
	if err := p.Signal(syscall.SIGINT); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("the second Signal = %v, want os.ErrProcessDone", err)
	}
	if err := s.WriteFile(context.Background(), "go", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if status, err := waitFor(t, p); status != -1 || err != nil {
		t.Errorf("Wait = %d, %v; want -1: a SIGINT was delivered", status, err)
	}
	p.Close()
	noTrace(t, h, lockDir)
}

// TestStarterIsAWorkspace pins what a Starter says of itself.
func TestStarterIsAWorkspace(t *testing.T) {
	dir := resolvedTempDir(t)
	s, _ := openStarter(t, newHostDocker(t), starterConfig(dir, []string{"A=1"}))
	want := workspace.Descriptor{Kind: workspace.KindContainer, Ref: testImageID, Root: dir, Instance: s.Descriptor().Instance}
	if want.Instance == "" {
		t.Error("Descriptor has no Instance")
	}
	if d := s.Descriptor(); d != want {
		t.Errorf("Descriptor = %+v, want %+v", d, want)
	}
	if s.Root() != dir {
		t.Errorf("Root = %q, want %q", s.Root(), dir)
	}
	if got := workspace.ReachOf(s); got != workspace.ReachAll {
		t.Errorf("Reach = %q, want all", got)
	}
	env := s.Env()
	env[0] = "CHANGED=1"
	if got := s.Env(); !slices.Equal(got, []string{"A=1"}) {
		t.Errorf("Env after a caller changed its copy = %q", got)
	}
	if err := s.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Errorf("a second Close: %v", err)
	}
	if _, err := s.Exec(context.Background(), workspace.Command{Args: []string{"true"}}); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("Exec after Close = %v, want fs.ErrClosed", err)
	}
}

// TestStarterExec is the contract of Workspace.Exec over the fake.
func TestStarterExec(t *testing.T) {
	dir := resolvedTempDir(t)
	h := newHostDocker(t)
	s, lockDir := openStarter(t, h, starterConfig(dir, []string{"PATH=" + os.Getenv("PATH")}))
	ctx := context.Background()

	t.Run("status and both streams", func(t *testing.T) {
		out, err := s.Exec(ctx, workspace.Command{Args: []string{"sh", "-c", "echo out; echo err >&2; exit 3"}})
		if err != nil || string(out.Stdout) != "out\n" || string(out.Stderr) != "err\n" || out.ExitCode != 3 {
			t.Fatalf("Exec = %+v, %v", out, err)
		}
	})
	t.Run("stdin", func(t *testing.T) {
		out, err := s.Exec(ctx, workspace.Command{Args: []string{"cat"}, Stdin: []byte("in")})
		if err != nil || string(out.Stdout) != "in" || out.ExitCode != 0 {
			t.Fatalf("Exec = %+v, %v", out, err)
		}
	})
	t.Run("no stdin is none", func(t *testing.T) {
		out, err := s.Exec(ctx, workspace.Command{Args: []string{"cat"}})
		if err != nil || len(out.Stdout) != 0 || out.ExitCode != 0 {
			t.Fatalf("Exec = %+v, %v", out, err)
		}
	})
	t.Run("a timeout is an output, not an error", func(t *testing.T) {
		out, err := s.Exec(ctx, workspace.Command{Args: []string{"sleep", "30"}, Timeout: 200 * time.Millisecond})
		if err != nil || out.ExitCode != -1 || !out.TimedOut || out.Interrupted {
			t.Fatalf("Exec = %+v, %v; want -1 and TimedOut, no error", out, err)
		}
	})
	t.Run("the end of the context is an interrupt with its error", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		time.AfterFunc(300*time.Millisecond, cancel)
		defer cancel()
		out, err := s.Exec(cctx, workspace.Command{Args: []string{"sh", "-c", "echo started; sleep 30"}})
		if !errors.Is(err, context.Canceled) || out == nil || out.ExitCode != -1 || !out.Interrupted || out.TimedOut {
			t.Fatalf("Exec = %+v, %v; want -1, Interrupted and context.Canceled", out, err)
		}
	})
	t.Run("a stream gets both, interleaved", func(t *testing.T) {
		var stream strings.Builder
		out, err := s.Exec(ctx, workspace.Command{Args: []string{"sh", "-c", "echo a; sleep 0.2; echo b >&2"}, Stream: &stream})
		if err != nil || stream.String() != "a\nb\n" || len(out.Stdout)+len(out.Stderr) != 0 {
			t.Fatalf("stream %q, output %+v, %v", stream.String(), out, err)
		}
	})
	t.Run("a terminal is unsupported", func(t *testing.T) {
		if _, err := s.Exec(ctx, workspace.Command{Args: []string{"true"}, Terminal: &workspace.TerminalSize{Rows: 1, Cols: 1}}); !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("Exec with a terminal = %v, want errors.ErrUnsupported", err)
		}
		if p, err := s.Start(ctx, workspace.Command{Args: []string{"true"}, Terminal: &workspace.TerminalSize{Rows: 1, Cols: 1}}); !errors.Is(err, errors.ErrUnsupported) {
			if p != nil {
				p.Close()
			}
			t.Fatalf("Start with a terminal = %v, want errors.ErrUnsupported", err)
		}
	})
	if h.boxCount() != 0 {
		t.Errorf("%d containers left after the Execs", h.boxCount())
	}
	if names := lockFiles(t, lockDir); len(names) != 0 {
		t.Errorf("lock files left after the Execs: %v", names)
	}
}

// TestStarterStatus: an exit of 128 plus a signal's number is -1 only when this
// starter sent that signal.
func TestStarterStatus(t *testing.T) {
	dir := resolvedTempDir(t)
	s, _ := openStarter(t, newHostDocker(t), starterConfig(dir, []string{"PATH=" + os.Getenv("PATH")}))
	ctx := context.Background()

	// A program that ends at once is a process that exited, not a failed start,
	// however soon its container is removed.
	for range 20 {
		q, err := s.Start(ctx, workspace.Command{Args: []string{"true"}})
		if err != nil {
			t.Fatalf("Start of a program that ends at once: %v", err)
		}
		if status, err := waitFor(t, q); status != 0 || err != nil {
			t.Fatalf("Wait = %d, %v", status, err)
		}
		q.Close()
	}

	p, err := s.Start(ctx, workspace.Command{Args: []string{"sh", "-c", "exit 143"}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if status, err := waitFor(t, p); status != 143 || err != nil {
		t.Errorf("a program that exits 143 by itself: Wait = %d, %v; want 143", status, err)
	}

	q, err := s.Start(ctx, workspace.Command{Args: []string{"sh", "-c", "echo up; exec sleep 30"}})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if line, err := readLine(q.Stdout()); err != nil || line != "up" {
		t.Fatalf("first line %q, %v", line, err)
	}
	if err := q.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if status, err := waitFor(t, q); status != -1 || err != nil {
		t.Errorf("a program a sent TERM ended: Wait = %d, %v; want -1", status, err)
	}
	if err := q.Signal(syscall.SIGTERM); !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("Signal after the end = %v, want os.ErrProcessDone", err)
	}

	// A runtime may end a process it was sent TERM with KILL instead (kata
	// does): 137 after a signal was sent is the signal's end, and by itself it is
	// the program's.
	r, err := s.Start(ctx, workspace.Command{Args: []string{"sh", "-c", `trap 'exit 137' TERM; echo up; while :; do sleep 0.1; done`}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if line, err := readLine(r.Stdout()); err != nil || line != "up" {
		t.Fatalf("first line %q, %v", line, err)
	}
	if err := r.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if status, err := waitFor(t, r); status != -1 || err != nil {
		t.Errorf("a program that ended with 137 after TERM was sent: Wait = %d, %v; want -1", status, err)
	}
	u, err := s.Start(ctx, workspace.Command{Args: []string{"sh", "-c", "exit 137"}})
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	if status, err := waitFor(t, u); status != 137 || err != nil {
		t.Errorf("a program that exits 137 by itself: Wait = %d, %v; want 137", status, err)
	}
}

// readLine reads a line from r, a byte at a time so nothing after it is lost.
func readLine(r io.Reader) (string, error) {
	var line []byte
	buf := make([]byte, 1)
	for {
		if _, err := r.Read(buf); err != nil {
			return string(line), err
		}
		if buf[0] == '\n' {
			return string(line), nil
		}
		line = append(line, buf[0])
	}
}

// TestStarterFiles: the starter's files are the work directory's bind source,
// and none where the work directory is no bind.
func TestStarterFiles(t *testing.T) {
	ctx := context.Background()
	t.Run("a read-only mount", func(t *testing.T) {
		dir := resolvedTempDir(t)
		os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644)
		cfg := starterConfig(dir, nil)
		cfg.Mounts[0].ReadOnly = true
		s, _ := openStarter(t, newHostDocker(t), cfg)
		if got, err := fs.ReadFile(s.FS(), "f"); err != nil || string(got) != "x" {
			t.Errorf("read = %q, %v", got, err)
		}
		if err := s.WriteFile(ctx, "g", []byte("y"), 0o644); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("WriteFile = %v, want fs.ErrPermission", err)
		}
		if err := s.Remove(ctx, "f"); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("Remove = %v, want fs.ErrPermission", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "g")); err == nil {
			t.Error("WriteFile wrote through a read-only mount")
		}
	})
	t.Run("no files", func(t *testing.T) {
		for name, mutate := range map[string]func(*Config){
			"a volume at the work directory": func(c *Config) {
				c.Mounts = []Mount{{Source: "workvol", Target: c.WorkDir, Volume: true}}
			},
			"a tmpfs at the work directory": func(c *Config) {
				c.Mounts = nil
				c.Tmpfs = []Tmpfs{{Path: c.WorkDir}}
			},
			"a bind above the work directory": func(c *Config) {
				c.Mounts = []Mount{{Source: filepath.Dir(c.WorkDir), Target: filepath.Dir(c.WorkDir), ReadOnly: true}}
			},
		} {
			t.Run(name, func(t *testing.T) {
				dir := resolvedTempDir(t)
				cfg := starterConfig(dir, []string{"PATH=" + os.Getenv("PATH")})
				mutate(&cfg)
				h := newHostDocker(t)
				s, _ := openStarter(t, h, cfg)
				if s.Root() != dir {
					t.Errorf("Root = %q, want %q", s.Root(), dir)
				}
				if _, err := s.FS().Open("f"); !errors.Is(err, errors.ErrUnsupported) {
					t.Errorf("Open = %v, want errors.ErrUnsupported", err)
				}
				if err := s.WriteFile(ctx, "f", nil, 0o644); !errors.Is(err, errors.ErrUnsupported) {
					t.Errorf("WriteFile = %v, want errors.ErrUnsupported", err)
				}
				if err := s.Remove(ctx, "f"); !errors.Is(err, errors.ErrUnsupported) {
					t.Errorf("Remove = %v, want errors.ErrUnsupported", err)
				}
				// Without files only the root is a known directory.
				for _, dir := range []string{"", "."} {
					out, err := s.Exec(ctx, workspace.Command{Args: []string{"pwd"}, Dir: dir})
					if err != nil || strings.TrimSpace(string(out.Stdout)) != s.Root() {
						t.Errorf("pwd in %q = %+v, %v", dir, out, err)
					}
				}
				for dir, want := range map[string]error{"sub": errors.ErrUnsupported, "../x": workspace.ErrOutside, "/etc": workspace.ErrOutside} {
					if _, err := s.Exec(ctx, workspace.Command{Args: []string{"pwd"}, Dir: dir}); !errors.Is(err, want) {
						t.Errorf("Dir %q: %v, want %v", dir, err, want)
					}
				}
				if n := h.boxCount(); n != 0 {
					t.Errorf("%d containers left", n)
				}
			})
		}
	})
}

// TestNewStarterRefuses: what NewStarter refuses before it makes anything.
func TestNewStarterRefuses(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name   string
		change func(t *testing.T, c *Config, h *hostDocker)
		want   string
	}{
		{"an invalid configuration", func(t *testing.T, c *Config, h *hostDocker) { c.Limits.PIDs = 0 }, "pids"},
		{"a mount under the work directory", func(t *testing.T, c *Config, h *hostDocker) {
			c.Mounts = append(c.Mounts, Mount{Source: "cachevol", Target: filepath.Join(c.WorkDir, "cache"), Volume: true})
		}, "mounted under the work directory"},
		{"a tmpfs under the work directory", func(t *testing.T, c *Config, h *hostDocker) {
			c.Tmpfs = []Tmpfs{{Path: filepath.Join(c.WorkDir, "tmp")}}
		}, "mounted under the work directory"},
		{"a reserved label", func(t *testing.T, c *Config, h *hostDocker) { c.Labels = map[string]string{OwnerLabel: "x"} }, "reserved"},
		{"an image that is not there", func(t *testing.T, c *Config, h *hostDocker) { h.set(func(k *hostKnobs) { k.noImage = true }) }, "docker pull"},
		{"a bind on a remote docker", func(t *testing.T, c *Config, h *hostDocker) {
			h.set(func(k *hostKnobs) { k.endpoint = "tcp://10.0.0.9:2376" })
		}, "remote docker"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fastPolls(t)
			dir := resolvedTempDir(t)
			cfg := starterConfig(dir, nil)
			h := newHostDocker(t)
			tt.change(t, &cfg, h)
			lockDir := t.TempDir()
			s, err := NewStarter(ctx, cfg, WithDocker(h), WithLockDir(lockDir))
			if err == nil {
				s.Close()
				t.Fatal("NewStarter made a starter")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q lacks %q", err, tt.want)
			}
			if n := h.boxCount(); n != 0 || len(h.callsOf("create")) != 0 {
				t.Errorf("a refused NewStarter made %d containers, %d creates", n, len(h.callsOf("create")))
			}
		})
	}
	t.Run("the name is ignored", func(t *testing.T) {
		dir := resolvedTempDir(t)
		cfg := starterConfig(dir, []string{"PATH=" + os.Getenv("PATH")})
		cfg.Name = runPrefix + "mine"
		h := newHostDocker(t)
		s, _ := openStarter(t, h, cfg)
		if _, err := s.Exec(ctx, workspace.Command{Args: []string{"true"}}); err != nil {
			t.Fatal(err)
		}
		creates := h.callsOf("create")
		if len(creates) != 1 || !strings.Contains(creates[0].joined(), "--name "+procPrefix) {
			t.Fatalf("create calls %v, want one named with %s", creates, procPrefix)
		}
	})
	t.Run("a secret needs an EnvDocker", func(t *testing.T) {
		dir := resolvedTempDir(t)
		cfg := starterConfig(dir, []string{"TOKEN=" + secretValue})
		cfg.SecretEnv = []string{"TOKEN"}
		f := &fakeDocker{}
		if _, err := NewStarter(ctx, cfg, WithDocker(f), WithLockDir(t.TempDir())); !errors.Is(err, errNotEnvDocker) {
			t.Fatalf("NewStarter = %v, want errNotEnvDocker", err)
		}
		if n := len(f.callsWith("")); n != 0 {
			t.Errorf("%d docker calls before the refusal", n)
		}
	})
}

// TestNewRefusesTheStarterPrefix: a name with the prefix a starter's containers
// take is New's refusal, as a run's is.
func TestNewRefusesTheStarterPrefix(t *testing.T) {
	for _, name := range []string{procPrefix + "x", procPrefix} {
		f := &fakeDocker{rules: startRules()}
		_, opts := testOpts(t, f)
		cfg := testConfig()
		cfg.Name = name
		_, err := New(context.Background(), cfg, opts...)
		if err == nil || !strings.Contains(err.Error(), "reserved for one-shot runs") {
			t.Errorf("New(%q) = %v, want the reserved prefix refused", name, err)
		}
		if n := len(f.callsWith("")); n != 0 {
			t.Errorf("New(%q) made %d docker calls", name, n)
		}
	}
}
