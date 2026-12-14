package container

// This file is a network allow container's egress: the sidecar that runs the
// egress proxy, the container's internal network the sidecar is joined to, the
// shared network the sidecar reaches out on, and the rules directory the
// sidecar reads. startEgress makes them in order, and stop removes what it
// made. New and Run start one egress per allow container and end it with the
// container. The docker command lines are network.go's.
//
// A box's egress can outlive the box's own process: a crashed New or Run leaves
// it. So the lifecycle also finds it by name and label. startEgress clears a
// stale one of its own under the box's lock (clearLeftovers), Remove and Sweep
// end what a box left (stopEgressOf), and Sweep ends an egress whose box has no
// container left (sweepEgress). A sidecar is found by its label, the box's name
// as its value, and never by its name.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// proxyLabel is the label key a sidecar carries, with the name of the box it
// serves as its value (ProxyArgs sets it).
const proxyLabel = label + ".proxy"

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

// hostAddresses is the docker host's own addresses, which every sidecar's rules
// deny (writeRules). A test replaces it.
var hostAddresses = HostAddresses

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
// answers its check. It runs under the container's lock. In order: the docker
// engine must be Docker 28 or newer; a stale sidecar and network of the name
// that this owner made are cleared, and another owner's or an unlabelled one
// is refused (clearLeftovers); the shared egress network must exist with its
// containers apart (ensureEgressNetwork); the internal network is made and must
// report an isolated gateway; the rules are written, denying the docker host's
// own addresses whatever the configuration's Deny names; the sidecar runs and joins the
// internal network; its address is read; and its proxy answers. Whatever it
// made is removed again when a step fails, and a failed cleanup is joined into
// the error with errEgressKept.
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
	if err := e.clearLeftovers(ctx); err != nil {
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

// ensureEgressNetwork makes sure the shared egress network exists and keeps its
// containers apart, with container-to-container traffic off (enableICC). A
// network that is there without that is replaced (replaceEgressNetwork), and a
// network that is made is read back. Another process may make the network
// first, which is fine, as long as it is apart.
func (e *egress) ensureEgressNetwork(ctx context.Context) error {
	found, apart, err := egressNetworkApart(ctx, e.d)
	if err != nil {
		return err
	}
	if apart {
		return nil
	}
	if found {
		if err := e.replaceEgressNetwork(ctx); err != nil {
			return err
		}
	}
	if _, err := dockerOutput(ctx, e.d, EgressCreateArgs(), nil); err != nil && !strings.Contains(err.Error(), "already exists") {
		return fmt.Errorf("container: making the egress network: %w", err)
	}
	if _, apart, err = egressNetworkApart(ctx, e.d); err != nil {
		return err
	}
	if !apart {
		return fmt.Errorf("container: docker did not turn off container-to-container traffic on %s (its %s option is not false)", EgressNetwork, enableICC)
	}
	return nil
}

// egressNetworkApart reports whether the egress network exists (found), and
// whether its container-to-container traffic is off (apart). A missing network
// is neither.
func egressNetworkApart(ctx context.Context, d Docker) (found, apart bool, err error) {
	out, err := dockerOutput(ctx, d, []string{"network", "inspect", "--format", `{{index .Options "` + enableICC + `"}}`, EgressNetwork}, nil)
	switch {
	case missingNetwork(err):
		return false, false, nil
	case err != nil:
		return false, false, fmt.Errorf("container: the egress network: %w", err)
	}
	return true, strings.TrimSpace(string(out)) == "false", nil
}

// replaceEgressNetwork removes the egress network that lets its containers reach
// each other, so it can be made again. Only one this package labelled is
// removed: one no one labelled is refused, and so is one a container still
// uses (docker refuses its removal), which the person removes once no container
// uses it.
func (e *egress) replaceEgressNetwork(ctx context.Context) error {
	out, err := dockerOutput(ctx, e.d, []string{"network", "inspect", "--format", `{{index .Labels "` + label + `"}}`, EgressNetwork}, nil)
	if err != nil {
		return fmt.Errorf("container: the egress network's labels: %w", err)
	}
	if strings.TrimSpace(string(out)) != "1" {
		return fmt.Errorf("container: the egress network %s lets its containers reach each other, and it is not one this package made (it has no %s label); remove %s yourself, then run again", EgressNetwork, label, EgressNetwork)
	}
	if _, err := dockerOutput(ctx, e.d, []string{"network", "rm", EgressNetwork}, nil); err != nil && !missingNetwork(err) {
		return fmt.Errorf("container: the egress network %s lets its containers reach each other, and it cannot be remade while a container uses it; remove %s once no container uses it: %w", EgressNetwork, EgressNetwork, err)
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
	rules := e.cfg.ProxyRules()
	// The docker host's own addresses are always denied, whatever the sidecar's
	// Deny names, so a caller cannot forget them.
	host, err := hostAddresses()
	if err != nil {
		return fmt.Errorf("container: the docker host's addresses: %w", err)
	}
	rules.Deny = append(rules.Deny, host...)
	if err := WriteProxyRules(file, rules); err != nil {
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
		// owner made is removed, by its id. When that removal fails the sidecar
		// may be left, so the lock is kept for Sweep (errEgressKept).
		if rerr := removeOwnNamed(e.d, cfg.ProxyName(), e.owner); rerr != nil {
			return errors.Join(err, rerr, errEgressKept)
		}
		return err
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

// clearLeftovers clears what a crashed New or Run left under the container's
// name: a container named <name>-proxy and a network named <name>-net, when
// both carry this owner's label. The lock is held, so no live process is using
// them, and they go by id. One that another owner made, or no one labelled, is
// refused with an error naming it, and nothing is removed for the refusal: all
// the checks run before the first removal. A container at <name>-proxy that is
// this owner's but is not the sidecar of this box (its label names another box)
// is refused too.
func (e *egress) clearLeftovers(ctx context.Context) error {
	proxyName, netName := e.cfg.ProxyName(), e.cfg.NetworkName()
	proxy, err := findNamed(ctx, e.d, proxyName)
	if err != nil {
		return err
	}
	if proxy != nil {
		owner := proxy.owner
		if !proxy.labelled {
			owner = ""
		}
		if err := checkLeftover("container", proxyName, owner, e.owner); err != nil {
			return err
		}
		in, err := inspect(ctx, e.d, proxy.id)
		if err != nil && !noSuchContainer(err) {
			return err
		}
		if err == nil && in.Labels[proxyLabel] != e.cfg.Name {
			return fmt.Errorf("container: %q is a container this package made that is not the egress sidecar of %q; choose another name", proxyName, e.cfg.Name)
		}
	}
	netID, netOwner, netFound, err := findNetwork(ctx, e.d, netName)
	if err != nil {
		return err
	}
	if netFound {
		if err := checkLeftover("network", netName, netOwner, e.owner); err != nil {
			return err
		}
	}
	if proxy != nil {
		_, err := dockerOutput(ctx, e.d, []string{"rm", "-f", "-v", proxy.id}, nil)
		if err != nil && !noSuchContainer(err) {
			return fmt.Errorf("container: removing the stale egress sidecar %s: %w", proxyName, err)
		}
	}
	if netFound {
		_, err := dockerOutput(ctx, e.d, []string{"network", "rm", netID}, nil)
		if err != nil && !missingNetwork(err) {
			return fmt.Errorf("container: removing the stale network %s: %w", netName, err)
		}
	}
	return nil
}

// checkLeftover refuses a leftover under a box's name that owner did not make:
// one with no owner label ("") or another owner's. mine is this owner.
func checkLeftover(kind, name, owner, mine string) error {
	switch {
	case owner == "":
		return fmt.Errorf("container: the %s %q is one this package did not make; choose another name", kind, name)
	case owner != mine:
		return fmt.Errorf("container: the %s %q is one of another owner; choose another name", kind, name)
	}
	return nil
}

// findNetwork is the network docker lists under name: its id and its owner
// label ("" when it has none), or found false when there is none. Docker's name
// filter matches part of a name, so the names are matched exactly here.
func findNetwork(ctx context.Context, d Docker, name string) (id, owner string, found bool, err error) {
	format := `{{.ID}}` + "\t" + `{{.Name}}` + "\t" + `{{.Label "` + OwnerLabel + `"}}`
	out, err := dockerOutput(ctx, d, []string{"network", "ls", "--filter", "name=" + name, "--format", format}, nil)
	if err != nil {
		return "", "", false, fmt.Errorf("container: listing the network %s: %w", name, err)
	}
	for _, row := range rows(out) {
		f := strings.Split(row, "\t")
		if len(f) == 3 && f[1] == name {
			return f[0], f[2], true, nil
		}
	}
	return "", "", false, nil
}

// sidecar is an egress sidecar docker lists: its id, the box it serves and its
// owner label ("" when it has none).
type sidecar struct{ id, box, owner string }

// netRow is a network docker lists: its id and its name.
type netRow struct{ id, name string }

// listSidecars is the egress sidecars docker lists, found by their label: those
// serving box, or every one when box is "". A sidecar is never found by its
// name.
func listSidecars(ctx context.Context, d Docker, box string) ([]sidecar, error) {
	filter := "label=" + proxyLabel
	if box != "" {
		filter += "=" + box
	}
	format := `{{.ID}}` + "\t" + `{{.Label "` + proxyLabel + `"}}` + "\t" + `{{.Label "` + OwnerLabel + `"}}`
	out, err := dockerOutput(ctx, d, []string{"ps", "-a", "--no-trunc", "--format", format, "--filter", filter}, nil)
	if err != nil {
		return nil, fmt.Errorf("container: listing the egress sidecars: %w", err)
	}
	var sc []sidecar
	for _, row := range rows(out) {
		f := strings.Split(row, "\t")
		if len(f) != 3 {
			return nil, fmt.Errorf("container: docker ps gave %q for the egress sidecars", row)
		}
		if f[1] == "" || (box != "" && f[1] != box) {
			continue
		}
		sc = append(sc, sidecar{id: f[0], box: f[1], owner: f[2]})
	}
	return sc, nil
}

// listOwnNetworks is the networks docker lists under owner's label, each with
// its id and name. name, when not "", narrows the list by docker's name filter,
// which matches part of a name: the caller matches the exact name.
func listOwnNetworks(ctx context.Context, d Docker, owner, name string) ([]netRow, error) {
	args := []string{"network", "ls", "--filter", "label=" + OwnerLabel + "=" + owner}
	if name != "" {
		args = append(args, "--filter", "name="+name)
	}
	args = append(args, "--format", "{{.ID}} {{.Name}}")
	out, err := dockerOutput(ctx, d, args, nil)
	if err != nil {
		return nil, fmt.Errorf("container: listing the networks: %w", err)
	}
	var nets []netRow
	for _, row := range rows(out) {
		f := strings.Fields(row)
		if len(f) != 2 {
			return nil, fmt.Errorf("container: docker network ls gave %q", row)
		}
		nets = append(nets, netRow{id: f[0], name: f[1]})
	}
	return nets, nil
}

// stopEgressOf removes the egress the box named box left under owner: its
// sidecar, found by label and removed by id when owner made it; its internal
// network, found by name under owner's label; and its rules directory under
// lockDir. The caller holds the box's lock. It runs on a context of its own
// (egressRemoveWait), so a cancelled caller still cleans up. A part docker says
// is gone counts as removed, and a directory need not be there. Every part is
// tried, and the errors are joined. It never removes the shared egress network,
// nor a container or network of another owner.
func stopEgressOf(ctx context.Context, d Docker, box, owner, lockDir string) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), egressRemoveWait)
	defer cancel()
	var errs []error
	sidecars, err := listSidecars(rctx, d, box)
	if err != nil {
		errs = append(errs, err)
	}
	for _, s := range sidecars {
		if s.owner != owner {
			continue
		}
		if _, err := dockerOutput(rctx, d, []string{"rm", "-f", "-v", s.id}, nil); err != nil && !noSuchContainer(err) {
			errs = append(errs, fmt.Errorf("container: removing the egress sidecar of %q: %w", box, err))
		}
	}
	nets, err := listOwnNetworks(rctx, d, owner, box+"-net")
	if err != nil {
		errs = append(errs, err)
	}
	for _, n := range nets {
		if n.name != box+"-net" {
			continue
		}
		if _, err := dockerOutput(rctx, d, []string{"network", "rm", n.id}, nil); err != nil && !missingNetwork(err) {
			errs = append(errs, fmt.Errorf("container: removing the network %s: %w", n.name, err))
		}
	}
	if err := os.RemoveAll(filepath.Join(lockDir, box+".proxy")); err != nil {
		errs = append(errs, fmt.Errorf("container: removing the egress rules of %q: %w", box, err))
	}
	return errors.Join(errs...)
}

// sweepEgress ends the egress that owner's boxes left with no container here:
// the sidecar (by label) or the internal network (by name and owner label) of
// a box whose name has a lock file in dir. A box in skip is left: Sweep ended
// its egress with the box. Each box is taken by sweepBoxEgress. The errors are
// returned; no box name is, as the boxes were not removed by this call.
func sweepEgress(ctx context.Context, d Docker, dir, owner string, labels map[string]string, skip []string) []error {
	sidecars, err := listSidecars(ctx, d, "")
	if err != nil {
		return []error{err}
	}
	nets, err := listOwnNetworks(ctx, d, owner, "")
	if err != nil {
		return []error{err}
	}
	ours := map[string]sidecar{}
	for _, s := range sidecars {
		if s.owner == owner {
			ours[s.box] = s
		}
	}
	boxes := map[string]bool{}
	for b := range ours {
		boxes[b] = true
	}
	for _, n := range nets {
		if b, ok := strings.CutSuffix(n.name, "-net"); ok && b != "" {
			boxes[b] = true
		}
	}
	for _, b := range skip {
		delete(boxes, b)
	}
	var errs []error
	for _, box := range slices.Sorted(maps.Keys(boxes)) {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		var sc *sidecar
		if s, ok := ours[box]; ok {
			sc = &s
		}
		if err := sweepBoxEgress(ctx, d, dir, owner, box, labels, sc); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// sweepBoxEgress ends the egress of the box named box, when its lock in dir is
// free and no container of its name is left. sc is the box's sidecar, or nil.
// A sidecar that does not carry labels leaves the box alone (its network too);
// a network carries no labels, so a box with only a network is swept. A one-
// shot run's lock file goes with its egress, as a sweep of its container does.
func sweepBoxEgress(ctx context.Context, d Docker, dir, owner, box string, labels map[string]string, sc *sidecar) (err error) {
	f, err := tryLock(lockPath(dir, box), false)
	if errors.Is(err, ErrLocked) || (err == nil && f == nil) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock(f)) }()
	cur, err := findNamed(ctx, d, box)
	if err != nil || cur != nil {
		return err
	}
	if sc != nil {
		in, ierr := inspect(ctx, d, sc.id)
		switch {
		case noSuchContainer(ierr):
			// The sidecar is gone; its network is still swept.
		case ierr != nil:
			return ierr
		case !carries(in.Labels, labels):
			return nil
		}
	}
	if err := stopEgressOf(ctx, d, box, owner, dir); err != nil {
		return err
	}
	if strings.HasPrefix(box, runPrefix) {
		if rerr := os.Remove(lockPath(dir, box)); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return fmt.Errorf("container: removing the lock of %q: %w", box, rerr)
		}
	}
	return nil
}
