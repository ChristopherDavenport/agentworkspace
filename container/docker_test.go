//go:build docker

package container

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// These tests run real containers under docker: go test -tags docker
// ./container/ -run Docker. Each runtime docker lists is tried; one it does
// not list is skipped.

// dockerRuntimes is the set of runtime names docker info lists.
func dockerRuntimes(t *testing.T) map[string]bool {
	t.Helper()
	out, err := exec.Command("docker", "info", "--format", "{{json .Runtimes}}").Output()
	if err != nil {
		t.Skipf("docker info: %v", err)
	}
	var rt map[string]json.RawMessage
	if err := json.Unmarshal(out, &rt); err != nil {
		t.Fatalf("docker info runtimes: %v", err)
	}
	have := make(map[string]bool, len(rt))
	for name := range rt {
		have[name] = true
	}
	return have
}

// dockerConfig is the configuration the real-docker tests make: busybox, as
// the current user, with a memory /tmp and no network.
func dockerConfig(t *testing.T, rt Runtime) Config {
	t.Helper()
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return Config{
		Image:   "busybox:latest",
		Runtime: rt,
		User:    fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		Name:    "aw-docker-" + string(rt) + "-" + hex.EncodeToString(b[:]),
		WorkDir: "/tmp",
		Tmpfs:   []Tmpfs{{Path: "/tmp"}},
		Network: Network{Mode: NetworkNone},
		Limits:  Limits{CPUs: 1, MemoryBytes: 256 << 20, PIDs: 128},
		Labels:  map[string]string{"test": "docker"},
	}
}

