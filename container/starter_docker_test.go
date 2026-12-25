//go:build docker

package container

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/workspacetest"
)

// These tests run a Starter's processes in real containers under docker:
//
//	go test -tags docker ./container/ -run DockerStarter
//
// Each runtime docker lists (runc, runsc, kata) is tried; one it does not list is
// skipped. The image is the one named by AGENTWORKSPACE_STARTER_IMAGE, busybox:latest
// when it is unset. It must be on the docker host already, as a starter never
// pulls, and it needs sh, setsid and the common utilities (cat, sleep, pwd, env,
// head, grep, mv, and wget or curl for the allow test) on the PATH the tests give: the conformance tables run
// shell scripts in it.

// starterImageVar names the image the starter's real-docker tests run.
const starterImageVar = "AGENTWORKSPACE_STARTER_IMAGE"

// starterImage is the image to run, or skips the test when docker does not have
// it.
func starterImage(t *testing.T) string {
	t.Helper()
	image := os.Getenv(starterImageVar)
	if image == "" {
		image = "busybox:latest"
	}
	if out, err := exec.Command("docker", "image", "inspect", "-f", "{{.Id}}", image).CombinedOutput(); err != nil {
		t.Skipf("image %s is not on this docker host (%v: %s); set %s to one with sh, setsid and the common utilities", image, err, strings.TrimSpace(string(out)), starterImageVar)
	}
	return image
}

// starterRuntimes runs f as a subtest for each runtime docker lists.
func starterRuntimes(t *testing.T, f func(t *testing.T, rt Runtime)) {
	t.Helper()
	have := dockerRuntimes(t)
	for _, rt := range []Runtime{RuntimeRunc, RuntimeRunsc, RuntimeKata} {
		t.Run(string(rt), func(t *testing.T) {
			if !have[string(rt)] {
				t.Skipf("docker does not list the %s runtime", rt)
			}
			f(t, rt)
		})
	}
}

// starterEnvPath is the PATH the tests give a process that needs only the
// image's own utilities.
const starterEnvPath = "PATH=/usr/local/bin:/usr/bin:/bin"

// starterDockerConfig is the Config of the starter's tests: the image, the
// current user, dir bind-mounted at its own path and the work directory, a
// memory /tmp, no network.
func starterDockerConfig(t *testing.T, rt Runtime, dir string, env []string) Config {
	t.Helper()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return Config{
		Image:   starterImage(t),
		Runtime: rt,
		User:    fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		WorkDir: dir,
		Env:     env,
		Mounts:  []Mount{{Source: dir, Target: dir}},
		Tmpfs:   []Tmpfs{{Path: "/tmp"}},
		Network: Network{Mode: NetworkNone},
		Limits:  Limits{CPUs: 1, MemoryBytes: 512 << 20, PIDs: 256},
		Labels:  map[string]string{"test": "docker-starter"},
	}
}

// recordingDocker is the docker CLI that keeps every argument list it ran and the
// variables it was given besides, so a test can show a secret was in none of the
// first.
type recordingDocker struct {
	mu    sync.Mutex
	argv  [][]string
	given [][]string
}

func (r *recordingDocker) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return r.RunEnv(ctx, nil, args, stdin, stdout, stderr)
}

func (r *recordingDocker) RunEnv(ctx context.Context, env, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	r.mu.Lock()
	r.argv = append(r.argv, slices.Clone(args))
	r.given = append(r.given, slices.Clone(env))
	r.mu.Unlock()
	return CLI{}.RunEnv(ctx, env, args, stdin, stdout, stderr)
}

// without fails the test for every recorded command line that holds value.
func (r *recordingDocker) without(t *testing.T, what, value string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.argv) == 0 {
		t.Fatal("no docker command recorded")
	}
	for _, args := range r.argv {
		if strings.Contains(strings.Join(args, "\x00"), value) {
			t.Errorf("%s is in the command line of docker %s", what, args[0])
		}
	}
}

// given reports whether any docker command was given variable kv in its own
// environment.
func (r *recordingDocker) gaveEnv(sub, kv string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, args := range r.argv {
		if len(args) > 0 && args[0] == sub && slices.Contains(r.given[i], kv) {
			return true
		}
	}
	return false
}

