package container

// This file is a network allow's configuration and its docker command lines:
// the egress sidecar a Config.Proxy describes, the names its containers and
// networks carry, the arguments that make the sidecar and its networks, and
// the proxy variables an allow container is started with. The sidecar runs
// proxy.go's egress proxy (ProxyMain) on the shared EgressNetwork. egress.go
// starts it, joins it to the container and ends it with the container, and
// the lifecycle (New and Run) calls that.

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// EgressNetwork is the docker network every egress sidecar reaches out on. It
// is an ordinary bridge, so a sidecar has a route to the internet, with
// container-to-container traffic off (enableICC), so one sidecar cannot reach
// another's proxy. It is shared by the sidecars of every container;
// EgressCreateArgs makes it.
const EgressNetwork = "agentworkspace-egress"

// enableICC is the bridge option that turns container-to-container traffic on
// the network off when it is "false".
const enableICC = "com.docker.network.bridge.enable_icc"

const (
	// proxyBinaryPath is where the sidecar finds the program, mounted
	// read-only from the host.
	proxyBinaryPath = "/usr/local/bin/agentworkspace-proxy"
	// proxyRulesDir is where the sidecar finds its rules file, mounted
	// read-only from the host directory the lifecycle writes.
	proxyRulesDir = "/etc/agentworkspace-proxy"
	// proxyRulesFile is the name of the rules file in proxyRulesDir.
	proxyRulesFile = "egress.json"
)

// proxyEnvName are the variables an allow container is given, all of them
// set by proxyEnv. Config.Env may not set one.
var proxyEnvName = map[string]bool{
	"HTTP_PROXY":         true,
	"HTTPS_PROXY":        true,
	"http_proxy":         true,
	"https_proxy":        true,
	"NO_PROXY":           true,
	"no_proxy":           true,
	"NODE_USE_ENV_PROXY": true,
}

// ProxySidecar is the egress sidecar an allow network goes through: a
// program of the caller's, whose hidden subcommand runs the egress proxy
// (ProxyMain), started as a container of its own on EgressNetwork. Its
// rules are the configuration's allow list (Config.ProxyRules), and it
// reaches only public addresses, on the ports its rules take (80 and 443 for a
// host that names no port), whatever Deny names.
type ProxySidecar struct {
	// Binary is the host path of the program. It must be an absolute path
	// to a regular file; its links are followed, and the resolved path is
	// what is mounted, read-only. It must not have ':', ',' or '"' in it. It
	// must lie outside anything any box can write: a box on network none that
	// could overwrite it would have the next sidecar run its code. checkBinds
	// sees only this configuration's Proxy, so the caller keeps the program
	// out of the boxes' reach.
	Binary string
	// Args are the program's arguments before the proxy's own flags, such
	// as ["box", "proxy"] for a program whose subcommand is "box proxy".
	// No entry is empty, and none starts with --listen, --rules or --check,
	// which the sidecar sets itself.
	Args []string
	// Image is the sidecar's image reference. Empty means the container's
	// Image. It must be an image reference.
	Image string
	// Deny are address prefixes the proxy never dials, on top of the
	// addresses it always refuses and of the docker host's own addresses
	// (HostAddresses), which startEgress always denies whatever Deny names.
	// Each prefix is valid, written in IPv4 form when it names IPv4
	// addresses.
	Deny []netip.Prefix
}

// NetworkName is the name of the container's internal network, the one an
// allow container is joined to and its sidecar is connected to. It is named
// for the container, so each container has its own.
func (c Config) NetworkName() string {
	return c.Name + "-net"
}

// ProxyName is the name of the container's egress sidecar, which is named for
// the container, as NetworkName is.
func (c Config) ProxyName() string {
	return c.Name + "-proxy"
}

// ProxyRules are the rules the container's sidecar takes requests by: the
// configuration's hosts as its allow list, and the sidecar's Deny prefixes.
// startEgress adds the docker host's own addresses to the Deny it writes.
func (c Config) ProxyRules() ProxyRules {
	r := ProxyRules{Allow: slices.Clone(c.Network.Hosts)}
	if c.Proxy != nil {
		r.Deny = slices.Clone(c.Proxy.Deny)
	}
	return r
}

// ProxyArgs are docker's arguments that run the container's egress sidecar: a
// detached run of the sidecar's image, whose entrypoint is the proxy program
// mounted at proxyBinaryPath, with the rules file in rulesDir (a host
// directory, mounted read-only at proxyRulesDir) and the proxy listening on
// every address of its network at ProxyPort. It is named ProxyName, labelled
// as the container is (the lifecycle adds the owner label to Labels first),
// and hardened and limited like the container, with a smaller memory limit and
// process limit, since it only relays. It refuses a configuration Validate
// refuses, one that is not network allow, and a rulesDir that is not absolute
// or has docker's separators in it.
func (c Config) ProxyArgs(rulesDir string) ([]string, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if c.Network.Mode != NetworkAllow {
		return nil, fmt.Errorf("container: a proxy is for network allow, and this network is %q", c.Network.Mode)
	}
	bin, err := c.Proxy.binary()
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(rulesDir) || !dockerSafe(rulesDir) {
		return nil, fmt.Errorf("container: the proxy's rules directory %q is not an absolute host path without ':', ',' or quotes", rulesDir)
	}
	image := c.Proxy.Image
	if image == "" {
		image = c.Image
	}
	args := []string{"run", "-d", "--init", "--name", c.ProxyName(), "--label", label + "=1", "--label", label + ".proxy=" + c.Name}
	for _, k := range slices.Sorted(maps.Keys(c.Labels)) {
		args = append(args, "--label", k+"="+c.Labels[k])
	}
	args = append(args,
		// The sidecar runs under runc, not the container's sandbox: gVisor's
		// DNS fails on a user-defined network, and the egress network is one.
		"--runtime", "runc",
		"--user", c.User,
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--read-only",
		"--log-driver", "none",
		"--memory", "134217728", "--memory-swap", "134217728",
		"--pids-limit", "64",
		"--network", EgressNetwork,
		"--mount", "type=bind,src="+bin+",dst="+proxyBinaryPath+",readonly",
		"--mount", "type=bind,src="+rulesDir+",dst="+proxyRulesDir+",readonly",
		"--entrypoint", proxyBinaryPath,
		image,
	)
	args = append(args, c.Proxy.Args...)
	return append(args,
		"--listen", "0.0.0.0:"+ProxyPort,
		"--rules", path.Join(proxyRulesDir, proxyRulesFile),
	), nil
}

