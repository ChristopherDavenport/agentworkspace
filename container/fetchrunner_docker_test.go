//go:build docker

package container

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// These tests run a FetchRunner's commands in real containers under docker:
// go test -tags docker ./container/ -run DockerFetch. They need runc, and skip
// when docker does not list it.

// fetchDockerRunc skips the test unless docker lists the runc runtime.
func fetchDockerRunc(t *testing.T) {
	t.Helper()
	out, err := exec.Command("docker", "info", "--format", "{{json .Runtimes}}").Output()
	if err != nil {
		t.Skipf("docker info: %v", err)
	}
	if !strings.Contains(string(out), `"runc"`) {
		t.Skip("docker does not list the runc runtime")
	}
}

// fetchDockerTemplate is the runner's template for the real-docker tests:
// busybox as the current user, a memory /tmp, HOME there, and the image's own
// environment passed in as well, which Env adds to and which docker applies
// whether or not it is passed. The image must be on the docker host already.
func fetchDockerTemplate(t *testing.T, ctx context.Context) Config {
	t.Helper()
	env, err := ImageEnv(ctx, nil, "busybox:latest")
	if err != nil {
		t.Fatalf("busybox's environment (the image must be on this docker host): %v", err)
	}
	return Config{
		Image:   "busybox:latest",
		Runtime: RuntimeRunc,
		User:    fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		Tmpfs:   []Tmpfs{{Path: "/tmp"}},
		Env:     append(env, "HOME=/tmp"),
		Limits:  Limits{CPUs: 1, MemoryBytes: 256 << 20, PIDs: 128},
		Labels:  map[string]string{"test": "fetch-docker"},
	}
}

// fetchProxyBinary builds the egress proxy program (testdata/proxy) into a file
// of the test's own, as TestDockerAllow does: a static Linux program the
// sidecar's image runs.
func fetchProxyBinary(t *testing.T) string {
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

// fetchDockerNoContainers fails the test when a container this package made
// is left under docker, sidecars included.
func fetchDockerNoContainers(t *testing.T) {
	t.Helper()
	out, err := exec.Command("docker", "ps", "-a", "-q", "--filter", "label="+label+"=1").Output()
	if err != nil {
		t.Fatalf("docker ps: %v", err)
	}
	if left := strings.TrimSpace(string(out)); left != "" {
		t.Errorf("containers left after the fetch: %s", left)
	}
}

// TestDockerFetchNoHosts: a job with no hosts runs with no network. Its
// commands write the input and the staging directory, which land on the host;
// they see the job's environment with {staging} expanded; and a write to the
// read-only root fails, which ends the job.
func TestDockerFetchNoHosts(t *testing.T) {
	fetchDockerRunc(t)
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()
	input, staging := t.TempDir(), t.TempDir()
	r := FetchRunner{Config: fetchDockerTemplate(t, ctx), Options: []Option{WithLockDir(t.TempDir())}}
	res, err := r.Run(ctx, fetch.Job{
		Commands: [][]string{
			{"sh", "-c", "echo hi > /fetch/input/out.txt"},
			{"sh", "-c", "mkdir -p /fetch/staging/c && echo x > /fetch/staging/c/f"},
			{"sh", "-c", `test "$CACHE" = /fetch/staging/c`},
			{"sh", "-c", "echo y > /etc/z"},
		},
		Env:     []string{"CACHE={staging}/c"},
		Input:   input,
		Staging: staging,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Ran != 3 || res.Failed != "sh -c echo y > /etc/z" || res.Exit == 0 {
		t.Fatalf("Run = %+v; want three commands run and the write to the read-only root failed", res)
	}
	if b, err := os.ReadFile(filepath.Join(input, "out.txt")); err != nil || string(b) != "hi\n" {
		t.Errorf("the input's out.txt = %q, %v; want hi", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(staging, "c", "f")); err != nil || string(b) != "x\n" {
		t.Errorf("the staging's c/f = %q, %v; want x", b, err)
	}
	fetchDockerNoContainers(t)
}

// TestDockerFetchHosts: a job with hosts runs on an allow network through the
// egress proxy. example.com is fetched into the input when this machine
// reaches it, and example.org is refused, which ends the job.
func TestDockerFetchHosts(t *testing.T) {
	fetchDockerRunc(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	defer cancel()
	deny, err := HostAddresses()
	if err != nil {
		t.Fatal(err)
	}
	cfg := fetchDockerTemplate(t, ctx)
	cfg.Proxy = &ProxySidecar{Binary: fetchProxyBinary(t), Deny: deny}
	reach := false
	if conn, err := net.DialTimeout("tcp", "example.com:80", 3*time.Second); err == nil {
		conn.Close()
		reach = true
	} else {
		t.Logf("this machine does not reach example.com:80 (%v): the check through the proxy is skipped", err)
	}
	var commands [][]string
	if reach {
		commands = append(commands, []string{"wget", "-q", "-O", "/fetch/input/page.html", "http://example.com/"})
	}
	commands = append(commands, []string{"wget", "-q", "-O", "-", "-T", "5", "http://example.org/"})
	input, staging := t.TempDir(), t.TempDir()
	r := FetchRunner{Config: cfg, Options: []Option{WithLockDir(t.TempDir())}}
	res, err := r.Run(ctx, fetch.Job{Commands: commands, Hosts: []string{"example.com"}, Input: input, Staging: staging})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	wantRan := 0
	if reach {
		wantRan = 1
	}
	if res.Ran != wantRan || res.Failed != "wget -q -O - -T 5 http://example.org/" || res.Exit == 0 {
		t.Fatalf("Run = %+v; want %d commands run and example.org refused", res, wantRan)
	}
	if reach {
		page, err := os.ReadFile(filepath.Join(input, "page.html"))
		if err != nil || !strings.Contains(string(page), "Example Domain") {
			t.Errorf("the fetched page = %q, %v; want Example Domain", page, err)
		}
	}
	fetchDockerNoContainers(t)
}
