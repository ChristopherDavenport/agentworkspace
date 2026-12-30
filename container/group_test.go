package container

import (
	"context"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

const groupNet = "agentworkspace-abc-site-group"

// groupConfig is a container named name, called member in the group "site".
func groupConfig(name, member string) Config {
	c := testConfigNamed(name)
	c.Runtime, c.RuntimeName = RuntimeRunc, ""
	c.Group = &Group{Network: groupNet, Name: "site", Member: member}
	return c
}

func TestGroupNetworkName(t *testing.T) {
	if got := GroupNetworkName("abc", "site"); got != groupNet {
		t.Errorf("GroupNetworkName = %q, want %q", got, groupNet)
	}
	if strings.HasSuffix(groupNet, "-net") {
		t.Error("a sweep of boxes' networks would take it")
	}
}

func TestValidateGroup(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*Config)
		want   string
	}{
		"network":      {func(c *Config) { c.Group.Network = "bridge" }, "is not a network name ending in"},
		"injection":    {func(c *Config) { c.Group.Network = "a,alias=b-group" }, "is not a network name ending in"},
		"name":         {func(c *Config) { c.Group.Name = "a b" }, `"a b" is not a group name`},
		"member":       {func(c *Config) { c.Group.Member = "a,b" }, `"a,b" is not a member's name`},
		"reserved":     {func(c *Config) { c.Group.Member = "proxy" }, "the environment's own"},
		"container":    {func(c *Config) { c.Name = "db.internal" }, "answer for the member"},
		"another's":    {func(c *Config) { c.ServicesOf = "other" }, "joins no group"},
		"other kernel": {func(c *Config) { c.Runtime = RuntimeRunsc }, "names do not resolve"},
	} {
		t.Run(name, func(t *testing.T) {
			c := groupConfig("box-a", "web")
			tc.change(&c)
			if err := c.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Validate = %v, want %q", err, tc.want)
			}
		})
	}
	if err := groupConfig("box-a", "web").Validate(); err != nil {
		t.Errorf("a sound group: %v", err)
	}
}

// The network arguments of a member, by the network it has besides.
func TestGroupArgs(t *testing.T) {
	networks := func(args []string) (out []string) {
		for i, a := range args {
			if a == "--network" {
				out = append(out, args[i+1])
			}
		}
		return out
	}
	member := "name=" + groupNet + ",alias=web.internal"
	c := groupConfig("box-a", "web")
	args, err := c.RunArgs()
	if err != nil {
		t.Fatal(err)
	}
	if got := networks(args); !slices.Equal(got, []string{member}) {
		t.Errorf("networks of none = %q", got)
	}
	if !strings.Contains(strings.Join(args, " "), "--sysctl net.ipv4.ip_forward=0") {
		t.Error("a member forwards packets")
	}
	c.ServiceNetwork, c.ServiceNames = true, []string{"db"}
	if args, err = c.RunArgs(); err != nil {
		t.Fatal(err)
	}
	if got := networks(args); !slices.Equal(got, []string{"box-a-svc", member}) {
		t.Errorf("networks with services = %q", got)
	}
	a := allowConfig()
	a.Runtime, a.RuntimeName, a.Group = RuntimeRunc, "", c.Group
	if args, err = a.RunArgsVia(netip.MustParseAddrPort("172.30.0.2:3128")); err != nil {
		t.Fatal(err)
	}
	if got := networks(args); !slices.Equal(got, []string{a.NetworkName(), member}) {
		t.Errorf("networks of allow = %q", got)
	}
	if !slices.Contains(args, "NO_PROXY=localhost,127.0.0.1,.internal") {
		t.Errorf("the members' domain is not past the proxy: %q", args)
	}
	// The sidecar serves one box: a neighbour that reached it would have its egress.
	side, err := a.ProxyArgs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(side, " "), groupNet) {
		t.Error("the sidecar is on the group's network")
	}
}

