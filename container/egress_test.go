package container

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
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
		{prefix: "network inspect --format {{.Name}}", outs: []string{EgressNetwork + "\n"}},
		{prefix: "network create --label", outs: []string{"egressid\n"}},
		{prefix: "network create --internal", outs: []string{"netid\n"}},
		{prefix: "network inspect --format {{index .Options", outs: []string{"isolated\n"}},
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

// startNoise are the calls a start makes that are not the sidecar's: the
// endpoint, the box's name check, its waits and its image.
var startNoise = []string{"context inspect", "ps -a", "inspect -f", "inspect --format {{.Image}}"}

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
		"network inspect --format {{.Name}} agentworkspace-egress",
		"network create --internal",
		"network inspect --format {{index .Options",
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
	// readable by the sidecar's user.
	file := filepath.Join(dir, "aw-test.proxy", proxyRulesFile)
	got, err := ReadProxyRules(file)
	if err != nil {
		t.Fatal(err)
	}
	want := ProxyRules{Allow: []string{"example.com", "*.example.org"}, Deny: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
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
	// Nothing was made: the endpoint and the version were the only calls.
	assertCalls(t, f.callsWith(""), []string{"context inspect", "version --format"})
	if !lockFree(t, dir, "aw-test") {
		t.Fatal("a refused New kept the lock")
	}
}

func TestEgressRefusesAnUnisolatedGateway(t *testing.T) {
	fastPolls(t)
	f := &fakeDocker{rules: append([]*rule{{prefix: "network inspect --format {{index .Options", outs: []string{"nat\n"}}}, allowRules()...)}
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
		{prefix: "network inspect --format {{.Name}}", err: errors.New("Error: No such network: agentworkspace-egress")},
		{prefix: "network create --label", err: errors.New("Error response from daemon: network with name agentworkspace-egress already exists")},
	}, allowRules()...)}
	_, opts := testOpts(t, f)
	c, err := New(context.Background(), allowConfig(), opts...)
	if err != nil {
		t.Fatalf("New: %v; another process made the egress network, which is fine", err)
	}
	if got := f.callsWith("network create --label"); len(got) != 1 {
		t.Fatalf("the egress network create calls %q, want one", got)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.callsWith("network rm agentworkspace-egress"); len(got) != 0 {
		t.Fatalf("Close removed the shared egress network: %q", got)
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
