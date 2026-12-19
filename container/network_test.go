package container

import (
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// allowed is a valid network allow configuration: the typical one, on an
// allow network to two hosts, with a proxy sidecar on the fixture's program
// and one deny prefix. Each call gives a new configuration.
func allowed() Config {
	c := typical()
	c.Network = Network{Mode: NetworkAllow, Hosts: []string{"example.com", "*.example.org"}}
	c.Proxy = &ProxySidecar{
		Binary: fixture.binary,
		Args:   []string{"box", "proxy"},
		Deny:   []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
	}
	return c
}

// proxyAddr is the address the sidecar listens on in the tests that give one.
var proxyAddr = netip.MustParseAddrPort("172.18.0.5:3128")

// TestValidateNetwork pins each refusal of the allow network and its sidecar,
// and the shapes that are allowed, on a configuration that is otherwise valid.
func TestValidateNetwork(t *testing.T) {
	setHost(t, homeAt(resolvedTempDir(t)), nil, nil)
	// A program whose name holds a colon, which docker's mount cannot take.
	colon := filepath.Join(resolvedTempDir(t), "proxy:bin")
	if err := os.WriteFile(colon, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		change func(*Config)
		// want is a fragment of the error Validate reports; empty means
		// the configuration is valid.
		want string
	}{
		{name: "allowed shape", change: func(*Config) {}},
		{name: "allow to every host", change: func(c *Config) { c.Network.Hosts = []string{"*"} }},
		{name: "allow to one exact host", change: func(c *Config) { c.Network.Hosts = []string{"example.com"} }},
		{name: "allow to a host on a named port", change: func(c *Config) { c.Network.Hosts = []string{"example.com:8443", "*.example.org:443"} }},
		{name: "allow to every host on a port", change: func(c *Config) { c.Network.Hosts = []string{"*:443"} }, want: `network host "*:443"`},
		{name: "allow to a host on port 0", change: func(c *Config) { c.Network.Hosts = []string{"example.com:0"} }, want: `network host "example.com:0"`},
		{name: "allow with no image of its own", change: func(c *Config) { c.Proxy.Image = "" }},
		{name: "allow with an image of its own", change: func(c *Config) { c.Proxy.Image = "example.org/box:2" }},
		{name: "allow with no deny prefixes", change: func(c *Config) { c.Proxy.Deny = nil }},
		{name: "allow with no proxy args", change: func(c *Config) { c.Proxy.Args = nil }},
		{name: "allow with no hosts", change: func(c *Config) { c.Network.Hosts = nil }, want: "network allow names no hosts"},
		{name: "allow with a host that has a scheme", change: func(c *Config) { c.Network.Hosts = []string{"http://example.com"} }, want: `network host "http://example.com"`},
		{name: "allow with an address as a host", change: func(c *Config) { c.Network.Hosts = []string{"10.0.0.1"} }, want: "an address, not a host name"},
		{name: "allow with a * in the middle", change: func(c *Config) { c.Network.Hosts = []string{"a.*.com"} }, want: `network host "a.*.com"`},
		{name: "allow with an empty suffix", change: func(c *Config) { c.Network.Hosts = []string{"*."} }, want: `network host "*.": an empty host name`},
		{name: "allow with no proxy", change: func(c *Config) { c.Proxy = nil }, want: "network allow needs a proxy"},
		{name: "none with a proxy", change: func(c *Config) { c.Network = Network{Mode: NetworkNone} }, want: "a proxy needs network allow"},
		{name: "none with hosts", change: func(c *Config) { c.Network = Network{Mode: NetworkNone, Hosts: []string{"example.com"}}; c.Proxy = nil }, want: "need an allow mode"},
		{name: "none with a proxy variable", change: func(c *Config) {
			c.Network = Network{Mode: NetworkNone}
			c.Proxy = nil
			c.Env = append(c.Env, "HTTP_PROXY=x")
		}},
		{name: "a mode that is not known", change: func(c *Config) { c.Network.Mode = "host" }, want: `network mode "host" is not none or allow`},
		{name: "binary relative", change: func(c *Config) { c.Proxy.Binary = "agentworkspace-proxy" }, want: `proxy binary "agentworkspace-proxy" is not an absolute path`},
		{name: "binary missing", change: func(c *Config) { c.Proxy.Binary = filepath.Join(fixture.root, "missing") }, want: "does not exist"},
		{name: "binary a directory", change: func(c *Config) { c.Proxy.Binary = fixture.project }, want: "is not a regular file"},
		{name: "binary with a colon", change: func(c *Config) { c.Proxy.Binary = colon }, want: "has ':', ',' or quotes"},
		{name: "an empty proxy argument", change: func(c *Config) { c.Proxy.Args = []string{"box", ""} }, want: "proxy argument 1 is empty"},
		{name: "a proxy argument that sets --listen", change: func(c *Config) { c.Proxy.Args = []string{"--listen=:1"} }, want: `proxy argument "--listen=:1"`},
		{name: "a proxy argument that sets --rules", change: func(c *Config) { c.Proxy.Args = []string{"--rules", "x"} }, want: `proxy argument "--rules"`},
		{name: "a proxy argument that sets --check", change: func(c *Config) { c.Proxy.Args = []string{"--check=x"} }, want: `proxy argument "--check=x"`},
		{name: "an image that starts with a dash", change: func(c *Config) { c.Proxy.Image = "-x" }, want: `image "-x" is not an image reference`},
		{name: "an invalid deny prefix", change: func(c *Config) { c.Proxy.Deny = []netip.Prefix{{}} }, want: "deny: an invalid prefix"},
		{name: "a deny prefix that is IPv4-mapped", change: func(c *Config) {
			c.Proxy.Deny = []netip.Prefix{netip.MustParsePrefix("::ffff:10.0.0.0/104")}
		}, want: "IPv4-mapped"},
		{name: "env sets HTTP_PROXY", change: func(c *Config) { c.Env = append(c.Env, "HTTP_PROXY=x") }, want: "sets HTTP_PROXY, which the proxy sets"},
		{name: "env sets no_proxy", change: func(c *Config) { c.Env = append(c.Env, "no_proxy=x") }, want: "sets no_proxy"},
		{name: "env sets NODE_USE_ENV_PROXY", change: func(c *Config) { c.Env = append(c.Env, "NODE_USE_ENV_PROXY=0") }, want: "sets NODE_USE_ENV_PROXY"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := allowed()
			tt.change(&c)
			err := c.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() = %v, want an error containing %q", err, tt.want)
			}
		})
	}
}

