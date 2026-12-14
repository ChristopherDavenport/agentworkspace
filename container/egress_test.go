package container

import (
	"context"
	"errors"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// allowConfig is a valid network allow configuration, named as the lifecycle
// tests name theirs.
func allowConfig() Config {
	c := allowed()
	c.Name = "aw-test"
	return c
}

// egressRules are the answers to an allow start that succeeds on a Docker 29
// engine: the shared network exists, the internal network is isolated, and the
// sidecar runs at 172.18.0.5 and answers its check. proxy is the start of the
// sidecar's name, which the rules match. Rules that come first answer instead,
// so a test changes one answer by putting its own rule ahead of these.
func egressRules(proxy string) []*rule {
	return []*rule{
		{prefix: "version --format", outs: []string{"29.1.0\n"}},
		// The egress network is missing, then made with its option off.
		{prefix: iccInspect, replies: []reply{{err: errors.New("Error: No such network: agentworkspace-egress")}, {out: "false\n"}}},
		{prefix: "network create -o com.docker.network.bridge.enable_icc=false --label", outs: []string{"egressid\n"}},
		{prefix: "network create --internal", outs: []string{"netid\n"}},
		{prefix: gatewayInspect, outs: []string{"isolated\n"}},
		{prefix: "run -d --init --name " + proxy, outs: []string{"proxyid\n"}},
		{prefix: "network connect", outs: []string{""}},
		{prefix: "inspect --format {{(index .NetworkSettings", outs: []string{"172.18.0.5\n"}},
		{prefix: "exec " + proxy, outs: []string{""}},
	}
}

// allowRules are the answers to a New of allowConfig that starts its sidecar
// and its container.
func allowRules() []*rule {
	return append(egressRules("aw-test-proxy"), startRules()...)
}

// iccInspect and gatewayInspect are the prefixes of docker's reads of the egress
// network's container-to-container option and of an internal network's gateway
// mode.
const (
	iccInspect     = `network inspect --format {{index .Options "com.docker.network.bridge.enable_icc"}}`
	gatewayInspect = `network inspect --format {{index .Options "com.docker.network.bridge.gateway_mode_ipv4"}}`
)

// fakeHostAddresses replaces the docker host's addresses for one test.
func fakeHostAddresses(t *testing.T, addrs ...netip.Prefix) {
	t.Helper()
	saved := hostAddresses
	t.Cleanup(func() { hostAddresses = saved })
	hostAddresses = func() ([]netip.Prefix, error) { return addrs, nil }
}

// startNoise are the calls a start makes that are not the sidecar's: the
// endpoint, the box's name check and the look for a stale sidecar of the
// name, the stale network's look, its waits and its image.
var startNoise = []string{"context inspect", "ps -a", "network ls --filter name=", "inspect -f", "inspect --format {{.Image}}"}

// sidecarCalls are the docker calls f was given, without startNoise's.
func sidecarCalls(f *fakeDocker) []string {
	var got []string
	for _, c := range f.callsWith("") {
		if !hasAnyPrefix(c, startNoise) {
			got = append(got, c)
		}
	}
	return got
}

// hasAnyPrefix reports whether s begins with one of prefixes.
func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// assertCalls fails unless got has as many calls as want, each beginning with
// the want at its place.
func assertCalls(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("calls:\n%s\nwant %d calls", strings.Join(got, "\n"), len(want))
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Fatalf("call %d is %q, want it to begin %q", i, got[i], want[i])
		}
	}
}