// starterOwned makes the starter of cfg over d, with a lock directory of its own,
// which it returns; the starter is closed when the test ends, and then every
// container and network that lock directory's owner made is removed, so a test
// that fails leaves nothing. Only that owner's are touched.
func starterOwned(t *testing.T, cfg Config, d Docker) (*Starter, string) {
	t.Helper()
	lockDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	s, err := NewStarter(ctx, cfg, WithDocker(d), WithLockDir(lockDir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.Close()
		starterRemoveOwned(t, lockDir)
	})
	return s, lockDir
}

// starterOwnedIDs is the ids docker lists with this lock directory's owner label:
// the containers (sidecars too) and networks the starters over it made.
func starterOwnedIDs(t *testing.T, lockDir string) (containers, networks []string) {
	t.Helper()
	owner, err := ownerOf(lockDir)
	if err != nil {
		t.Fatal(err)
	}
	filter := "label=" + OwnerLabel + "=" + owner
	return strings.Fields(dockerOut(t, "ps", "-a", "-q", "--filter", filter)), strings.Fields(dockerOut(t, "network", "ls", "-q", "--filter", filter))
}

// starterRemoveOwned removes what is left of this lock directory's owner.
func starterRemoveOwned(t *testing.T, lockDir string) {
	t.Helper()
	containers, networks := starterOwnedIDs(t, lockDir)
	for _, id := range containers {
		exec.Command("docker", "rm", "-f", "-v", id).Run()
	}
	for _, id := range networks {
		exec.Command("docker", "network", "rm", id).Run()
	}
}

// starterNothingLeft fails the test for a container or network of this lock
// directory's owner, and for a lock file in it.
func starterNothingLeft(t *testing.T, lockDir string) {
	t.Helper()
	containers, networks := starterOwnedIDs(t, lockDir)
	if len(containers) != 0 {
		t.Errorf("containers left: %v", containers)
	}
	if len(networks) != 0 {
		t.Errorf("networks left: %v", networks)
	}
	if names := lockFiles(t, lockDir); len(names) != 0 {
		t.Errorf("lock files left: %v", names)
	}
}

// TestDockerStarterAStreamChangesNoFailure: in a real container, a program that
// is not there or cannot run is the same error with a Stream as without, and an
// exit the same status; a script with no #! line runs both ways, as docker's
// init runs it.
func TestDockerStarterAStreamChangesNoFailure(t *testing.T) {
	starterRuntimes(t, func(t *testing.T, rt Runtime) {
		dir := resolvedTempDir(t)
		for name, mode := range map[string]os.FileMode{"plain.txt": 0o644, "noshebang": 0o755} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("exit 5\n"), mode); err != nil {
				t.Fatal(err)
			}
		}
		s, lockDir := starterOwned(t, starterDockerConfig(t, rt, dir, []string{starterEnvPath}), CLI{})
		ctx := context.Background()
		for _, args := range [][]string{
			{"agentworkspace-missing"}, {"./agentworkspace-missing"}, {"./plain.txt"},
			{"sh", "-c", "exit 7"}, {"false"}, {"./noshebang"},
		} {
			var said []string
			for _, stream := range []io.Writer{nil, io.Discard} {
				out, err := s.Exec(ctx, workspace.Command{Args: args, Stream: stream})
				if err != nil {
					said = append(said, err.Error())
				} else {
					said = append(said, fmt.Sprintf("status %d", out.ExitCode))
				}
			}
			if said[0] != said[1] {
				t.Errorf("%q: %q without a stream, %q with", args, said[0], said[1])
			}
		}
		s.Close()
		starterNothingLeft(t, lockDir)
	})
}