// TestRunArgsVia pins the whole argv of an allow container: the network is its
// own internal one, and the proxy variables follow the configuration's
// environment.
func TestRunArgsVia(t *testing.T) {
	want := []string{
		"run", "-d", "--init", "--name", "aw-place",
		"--label", "io.github.christopherdavenport.agentworkspace.container=1",
		"--label", "a=b", "--label", "dax.place=project",
		"--runtime", "runsc", "--user", "1000:1000",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only",
		"--log-driver", "none",
		"--tmpfs", "/tmp:exec,mode=1777", "--tmpfs", "/home/box:exec,mode=1777",
		"-e", "HOME=/home/box", "-e", "GOFLAGS=-mod=readonly",
		"-e", "HTTP_PROXY=http://172.18.0.5:3128", "-e", "HTTPS_PROXY=http://172.18.0.5:3128",
		"-e", "http_proxy=http://172.18.0.5:3128", "-e", "https_proxy=http://172.18.0.5:3128",
		"-e", "NO_PROXY=localhost,127.0.0.1", "-e", "no_proxy=localhost,127.0.0.1",
		"-e", "NODE_USE_ENV_PROXY=1",
		"--memory", "2147483648", "--memory-swap", "2147483648",
		"--cpus", "1.5", "--pids-limit", "256",
		"--network", "aw-place-net",
		"--mount", "type=bind,src=" + fixture.project + ",dst=/work",
		"--mount", "type=bind,src=" + fixture.ref + ",dst=/ref,readonly",
		"--mount", "type=volume,src=gocache,dst=/home/box/.cache,volume-nocopy",
		"-w", "/work",
		"--ulimit", "nproc=256:256",
		"--entrypoint", "sleep", "example.com/tools:1.2", "infinity",
	}
	argvEqual(t, built(t)(allowed().RunArgsVia(proxyAddr)), want)
}