func TestNewWithAllowStartsTheSidecarFirst(t *testing.T) {
	fastPolls(t)
	fakeHostAddresses(t, netip.MustParsePrefix("203.0.113.7/32"))
	f := &fakeDocker{rules: allowRules()}
	dir, opts := testOpts(t, f)
	c, err := New(context.Background(), allowConfig(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := ownerOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	assertCalls(t, sidecarCalls(f), []string{
		"version --format {{.Server.Version}}",
		iccInspect + " agentworkspace-egress",
		"network create -o com.docker.network.bridge.enable_icc=false --label",
		iccInspect + " agentworkspace-egress",
		"network create --internal",
		gatewayInspect + " aw-test-net",
		"run -d --init --name aw-test-proxy",
		"network connect aw-test-net aw-test-proxy",
		"inspect --format {{(index .NetworkSettings",
		"exec aw-test-proxy /usr/local/bin/agentworkspace-proxy box proxy --check 127.0.0.1:3128",
		"run -d --init --name aw-test --label",
	})
	// The sidecar and the box both carry the owner label; the box reaches the
	// proxy at the sidecar's address on its own network.
	proxy := f.callsWith("run -d --init --name aw-test-proxy")
	if len(proxy) != 1 || !strings.Contains(proxy[0], "--label "+OwnerLabel+"="+owner) {
		t.Fatalf("sidecar run %q carries no owner label %s", proxy, owner)
	}
	box := f.callsWith("run -d --init --name aw-test --label")
	for _, want := range []string{"--label " + OwnerLabel + "=" + owner, "-e HTTP_PROXY=http://172.18.0.5:3128", "--network aw-test-net"} {
		if len(box) != 1 || !strings.Contains(box[0], want) {
			t.Fatalf("box run %q lacks %q", box, want)
		}
	}
	// The rules file the sidecar reads: the allow list and the deny prefixes,
	// the configuration's and the docker host's, readable by the sidecar's user.
	file := filepath.Join(dir, "aw-test.proxy", proxyRulesFile)
	got, err := ReadProxyRules(file)
	if err != nil {
		t.Fatal(err)
	}
	want := ProxyRules{Allow: []string{"example.com", "*.example.org"}, Deny: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("203.0.113.7/32")}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rules %+v, want %+v", got, want)
	}
	if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("rules file mode: %v, %v; want 0644", fi, err)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestCloseStopsTheSidecar(t *testing.T) {
	fastPolls(t)
	want := []string{"rm -f -v abc123", "rm -f -v aw-test-proxy", "network rm aw-test-net"}
	t.Run("the box and the sidecar and its network are removed", func(t *testing.T) {
		f := &fakeDocker{rules: allowRules()}
		dir, opts := testOpts(t, f)
		c, err := New(context.Background(), allowConfig(), opts...)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		all := f.callsWith("")
		assertCalls(t, all[len(all)-3:], want)
		if got := f.callsWith("network rm agentworkspace-egress"); len(got) != 0 {
			t.Fatalf("Close removed the shared egress network: %q", got)
		}
		if _, err := os.Stat(filepath.Join(dir, "aw-test.proxy")); !os.IsNotExist(err) {
			t.Fatalf("the rules directory is left: %v", err)
		}
		if !lockFree(t, dir, "aw-test") {
			t.Fatal("Close kept the lock")
		}
	})
	t.Run("the sidecar and its network are already gone", func(t *testing.T) {
		f := &fakeDocker{rules: append([]*rule{
			{prefix: "rm -f -v aw-test-proxy", err: errors.New("Error response from daemon: No such container: aw-test-proxy")},
			{prefix: "network rm aw-test-net", err: errors.New("Error response from daemon: network aw-test-net not found")},
		}, allowRules()...)}
		dir, opts := testOpts(t, f)
		c, err := New(context.Background(), allowConfig(), opts...)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if !lockFree(t, dir, "aw-test") {
			t.Fatal("Close kept the lock")
		}
	})
	t.Run("docker fails on the network and a retry finishes", func(t *testing.T) {
		netRm := &rule{prefix: "network rm aw-test-net", err: errors.New("Error: device busy")}
		f := &fakeDocker{rules: append([]*rule{netRm}, allowRules()...)}
		dir, opts := testOpts(t, f)
		c, err := New(context.Background(), allowConfig(), opts...)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Close(context.Background()); err == nil || !strings.Contains(err.Error(), "device busy") {
			t.Fatalf("Close = %v, want the network's removal failure", err)
		}
		if _, err := New(context.Background(), allowConfig(), opts...); !errors.Is(err, ErrLocked) {
			t.Fatalf("New while Close failed: %v, want ErrLocked", err)
		}
		netRm.err = nil
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("retry: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "aw-test.proxy")); !os.IsNotExist(err) {
			t.Fatalf("the rules directory is left after the retry: %v", err)
		}
		if !lockFree(t, dir, "aw-test") {
			t.Fatal("the retried Close kept the lock")
		}
	})
}

func TestEgressRefusesAnOldDocker(t *testing.T) {
	fastPolls(t)
	f := &fakeDocker{rules: append([]*rule{{prefix: "version --format", outs: []string{"27.5.1\n"}}}, allowRules()...)}
	dir, opts := testOpts(t, f)
	if _, err := New(context.Background(), allowConfig(), opts...); err == nil || !strings.Contains(err.Error(), "27.5.1") || !strings.Contains(err.Error(), "Docker 28") {
		t.Fatalf("New = %v, want the engine's version named and Docker 28 asked for", err)
	}
	// Nothing was made: the endpoint, the box's name check and the version were
	// the only calls.
	assertCalls(t, f.callsWith(""), []string{"context inspect", "ps -a", "version --format"})
	if !lockFree(t, dir, "aw-test") {
		t.Fatal("a refused New kept the lock")
	}
}

func TestEgressRefusesAnUnisolatedGateway(t *testing.T) {
	fastPolls(t)
	f := &fakeDocker{rules: append([]*rule{{prefix: gatewayInspect, outs: []string{"nat\n"}}}, allowRules()...)}
	dir, opts := testOpts(t, f)
	if _, err := New(context.Background(), allowConfig(), opts...); err == nil || !strings.Contains(err.Error(), "did not isolate") {
		t.Fatalf("New = %v, want the gateway refused", err)
	}
	if got := f.callsWith("network rm aw-test-net"); len(got) != 1 {
		t.Fatalf("network removals %q, want the unisolated network removed", got)
	}
	if got := f.callsWith("run -d --init --name aw-test-proxy"); len(got) != 0 {
		t.Fatalf("the sidecar ran beside an unisolated network: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "aw-test.proxy")); !os.IsNotExist(err) {
		t.Fatalf("the rules directory is left: %v", err)
	}
	if !lockFree(t, dir, "aw-test") {
		t.Fatal("a refused New kept the lock")
	}
}

func TestEgressMadeOnceByAnother(t *testing.T) {
	fastPolls(t)
	f := &fakeDocker{rules: append([]*rule{
		{prefix: "network create -o com.docker.network.bridge.enable_icc=false --label", err: errors.New("Error response from daemon: network with name agentworkspace-egress already exists")},
	}, allowRules()...)}
	_, opts := testOpts(t, f)
	c, err := New(context.Background(), allowConfig(), opts...)
	if err != nil {
		t.Fatalf("New: %v; another process made the egress network, which is fine", err)
	}
	if got := f.callsWith("network create -o com.docker.network.bridge.enable_icc=false --label"); len(got) != 1 {
		t.Fatalf("the egress network create calls %q, want one", got)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.callsWith("network rm agentworkspace-egress"); len(got) != 0 {
		t.Fatalf("Close removed the shared egress network: %q", got)
	}
}

// TestEgressNetworkIsApart: the shared egress network is made with its
// container-to-container traffic off. One that is there with it on is replaced
// when this package labelled it and no container uses it; one no one labelled,
// or one docker will not remove, is refused, and so is a network docker keeps
// with the traffic on after making it.
func TestEgressNetworkIsApart(t *testing.T) {
	fastPolls(t)
	icc := func(replies ...reply) *rule { return &rule{prefix: iccInspect, replies: replies} }
	labelled := func(v string) *rule {
		return &rule{prefix: `network inspect --format {{index .Labels`, outs: []string{v + "\n"}}
	}
	missing := reply{err: errors.New("Error: No such network: agentworkspace-egress")}
	on, off := reply{out: "true\n"}, reply{out: "false\n"}
	tests := []struct {
		name   string
		first  []*rule // the answers ahead of allowRules'
		rm     int     // removals of the egress network asked for
		create int     // creations of the egress network asked for
		want   string  // a fragment of the error; empty means the start succeeds
	}{
		{name: "made with the option off", create: 1},
		{name: "kept when the option is off", first: []*rule{icc(off)}},
		{name: "replaced when labelled and no container uses it", first: []*rule{icc(on, off), labelled("1")}, rm: 1, create: 1},
		{name: "refused when a container still uses it", first: []*rule{icc(on), labelled("1"),
			{prefix: "network rm " + EgressNetwork, err: errors.New("Error response from daemon: network agentworkspace-egress has active endpoints")}},
			rm: 1, want: "remove agentworkspace-egress once no container uses it"},
		{name: "refused when no one labelled it", first: []*rule{icc(on), labelled("")}, want: "is not one this package made"},
		{name: "refused when docker keeps the traffic on after making it", first: []*rule{icc(missing, on)}, create: 1, want: "did not turn off container-to-container traffic"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDocker{rules: append(slices.Clone(tt.first), allowRules()...)}
			dir, opts := testOpts(t, f)
			c, err := New(context.Background(), allowConfig(), opts...)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				if err := c.Close(context.Background()); err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("New = %v, want an error containing %q", err, tt.want)
			}
			if got := f.callsWith("network rm " + EgressNetwork); len(got) != tt.rm {
				t.Fatalf("removals of the egress network %q, want %d", got, tt.rm)
			}
			creates := f.callsWith("network create -o com.docker.network.bridge.enable_icc=false --label")
			if len(creates) != tt.create {
				t.Fatalf("creations of the egress network %q, want %d", creates, tt.create)
			}
			if tt.want != "" {
				if got := f.callsWith("run -d --init --name aw-test-proxy"); len(got) != 0 {
					t.Fatalf("the sidecar ran beside a refused egress network: %q", got)
				}
			}
			if !lockFree(t, dir, "aw-test") {
				t.Fatal("the lock is kept")
			}
		})
	}
}

// TestEgressDeniesTheHostAddresses: the sidecar's rules deny the docker host's
// own addresses, whatever the configuration's Deny names.
func TestEgressDeniesTheHostAddresses(t *testing.T) {
	fastPolls(t)
	host := netip.MustParsePrefix("203.0.113.7/32")
	for _, tt := range []struct {
		name string
		deny []netip.Prefix
		want []netip.Prefix
	}{
		{"with no deny of its own", nil, []netip.Prefix{host}},
		{"beside the configuration's deny", []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), host}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fakeHostAddresses(t, host)
			f := &fakeDocker{rules: allowRules()}
			dir, opts := testOpts(t, f)
			cfg := allowConfig()
			cfg.Proxy.Deny = tt.deny
			c, err := New(context.Background(), cfg, opts...)
			if err != nil {
				t.Fatal(err)
			}
			got, err := ReadProxyRules(filepath.Join(dir, "aw-test.proxy", proxyRulesFile))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.Deny, tt.want) {
				t.Fatalf("rules deny %v, want %v", got.Deny, tt.want)
			}
			if err := c.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestStartEgressKeepsTheLockWhenASidecarIsLeft: a sidecar that does not start
// and that cannot be removed may be left under the name, so the error carries
// errEgressKept, which keeps a one-shot run's lock file for Sweep.
func TestStartEgressKeepsTheLockWhenASidecarIsLeft(t *testing.T) {
	fastPolls(t)
	f := &fakeDocker{}
	dir, _ := testOpts(t, f)
	owner, err := ownerOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	f.rules = append([]*rule{
		// Nothing is under the name when the start looks, then the sidecar the
		// failed run left is found for its cleanup.
		{prefix: "ps -a --no-trunc --filter name=^aw-test-proxy$", replies: []reply{{}, {out: "aw-test-proxy\tleft\trunning\t1\t" + owner + "\n"}}},
		{prefix: "run -d --init --name aw-test-proxy", err: exitStatus(125), stderr: "docker: failed to start\n"},
		{prefix: "rm -f -v left", err: errors.New("Error: device busy")},
	}, egressRules("aw-test-proxy")...)
	_, err = startEgress(context.Background(), f, allowConfig(), owner, dir)
	if !errors.Is(err, errEgressKept) || !strings.Contains(err.Error(), "device busy") {
		t.Fatalf("startEgress = %v, want the removal failure and errEgressKept", err)
	}
	if got := f.callsWith("rm -f -v left"); len(got) != 1 {
		t.Fatalf("removals %q, want the left sidecar tried once", got)
	}
}

func TestEgressFailedHealthCleansUp(t *testing.T) {
	fastPolls(t)
	f := &fakeDocker{rules: append([]*rule{
		{prefix: "exec aw-test-proxy", err: exitStatus(1), stderr: "egress proxy: connection refused\n"},
	}, allowRules()...)}
	dir, opts := testOpts(t, f)
	if _, err := New(context.Background(), allowConfig(), opts...); err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("New = %v, want the proxy's failure named", err)
	}
	for _, prefix := range []string{"rm -f -v aw-test-proxy", "network rm aw-test-net"} {
		if got := f.callsWith(prefix); len(got) != 1 {
			t.Fatalf("calls %q, want one", got)
		}
	}
	if got := f.callsWith("run -d --init --name aw-test --label"); len(got) != 0 {
		t.Fatalf("the box ran beside a failed sidecar: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "aw-test.proxy")); !os.IsNotExist(err) {
		t.Fatalf("the rules directory is left: %v", err)
	}
	if !lockFree(t, dir, "aw-test") {
		t.Fatal("a failed New kept the lock")
	}
}

func TestRunWithAllow(t *testing.T) {
	rules := append([]*rule{endpointRule(unixEndpoint)}, egressRules("agentworkspace-run-")...)
	rules = append(rules, &rule{prefix: "run --rm", outs: []string{"hi\n"}})
	f := &fakeDocker{rules: rules}
	dir, opts := testOpts(t, f)
	stdout, _, exit, err := Run(context.Background(), allowConfig(), []string{"echo", "hi"}, nil, opts...)
	if err != nil || exit != 0 || string(stdout) != "hi\n" {
		t.Fatalf("Run = %q, exit %d, err %v; want hi, exit 0", stdout, exit, err)
	}
	runs := f.callsWith("run --rm")
	if len(runs) != 1 {
		t.Fatalf("run calls %q", runs)
	}
	name := strings.Fields(strings.TrimPrefix(runs[0], "run --rm -i --init --name "))[0]
	for _, want := range []string{"--network " + name + "-net", "-e HTTP_PROXY=http://172.18.0.5:3128"} {
		if !strings.Contains(runs[0], want) {
			t.Fatalf("run call %q lacks %q", runs[0], want)
		}
	}
	if got := f.callsWith("run -d --init --name " + name + "-proxy"); len(got) != 1 {
		t.Fatalf("sidecar runs %q, want one for the run", got)
	}
	// A clean run is removed by --rm; the sidecar and its network are removed
	// after it, and nothing else is.
	for _, prefix := range []string{"rm -f -v " + name + "-proxy", "network rm " + name + "-net"} {
		if got := f.callsWith(prefix); len(got) != 1 {
			t.Fatalf("calls %q, want one", got)
		}
	}
	for _, c := range f.callsWith("rm -f -v " + name) {
		if c == "rm -f -v "+name {
			t.Fatalf("a clean run's container was removed by name: %q", c)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, name+".proxy")); !os.IsNotExist(err) {
		t.Fatalf("the run's rules directory is left: %v", err)
	}
	if names := lockFiles(t, dir); len(names) != 0 {
		t.Fatalf("lock files left after a clean run: %v", names)
	}
}

func TestNewWithNoneMakesNoEgress(t *testing.T) {
	fastPolls(t)
	f := &fakeDocker{rules: startRules()}
	dir, opts := testOpts(t, f)
	c, err := New(context.Background(), testConfig(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range f.callsWith("") {
		if strings.HasPrefix(call, "version") || strings.HasPrefix(call, "network") || strings.HasPrefix(call, "exec") || strings.Contains(call, "-proxy") || strings.Contains(call, "egress") {
			t.Fatalf("a none network made an egress call: %q", call)
		}
	}
	if box := f.callsWith("run -d"); len(box) != 1 || strings.Contains(box[0], "HTTP_PROXY") {
		t.Fatalf("the box run %q, want one with no proxy", box)
	}
	if _, err := os.Stat(filepath.Join(dir, "aw-test.proxy")); !os.IsNotExist(err) {
		t.Fatalf("a none network made a rules directory: %v", err)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestAllowRefusesARemoteDocker(t *testing.T) {
	fastPolls(t)
	remote := "tcp://10.0.0.9:2376"
	t.Run("New", func(t *testing.T) {
		f := &fakeDocker{rules: []*rule{endpointRule(remote)}}
		dir, opts := testOpts(t, f)
		if _, err := New(context.Background(), allowConfig(), opts...); err == nil || !strings.Contains(err.Error(), "remote docker") {
			t.Fatalf("New = %v, want a remote docker refused", err)
		}
		assertCalls(t, f.callsWith(""), []string{"context inspect"})
		if names := lockFiles(t, dir); len(names) != 0 {
			t.Fatalf("a refused New made lock files: %v", names)
		}
	})
	t.Run("Run", func(t *testing.T) {
		f := &fakeDocker{rules: []*rule{endpointRule(remote)}}
		_, opts := testOpts(t, f)
		_, _, exit, err := Run(context.Background(), allowConfig(), []string{"true"}, nil, opts...)
		if err == nil || !strings.Contains(err.Error(), "remote docker") || exit != -1 {
			t.Fatalf("Run = exit %d, err %v; want -1 and a remote docker refused", exit, err)
		}
		assertCalls(t, f.callsWith(""), []string{"context inspect"})
	})
}

// inspectRule answers docker inspect of the container id, named name, with
// labels.
func inspectRule(t *testing.T, id, name string, labels map[string]string) *rule {
	t.Helper()
	return &rule{prefix: "inspect --type container -f " + inspectFormat + " " + id, outs: []string{"/" + name + "\t" + id + "\ttrue\t" + mustJSON(t, labels) + "\n"}}
}

// indexPrefix is the index of the first of calls that begins with prefix, or -1.
func indexPrefix(calls []string, prefix string) int {
	for i, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

// egressCalls are the calls of f that remove or make a container or network.
func egressCalls(f *fakeDocker) []string {
	var got []string
	for _, c := range f.callsWith("") {
		if strings.HasPrefix(c, "rm -f") || strings.HasPrefix(c, "network rm") {
			got = append(got, c)
		}
	}
	return got
}

// TestNewRefusesANameBeforeItsSidecar: a name another owner holds is refused
// before any sidecar or network is made, so the refusal leaves nothing behind.
func TestNewRefusesANameBeforeItsSidecar(t *testing.T) {
	fastPolls(t)
	f := &fakeDocker{rules: append([]*rule{
		endpointRule(unixEndpoint),
		{prefix: "ps -a --no-trunc --filter name=^aw-test$", outs: []string{"aw-test\tid9\trunning\t1\tfeedfacefeedface\n"}},
	}, allowRules()...)}
	dir, opts := testOpts(t, f)
	_, err := New(context.Background(), allowConfig(), opts...)
	if err == nil || !strings.Contains(err.Error(), "another owner") {
		t.Fatalf("New = %v, want the name refused as another owner's", err)
	}
	for _, c := range f.callsWith("") {
		if !hasAnyPrefix(c, []string{"context inspect", "ps -a"}) {
			t.Fatalf("a refused name made the call %q", c)
		}
	}
	if !lockFree(t, dir, "aw-test") {
		t.Fatal("a refused New kept the lock")
	}
}

// TestStartEgressClearsOurLeftovers: a stale sidecar and network of the name,
// labelled with this owner's label, are removed by id before the new egress is
// made.
func TestStartEgressClearsOurLeftovers(t *testing.T) {
	fastPolls(t)
	f := &fakeDocker{}
	dir, opts := testOpts(t, f)
	owner, err := ownerOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	labels := mustJSON(t, map[string]string{label: "1", proxyLabel: "aw-test", OwnerLabel: owner})
	f.rules = append([]*rule{
		{prefix: "ps -a --no-trunc --filter name=^aw-test-proxy$", outs: []string{"aw-test-proxy\toldproxy\texited\t1\t" + owner + "\n"}},
		{prefix: "inspect --type container -f " + inspectFormat + " oldproxy", outs: []string{"/aw-test-proxy\toldproxy\tfalse\t" + labels + "\n"}},
		{prefix: "network ls --filter name=aw-test-net --format", outs: []string{"oldnet\taw-test-net\t" + owner + "\n"}},
	}, allowRules()...)
	c, err := New(context.Background(), allowConfig(), opts...)
	if err != nil {
		t.Fatalf("New: %v; our own leftovers should be cleared", err)
	}
	all := f.callsWith("")
	rm, netRm, create := indexPrefix(all, "rm -f -v oldproxy"), indexPrefix(all, "network rm oldnet"), indexPrefix(all, "network create --internal")
	if rm < 0 || netRm < 0 || create < 0 || rm > create || netRm > create {
		t.Fatalf("calls %q: want the stale sidecar and network removed before the network is made", all)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// TestStartEgressRefusesOthersLeftovers: a stale sidecar or network that
// another owner made, or no one labelled, is refused with the name in the
// error, and nothing is removed for it.
func TestStartEgressRefusesOthersLeftovers(t *testing.T) {
	fastPolls(t)
	tests := []struct {
		name      string
		proxy     string // docker's row for <name>-proxy, "{ours}" for this owner, or ""
		net       string // docker's row for <name>-net, "{ours}" for this owner, or ""
		sidecarOf string // the box the sidecar's label names, when it is this owner's
		want      string
	}{
		{name: "a sidecar of another owner", proxy: "aw-test-proxy\toldproxy\trunning\t1\tfeedfacefeedface\n", want: "another owner"},
		{name: "a sidecar with no owner label", proxy: "aw-test-proxy\toldproxy\trunning\t1\t\n", want: "did not make"},
		{name: "a container this package did not make", proxy: "aw-test-proxy\toldproxy\trunning\t\t\n", want: "did not make"},
		{name: "a box of this owner at the sidecar's name", proxy: "aw-test-proxy\toldproxy\trunning\t1\t{ours}\n", sidecarOf: "aw-other", want: "not the egress sidecar"},
		{name: "a network of another owner", net: "oldnet\taw-test-net\tfeedfacefeedface\n", want: "another owner"},
		{name: "a network no one labelled", net: "oldnet\taw-test-net\t\n", want: "did not make"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDocker{}
			dir, opts := testOpts(t, f)
			owner, err := ownerOf(dir)
			if err != nil {
				t.Fatal(err)
			}
			var rules []*rule
			if tt.proxy != "" {
				row := strings.ReplaceAll(tt.proxy, "{ours}", owner)
				rules = append(rules, &rule{prefix: "ps -a --no-trunc --filter name=^aw-test-proxy$", outs: []string{row}})
				sidecarOf := "aw-test"
				if tt.sidecarOf != "" {
					sidecarOf = tt.sidecarOf
				}
				labels := map[string]string{label: "1", proxyLabel: sidecarOf, OwnerLabel: owner}
				rules = append(rules, inspectRule(t, "oldproxy", "aw-test-proxy", labels))
			}
			if tt.net != "" {
				rules = append(rules, &rule{prefix: "network ls --filter name=aw-test-net --format", outs: []string{strings.ReplaceAll(tt.net, "{ours}", owner)}})
			}
			f.rules = append(rules, allowRules()...)
			_, err = New(context.Background(), allowConfig(), opts...)
			if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "aw-test") {
				t.Fatalf("New = %v, want a refusal naming the leftover, with %q", err, tt.want)
			}
			if got := egressCalls(f); len(got) != 0 {
				t.Fatalf("a refused leftover removed %q", got)
			}
			if got := f.callsWith("network create --internal"); len(got) != 0 {
				t.Fatalf("the network was made beside a refused leftover: %q", got)
			}
			if !lockFree(t, dir, "aw-test") {
				t.Fatal("a refused New kept the lock")
			}
		})
	}
}

// TestRemoveClearsTheEgress: Remove ends the box and then the egress it left,
// by id and only the owner's; a name whose box is gone still has its egress
// cleared, and its rules directory goes with it.
func TestRemoveClearsTheEgress(t *testing.T) {
	tests := []struct {
		name    string
		box     string // docker's row for the box, "" for none
		sidecar string // the sidecar's owner label, "{ours}" or another's
		want    []string
	}{
		{name: "the box and its egress", box: "aw-test\tid1\trunning\t1\t{ours}\n", sidecar: "{ours}", want: []string{"rm -f -v id1", "rm -f -v sid", "network rm netid"}},
		{name: "the box is gone, its egress is left", sidecar: "{ours}", want: []string{"rm -f -v sid", "network rm netid"}},
		{name: "another owner's sidecar is left", box: "aw-test\tid1\trunning\t1\t{ours}\n", sidecar: "feedfacefeedface", want: []string{"rm -f -v id1", "network rm netid"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDocker{}
			dir, opts := testOpts(t, f)
			owner, err := ownerOf(dir)
			if err != nil {
				t.Fatal(err)
			}
			subst := strings.NewReplacer("{ours}", owner)
			f.rules = []*rule{
				{prefix: "ps -a --no-trunc --filter name=^aw-test$", outs: []string{subst.Replace(tt.box)}},
				{prefix: "ps -a --no-trunc --format", outs: []string{"sid\taw-test\t" + subst.Replace(tt.sidecar) + "\n"}},
				{prefix: "network ls --filter label=" + OwnerLabel + "=" + owner + " --filter name=", outs: []string{"netid aw-test-net\n"}},
			}
			rules := filepath.Join(dir, "aw-test.proxy")
			if err := os.MkdirAll(rules, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := Remove(context.Background(), "aw-test", opts...); err != nil {
				t.Fatalf("Remove: %v", err)
			}
			if got := egressCalls(f); !slices.Equal(got, tt.want) {
				t.Fatalf("removals %q, want %q", got, tt.want)
			}
			if _, err := os.Stat(rules); !os.IsNotExist(err) {
				t.Fatalf("the rules directory is left: %v", err)
			}
		})
	}
}

// TestSweepClearsAnAllowBoxsEgress: a crashed allow box is swept after its
// recover runs, and its sidecar, network and rules go with its container.
func TestSweepClearsAnAllowBoxsEgress(t *testing.T) {
	f := &fakeDocker{}
	dir, opts := testOpts(t, f)
	owner, err := ownerOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	both := map[string]string{"test": "docker"}
	box := mustJSON(t, map[string]string{label: "1", "test": "docker", OwnerLabel: owner})
	f.rules = []*rule{
		{prefix: "ps -a --no-trunc --filter label=", outs: []string{"id-aw-allow\n"}},
		{prefix: "inspect --type container", replies: []reply{{out: "/aw-allow\tid-aw-allow\ttrue\t" + box + "\n"}}},
		{prefix: "ps -a --no-trunc --filter name=^aw-allow$", outs: []string{"aw-allow\tid-aw-allow\trunning\t1\t" + owner + "\n"}},
		{prefix: "ps -a --no-trunc --format", outs: []string{"sid-aw-allow\taw-allow\t" + owner + "\n"}},
		{prefix: "network ls --filter label=" + OwnerLabel + "=" + owner + " --filter name=", outs: []string{"net-aw-allow aw-allow-net\n"}},
		{prefix: "rm -f -v", outs: []string{""}},
	}
	lf, err := tryLock(lockPath(dir, "aw-allow"), true)
	if err != nil {
		t.Fatal(err)
	}
	unlock(lf)
	rules := filepath.Join(dir, "aw-allow.proxy")
	if err := os.MkdirAll(rules, 0o755); err != nil {
		t.Fatal(err)
	}
	var recovered []string
	removed, err := Sweep(context.Background(), both, func(_ context.Context, name string) error {
		recovered = append(recovered, name)
		return nil
	}, opts...)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if !slices.Equal(removed, []string{"aw-allow"}) || !slices.Equal(recovered, []string{"aw-allow"}) {
		t.Fatalf("removed %q, recovered %q; want aw-allow for both", removed, recovered)
	}
	if got := egressCalls(f); !slices.Equal(got, []string{"rm -f -v id-aw-allow", "rm -f -v sid-aw-allow", "network rm net-aw-allow"}) {
		t.Fatalf("removals %q", got)
	}
	if _, err := os.Stat(rules); !os.IsNotExist(err) {
		t.Fatalf("the rules directory is left: %v", err)
	}
}

// TestSweepClearsOrphanEgress: the egress of a box with no container here is
// ended when its lock is free, and left when it is held or the sidecar does
// not carry the labels. A one-shot run's lock file goes with its egress. Sweep
// reports no box name for these.
func TestSweepClearsOrphanEgress(t *testing.T) {
	f := &fakeDocker{}
	dir, opts := testOpts(t, f)
	owner, err := ownerOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	both := map[string]string{"test": "docker"}
	sidecarLabels := func(box string, labels map[string]string) *rule {
		all := map[string]string{label: "1", proxyLabel: box, OwnerLabel: owner}
		for k, v := range labels {
			all[k] = v
		}
		return inspectRule(t, "sid-"+box, "x", all)
	}
	f.rules = []*rule{
		{prefix: "ps -a --no-trunc --format", outs: []string{
			"sid-aw-orph\taw-orph\t" + owner + "\n" +
				"sid-aw-busy\taw-busy\t" + owner + "\n" +
				"sid-aw-other\taw-other\t" + owner + "\n" +
				"sid-agentworkspace-run-ab\tagentworkspace-run-ab\t" + owner + "\n",
		}},
		{prefix: "network ls --filter label=" + OwnerLabel + "=" + owner + " --format", outs: []string{
			"nid-orph aw-orph-net\nnid-busy aw-busy-net\nnid-other aw-other-net\n",
		}},
		{prefix: "network ls --filter label=" + OwnerLabel + "=" + owner + " --filter name=", outs: []string{
			"nid-orph aw-orph-net\nnid-busy aw-busy-net\nnid-other aw-other-net\n",
		}},
		sidecarLabels("aw-orph", both),
		sidecarLabels("aw-other", nil),
		sidecarLabels("agentworkspace-run-ab", both),
	}
	for _, name := range []string{"aw-orph", "aw-other", "agentworkspace-run-ab"} {
		lf, err := tryLock(lockPath(dir, name), true)
		if err != nil {
			t.Fatal(err)
		}
		unlock(lf)
	}
	busy, err := tryLock(lockPath(dir, "aw-busy"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock(busy)

	removed, err := Sweep(context.Background(), both, nil, opts...)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(removed) != 0 {
		t.Fatalf("removed %q; an orphan egress names no box", removed)
	}
	want := []string{"rm -f -v sid-agentworkspace-run-ab", "rm -f -v sid-aw-orph", "network rm nid-orph"}
	// The sidecars are sorted by their boxes, and the run's box comes first.
	if got := egressCalls(f); !slices.Equal(got, want) {
		t.Fatalf("removals %q, want %q", got, want)
	}
	if _, err := os.Stat(lockPath(dir, "agentworkspace-run-ab")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the one-shot run's lock file is left: %v", err)
	}
	for _, name := range []string{"aw-orph", "aw-busy", "aw-other"} {
		if _, err := os.Stat(lockPath(dir, name)); err != nil {
			t.Fatalf("the lock file of %s is gone: %v", name, err)
		}
	}
}
