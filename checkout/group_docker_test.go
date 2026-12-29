//go:build docker

package checkout

// Docker tests of a group: places that share a network. They need the image
// AGENTWORKSPACE_CHECKOUT_IMAGE names (sh and git), and run under runc whatever
// AGENTWORKSPACE_CHECKOUT_RUNTIME says, since a group needs it. The one of the internet
// needs a network that reaches example.com.

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// groupPlace is a place of a test of groups, with the program testdata/peer in it.
type groupPlace struct {
	t  *testing.T
	m  *DockerMaker
	id string
	c  *container.Container
}

// groupMaker is a maker over a repository of the test's that allows groups.
func groupMaker(t *testing.T, change func(*DockerOptions)) *realPlace {
	t.Helper()
	p := newRealPlace(t, func(o *DockerOptions) {
		o.Groups, o.Runtime = true, agentworkspace.RuntimeRunc
		if change != nil {
			change(o)
		}
	})
	p.runtime = agentworkspace.RuntimeRunc
	return p
}

// peerProgram builds testdata/peer.
func peerProgram(t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "peer")
	cmd := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", out, "./testdata/peer")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the peer: %v\n%s", err, b)
	}
	return out
}

// hold finds the container of the place id the maker holds, and registers the place's end.
func hold(t *testing.T, m *DockerMaker, id, peer string) *groupPlace {
	t.Helper()
	m.mu.Lock()
	lp := m.live[id]
	m.mu.Unlock()
	if lp == nil {
		t.Fatalf("the maker does not hold %s", id)
	}
	g := &groupPlace{t: t, m: m, id: id, c: lp.c}
	t.Cleanup(func() {
		if m.holds(id) {
			if _, err := m.Abandon(context.Background(), id); err != nil {
				t.Errorf("abandon %s: %v", id, err)
			}
		}
	})
	g.install(peer)
	return g
}

func (g *groupPlace) install(peer string) {
	g.t.Helper()
	f, err := os.Open(peer)
	if err != nil {
		g.t.Fatal(err)
	}
	defer f.Close()
	if _, e, code, err := g.c.Exec(g.t.Context(), []string{"sh", "-c", "cat > /tmp/peer && chmod +x /tmp/peer"}, nil, "", f); err != nil || code != 0 {
		g.t.Fatalf("installing the peer: exit %d, %v: %s", code, err, e)
	}
}

// join makes a place in the group, or in none for "".
func join(t *testing.T, p *realPlace, peer, group, member string, network *agentworkspace.PlaceNetwork) *groupPlace {
	t.Helper()
	req := agentworkspace.MakeRequest{Location: p.repo, Image: p.image, Runtime: agentworkspace.RuntimeRunc, Network: network}
	if group != "" {
		req.Group = &agentworkspace.PlaceGroup{Name: group, Member: member}
	}
	made, err := p.m.Make(p.ctx, req)
	if err != nil {
		t.Fatalf("make %s: %v", member, err)
	}
	return hold(t, p.m, made.ID, peer)
}

// peer runs the program with args in the place, and reports its output and whether it
// succeeded.
func (g *groupPlace) peer(args ...string) (string, bool) {
	g.t.Helper()
	o, e, code, err := g.c.Exec(g.t.Context(), append([]string{"/tmp/peer"}, args...), nil, "", nil)
	if err != nil {
		g.t.Fatalf("peer %q: %v", args, err)
	}
	return strings.TrimSpace(string(o) + string(e)), code == 0
}

// serve starts a server of text at port on every address of the place, and waits until it
// listens.
func (g *groupPlace) serve(port, text string) {
	g.t.Helper()
	script := fmt.Sprintf("/tmp/peer serve 0.0.0.0:%s '%s' > /tmp/log%s 2>&1 & until grep -q . /tmp/log%s; do sleep 0.05; done; cat /tmp/log%s", port, text, port, port, port)
	o, _, code, err := g.c.Exec(g.t.Context(), []string{"timeout", "20", "sh", "-c", script}, nil, "", nil)
	if err != nil || code != 0 || !strings.Contains(string(o), "listening") {
		g.t.Fatalf("serve %s: exit %d, %v: %s", port, code, err, o)
	}
}

func (g *groupPlace) mustGet(url, want string) {
	g.t.Helper()
	if out, ok := g.peer("get", url); !ok || !strings.Contains(out, want) {
		g.t.Errorf("get %s: %t, %q; want %q", url, ok, out, want)
	}
}

func (g *groupPlace) mustNot(args ...string) {
	g.t.Helper()
	if out, ok := g.peer(args...); ok {
		g.t.Errorf("peer %q succeeded: %q", args, out)
	}
}

// groupNetworks are the networks of the groups the maker's lock directory owns.
func groupNetworks(t *testing.T, lockDir string) string {
	t.Helper()
	owner, err := os.ReadFile(filepath.Join(lockDir, "owner"))
	if err != nil {
		t.Fatal(err)
	}
	out, code := dockerOut(t, "network", "ls", "--filter", "label="+container.OwnerLabel+"="+strings.TrimSpace(string(owner)), "--format", "{{.Name}}")
	if code != 0 {
		t.Fatalf("docker network ls: %s", out)
	}
	return out
}