// TestOneShotArgsVia pins the whole argv of a one-shot allow run, which has
// the same network and proxy variables as RunArgsVia's container.
func TestOneShotArgsVia(t *testing.T) {
	want := []string{
		"run", "--rm", "-i", "--init", "--name", "aw-place",
		"--label", "io.github.christopherdavenport.agentworkspace.container=1",
		"--label", "a=b", "--label", "dax.place=project",
		"--runtime", "runsc", "--user", "1000:1000",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only",
		"--log-driver", "none",
		"--tmpfs", "/tmp:exec,mode=1777", "--tmpfs", "/home/box:exec,mode=1777",
		"-e", "HOME=/home/box", "-e", "GOFLAGS=-mod=readonly",
		"-e", "HTTP_PROXY=http://172.18.0.5:3128", "-e", "HTTPS_PROXY=http://172.18.0.5:3128",
		"-e", "http_proxy=http://172.18.0.5:3128", "-e", "https_proxy=http://172.18.0.5:3128",
		"-e", "NO_PROXY=localhost,127.0.0.1", "-e", "no_proxy=localhost,127.0.0.1",
		"-e", "NODE_USE_ENV_PROXY=1",
		"--memory", "2147483648", "--memory-swap", "2147483648",
		"--cpus", "1.5", "--pids-limit", "256",
		"--network", "aw-place-net",
		"--mount", "type=bind,src=" + fixture.project + ",dst=/work",
		"--mount", "type=bind,src=" + fixture.ref + ",dst=/ref,readonly",
		"--mount", "type=volume,src=gocache,dst=/home/box/.cache,volume-nocopy",
		"-w", "/work",
		"--ulimit", "nproc=256:256",
		"--entrypoint", "go", "example.com/tools:1.2", "version",
	}
	argvEqual(t, built(t)(allowed().OneShotArgsVia(proxyAddr, []string{"go", "version"})), want)
}

// TestAllowArgsRefusals: the plain builders refuse an allow network, which
// needs the address, and the Via forms refuse a network that is not allow, an
// address that is not one, and a configuration that is not valid.
func TestAllowArgsRefusals(t *testing.T) {
	none := typical()
	noHosts := allowed()
	noHosts.Network.Hosts = nil
	tests := []struct {
		name string
		args func() ([]string, error)
		want string
	}{
		{"RunArgs of an allow network", func() ([]string, error) { return allowed().RunArgs() }, "call RunArgsVia"},
		{"OneShotArgs of an allow network", func() ([]string, error) { return allowed().OneShotArgs([]string{"true"}) }, "call OneShotArgsVia"},
		{"RunArgsVia of a none network", func() ([]string, error) { return none.RunArgsVia(proxyAddr) }, `is for network allow, and this network is "none"`},
		{"OneShotArgsVia of a none network", func() ([]string, error) { return none.OneShotArgsVia(proxyAddr, []string{"true"}) }, `is for network allow, and this network is "none"`},
		{"RunArgsVia with no address", func() ([]string, error) { return allowed().RunArgsVia(netip.AddrPort{}) }, "needs the proxy's address"},
		{"RunArgsVia with no port", func() ([]string, error) {
			return allowed().RunArgsVia(netip.MustParseAddrPort("172.18.0.5:0"))
		}, "needs the proxy's address"},
		{"OneShotArgsVia with no address", func() ([]string, error) { return allowed().OneShotArgsVia(netip.AddrPort{}, []string{"true"}) }, "needs the proxy's address"},
		{"RunArgsVia of an allow network with no hosts", func() ([]string, error) { return noHosts.RunArgsVia(proxyAddr) }, "names no hosts"},
		{"OneShotArgsVia with an empty argv", func() ([]string, error) { return allowed().OneShotArgsVia(proxyAddr, nil) }, "needs an argv"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.args()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("args = %q, %v; want an error containing %q", got, err, tt.want)
			}
		})
	}
}