func TestDockerLifecycle(t *testing.T) {
	have := dockerRuntimes(t)
	for _, rt := range []Runtime{RuntimeRunc, RuntimeRunsc, RuntimeKata} {
		t.Run(string(rt), func(t *testing.T) {
			if !have[string(rt)] {
				t.Skipf("docker does not list the %s runtime", rt)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
			defer cancel()
			cfg := dockerConfig(t, rt)
			if err := cfg.Validate(); err != nil {
				t.Fatal(err)
			}
			c, err := New(ctx, cfg, WithLockDir(t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close(context.Background())

			exec := func(argv ...string) ([]byte, int) {
				t.Helper()
				out, _, exit, err := c.Exec(ctx, argv, nil, "", nil)
				if err != nil {
					t.Fatalf("exec %q: %v", argv, err)
				}
				return out, exit
			}
			if out, exit := exec("id", "-u"); exit != 0 || strings.TrimSpace(string(out)) != fmt.Sprint(os.Getuid()) {
				t.Errorf("id -u = %q (exit %d), want uid %d", out, exit, os.Getuid())
			}
			if _, exit := exec("wget", "-T", "2", "-q", "-O", "-", "http://1.1.1.1"); exit == 0 {
				t.Error("wget reached the internet from a container with no network")
			}
			if _, exit := exec("sh", "-c", "echo x > /x"); exit == 0 {
				t.Error("a write to / succeeded on a read-only root")
			}
			if _, exit := exec("sh", "-c", "echo x > /tmp/x"); exit != 0 {
				t.Error("a write to the /tmp tmpfs failed")
			}
			if rt == RuntimeKata {
				// The VM is sized by the annotations: one vCPU for one CPU.
				if out, exit := exec("nproc"); exit != 0 || strings.TrimSpace(string(out)) != "1" {
					t.Errorf("nproc under kata = %q (exit %d), want 1", out, exit)
				}
			}
			if err := c.Close(ctx); err != nil {
				t.Fatal(err)
			}
			infos, err := List(ctx, WithLockDir(t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			for _, in := range infos {
				if in.Name == cfg.Name {
					t.Errorf("%s still listed after Close", cfg.Name)
				}
			}

			out, _, exit, err := Run(ctx, cfg, []string{"echo", "hi"}, nil, WithLockDir(t.TempDir()))
			if err != nil || exit != 0 || string(out) != "hi\n" {
				t.Errorf("Run echo: out %q exit %d err %v", out, exit, err)
			}
		})
	}
}

// TestDockerRunCancelRemovesTheContainer: a one-shot run whose context ends
// is removed by name, so no container of the configuration's label is left,
// and its lock file goes with it.
func TestDockerRunCancelRemovesTheContainer(t *testing.T) {
	if !dockerRuntimes(t)[string(RuntimeRunc)] {
		t.Skip("docker does not list the runc runtime")
	}
	cfg := dockerConfig(t, RuntimeRunc)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	lockDir := t.TempDir()
	exit, err := RunStream(ctx, cfg, []string{"sleep", "60"}, nil, nil, nil, WithLockDir(lockDir))
	if exit != -1 || err == nil {
		t.Fatalf("a cancelled run gave exit %d, err %v; want -1 and an error", exit, err)
	}
	out, err := exec.Command("docker", "ps", "-a", "-q", "--filter", "label=test=docker").Output()
	if err != nil {
		t.Fatalf("docker ps: %v", err)
	}
	if left := strings.TrimSpace(string(out)); left != "" {
		t.Errorf("containers left after the cancelled run: %s", left)
	}
	if names := lockFiles(t, lockDir); len(names) != 0 {
		t.Errorf("lock files left after the cancelled run: %v", names)
	}
}

// TestDockerSweepRemovesAFreeLock: a container whose lock is free (its process
// is gone, here simulated by dropping the lock) is swept: its recover runs
// first, and docker removes it.
func TestDockerSweepRemovesAFreeLock(t *testing.T) {
	if !dockerRuntimes(t)[string(RuntimeRunc)] {
		t.Skip("docker does not list the runc runtime")
	}
	cfg := dockerConfig(t, RuntimeRunc)
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()
	lockDir := t.TempDir()
	c, err := New(ctx, cfg, WithLockDir(lockDir))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	c.release()

	var recovered []string
	removed, err := Sweep(ctx, cfg.Labels, func(_ context.Context, name string) error {
		recovered = append(recovered, name)
		return nil
	}, WithLockDir(lockDir))
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if !slices.Equal(removed, []string{cfg.Name}) || !slices.Equal(recovered, []string{cfg.Name}) {
		t.Fatalf("removed %q, recovered %q; want %s for both", removed, recovered, cfg.Name)
	}
	out, err := exec.Command("docker", "ps", "-a", "-q", "--filter", "name=^"+cfg.Name+"$").Output()
	if err != nil {
		t.Fatalf("docker ps: %v", err)
	}
	if left := strings.TrimSpace(string(out)); left != "" {
		t.Errorf("%s still there after the sweep: %s", cfg.Name, left)
	}
}

// proxyBinary builds the egress proxy program (testdata/proxy) into a file of
// the test's own: a static Linux program, which the sidecar's image runs. The
// go command is the one running the tests.
func proxyBinary(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "agentworkspace-proxy")
	cmd := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", out, "./testdata/proxy")
	cmd.Dir = wd
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the egress proxy: %v\n%s", err, b)
	}
	return out
}

// dockerOut is what docker prints for args, trimmed. A docker command that
// fails fails the test.
func dockerOut(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).Output()
	if err != nil {
		t.Fatalf("docker %s: %v", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out))
}

// hostService serves HTTP 200 on every address of this machine, on a port of
// its own, until the test ends, and returns the port. A box must not reach it
// through its network's gateway.
func hostService(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "host\n")
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Close() })
	return ln.Addr().(*net.TCPAddr).Port
}

// hostTargets are the addresses a box could try to reach this machine's
// services at: this machine's own IPv4 addresses but loopback, which in the
// box is the box, and its network's gateway when docker reports one (an
// isolated network has none).
func hostTargets(t *testing.T, own []netip.Prefix, network string) []string {
	t.Helper()
	var out []string
	for _, p := range own {
		if a := p.Addr(); a.Is4() && !a.IsLoopback() {
			out = append(out, a.String())
		}
	}
	gw := dockerOut(t, "network", "inspect", "--format", "{{(index .IPAM.Config 0).Gateway}}", network)
	if a, err := netip.ParseAddr(strings.TrimSpace(gw)); err == nil && !slices.Contains(out, a.String()) {
		out = append(out, a.String())
	} else if err != nil {
		t.Logf("network %s reports no gateway address (%q)", network, gw)
	}
	if len(out) == 0 {
		t.Fatal("no address of this machine to try from the box")
	}
	return out
}