// TestDockerStarterConformance runs the tables every Starter keeps, and the ones
// every Workspace keeps, over real containers, the temporary directory
// bind-mounted at its own path and as the work directory.
func TestDockerStarterConformance(t *testing.T) {
	starterRuntimes(t, func(t *testing.T, rt Runtime) {
		var mu sync.Mutex
		var dirs []string
		track := func(lockDir string) {
			mu.Lock()
			dirs = append(dirs, lockDir)
			mu.Unlock()
		}
		t.Run("RunStarter", func(t *testing.T) {
			workspacetest.RunStarter(t, workspacetest.Starter{
				Name: "container starter on " + string(rt),
				Open: func(t *testing.T, dir string, env []string) workspace.Starter {
					s, lockDir := starterOwned(t, starterDockerConfig(t, rt, dir, env), CLI{})
					track(lockDir)
					return s
				},
			})
		})
		t.Run("Run", func(t *testing.T) {
			workspacetest.Run(t, workspacetest.Backend{
				Name:  "container starter on " + string(rt),
				Links: true,
				Open: func(t *testing.T, dir string) workspace.Workspace {
					s, lockDir := starterOwned(t, starterDockerConfig(t, rt, dir, []string{starterEnvPath}), CLI{})
					track(lockDir)
					return s
				},
			})
		})
		// Every starter is closed: nothing of any is left.
		mu.Lock()
		defer mu.Unlock()
		for _, lockDir := range dirs {
			containers, networks := starterOwnedIDs(t, lockDir)
			if len(containers)+len(networks) != 0 {
				t.Errorf("left after the tables: containers %v, networks %v", containers, networks)
			}
		}
	})
}

// TestDockerStarterSecrets: a secret, named in SecretEnv, is in the environment
// of the process (Start's and Exec's), and in no docker command line. One
// docker command, create, is given its value in its own environment.
func TestDockerStarterSecrets(t *testing.T) {
	const (
		cfgSecret = "cfg-secret-7f3a91c2"
		cmdSecret = "cmd-secret-5b0d44e8"
	)
	starterRuntimes(t, func(t *testing.T, rt Runtime) {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		cfg := starterDockerConfig(t, rt, t.TempDir(), []string{starterEnvPath, "CFGTOKEN=" + cfgSecret, "PLAIN=shown"})
		cfg.SecretEnv = []string{"CFGTOKEN", "CMDTOKEN"}
		rec := &recordingDocker{}
		s, lockDir := starterOwned(t, cfg, rec)

		out, err := s.Exec(ctx, workspace.Command{Args: []string{"sh", "-c", `echo "$CFGTOKEN $CMDTOKEN $PLAIN"`}, Env: []string{"CMDTOKEN=" + cmdSecret}})
		if want := cfgSecret + " " + cmdSecret + " shown\n"; err != nil || string(out.Stdout) != want {
			t.Errorf("Exec: the process saw %q, %v; want %q", out.Stdout, err, want)
		}
		p, err := s.Start(ctx, workspace.Command{Args: []string{"sh", "-c", `echo "$CFGTOKEN $CMDTOKEN $PLAIN"; exec cat`}, Env: []string{"CMDTOKEN=" + cmdSecret}})
		if err != nil {
			t.Fatal(err)
		}
		line, err := bufio.NewReader(p.Stdout()).ReadString('\n')
		if want := cfgSecret + " " + cmdSecret + " shown\n"; err != nil || line != want {
			t.Errorf("Start: the process saw %q, %v; want %q", line, err, want)
		}
		if err := p.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		rec.without(t, "the configuration's secret", cfgSecret)
		rec.without(t, "the command's secret", cmdSecret)
		if !rec.gaveEnv("create", "CFGTOKEN="+cfgSecret) || !rec.gaveEnv("create", "CMDTOKEN="+cmdSecret) {
			t.Error("docker create was not given the secrets in its environment")
		}
		starterNothingLeft(t, lockDir)
	})
}

