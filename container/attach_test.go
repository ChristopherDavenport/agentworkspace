package container

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// attachInspect is docker inspect's JSON for the container aw-test with id
// abc123, made under owner (with no owner label when owner is ""), running or
// not, on network. It has one bind mount and one read-only volume.
func attachInspect(t *testing.T, owner, network string, running bool) string {
	t.Helper()
	labels := map[string]string{"k": "v"}
	if owner != "" {
		labels[OwnerLabel] = owner
	}
	return mustJSON(t, map[string]any{
		"Name":  "/aw-test",
		"Id":    "abc123",
		"Image": testImageID,
		"State": map[string]any{"Running": running},
		"Config": map[string]any{
			"Image": "example.com/tools:1.2", "User": "1000:1000", "WorkingDir": "/work", "Labels": labels,
		},
		"HostConfig": map[string]any{
			"NetworkMode": network, "Runtime": "runsc", "NanoCpus": 2000000000, "Memory": 1073741824, "PidsLimit": 256,
		},
		"Mounts": []map[string]any{
			{"Type": "bind", "Source": "/srv/project", "Destination": "/work", "RW": true},
			{"Type": "volume", "Name": "cache-vol", "Destination": "/cache", "RW": false},
		},
	})
}

// attachRules answers an Attach of the container abc123 with inspect's JSON, on
// this machine's socket.
func attachRules(inspect string) []*rule {
	return []*rule{
		endpointRule(unixEndpoint),
		{prefix: "inspect --type container -f {{json .}} abc123", outs: []string{inspect + "\n"}},
	}
}

// ownerIn is the owner ID of the lock directory dir.
func ownerIn(t *testing.T, dir string) string {
	t.Helper()
	owner, err := ownerOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	return owner
}

func TestAttachTakesBackARunningContainer(t *testing.T) {
	f := &fakeDocker{}
	dir, opts := testOpts(t, f)
	f.rules = append(attachRules(attachInspect(t, ownerIn(t, dir), "none", true)),
		&rule{prefix: "exec -i", outs: []string{"hello\n"}})
	ctx := context.Background()
	c, err := Attach(ctx, "abc123", opts...)
	if err != nil {
		t.Fatal(err)
	}
	if c.ID() != "abc123" || c.Name() != "aw-test" {
		t.Fatalf("ID %q, Name %q", c.ID(), c.Name())
	}
	want := workspace.Descriptor{Kind: workspace.KindContainer, Ref: testImageID, Instance: "abc123", Root: "/work"}
	if d := c.Descriptor(); d != want {
		t.Fatalf("Descriptor() = %+v, want %+v", d, want)
	}
	stdout, _, exit, err := c.Exec(ctx, []string{"true"}, nil, "", nil)
	if err != nil || exit != 0 || string(stdout) != "hello\n" {
		t.Fatalf("Exec = %q, %d, %v", stdout, exit, err)
	}
	if got := f.callsWith("exec -i --user 1000:1000 -w /work abc123 true"); len(got) != 1 {
		t.Fatalf("exec calls %q, want one, by id", got)
	}

	cfg := c.Config()
	if cfg.Image != "example.com/tools:1.2" || cfg.User != "1000:1000" || cfg.WorkDir != "/work" {
		t.Fatalf("image %q, user %q, workdir %q", cfg.Image, cfg.User, cfg.WorkDir)
	}
	if cfg.Runtime != RuntimeRunsc || cfg.RuntimeName != "" {
		t.Fatalf("runtime %q, name %q", cfg.Runtime, cfg.RuntimeName)
	}
	if cfg.Network.Mode != NetworkNone {
		t.Fatalf("network %q, want none", cfg.Network.Mode)
	}
	if want := (Limits{CPUs: 2, MemoryBytes: 1 << 30, PIDs: 256}); cfg.Limits != want {
		t.Fatalf("limits %+v, want %+v", cfg.Limits, want)
	}
	if _, ok := cfg.Labels[OwnerLabel]; ok || cfg.Labels["k"] != "v" {
		t.Fatalf("labels %v: the owner label must be left out, the others kept", cfg.Labels)
	}
	if len(cfg.Mounts) != 2 || cfg.Mounts[0].Source != "/srv/project" || cfg.Mounts[0].ReadOnly ||
		cfg.Mounts[1].Source != "cache-vol" || !cfg.Mounts[1].Volume || !cfg.Mounts[1].ReadOnly {
		t.Fatalf("mounts %+v", cfg.Mounts)
	}

	if err := c.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := f.callsWith("rm -f -v abc123"); len(got) != 1 {
		t.Fatalf("rm calls %q, want one, by id", got)
	}
	if !lockFree(t, dir, "aw-test") {
		t.Fatal("Close kept the lock")
	}
}