// TestDockerAllow: a network allow box, with its egress proxy sidecar on the
// box's own network, on each runtime docker lists. From the box, example.com
// is reached through the proxy when this machine reaches it, example.org is
// refused by the proxy, and a direct connection past the proxy fails. The box
// cannot reach a service on this machine through its network's gateway. Close
// removes the box, its sidecar, its network and its rules. A one-shot run
// whose request is refused exits non-zero and leaves nothing behind.
func TestDockerAllow(t *testing.T) {
	have := dockerRuntimes(t)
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
	for _, rt := range []Runtime{RuntimeRunc, RuntimeRunsc, RuntimeKata} {
		t.Run(string(rt), func(t *testing.T) {
			if !have[string(rt)] {
				t.Skipf("docker does not list the %s runtime", rt)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
			defer cancel()
			cfg := dockerConfig(t, rt)
			cfg.Network = Network{Mode: NetworkAllow, Hosts: []string{"example.com"}}
			cfg.Proxy = &ProxySidecar{Binary: bin, Deny: deny}
			if err := cfg.Validate(); err != nil {
				t.Fatal(err)
			}
			lockDir := t.TempDir()
			c, err := New(ctx, cfg, WithLockDir(lockDir))
			if err != nil {
				t.Fatal(err)
			}
			closed := false
			defer func() {
				if !closed {
					c.Close(context.Background())
				}
			}()

			run := func(argv ...string) (string, int) {
				t.Helper()
				out, _, exit, err := c.Exec(ctx, argv, nil, "", nil)
				if err != nil {
					t.Fatalf("exec %q: %v", argv, err)
				}
				return string(out), exit
			}
			// The box's network is isolated: neither its gateway nor any of this
			// machine's own IPv4 addresses is a way to this machine's services.
			// Each address is first shown to answer from this machine, so a
			// refusal from the box is the network's and not a dead address.
			port := hostService(t)
			for _, target := range hostTargets(t, deny, cfg.NetworkName()) {
				hp := net.JoinHostPort(target, fmt.Sprint(port))
				resp, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://" + hp + "/")
				if err != nil {
					t.Logf("this machine does not answer itself at %s (%v): not tried from the box", hp, err)
					continue
				}
				resp.Body.Close()
				if out, exit := run("sh", "-c", "unset http_proxy HTTP_PROXY; wget -q -O - -T 3 http://"+hp+"/"); exit == 0 {
					t.Errorf("the box reached this machine's service at %s: %q", hp, out)
				}
			}
			if reach {
				out, exit := run("wget", "-q", "-O", "-", "-T", "10", "http://example.com/")
				if exit != 0 || !strings.Contains(out, "Example Domain") {
					t.Errorf("through the proxy, example.com: exit %d, output %q; want exit 0 and Example Domain", exit, out)
				}
			}
			if out, exit := run("wget", "-q", "-O", "-", "-T", "10", "http://example.org/"); exit == 0 {
				t.Errorf("the proxy gave example.org, which the rules do not allow: %q", out)
			}
			if _, exit := run("sh", "-c", "unset http_proxy HTTP_PROXY https_proxy HTTPS_PROXY; wget -q -O - -T 3 http://1.1.1.1/"); exit == 0 {
				t.Error("a direct connection past the proxy reached 1.1.1.1")
			}
			if err := c.Close(ctx); err != nil {
				t.Fatal(err)
			}
			closed = true
			if got := dockerOut(t, "ps", "-a", "-q", "--filter", "name="+cfg.Name); got != "" {
				t.Errorf("containers left after Close: %s", got)
			}
			if got := dockerOut(t, "network", "ls", "-q", "--filter", "name="+cfg.Name+"-net"); got != "" {
				t.Errorf("networks left after Close: %s", got)
			}
			if _, err := os.Stat(filepath.Join(lockDir, cfg.Name+".proxy")); !os.IsNotExist(err) {
				t.Errorf("the rules directory is left after Close: %v", err)
			}
			if !lockFree(t, lockDir, cfg.Name) {
				t.Error("Close kept the lock")
			}

			runDir := t.TempDir()
			_, _, exit, err := Run(ctx, cfg, []string{"wget", "-q", "-O", "/dev/null", "-T", "3", "http://example.org/"}, nil, WithLockDir(runDir))
			if err != nil {
				t.Errorf("a one-shot run: %v", err)
			}
			if exit == 0 {
				t.Error("a one-shot run reached example.org through the proxy")
			}
			owner, err := ownerOf(runDir)
			if err != nil {
				t.Fatal(err)
			}
			if got := dockerOut(t, "ps", "-a", "-q", "--filter", "label="+OwnerLabel+"="+owner); got != "" {
				t.Errorf("containers left after the run: %s", got)
			}
			if got := dockerOut(t, "network", "ls", "-q", "--filter", "label="+OwnerLabel+"="+owner); got != "" {
				t.Errorf("networks left after the run: %s", got)
			}
			if names := lockFiles(t, runDir); len(names) != 0 {
				t.Errorf("lock files left after the run: %v", names)
			}
		})
	}
}