// hostListener is a server on every address of this machine, and its port.
func hostListener(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return port
}

func TestDockerGroupMembersReachEachOtherAndNothingElse(t *testing.T) {
	p, peer := groupMaker(t, nil), peerProgram(t)
	web := join(t, p, peer, "site", "web", nil)
	client := join(t, p, peer, "site", "client", nil)
	other := join(t, p, peer, "elsewhere", "other", nil)
	web.serve("8080", "from web")
	client.serve("9999", "from client")
	other.serve("8080", "from other")

	client.mustGet("http://web.internal:8080/", "from web")
	web.mustGet("http://client.internal:9999/", "from client")

	// Another group, by name and by address, from both sides.
	client.mustNot("get", "http://other.internal:8080/")
	other.mustNot("get", "http://web.internal:8080/")
	addrs, _ := other.peer("addrs")
	if len(strings.Fields(addrs)) != 1 {
		t.Errorf("the other group's member has the addresses %q, want one", addrs)
	}
	for _, a := range strings.Fields(addrs) {
		client.mustNot("dial", net.JoinHostPort(a, "8080"))
	}

	// This machine, at each of its addresses: the gateways of every network, docker's own
	// bridge, the home network. The test reaches the server at each; a member at none.
	port := hostListener(t)
	hostAddrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	tried := 0
	for _, a := range hostAddrs {
		ip := a.(*net.IPNet).IP
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			continue
		}
		at := net.JoinHostPort(ip.String(), port)
		c, err := net.DialTimeout("tcp", at, 3*time.Second)
		if err != nil {
			t.Logf("the test does not reach %s itself: %v", at, err)
			continue
		}
		c.Close()
		tried++
		client.mustNot("dial", at)
	}
	if tried == 0 {
		t.Error("no address of this machine was tried")
	}
	client.mustNot("dial", "host.docker.internal:"+port)
	client.mustNot("dial", "1.1.1.1:443")
	client.mustNot("dial", "169.254.169.254:80")
	client.mustNot("get", "http://example.com/")

	// The first to leave takes nothing from the one that stays, and the last takes it all.
	if _, err := p.m.Abandon(p.ctx, web.id); err != nil {
		t.Fatal(err)
	}
	client.mustNot("get", "http://web.internal:8080/")
	back := join(t, p, peer, "site", "web", nil)
	back.serve("8080", "web again")
	client.mustGet("http://web.internal:8080/", "web again")
	for _, g := range []*groupPlace{back, client, other} {
		if _, err := p.m.Abandon(p.ctx, g.id); err != nil {
			t.Fatal(err)
		}
	}
	if left := groupNetworks(t, p.lock); left != "" {
		t.Errorf("the networks left: %q", left)
	}
}

func TestDockerAMembersEgressIsItsOwn(t *testing.T) {
	p, peer := groupMaker(t, func(o *DockerOptions) {
		o.Networks = []string{"none", "allow"}
		o.PlaceProxy = &container.ProxySidecar{Binary: egressProxy(t)}
	}), peerProgram(t)
	open := join(t, p, peer, "site", "open", &agentworkspace.PlaceNetwork{Mode: "allow", Hosts: []string{"example.com"}})
	closed := join(t, p, peer, "site", "closed", nil)
	open.serve("8080", "from open")
	closed.serve("8080", "from closed")

	open.mustGet("http://example.com/", "200")
	// Past its proxy, to a member that has none, and back.
	open.mustGet("http://closed.internal:8080/", "from closed")
	closed.mustGet("http://open.internal:8080/", "from open")

	closed.mustNot("get", "http://example.com/")
	// The proxy the neighbour goes through: at its own address, and through the neighbour.
	proxy, _, _ := open.exec("printenv HTTP_PROXY")
	proxy = strings.TrimPrefix(strings.TrimSpace(proxy), "http://")
	if _, ok := open.peer("dial", proxy); !ok {
		t.Fatalf("the member does not reach its own proxy at %q", proxy)
	}
	closed.mustNot("dial", proxy)
	addrs, _ := open.peer("addrs")
	if len(strings.Fields(addrs)) != 2 {
		t.Errorf("the member with egress has the addresses %q, want two", addrs)
	}
	for _, a := range strings.Fields(addrs) {
		closed.mustNot("dial", net.JoinHostPort(a, container.ProxyPort))
	}
	if fwd, _, _ := open.exec("cat /proc/sys/net/ipv4/ip_forward"); strings.TrimSpace(fwd) != "0" {
		t.Errorf("the member with two networks forwards: ip_forward is %q", fwd)
	}
}