// TestDockerAttachedSecrets: a container New made with SecretEnv, taken back by
// Attach (as a recovery does after the program that made it is gone), passes a
// listed name by name too: its Exec's value is in docker's environment and in
// the process, and in no command line of New's or Attach's docker.
func TestDockerAttachedSecrets(t *testing.T) {
	const (
		cfgSecret = "cfg-secret-2d81c7aa"
		cmdSecret = "cmd-secret-93be10f4"
	)
	starterRuntimes(t, func(t *testing.T, rt Runtime) {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		cfg := starterDockerConfig(t, rt, t.TempDir(), []string{starterEnvPath, "CFGTOKEN=" + cfgSecret})
		cfg.SecretEnv = []string{"CFGTOKEN", "CMDTOKEN"}
		cfg.Name = "aw-attach-" + string(rt) + "-" + fmt.Sprint(time.Now().UnixNano())
		lockDir := t.TempDir()
		rec := &recordingDocker{}
		made, err := New(ctx, cfg, WithDocker(rec), WithLockDir(lockDir))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			made.Close(context.Background())
			starterRemoveOwned(t, lockDir)
		})
		// The program is gone: its lock is released, the container left running.
		made.abandon()
		rec2 := &recordingDocker{}
		c, err := Attach(ctx, made.ID(), WithDocker(rec2), WithLockDir(lockDir))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close(context.Background()) })
		if got := c.Config().SecretEnv; !slices.Equal(got, []string{"CFGTOKEN", "CMDTOKEN"}) {
			t.Errorf("SecretEnv read back = %v", got)
		}
		out, _, exit, err := c.Exec(ctx, []string{"sh", "-c", `echo "$CFGTOKEN $CMDTOKEN"`}, []string{"CMDTOKEN=" + cmdSecret}, "", nil)
		if want := cfgSecret + " " + cmdSecret + "\n"; err != nil || exit != 0 || string(out) != want {
			t.Errorf("Exec: the process saw %q (exit %d), %v; want %q", out, exit, err, want)
		}
		rec.without(t, "the configuration's secret", cfgSecret)
		rec.without(t, "the command's secret", cmdSecret)
		rec2.without(t, "the configuration's secret", cfgSecret)
		rec2.without(t, "the command's secret", cmdSecret)
		if !rec2.gaveEnv("exec", "CMDTOKEN="+cmdSecret) {
			t.Error("docker exec was not given the secret in its environment")
		}
	})
}

// TestDockerAttachedSecretsAreNotTheImages: an image that sets SecretEnvLabel
// itself gives no container secret names: New, without SecretEnv, sets the label
// empty over it, and Attach reads none.
func TestDockerAttachedSecretsAreNotTheImages(t *testing.T) {
	base := starterImage(t)
	image := fmt.Sprintf("agentworkspace-test-secret-label:%d", time.Now().UnixNano())
	id := dockerOut(t, "create", base)
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", "-v", id).Run() })
	dockerOut(t, "commit", "--change", "LABEL "+SecretEnvLabel+"=IMAGETOKEN", id, image)
	t.Cleanup(func() { exec.Command("docker", "rmi", "-f", image).Run() })
	format := fmt.Sprintf("{{index .Config.Labels %q}}", SecretEnvLabel)
	if got := dockerOut(t, "image", "inspect", "-f", format, image); got != "IMAGETOKEN" {
		t.Fatalf("the image's label %s = %q, want IMAGETOKEN", SecretEnvLabel, got)
	}
	starterRuntimes(t, func(t *testing.T, rt Runtime) {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		cfg := starterDockerConfig(t, rt, t.TempDir(), []string{starterEnvPath})
		cfg.Image = image
		cfg.Name = "aw-label-" + string(rt) + "-" + fmt.Sprint(time.Now().UnixNano())
		lockDir := t.TempDir()
		made, err := New(ctx, cfg, WithDocker(CLI{}), WithLockDir(lockDir))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			made.Close(context.Background())
			starterRemoveOwned(t, lockDir)
		})
		// The program is gone: its lock is released, the container left running.
		made.abandon()
		c, err := Attach(ctx, made.ID(), WithDocker(CLI{}), WithLockDir(lockDir))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close(context.Background()) })
		if got := c.Config().SecretEnv; len(got) != 0 {
			t.Errorf("SecretEnv read back = %v, want none", got)
		}
	})
}

// TestDockerStarterABlockedStreamHoldsNothingUp: under continuous output to
// standard error, a Stream whose Write blocks holds up neither a started
// process's Close nor an Exec's Timeout, and no container is left.
func TestDockerStarterABlockedStreamHoldsNothingUp(t *testing.T) {
	const (
		flood = "while :; do head -c 100000 /dev/zero >&2; sleep 0.05; done"
		bound = 20 * time.Second
	)
	starterRuntimes(t, func(t *testing.T, rt Runtime) {
		t.Run("Start then Close", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			s, lockDir := starterOwned(t, starterDockerConfig(t, rt, t.TempDir(), []string{starterEnvPath}), CLI{})
			bs := newBlockingStream(t)
			p, err := s.Start(ctx, workspace.Command{Args: []string{"sh", "-c", flood}, Stream: bs})
			if err != nil {
				t.Fatal(err)
			}
			bs.held(t)
			time.Sleep(time.Second) // the pipe fills
			var cerr error
			boundedly(t, bound, "Close", func() { cerr = p.Close() })
			if cerr != nil {
				t.Errorf("Close: %v", cerr)
			}
			starterNothingLeft(t, lockDir)
		})
		t.Run("Exec ended by its Timeout", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			s, lockDir := starterOwned(t, starterDockerConfig(t, rt, t.TempDir(), []string{starterEnvPath}), CLI{})
			bs := newBlockingStream(t)
			var out *workspace.Output
			var err error
			boundedly(t, bound, "Exec", func() {
				out, err = s.Exec(ctx, workspace.Command{Args: []string{"sh", "-c", flood}, Stream: bs, Timeout: 2 * time.Second})
			})
			if err != nil || out == nil || !out.TimedOut || out.ExitCode != -1 {
				t.Errorf("Exec = %+v, %v; want TimedOut and no error", out, err)
			}
			starterNothingLeft(t, lockDir)
		})
	})
}