func TestAttachRefusesAHeldLock(t *testing.T) {
	f := &fakeDocker{}
	dir, opts := testOpts(t, f)
	f.rules = attachRules(attachInspect(t, ownerIn(t, dir), "none", true))
	held, err := tryLock(lockPath(dir, "aw-test"), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Attach(context.Background(), "abc123", opts...); !errors.Is(err, ErrLocked) {
		t.Fatalf("Attach = %v, want ErrLocked", err)
	}
	if got := f.callsWith("rm"); len(got) != 0 {
		t.Fatalf("Attach ended a container it did not hold: %q", got)
	}
	if err := unlock(held); err != nil {
		t.Fatal(err)
	}
	c, err := Attach(context.Background(), "abc123", opts...)
	if err != nil {
		t.Fatalf("Attach after the lock is free: %v", err)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestAttachRefusals(t *testing.T) {
	tests := []struct {
		name string
		// rules answers the Attach, given the lock directory's owner.
		rules func(owner string) []*rule
		// want is the error Attach returns, by errors.Is, when set.
		want error
		// text is a part of the error, when set.
		text string
		// noLock says the refusal is before any lock file is made.
		noLock bool
	}{
		{
			name:  "a stopped container",
			rules: func(o string) []*rule { return attachRules(attachInspect(t, o, "none", false)) },
			want:  ErrNotRunning,
		},
		{
			name: "a container docker no longer has",
			rules: func(string) []*rule {
				return []*rule{
					endpointRule(unixEndpoint),
					{prefix: "inspect --type container", err: errors.New("Error response from daemon: No such container: abc123")},
				}
			},
			want: ErrNotRunning,
		},
		{
			name:   "another owner's container",
			rules:  func(string) []*rule { return attachRules(attachInspect(t, "ffffffffffffffff", "none", true)) },
			text:   "another owner",
			noLock: true,
		},
		{
			name:   "a container with no owner label",
			rules:  func(string) []*rule { return attachRules(attachInspect(t, "", "none", true)) },
			text:   "did not make",
			noLock: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDocker{}
			dir, opts := testOpts(t, f)
			f.rules = tt.rules(ownerIn(t, dir))
			c, err := Attach(context.Background(), "abc123", opts...)
			if err == nil {
				c.Close(context.Background())
				t.Fatal("Attach returned no error")
			}
			if tt.want != nil && !errors.Is(err, tt.want) {
				t.Fatalf("Attach = %v, want %v", err, tt.want)
			}
			if tt.text != "" && !strings.Contains(err.Error(), tt.text) {
				t.Fatalf("Attach = %v, want an error naming %q", err, tt.text)
			}
			if got := f.callsWith("rm"); len(got) != 0 {
				t.Fatalf("a refused Attach ended a container: %q", got)
			}
			if tt.noLock {
				if _, err := os.Stat(lockPath(dir, "aw-test")); !os.IsNotExist(err) {
					t.Fatalf("a refused Attach made a lock file: %v", err)
				}
			} else if !lockFree(t, dir, "aw-test") {
				t.Fatal("a refused Attach kept the lock")
			}
		})
	}
}

func TestCloseOfAnAttachedAllowContainerStopsItsEgress(t *testing.T) {
	f := &fakeDocker{}
	dir, opts := testOpts(t, f)
	f.rules = attachRules(attachInspect(t, ownerIn(t, dir), "aw-test-net", true))
	// The rules directory the box's sidecar read, which Close removes too.
	rules := filepath.Join(dir, "aw-test.proxy")
	if err := os.MkdirAll(rules, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c, err := Attach(ctx, "abc123", opts...)
	if err != nil {
		t.Fatal(err)
	}
	if mode := c.Config().Network.Mode; mode != NetworkAllow {
		t.Fatalf("network %q, want allow", mode)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	all := f.callsWith("")
	assertCalls(t, all[len(all)-3:], []string{"rm -f -v abc123", "rm -f -v aw-test-proxy", "network rm aw-test-net"})
	if _, err := os.Stat(rules); !os.IsNotExist(err) {
		t.Fatalf("the rules directory is left: %v", err)
	}
	if !lockFree(t, dir, "aw-test") {
		t.Fatal("Close kept the lock")
	}
}

func TestStopKeepsTheContainerAndAttachWithStartStartsIt(t *testing.T) {
	f := &fakeDocker{}
	dir, opts := testOpts(t, f)
	owner := ownerIn(t, dir)
	f.rules = append(attachRules(attachInspect(t, owner, "none", true)), &rule{prefix: "stop -t 10 abc123"})
	ctx := context.Background()
	c, err := Attach(ctx, "abc123", opts...)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.callsWith("rm -f"); len(got) != 0 {
		t.Errorf("Stop removed the container: %q", got)
	}
	if !lockFree(t, dir, "aw-test") {
		t.Error("Stop kept the lock")
	}
	if err := c.Stop(ctx); err != nil {
		t.Errorf("a second Stop: %v", err)
	}
	// Stopped: Attach refuses it, and Attach with WithStart starts it.
	stopped := attachInspect(t, owner, "none", false)
	f.rules = append(attachRules(stopped), &rule{prefix: "start abc123"})
	if _, err := Attach(ctx, "abc123", opts...); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Attach of a stopped container: %v", err)
	}
	f.rules = []*rule{
		endpointRule(unixEndpoint),
		{prefix: "inspect --type container -f {{json .}} abc123", replies: []reply{{out: stopped + "\n"}, {out: stopped + "\n"}, {out: attachInspect(t, owner, "none", true) + "\n"}}},
		{prefix: "start abc123"},
	}
	if _, err := Attach(ctx, "abc123", append(opts, WithStart())...); err != nil {
		t.Fatalf("Attach with WithStart: %v", err)
	}
	if got := f.callsWith("start abc123"); len(got) != 1 {
		t.Errorf("start calls %q", got)
	}
}
