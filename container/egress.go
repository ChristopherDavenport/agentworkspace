package container

// This file is a network allow container's egress: the sidecar that runs the
// egress proxy, the container's internal network the sidecar is joined to, the
// shared network the sidecar reaches out on, and the rules directory the
// sidecar reads. startEgress makes them in order, and stop removes what it
// made. New and Run start one egress per allow container and end it with the
// container. The docker command lines are network.go's.

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// minEngine is the oldest docker engine whose isolated gateway mode the
// container's internal network needs (see NetworkCreateArgs).
const minEngine = 28

// egressRemoveWait bounds the removal of an egress's parts, which runs on a
// context of its own, so a cancelled caller still cleans up.
const egressRemoveWait = 10 * time.Second

// errEgressKept is joined into a startEgress error whose cleanup failed: the
// sidecar or its network may be left, so a one-shot run keeps its lock file
// for Sweep.
var errEgressKept = errors.New("container: the egress sidecar's parts were not all removed")

// anyProxyAddr stands in for the sidecar's address where only the arguments
// of an allow run are checked, before the sidecar runs.
var anyProxyAddr = netip.MustParseAddrPort("0.0.0.0:" + ProxyPort)

// egress is one container's egress: its sidecar, joined to the container's
// internal network, and the rules directory the sidecar reads.
type egress struct {
	d        Docker
	cfg      Config // the container's configuration, with Network.Mode allow
	owner    string
	rulesDir string         // <lock dir>/<cfg.Name>.proxy, on the host
	addr     netip.AddrPort // the sidecar's address on the internal network

	// proxyMade and netMade say what this egress made, so stop removes only
	// those: a name another container holds is never touched.
	proxyMade, netMade bool
}

// startEgress makes the egress of the allow container cfg describes, owned by
// owner, its rules under lockDir, and reports whether the sidecar runs and
// answers its check. In order: the docker engine must be Docker 28 or newer;
// the shared egress network must exist (made once, never removed); the
// internal network is made and must report an isolated gateway; the rules are
// written; the sidecar runs and joins the internal network; its address is
// read; and its proxy answers. Whatever it made is removed again when a step
// fails, and a failed cleanup is joined into the error with errEgressKept.
func startEgress(ctx context.Context, d Docker, cfg Config, owner, lockDir string) (*egress, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	e := &egress{d: d, cfg: cfg, owner: owner, rulesDir: filepath.Join(lockDir, cfg.Name+".proxy")}
	if err := e.start(ctx); err != nil {
		if serr := e.stop(); serr != nil {
			return nil, errors.Join(err, serr, errEgressKept)
		}
		return nil, err
	}
	return e, nil
}

// start is startEgress' steps after the configuration is checked.
func (e *egress) start(ctx context.Context) error {
	if err := checkEngine(ctx, e.d); err != nil {
		return err
	}
	if err := e.ensureEgressNetwork(ctx); err != nil {
		return err
	}
	if err := e.makeNetwork(ctx); err != nil {
		return err
	}
	if err := e.writeRules(); err != nil {
		return err
	}
	if err := e.runSidecar(ctx); err != nil {
		return err
	}
	if err := e.findAddress(ctx); err != nil {
		return err
	}
	return e.checkSidecar(ctx)
}

// stop removes the sidecar, then the internal network, then the rules
// directory, each only when this egress made it. It runs on a context of its
// own (egressRemoveWait), so a cancelled caller still cleans up. A container
// or network already gone counts as removed, and the directory need not be
// there. Every part is tried, and the errors are joined. A part that was
// removed is not tried again, so a stop that failed can be run again.
// The egress network is shared and is never removed. A nil egress does
// nothing.
func (e *egress) stop() error {
	if e == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), egressRemoveWait)
	defer cancel()
	var errs []error
	if e.proxyMade {
		_, err := dockerOutput(ctx, e.d, []string{"rm", "-f", "-v", e.cfg.ProxyName()}, nil)
		if err != nil && !noSuchContainer(err) {
			errs = append(errs, fmt.Errorf("container: removing the egress sidecar %s: %w", e.cfg.ProxyName(), err))
		} else {
			e.proxyMade = false
		}
	}
	if e.netMade {
		_, err := dockerOutput(ctx, e.d, []string{"network", "rm", e.cfg.NetworkName()}, nil)
		if err != nil && !missingNetwork(err) {
			errs = append(errs, fmt.Errorf("container: removing the network %s: %w", e.cfg.NetworkName(), err))
		} else {
			e.netMade = false
		}
	}
	if err := os.RemoveAll(e.rulesDir); err != nil {
		errs = append(errs, fmt.Errorf("container: removing the egress rules: %w", err))
	}
	return errors.Join(errs...)
}

// checkEngine refuses a docker engine older than Docker minEngine: the
// internal network's isolated gateway needs it.
func checkEngine(ctx context.Context, d Docker) error {
	out, err := dockerOutput(ctx, d, []string{"version", "--format", "{{.Server.Version}}"}, nil)
	if err != nil {
		return fmt.Errorf("container: the docker engine's version: %w", err)
	}
	v := strings.TrimSpace(string(out))
	major, _, _ := strings.Cut(v, ".")
	n, err := strconv.Atoi(major)
	if err != nil {
		return fmt.Errorf("container: the docker engine's version %q is not a version", v)
	}
	if n < minEngine {
		return fmt.Errorf("container: the docker engine is version %s; the isolated gateway needs Docker %d or newer", v, minEngine)
	}
	return nil
}