// secretFilter is an OutputFilter that writes each secret's value as its name in
// brackets, a line at a time.
func secretFilter(_ string, secrets map[string]string, r io.Reader) io.Reader {
	pr, pw := io.Pipe()
	go func() {
		br := bufio.NewReader(r)
		for {
			line, err := br.ReadString('\n')
			for name, v := range secrets {
				line = strings.ReplaceAll(line, v, "["+name+"]")
			}
			if line != "" {
				if _, werr := io.WriteString(pw, line); werr != nil {
					pr.CloseWithError(werr)
					return
				}
			}
			if err != nil {
				if err == io.EOF {
					err = nil
				}
				pw.CloseWithError(err)
				return
			}
		}
	}()
	return pr
}

// stderrBuffer is a bytes.Buffer safe for a stream's writer and the test's
// reader at once.
type stderrBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *stderrBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *stderrBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// offeredSecretServer is a server that prints its secret to both standard
// output and standard error and echoes what it is told, a line at a time.
func offeredSecretServer(secret string) workspace.OfferedServer {
	return workspace.OfferedServer{
		Server:  workspace.Server{Name: "holder", Description: "holds a token"},
		Command: workspace.Command{Args: []string{"sh", "-c", `echo "err $TOKEN $PLAIN" >&2; echo "out $TOKEN"; exec cat`}, Env: []string{"TOKEN=" + secret, "PLAIN=shown"}},
		Secrets: []string{"TOKEN"},
	}
}

// TestDockerStarterOffer: workspace.Offer over a Starter with a secret and a filter
// that replaces its value: a conversation with the server, a line at a time, and
// what it prints of the secret to standard output and standard error comes out
// replaced, while the secret is in none of docker's command lines.
func TestDockerStarterOffer(t *testing.T) {
	const secret = "tok-offered-0123456789abcdef"
	starterRuntimes(t, func(t *testing.T, rt Runtime) {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		cfg := starterDockerConfig(t, rt, t.TempDir(), []string{starterEnvPath})
		cfg.SecretEnv = []string{"TOKEN"}
		rec := &recordingDocker{}
		s, lockDir := starterOwned(t, cfg, rec)
		off, err := workspace.Offer(s, []workspace.OfferedServer{offeredSecretServer(secret)}, workspace.WithOutputFilter(secretFilter))
		if err != nil {
			t.Fatal(err)
		}
		var stderr stderrBuffer
		proc, err := off.StartServer(ctx, "holder", &stderr)
		if err != nil {
			t.Fatal(err)
		}
		out := bufio.NewReader(proc.Stdout())
		got, err := out.ReadString('\n')
		if got != "out [TOKEN]\n" || err != nil {
			t.Errorf("first line = %q, %v", got, err)
		}
		io.WriteString(proc.Stdin(), "echo "+secret+"\n")
		got, err = out.ReadString('\n')
		if got != "echo [TOKEN]\n" || err != nil {
			t.Errorf("answer = %q, %v", got, err)
		}
		proc.Stdin().Close()
		rest, _ := io.ReadAll(out)
		if len(rest) != 0 {
			t.Errorf("more output after the conversation: %q", rest)
		}
		if _, err := proc.Wait(); err != nil {
			t.Errorf("Wait: %v", err)
		}
		if err := proc.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		if got := stderr.String(); got != "err [TOKEN] shown\n" {
			t.Errorf("standard error = %q", got)
		}
		rec.without(t, "the secret", secret)
		starterNothingLeft(t, lockDir)
	})
}