// TestProxyArgs pins the sidecar's whole argv: its name and labels, its runtime
// (runc, beside the sandbox), its hardening and limits, the egress network, the
// two read-only mounts, and the proxy's flags after its own arguments.
func TestProxyArgs(t *testing.T) {
	want := []string{
		"run", "-d", "--init", "--name", "aw-place-proxy",
		"--label", label + "=1", "--label", label + ".proxy=aw-place",
		"--label", "a=b", "--label", "dax.place=project",
		"--runtime", "runc", "--user", "1000:1000",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only",
		"--log-driver", "none",
		"--memory", "134217728", "--memory-swap", "134217728", "--pids-limit", "64",
		"--network", "agentworkspace-egress",
		"--mount", "type=bind,src=" + fixture.binary + ",dst=/usr/local/bin/agentworkspace-proxy,readonly",
		"--mount", "type=bind,src=" + fixture.ref + ",dst=/etc/agentworkspace-proxy,readonly",
		"--entrypoint", "/usr/local/bin/agentworkspace-proxy", "example.com/tools:1.2",
		"box", "proxy",
		"--listen", "0.0.0.0:3128", "--rules", "/etc/agentworkspace-proxy/egress.json",
	}
	argvEqual(t, built(t)(allowed().ProxyArgs(fixture.ref)), want)
}

// TestProxyArgsImage: the sidecar runs its own image when the proxy names one,
// and the container's otherwise.
func TestProxyArgsImage(t *testing.T) {
	c := allowed()
	c.Proxy.Image = "example.org/box:2"
	args := built(t)(c.ProxyArgs(fixture.ref))
	i := slices.Index(args, "--entrypoint")
	if i < 0 || i+2 >= len(args) || args[i+2] != "example.org/box:2" {
		t.Fatalf("the sidecar's image is not example.org/box:2 in %q", args)
	}
}

// TestProxyArgsRefusals: the sidecar is made for an allow network only, with a
// rules directory that is an absolute path docker can take.
func TestProxyArgsRefusals(t *testing.T) {
	none := typical()
	badDeny := allowed()
	badDeny.Proxy.Args = []string{"--rules"}
	tests := []struct {
		name  string
		c     Config
		rules string
		want  string
	}{
		{"a none network", none, fixture.ref, "is for network allow, and this network is \"none\""},
		{"a relative rules directory", allowed(), "rules", "is not an absolute host path"},
		{"a rules directory with a comma", allowed(), "/a,b", "is not an absolute host path"},
		{"an invalid sidecar", badDeny, fixture.ref, "the sidecar sets --listen, --rules and --check"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.c.ProxyArgs(tt.rules)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ProxyArgs = %q, %v; want an error containing %q", got, err, tt.want)
			}
		})
	}
}