// ensureEgressNetwork makes the shared egress network when it is missing. Another
// process may make it first, which is fine.
func (e *egress) ensureEgressNetwork(ctx context.Context) error {
	_, err := dockerOutput(ctx, e.d, []string{"network", "inspect", "--format", "{{.Name}}", EgressNetwork}, nil)
	switch {
	case err == nil:
		return nil
	case !missingNetwork(err):
		return fmt.Errorf("container: the egress network: %w", err)
	}
	_, err = dockerOutput(ctx, e.d, EgressCreateArgs(), nil)
	if err != nil && !strings.Contains(err.Error(), "already exists") {
		return fmt.Errorf("container: making the egress network: %w", err)
	}
	return nil
}

// makeNetwork makes the container's internal network and reads back that its
// gateway is isolated. A network that is not isolated is refused, and stop
// removes it.
func (e *egress) makeNetwork(ctx context.Context) error {
	cfg := e.cfg
	if _, err := dockerOutput(ctx, e.d, cfg.NetworkCreateArgs(e.owner), nil); err != nil {
		return fmt.Errorf("container: making the network %s: %w", cfg.NetworkName(), err)
	}
	e.netMade = true
	out, err := dockerOutput(ctx, e.d, []string{"network", "inspect", "--format", `{{index .Options "com.docker.network.bridge.gateway_mode_ipv4"}}`, cfg.NetworkName()}, nil)
	if err != nil {
		return fmt.Errorf("container: the gateway mode of %s: %w", cfg.NetworkName(), err)
	}
	if got := strings.TrimSpace(string(out)); got != "isolated" {
		return fmt.Errorf("container: docker did not isolate the network's gateway (its gateway mode is %q); the isolated gateway needs Docker 28 or newer", got)
	}
	return nil
}

// writeRules writes the rules file the sidecar reads, into the rules directory.
// The file is readable by the sidecar's user: it holds host names and
// addresses and no secret.
func (e *egress) writeRules() error {
	if err := os.MkdirAll(e.rulesDir, 0o755); err != nil {
		return fmt.Errorf("container: the egress rules directory: %w", err)
	}
	file := filepath.Join(e.rulesDir, proxyRulesFile)
	if err := WriteProxyRules(file, e.cfg.ProxyRules()); err != nil {
		return err
	}
	if err := os.Chmod(file, 0o644); err != nil {
		return fmt.Errorf("container: the egress rules: %w", err)
	}
	return nil
}

// runSidecar runs the sidecar, labelled with the owner, and connects it to the
// container's internal network.
func (e *egress) runSidecar(ctx context.Context) error {
	cfg := e.cfg
	labels, err := withOwner(cfg.Labels, e.owner)
	if err != nil {
		return err
	}
	run := cfg
	run.Labels = labels
	args, err := run.ProxyArgs(e.rulesDir)
	if err != nil {
		return err
	}
	if _, err := dockerOutput(ctx, e.d, args, nil); err != nil {
		// A failed run may have left a sidecar under the name. Only one this
		// owner made is removed, by its id.
		return errors.Join(err, removeOwnNamed(e.d, cfg.ProxyName(), e.owner))
	}
	e.proxyMade = true
	if _, err := dockerOutput(ctx, e.d, []string{"network", "connect", cfg.NetworkName(), cfg.ProxyName()}, nil); err != nil {
		return fmt.Errorf("container: connecting the sidecar to %s: %w", cfg.NetworkName(), err)
	}
	return nil
}

// findAddress reads the sidecar's address on the internal network, which is
// where the container reaches the proxy.
func (e *egress) findAddress(ctx context.Context) error {
	cfg := e.cfg
	format := `{{(index .NetworkSettings.Networks "` + cfg.NetworkName() + `").IPAddress}}`
	out, err := dockerOutput(ctx, e.d, []string{"inspect", "--format", format, cfg.ProxyName()}, nil)
	if err != nil {
		return fmt.Errorf("container: the sidecar's address: %w", err)
	}
	s := strings.TrimSpace(string(out))
	ip, err := netip.ParseAddr(s)
	if err != nil {
		return fmt.Errorf("container: the sidecar's address on %s is %q: %w", cfg.NetworkName(), s, err)
	}
	port, err := strconv.ParseUint(ProxyPort, 10, 16)
	if err != nil {
		return err
	}
	e.addr = netip.AddrPortFrom(ip, uint16(port))
	return nil
}

// checkSidecar asks the sidecar's proxy, inside the sidecar, whether it is up.
// ProxyMain's --check retries while the proxy starts.
func (e *egress) checkSidecar(ctx context.Context) error {
	argv := append([]string{"exec", e.cfg.ProxyName(), proxyBinaryPath}, e.cfg.Proxy.Args...)
	argv = append(argv, "--check", "127.0.0.1:"+ProxyPort)
	if _, err := dockerOutput(ctx, e.d, argv, nil); err != nil {
		return fmt.Errorf("container: the egress proxy is not up: %w", err)
	}
	return nil
}

// missingNetwork reports whether docker said the network is not there.
func missingNetwork(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "No such network") || strings.Contains(err.Error(), "not found"))
}