// TestDockerStarterServerProvider runs the tables every ServerProvider keeps over
// an Offering of a Starter, whose servers' secrets are named to docker by name.
func TestDockerStarterServerProvider(t *testing.T) {
	starterRuntimes(t, func(t *testing.T, rt Runtime) {
		var mu sync.Mutex
		var dirs []string
		workspacetest.RunServerProvider(t, workspacetest.ServerProvider{
			Name: "container starter on " + string(rt),
			Open: func(t *testing.T, dir string, env []string, servers []workspace.OfferedServer, opts ...workspace.OfferOption) workspace.ServerProvider {
				cfg := starterDockerConfig(t, rt, dir, env)
				for _, sv := range servers {
					for _, name := range sv.Secrets {
						if !slices.Contains(cfg.SecretEnv, name) {
							cfg.SecretEnv = append(cfg.SecretEnv, name)
						}
					}
				}
				s, lockDir := starterOwned(t, cfg, CLI{})
				mu.Lock()
				dirs = append(dirs, lockDir)
				mu.Unlock()
				off, err := workspace.Offer(s, servers, opts...)
				if err != nil {
					t.Fatal(err)
				}
				return off
			},
		})
		mu.Lock()
		defer mu.Unlock()
		for _, lockDir := range dirs {
			containers, networks := starterOwnedIDs(t, lockDir)
			if len(containers)+len(networks) != 0 {
				t.Errorf("left after the tables: containers %v, networks %v", containers, networks)
			}
		}
	})
}

// TestDockerStarterSweepsALeftover: a process whose program is gone, its lock
// released and its container left running, is what a crashed program leaves. A
// Sweep with the same lock directory removes the container and its lock file.
func TestDockerStarterSweepsALeftover(t *testing.T) {
	starterRuntimes(t, func(t *testing.T, rt Runtime) {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		cfg := starterDockerConfig(t, rt, t.TempDir(), []string{starterEnvPath})
		s, lockDir := starterOwned(t, cfg, CLI{})
		p, err := s.Start(ctx, workspace.Command{Args: []string{"sleep", "120"}})
		if err != nil {
			t.Fatal(err)
		}
		cp := p.(*containerProcess)
		containers, _ := starterOwnedIDs(t, lockDir)
		if len(containers) != 1 {
			t.Fatalf("containers of the starter = %v, want one", containers)
		}
		if !strings.HasPrefix(cp.name, procPrefix) {
			t.Errorf("the container is named %q, want the prefix %q", cp.name, procPrefix)
		}
		// The process's lock is released as its end would have released it, and
		// nothing else is done: the container runs on and its lock file stays.
		unlock(cp.lock)
		if names := lockFiles(t, lockDir); len(names) != 1 {
			t.Fatalf("lock files = %v, want the process's", names)
		}
		removed, err := Sweep(ctx, cfg.Labels, nil, WithLockDir(lockDir))
		if err != nil {
			t.Fatalf("Sweep: %v", err)
		}
		if !slices.Equal(removed, []string{cp.name}) {
			t.Errorf("Sweep removed %q, want %q", removed, cp.name)
		}
		if containers, _ := starterOwnedIDs(t, lockDir); len(containers) != 0 {
			t.Errorf("containers left after the sweep: %v", containers)
		}
		if names := lockFiles(t, lockDir); len(names) != 0 {
			t.Errorf("lock files left after the sweep: %v", names)
		}
		// The process notices its container is gone and ends; its lock was
		// released by hand, so its own release of it may complain.
		waitFor(t, p)
		p.Close()
	})
}