func (g *groupPlace) exec(script string) (string, int, error) {
	o, e, code, err := g.c.Exec(g.t.Context(), []string{"sh", "-c", script}, nil, "", nil)
	return string(o) + string(e), code, err
}

// TestDockerADerivedMemberRestsAndReopensAlone takes a derived place through a rest: it
// joined the group because it was asked to, it leaves it at its rest, and it starts again
// in none, while the group lives and after it is gone, with a statement that says nothing of one.
func TestDockerADerivedMemberRestsAndReopensAlone(t *testing.T) {
	p, peer := groupMaker(t, nil), peerProgram(t)
	src := join(t, p, peer, "site", "web", nil)
	src.serve("8080", "from web")
	plain, err := p.m.Derive(p.ctx, src.id, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	alone := hold(t, p.m, plain.ID, peer)
	alone.mustNot("get", "http://web.internal:8080/")
	if plain.Place.Network.Mode != agentworkspace.NetworkNone {
		t.Errorf("a place derived from a member is on %q without asking", plain.Place.Network.Mode)
	}
	if _, err := p.m.Derive(p.ctx, src.id, agentworkspace.DeriveRequest{Group: &agentworkspace.PlaceGroup{Name: "site", Member: "web"}}); err == nil || !strings.Contains(err.Error(), "already has a member") {
		t.Errorf("a second member of the name: %v", err)
	}
	made, err := p.m.Derive(p.ctx, src.id, agentworkspace.DeriveRequest{Group: &agentworkspace.PlaceGroup{Name: "site", Member: "client"}})
	if err != nil {
		t.Fatal(err)
	}
	child := hold(t, p.m, made.ID, peer)
	child.mustGet("http://web.internal:8080/", "from web")
	rest := func() {
		t.Helper()
		if err := p.m.Rest(p.ctx, made.ID); err != nil {
			t.Fatal(err)
		}
	}
	reopen := func(when string) {
		t.Helper()
		again, err := p.m.Reopen(p.ctx, made.ID)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if again.Place.Network.Mode != agentworkspace.NetworkNone || slices.ContainsFunc(again.Place.Notes, func(n agentworkspace.Note) bool { return strings.Contains(n.Text, "group") }) {
			t.Errorf("%s: the statement: %+v, %+v", when, again.Place.Network, again.Place.Notes)
		}
		alone := hold(t, p.m, made.ID, peer)
		if addrs, ok := alone.peer("addrs"); !ok || addrs != "" {
			t.Errorf("%s: the place has the addresses %q, want none", when, addrs)
		}
		alone.mustNot("get", "http://web.internal:8080/")
	}
	rest()
	if left := groupNetworks(t, p.lock); !strings.HasSuffix(left, "-site-group") {
		t.Errorf("the rest took the network of the member that stays: %q", left)
	}
	reopen("while the group lives")
	rest()
	if _, err := p.m.Abandon(p.ctx, src.id); err != nil {
		t.Fatal(err)
	}
	if left := groupNetworks(t, p.lock); left != "" {
		t.Errorf("a resting member holds the network: %q", left)
	}
	reopen("after the group is gone")
}

// TestDockerSweepAfterAKilledMakerLeavesNoGroup kills the process that holds two members,
// with SIGKILL, and sweeps in this one.
func TestDockerSweepAfterAKilledMakerLeavesNoGroup(t *testing.T) {
	const ready = "both are in the group"
	if root := os.Getenv("AGENTWORKSPACE_TEST_GROUP_ROOT"); root != "" {
		g := testGit(t)
		m, err := NewDocker(DockerOptions{StateDir: filepath.Join(root, "state"), LockDir: filepath.Join(root, "lock"), Git: g, Groups: true, Runtime: agentworkspace.RuntimeRunc})
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range []string{"one", "two"} {
			if _, err := m.Make(t.Context(), agentworkspace.MakeRequest{Location: filepath.Join(root, "repo"), Image: os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE"),
				Group: &agentworkspace.PlaceGroup{Name: "site", Member: n}}); err != nil {
				t.Fatal(err)
			}
		}
		fmt.Println(ready)
		select {}
	}
	p := groupMaker(t, nil)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), "AGENTWORKSPACE_TEST_GROUP_ROOT="+filepath.Dir(p.state))
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var said strings.Builder
	buf := make([]byte, 1<<10)
	for !strings.Contains(said.String(), ready) {
		n, err := out.Read(buf)
		said.Write(buf[:n])
		if err != nil {
			break
		}
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if !strings.Contains(said.String(), ready) {
		t.Fatalf("the maker did not get there: %s", said.String())
	}
	if left := groupNetworks(t, p.lock); !strings.HasSuffix(left, "-site-group") {
		t.Fatalf("the networks after the kill: %q, want the group's", left)
	}
	swept, err := p.m.Sweep(p.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(swept) != 2 {
		t.Errorf("swept %+v, want both places", swept)
	}
	if left := groupNetworks(t, p.lock); left != "" {
		t.Errorf("the networks after the sweep: %q", left)
	}
}