func TestGroupPlace(t *testing.T) {
	alone := groupConfig("box-a", "web")
	alone.Group = nil
	c := groupConfig("box-a", "web")
	p := c.Place()
	if p.Network.Mode != workspace.NetworkInternal {
		t.Errorf("mode = %q, want internal", p.Network.Mode)
	}
	if len(p.Notes) != 1 || !strings.Contains(p.Notes[0].Text, "web.internal") || !strings.Contains(p.Notes[0].Text, "0.0.0.0") {
		t.Errorf("notes = %+v", p.Notes)
	}
	if got, want := mustJSON(t, c.Group.Left(p)), mustJSON(t, alone.Place()); got != want {
		t.Errorf("Left = %s\nwant %s", got, want)
	}
	if len(p.Notes) != 1 || p.Network.Mode != workspace.NetworkInternal {
		t.Error("Left changed the statement it was given")
	}
}

func newMember(t *testing.T, e *engine, dir string, c Config) *Container {
	t.Helper()
	got, err := New(t.Context(), c, WithDocker(e), WithLockDir(dir))
	if err != nil {
		t.Fatalf("New %s: %v", c.Name, err)
	}
	return got
}

func (e *engine) hasNetwork(name string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, ok := e.networks[name]
	return ok
}

func TestTheLastMemberRemovesTheNetwork(t *testing.T) {
	e, dir := newEngine(), t.TempDir()
	a := newMember(t, e, dir, groupConfig("box-a", "web"))
	b := newMember(t, e, dir, groupConfig("box-b", "client"))
	if err := a.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !e.hasNetwork(groupNet) {
		t.Fatal("the first to leave took the network from the other")
	}
	if err := b.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !e.empty() {
		t.Errorf("left: %s", e.left())
	}
}

func TestAMemberJoinsAndLeavesAtOnceWithOthers(t *testing.T) {
	e, dir := newEngine(), t.TempDir()
	groupLockPoll = time.Millisecond
	t.Cleanup(func() { groupLockPoll = 20 * time.Millisecond })
	var wg sync.WaitGroup
	for _, n := range []string{"one", "two", "three", "four", "five"} {
		wg.Go(func() {
			for range 5 {
				c, err := New(t.Context(), groupConfig("box-"+n, n), WithDocker(e), WithLockDir(dir))
				if err != nil {
					t.Errorf("%s: %v", n, err)
					return
				}
				if !e.hasNetwork(groupNet) {
					t.Errorf("%s runs on no network", n)
				}
				if err := c.Close(context.Background()); err != nil {
					t.Errorf("%s: %v", n, err)
				}
			}
		})
	}
	wg.Wait()
	if !e.empty() {
		t.Errorf("left: %s", e.left())
	}
}

func TestAGroupRefusesASecondMemberOfAName(t *testing.T) {
	e, dir := newEngine(), t.TempDir()
	newMember(t, e, dir, groupConfig("box-a", "web"))
	_, err := New(t.Context(), groupConfig("box-b", "web"), WithDocker(e), WithLockDir(dir))
	if err == nil || !strings.Contains(err.Error(), "already has a member named") {
		t.Errorf("New = %v", err)
	}
	if !e.hasNetwork(groupNet) {
		t.Error("the refusal took the network")
	}
}

// cancelOnRemove is an engine whose caller gives up once its container is removed.
type cancelOnRemove struct {
	*engine
	cancel context.CancelFunc
}

func (d *cancelOnRemove) RunEnv(ctx context.Context, env, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	code, err := d.engine.RunEnv(ctx, env, args, stdin, stdout, stderr)
	if args[0] == "rm" && d.cancel != nil {
		d.cancel()
	}
	return code, err
}

func (d *cancelOnRemove) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return d.RunEnv(ctx, nil, args, stdin, stdout, stderr)
}

func TestACancelledCloseStillLeavesTheGroup(t *testing.T) {
	e := &cancelOnRemove{engine: newEngine()}
	c, err := New(t.Context(), groupConfig("box-a", "web"), WithDocker(e), WithLockDir(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	e.cancel = cancel
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == nil {
		t.Fatal("the close was not cancelled")
	}
	if !e.empty() {
		t.Errorf("left: %s", e.left())
	}
}

func TestAFailedStartLeavesNoGroup(t *testing.T) {
	for name, setup := range map[string]func(*engine){
		"docker run":   func(e *engine) { e.failRun["box-a"] = "no such image" },
		"open network": func(e *engine) { e.openNetworks = true },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEngine()
			setup(e)
			if _, err := New(t.Context(), groupConfig("box-a", "web"), WithDocker(e), WithLockDir(t.TempDir())); err == nil {
				t.Fatal("New succeeded")
			}
			if !e.empty() {
				t.Errorf("left: %s", e.left())
			}
		})
	}
}