// NetworkCreateArgs are docker's arguments that make the container's internal
// network: an internal network, with no route out of its own, labelled as the
// containers are and with the owner's label. Its gateway mode is isolated,
// which keeps the network from reaching this machine's services through its
// gateway: measured, a plain --internal network reached host services under
// runc and runsc. It needs Docker 28 or newer, which the lifecycle checks.
func (c Config) NetworkCreateArgs(owner string) []string {
	return []string{
		"network", "create", "--internal", "--ipv6=false",
		"-o", "com.docker.network.bridge.gateway_mode_ipv4=isolated",
		"--label", label + "=1",
		"--label", OwnerLabel + "=" + owner,
		c.NetworkName(),
	}
}

// EgressCreateArgs are docker's arguments that make EgressNetwork, the shared
// network the sidecars reach out on: an ordinary bridge with container-to-
// container traffic off, so a sidecar cannot reach another's proxy, labelled as
// the containers are. Unlike NetworkCreateArgs it has no owner, as no one
// container owns it.
func EgressCreateArgs() []string {
	return []string{"network", "create", "-o", enableICC + "=false", "--label", label + "=1", EgressNetwork}
}

// checkVia is the refusal RunArgsVia and OneShotArgsVia share: the
// configuration must be valid and an allow network, and proxyAddr, the address
// the sidecar listens on, must be a valid address with a port.
func (c Config) checkVia(proxyAddr netip.AddrPort) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if c.Network.Mode != NetworkAllow {
		return fmt.Errorf("container: a proxy address is for network allow, and this network is %q", c.Network.Mode)
	}
	if !proxyAddr.IsValid() || proxyAddr.Port() == 0 {
		return errors.New("container: a network allow needs the proxy's address, an address with a port")
	}
	return nil
}

// proxyEnv is the variables an allow container is given, each set to the
// proxy at addr: the proxy variables in both cases, the local addresses
// bypass it, and Node.js reads them. Their names are proxyEnvName's.
func proxyEnv(addr netip.AddrPort, services ...string) []string {
	noProxy := strings.Join(append([]string{"localhost", "127.0.0.1"}, services...), ",")
	proxy := "http://" + addr.String()
	return []string{
		"HTTP_PROXY=" + proxy,
		"HTTPS_PROXY=" + proxy,
		"http_proxy=" + proxy,
		"https_proxy=" + proxy,
		"NO_PROXY=" + noProxy,
		"no_proxy=" + noProxy,
		"NODE_USE_ENV_PROXY=1",
	}
}

// validate reports every way p cannot be the container's sidecar: a binary
// that is not an absolute path to a regular file with no docker separators in
// its resolved path, an argument that is empty or sets a flag the sidecar
// sets, an image that is not a reference, and a deny prefix that is not valid.
// It returns nil for a valid sidecar, and reports all the problems it finds.
func (p ProxySidecar) validate() error {
	var errs []error
	if _, err := p.binary(); err != nil {
		errs = append(errs, err)
	}
	for i, a := range p.Args {
		switch {
		case a == "":
			errs = append(errs, fmt.Errorf("container: proxy argument %d is empty", i))
		case strings.HasPrefix(a, "--listen"), strings.HasPrefix(a, "--rules"), strings.HasPrefix(a, "--check"):
			errs = append(errs, fmt.Errorf("container: proxy argument %q: the sidecar sets --listen, --rules and --check itself", a))
		}
	}
	if p.Image != "" {
		if err := checkImage(p.Image); err != nil {
			errs = append(errs, err)
		}
	}
	if err := validRules(ProxyRules{Deny: p.Deny}); err != nil {
		errs = append(errs, fmt.Errorf("container: proxy %w", err))
	}
	return errors.Join(errs...)
}

// binary is the sidecar's program as docker mounts it: Binary with every
// symbolic link followed, which is the path mounted. It refuses a Binary that
// is not absolute, that does not exist, whose resolved path has docker's
// separators, or that is not a regular file. A program outside the home
// directory and its parents is not refused here, as a bind mount's source is,
// since the program is the caller's own and is mounted read-only.
func (p ProxySidecar) binary() (string, error) {
	if !filepath.IsAbs(p.Binary) {
		return "", fmt.Errorf("container: proxy binary %q is not an absolute path", p.Binary)
	}
	resolved, err := filepath.EvalSymlinks(p.Binary)
	if err != nil {
		return "", fmt.Errorf("container: proxy binary %q does not exist or cannot be followed: %w", p.Binary, err)
	}
	if !dockerSafe(resolved) {
		return "", fmt.Errorf("container: proxy binary %q resolves to %q, which has ':', ',' or quotes", p.Binary, resolved)
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("container: proxy binary %q: %w", p.Binary, err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("container: proxy binary %q is not a regular file", p.Binary)
	}
	return resolved, nil
}
