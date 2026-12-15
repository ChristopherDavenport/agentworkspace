package checkout

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// allowNetworkRules answers a fake docker as a local engine does for an allow
// place: Docker 29, the shared egress network with container-to-container traffic
// off, an isolated internal network, and a sidecar at 172.18.0.5 that answers its
// check. They go ahead of the fake's own rules.
func allowNetworkRules() []fakeRule {
	return []fakeRule{
		{has: "version --format", out: "29.1.0\n"},
		{has: "enable_icc", out: "false\n"},
		{has: "gateway_mode_ipv4", out: "isolated\n"},
		{has: "-proxy --label", out: "proxyid\n"},
		{has: "{{(index .NetworkSettings", out: "172.18.0.5\n"},
	}
}

// proxyProgram is a file of the test's own that stands for the egress proxy
// program; a fake docker never runs it.
func proxyProgram(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agentworkspace-proxy")
	if err := os.WriteFile(bin, []byte("proxy"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// allowFixture is newDockerFixture with a maker that allows the networks named.
// An allow network gets a PlaceProxy, and the fake answers an allow place's
// commands. It returns the fixture and the lock directory.
func allowFixture(t *testing.T, networks ...string) (*dockerFixture, string) {
	t.Helper()
	f := newDockerFixture(t)
	f.docker.rules = append(allowNetworkRules(), f.docker.rules...)
	lock := filepath.Join(filepath.Dir(f.state), "lock")
	opts := DockerOptions{
		StateDir:     f.state,
		LockDir:      lock,
		User:         currentUser(),
		Docker:       f.docker,
		Git:          f.g,
		ResolveCache: resolveTo(nil),
		Networks:     networks,
	}
	if slices.Contains(networks, "allow") {
		opts.PlaceProxy = &container.ProxySidecar{Binary: proxyProgram(t)}
	}
	m, err := NewDocker(opts)
	if err != nil {
		t.Fatal(err)
	}
	f.m = m
	return f, lock
}

// allowRequest is makeRequest over loc with an allow network of hosts.
func allowRequest(loc string, hosts ...string) agentworkspace.MakeRequest {
	req := makeRequest(loc)
	req.Network = &agentworkspace.PlaceNetwork{Mode: "allow", Hosts: hosts}
	return req
}

// TestMakeRunsAnAllowPlaceWithItsOwnSidecar: a request for an allow network with
// hosts gets an internal network of its own and a sidecar started with those
// hosts as its rules. The place statement and the manifest say so.
func TestMakeRunsAnAllowPlaceWithItsOwnSidecar(t *testing.T) {
	f, lock := allowFixture(t, "none", "allow")
	hosts := []string{"proxy.golang.org", "*.example.com:443"}
	made, err := f.m.Make(context.Background(), allowRequest(f.ws, hosts...))
	if err != nil {
		t.Fatal(err)
	}
	name := placePrefix + made.ID

	runs := f.docker.find("run -d --init --name " + name + " ")
	if len(runs) != 1 {
		t.Fatalf("the place's container runs %d times, want once; calls:\n%s", len(runs), strings.Join(f.docker.calls, "\n"))
	}
	if !strings.Contains(runs[0], "--network "+name+"-net") {
		t.Errorf("the place is not on its own network %s-net: %s", name, runs[0])
	}
	requireCalls(t, f.docker, "--name "+name+"-proxy --label", true)
	requireCalls(t, f.docker, "network create --internal", true)

	resolved, err := filepath.EvalSymlinks(lock)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := container.ReadProxyRules(filepath.Join(resolved, name+".proxy", "egress.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rules.Allow, hosts) {
		t.Errorf("the sidecar's rules allow %q, want %q", rules.Allow, hosts)
	}

	mf := mustManifest(t, filepath.Join(f.state, made.ID))
	if mf.Network == nil || mf.Network.Mode != "allow" || !slices.Equal(mf.Network.Hosts, hosts) {
		t.Errorf("the manifest records network %+v, want allow with %q", mf.Network, hosts)
	}
	n := made.Place.Network
	if n == nil || n.Mode != agentworkspace.NetworkAllow || !slices.Equal(n.Hosts, hosts) {
		t.Errorf("the place statement's network is %+v, want allow with %q", n, hosts)
	}
}

// TestMakeWithNoNetworkTakesNone: a request that names no network gets none, with
// no sidecar, and the manifest and place statement say none.
func TestMakeWithNoNetworkTakesNone(t *testing.T) {
	f := newDockerFixture(t)
	made, err := f.m.Make(context.Background(), makeRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	name := placePrefix + made.ID
	runs := f.docker.find("run -d --init --name " + name + " ")
	if len(runs) != 1 || !strings.Contains(runs[0], "--network none") {
		t.Errorf("the place's container runs %v, want one on network none", runs)
	}
	requireCalls(t, f.docker, "-proxy --label", false)
	if mf := mustManifest(t, filepath.Join(f.state, made.ID)); mf.Network == nil || mf.Network.Mode != "none" || len(mf.Network.Hosts) != 0 {
		t.Errorf("the manifest records network %+v, want none", mf.Network)
	}
	if n := made.Place.Network; n == nil || n.Mode != agentworkspace.NetworkNone {
		t.Errorf("the place statement's network is %+v, want none", n)
	}
}

// TestMakeRefusesANetworkBeforeAnythingIsWritten: a network the maker does not
// allow, and a network a request does not Check, are refused with no docker
// command and nothing in the state directory.
func TestMakeRefusesANetworkBeforeAnythingIsWritten(t *testing.T) {
	tests := []struct {
		name     string
		networks []string
		req      func(loc string) agentworkspace.MakeRequest
	}{
		{"allow on a maker that allows none", []string{"none"}, func(loc string) agentworkspace.MakeRequest {
			return allowRequest(loc, "proxy.golang.org")
		}},
		{"a mode that is not one", []string{"none", "allow"}, func(loc string) agentworkspace.MakeRequest {
			req := makeRequest(loc)
			req.Network = &agentworkspace.PlaceNetwork{Mode: "host"}
			return req
		}},
		{"a host with a scheme", []string{"none", "allow"}, func(loc string) agentworkspace.MakeRequest {
			return allowRequest(loc, "https://proxy.golang.org")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, _ := allowFixture(t, tt.networks...)
			if _, err := f.m.Make(context.Background(), tt.req(f.ws)); err == nil {
				t.Fatal("Make accepted the network")
			}
			if len(f.docker.calls) != 0 {
				t.Errorf("a refused network ran docker: %v", f.docker.calls)
			}
			if entries, _ := stateEntries(f.state); len(entries) != 0 {
				t.Errorf("a refused network left %d entries in the state directory", len(entries))
			}
		})
	}
}

// TestMakeRejectsAnAllowNetworkWithoutAProxy: a maker that lists allow needs a
// PlaceProxy, and one that does not list it refuses one.
func TestMakeRejectsAnAllowNetworkWithoutAProxy(t *testing.T) {
	f := newDockerFixture(t)
	for _, opts := range []DockerOptions{
		{Networks: []string{"allow"}},
		{Networks: []string{"none"}, PlaceProxy: &container.ProxySidecar{Binary: proxyProgram(t)}},
	} {
		opts.StateDir, opts.LockDir, opts.User, opts.Docker, opts.Git = f.state, filepath.Join(filepath.Dir(f.state), "lock"), currentUser(), f.docker, f.g
		if _, err := NewDocker(opts); err == nil {
			t.Errorf("NewDocker(%v, proxy %v) accepted it", opts.Networks, opts.PlaceProxy != nil)
		}
	}
}

// TestAnAllowPlaceEndsItsSidecarAtAbandon: Abandon removes the place's container,
// then its sidecar and its internal network.
func TestAnAllowPlaceEndsItsSidecarAtAbandon(t *testing.T) {
	ctx := context.Background()
	f, _ := allowFixture(t, "none", "allow")
	made, err := f.m.Make(ctx, allowRequest(f.ws, "proxy.golang.org"))
	if err != nil {
		t.Fatal(err)
	}
	name := placePrefix + made.ID
	if _, err := f.m.Abandon(ctx, made.ID); err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	requireCalls(t, f.docker, "rm -f -v "+name+"-proxy", true)
	requireCalls(t, f.docker, "network rm "+name+"-net", true)
}

// TestARerunOfAnAllowPlaceIsNetworkNone: a place on an allow network whose
// container is gone is packed by a one-shot run, which keeps network none.
func TestARerunOfAnAllowPlaceIsNetworkNone(t *testing.T) {
	ctx := context.Background()
	f, pd, sd := newSweepFixture(t)
	f.docker.rules = append(allowNetworkRules(), f.docker.rules...)
	f.m.o.Networks = []string{"none", "allow"}
	f.m.o.PlaceProxy = &container.ProxySidecar{Binary: proxyProgram(t)}
	made, err := f.m.Make(ctx, allowRequest(f.ws, "proxy.golang.org"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.state, made.ID)
	mf := mustManifest(t, dir)
	a, b := mf.Repos[0], mf.Repos[1]
	_, answers := agentWork(t, f, a, b)
	crashed(t, f, made.ID)
	sd.drop(placePrefix + made.ID)
	pd.answer = answers

	out, err := f.m.Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(out) != 1 || out[0].ID != made.ID || out[0].Action != sweepReturned {
		t.Fatalf("Sweep = %+v, want the place returned", out)
	}
	oneShotRuns(t, f, mf.ImageID, a.Path)
}

// TestPlaceHostsAreTheProxysAllowList: the root module copies container's host
// rule, so a host the request checks is one the container's proxy takes, and one
// it refuses is refused by both.
func TestPlaceHostsAreTheProxysAllowList(t *testing.T) {
	hosts := []string{
		"proxy.golang.org", "*.example.com", "*", "*.", "", "*:443", "example.com:443",
		"example.com:0", "example.com:080", "example.com:65535", "example.com:65536",
		"localhost", "10.0.0.1", "[::1]", "a.*.com", "*foo.com", "https://x.com",
		"x.com/p", "example..com", "a_b.example.com", "x-y.example.com",
	}
	bin := proxyProgram(t)
	for _, h := range hosts {
		req := agentworkspace.MakeRequest{Location: "/work/repo", Network: &agentworkspace.PlaceNetwork{Mode: "allow", Hosts: []string{h}}}
		rootErr := req.Check()
		rootRefused := rootErr != nil && strings.Contains(rootErr.Error(), "network host")
		c := container.Config{
			Name: "aw-check", Image: "example/dev:1", User: "1000:1000", WorkDir: "/work/repo",
			Network: container.Network{Mode: container.NetworkAllow, Hosts: []string{h}},
			Proxy:   &container.ProxySidecar{Binary: bin},
		}
		cerr := c.Validate()
		containerRefused := cerr != nil && strings.Contains(cerr.Error(), fmt.Sprintf("network host %q", h))
		if rootRefused != containerRefused {
			t.Errorf("host %q: the request refuses it %v, the container's proxy %v (request: %v; container: %v)", h, rootRefused, containerRefused, rootErr, cerr)
		}
	}
}