func TestAGroupNetworkOfAnotherOwnerIsRefused(t *testing.T) {
	e := newEngine()
	e.networks[groupNet] = map[string]string{"gateway": "isolated", OwnerLabel: strings.Repeat("f", 16)}
	_, err := New(t.Context(), groupConfig("box-a", "web"), WithDocker(e), WithLockDir(t.TempDir()))
	if err == nil || !strings.Contains(err.Error(), "not this owner's") {
		t.Errorf("New = %v", err)
	}
	if !e.hasNetwork(groupNet) {
		t.Error("another owner's network was removed")
	}
}

// A maker that died leaves the members' locks free and the network with them on it, or, when
// it died before its first member ran, with nobody.
func TestSweepRemovesAGroup(t *testing.T) {
	e, dir := newEngine(), t.TempDir()
	c := newMember(t, e, dir, groupConfig("box-a", "web"))
	opts := []Option{WithDocker(e), WithLockDir(dir)}
	sweep := func() {
		t.Helper()
		if _, err := Sweep(t.Context(), map[string]string{label: "1"}, nil, opts...); err != nil {
			t.Fatal(err)
		}
	}
	sweep()
	if !e.hasNetwork(groupNet) {
		t.Fatal("the sweep took the network of a live member")
	}
	c.abandon()
	sweep()
	if !e.empty() {
		t.Errorf("left: %s", e.left())
	}
	owner, err := ownerOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	e.networks[groupNet] = map[string]string{OwnerLabel: owner}
	if err := SweepGroups(t.Context(), opts...); err != nil {
		t.Fatal(err)
	}
	if !e.empty() {
		t.Errorf("an empty network is left: %s", e.left())
	}
}

func TestRemoveTakesTheGroup(t *testing.T) {
	e, dir := newEngine(), t.TempDir()
	newMember(t, e, dir, groupConfig("box-a", "web")).abandon()
	if err := Remove(t.Context(), "box-a", WithDocker(e), WithLockDir(dir)); err != nil {
		t.Fatal(err)
	}
	if !e.empty() {
		t.Errorf("left: %s", e.left())
	}
}

// A stopped member leaves its group, or it could not start once the others had gone.
func TestStopLeavesTheGroup(t *testing.T) {
	e, dir := newEngine(), t.TempDir()
	c := newMember(t, e, dir, groupConfig("box-a", "web"))
	if err := c.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if e.hasNetwork(groupNet) {
		t.Error("the network outlives its only member's stop")
	}
	if e.containers["box-a"] == nil {
		t.Error("the stopped container is gone")
	}
	// Again, as a caller that stopped the container by other means does.
	if err := LeaveGroup(t.Context(), c.ID(), WithDocker(e), WithLockDir(dir)); err != nil {
		t.Errorf("LeaveGroup of a container in none: %v", err)
	}
}

func TestOneShotsJoinNoGroup(t *testing.T) {
	e := newEngine()
	_, _, _, err := Run(t.Context(), groupConfig("box-a", "web"), []string{"true"}, nil, WithDocker(e), WithLockDir(t.TempDir()))
	if err == nil || !strings.Contains(err.Error(), "joins no group") {
		t.Errorf("Run = %v", err)
	}
}

func TestAWaitForTheGroupsLockEnds(t *testing.T) {
	dir := t.TempDir()
	f, err := tryLock(filepath.Join(dir, groupLockFile), true)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock(f)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := lockGroups(ctx, dir); err == nil || !strings.Contains(err.Error(), "join or leave") {
		t.Errorf("lockGroups = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, groupLockFile)); err != nil {
		t.Error("the lock file is gone, which would let two hold it")
	}
}
