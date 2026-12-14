//go:build docker

package container

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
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
	if entries, _ := os.ReadDir(lockDir); len(entries) != 0 {
		t.Errorf("lock files left after the cancelled run: %v", entries)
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