// TestProxyRulesOfTheConfig: the rules are the configuration's hosts as the
// allow list, and the sidecar's deny prefixes; a configuration with no sidecar
// denies nothing beyond the proxy's own.
func TestProxyRulesOfTheConfig(t *testing.T) {
	c := allowed()
	want := ProxyRules{Allow: []string{"example.com", "*.example.org"}, Deny: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
	if got := c.ProxyRules(); !reflect.DeepEqual(got, want) {
		t.Fatalf("ProxyRules() = %+v, want %+v", got, want)
	}
	c.Proxy = nil
	want = ProxyRules{Allow: []string{"example.com", "*.example.org"}}
	if got := c.ProxyRules(); !reflect.DeepEqual(got, want) {
		t.Fatalf("ProxyRules() without a sidecar = %+v, want %+v", got, want)
	}
}

// TestNetworkNames: each container's internal network and sidecar are named
// for it, and the shared egress network has the name the constant gives.
func TestNetworkNames(t *testing.T) {
	c := allowed()
	if got := c.NetworkName(); got != "aw-place-net" {
		t.Errorf("NetworkName() = %q, want aw-place-net", got)
	}
	if got := c.ProxyName(); got != "aw-place-proxy" {
		t.Errorf("ProxyName() = %q, want aw-place-proxy", got)
	}
	if EgressNetwork != "agentworkspace-egress" {
		t.Errorf("EgressNetwork = %q", EgressNetwork)
	}
}

// TestNetworkCreateArgs pins the internal network's command line, with the
// isolated gateway and the owner's label, and the egress network's, which has
// no owner and has container-to-container traffic off, so one sidecar cannot
// reach another's proxy.
func TestNetworkCreateArgs(t *testing.T) {
	argvEqual(t, allowed().NetworkCreateArgs("owner-1"), []string{
		"network", "create", "--internal", "--ipv6=false",
		"-o", "com.docker.network.bridge.gateway_mode_ipv4=isolated",
		"--label", label + "=1",
		"--label", OwnerLabel + "=owner-1",
		"aw-place-net",
	})
	argvEqual(t, EgressCreateArgs(), []string{
		"network", "create",
		"-o", "com.docker.network.bridge.enable_icc=false",
		"--label", label + "=1",
		"agentworkspace-egress",
	})
}

// TestPlaceWithAllow: an allow network's place statement names its hosts, as
// made, and carries the one note of what the proxy lets through. A none network
// has no note.
func TestPlaceWithAllow(t *testing.T) {
	c := allowed()
	p := c.Place()
	if err := p.Validate(); err != nil {
		t.Fatalf("Place().Validate() = %v", err)
	}
	wantNet := &workspace.Network{Source: workspace.SourceMade, Mode: workspace.NetworkAllow, Hosts: []string{"example.com", "*.example.org"}}
	if !reflect.DeepEqual(p.Network, wantNet) {
		t.Fatalf("Network = %+v, want %+v", p.Network, wantNet)
	}
	wantNotes := []workspace.Note{{Source: workspace.SourceMade, Text: "only public addresses are reachable, through the egress proxy, on ports 80 and 443 unless a host names its port"}}
	if !reflect.DeepEqual(p.Notes, wantNotes) {
		t.Fatalf("Notes = %+v, want %+v", p.Notes, wantNotes)
	}
	// The statement holds its own copy of the hosts.
	c.Network.Hosts[0] = "changed.example"
	if p.Network.Hosts[0] != "example.com" {
		t.Fatal("the statement shares its hosts with the configuration")
	}
	// A host that names its port is listed as given, and the note is the same:
	// the port it names is the one it opens, beside 80 and 443 for the rest.
	ported := allowed()
	ported.Network.Hosts = []string{"example.com:8443", "*.example.org"}
	pp := ported.Place()
	if err := pp.Validate(); err != nil {
		t.Fatalf("Place().Validate() with a ported host = %v", err)
	}
	wantPorted := &workspace.Network{Source: workspace.SourceMade, Mode: workspace.NetworkAllow, Hosts: []string{"example.com:8443", "*.example.org"}}
	if !reflect.DeepEqual(pp.Network, wantPorted) {
		t.Fatalf("ported Network = %+v, want %+v", pp.Network, wantPorted)
	}
	if !reflect.DeepEqual(pp.Notes, wantNotes) {
		t.Fatalf("ported Notes = %+v, want %+v", pp.Notes, wantNotes)
	}
	if n := typical().Place(); n.Notes != nil {
		t.Fatalf("a none network's Notes = %+v, want none", n.Notes)
	}
}