// TestDockerStarterAllow: on an allow network a process reaches an allowed host
// through the egress proxy, with a secret in the configuration too, and after
// Close no container, sidecar, network or lock file is left. The secret is in
// none of the command lines, the sidecar's included.
func TestDockerStarterAllow(t *testing.T) {
	const secret = "allow-secret-9c1e5d77"
	if !dockerRuntimes(t)[string(RuntimeRunc)] {
		t.Skip("docker does not list the runc runtime")
	}
	bin := proxyBinary(t)
	deny, err := HostAddresses()
	if err != nil {
		t.Fatal(err)
	}
	reach := false
	if conn, err := net.DialTimeout("tcp", "example.com:80", 3*time.Second); err == nil {
		conn.Close()
		reach = true
	} else {
		t.Logf("this machine does not reach example.com:80 (%v): the check through the proxy is skipped", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cfg := starterDockerConfig(t, RuntimeRunc, t.TempDir(), []string{starterEnvPath, "TOKEN=" + secret})
	cfg.SecretEnv = []string{"TOKEN"}
	cfg.Network = Network{Mode: NetworkAllow, Hosts: []string{"example.com"}}
	cfg.Proxy = &ProxySidecar{Binary: bin, Deny: deny}
	rec := &recordingDocker{}
	s, lockDir := starterOwned(t, cfg, rec)

	p, err := s.Start(ctx, workspace.Command{Args: []string{"sh", "-c", `echo "$TOKEN"; if command -v wget >/dev/null; then wget -q -O - -T 10 http://example.com/; else curl -s -m 10 http://example.com/; fi; echo "status $?"; exec cat`}})
	if err != nil {
		t.Fatal(err)
	}
	out := bufio.NewReader(p.Stdout())
	if got, err := out.ReadString('\n'); err != nil || got != secret+"\n" {
		t.Errorf("the process saw the secret as %q, %v", got, err)
	}
	var body strings.Builder
	for {
		line, err := out.ReadString('\n')
		body.WriteString(line)
		if err != nil || strings.HasPrefix(line, "status ") {
			break
		}
	}
	if reach && (!strings.Contains(body.String(), "Example Domain") || !strings.Contains(body.String(), "status 0")) {
		t.Errorf("through the proxy, example.com: %q; want Example Domain and status 0", body.String())
	}
	// The sidecar and network exist while the process runs.
	containers, networks := starterOwnedIDs(t, lockDir)
	if len(containers) != 2 || len(networks) != 1 {
		t.Errorf("while it runs: containers %v, networks %v; want the container and its sidecar, and one network", containers, networks)
	}
	if err := p.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	rec.without(t, "the secret", secret)
	starterNothingLeft(t, lockDir)
}

// replacingDocker is the docker CLI that runs do once, before the first docker
// command of the subcommand at.
type replacingDocker struct {
	CLI
	at   string
	do   func()
	once sync.Once
	mu   sync.Mutex
	subs []string
}

func (r *replacingDocker) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return r.RunEnv(ctx, nil, args, stdin, stdout, stderr)
}

func (r *replacingDocker) RunEnv(ctx context.Context, env, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if len(args) > 0 {
		r.mu.Lock()
		r.subs = append(r.subs, args[0])
		r.mu.Unlock()
		if args[0] == r.at {
			r.once.Do(r.do)
		}
	}
	return r.CLI.RunEnv(ctx, env, args, stdin, stdout, stderr)
}

func (r *replacingDocker) ran(sub string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.subs, sub)
}

// TestDockerStarterRefusesAReplacedBindSource: the work directory renamed away
// and another put at its path, while the program is looked up or right before
// docker start resolves it, refuses the start and leaves no container.
func TestDockerStarterRefusesAReplacedBindSource(t *testing.T) {
	starterRuntimes(t, func(t *testing.T, rt Runtime) {
		for _, during := range []string{"cp", "start"} {
			t.Run("during "+during, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
				defer cancel()
				dir := filepath.Join(t.TempDir(), "src")
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				cfg := starterDockerConfig(t, rt, dir, []string{starterEnvPath})
				src := cfg.Mounts[0].Source
				d := &replacingDocker{at: during, do: func() {
					if err := os.Rename(src, src+".old"); err != nil {
						t.Error(err)
					}
					if err := os.Mkdir(src, 0o755); err != nil {
						t.Error(err)
					}
				}}
				s, lockDir := starterOwned(t, cfg, d)
				_, err := s.Exec(ctx, workspace.Command{Args: []string{"sleep", "60"}})
				if err == nil || !strings.Contains(err.Error(), src) || !strings.Contains(err.Error(), "replaced since the starter was made") {
					t.Errorf("Exec = %v, want an error naming %s and saying it was replaced since the starter was made", err, src)
				}
				if during == "cp" && d.ran("start") {
					t.Error("docker start ran after the source was replaced")
				}
				starterNothingLeft(t, lockDir)
			})
		}
	})
}
