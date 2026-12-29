package container

// The lifecycle of a place's services: the environment's network and volumes, the
// services' containers started in dependency order and waited for, their state, output,
// restart, and their removal. service.go has the command lines. Everything a
// service makes carries the owner's label and serviceLabel+".place" with the place's
// name, so it is found, and removed, by label and by the exact name, never by a prefix.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// servicePlaceLabel is the label every part of an environment carries, with the name of
// the place's container as its value.
const servicePlaceLabel = serviceLabel + ".place"

// serviceNetworkLabel is the label of a place container that has services, so that
// Remove, Sweep and Attach know to end them with it.
// ServiceOrphanAge is how old, by docker's created time, the services, network and volumes
// of a place with no lock file must be for SweepServices to remove them: a make that has
// started its services holds no lock until its place exists, and is not over in minutes.
//
// The window in a make, derive or reopen between StartServices and the place container's
// own lock (taken inside New) is covered by MaxServiceReadyWithin being under this age. A
// plan run's services are covered by a lock the run holds (LockServices) for as long as
// they live, since a run may last longer than this age.
const ServiceOrphanAge = 15 * time.Minute

// LockServices takes the lock a sweep honours for the services started under name, which
// the caller holds for as long as they live: a run's services have no place container to
// hold one. It fails with ErrLocked when another holder has it. The options name the lock
// directory as SweepServices does. release drops the lock and removes the lock file; it is
// safe to call more than once.
func LockServices(name string, opts ...Option) (release func(), err error) {
	if err := nameError(name); err != nil {
		return nil, err
	}
	o := newOptions(opts)
	dir, _, err := o.scope()
	if err != nil {
		return nil, err
	}
	path := lockPath(dir, name)
	f, err := tryLock(path, true)
	if err != nil {
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			// Remove the file while the lock is held, so a sweep never sees a file
			// nobody holds.
			_ = os.Remove(path)
			_ = unlock(f)
		})
	}, nil
}

// MaxServiceReadyWithin is the most ServiceEnvConfig.ReadyWithin may be: a make's wait is
// always well under ServiceOrphanAge, so the sweep never takes the services of a make that
// is still waiting.
const MaxServiceReadyWithin = 5 * time.Minute

// maxServiceObjectName bounds the name of a service's container, of the network and of a
// volume, so each is a valid DNS label for the names a place resolves.
const maxServiceObjectName = 63

const serviceNetworkLabel = serviceLabel + ".network"

// Bounds of the service lifecycle, vars so a test can shorten them.
var (
	// serviceReadyWithin is how long StartServices waits for every service to be ready.
	serviceReadyWithin = 120 * time.Second
	// servicePoll is how often a wait asks docker for a service's state.
	servicePoll = 500 * time.Millisecond
	// serviceRemoveWait bounds a removal, which runs on a context of its own.
	serviceRemoveWait = 30 * time.Second
)

const (
	// healthClip bounds the health output and the output a failed make reports.
	healthClip = 2 << 10
	// DefaultServiceLogBytes is the output a ServiceLogs read returns when it names no bound.
	DefaultServiceLogBytes = 16 << 10
	// MaxServiceLogBytes is the most a ServiceLogs read returns.
	MaxServiceLogBytes = 64 << 10
)

// ServiceEnvConfig is what an environment is made from.
type ServiceEnvConfig struct {
	// Place is the place's container name, which names the environment's parts.
	Place string
	// Services are the services, checked by the caller (workspace.ValidateServices).
	Services []workspace.Service
	// ImageIDs maps a service's name to the content id of its image, which its container is
	// made from; ImageVolumes to the paths the image declares as volumes (ImageVolumes).
	ImageIDs     map[string]string
	ImageVolumes map[string][]string
	// Runtime and RuntimeName are the place's.
	Runtime     Runtime
	RuntimeName string
	// Default are the limits of a service that names none, field by field.
	Default Limits
	// VolumeBytes is the size of a named volume and of a declared tmpfs; zero is
	// DefaultServiceVolumeBytes.
	VolumeBytes int64
	// ReadyWithin bounds the wait for every service to be ready; zero is 120 s.
	ReadyWithin time.Duration
	// Labels are labels every part carries beside this package's, such as the checkout's id.
	Labels map[string]string
	// Starts are the starts counted so far, by service, for an environment taken over from
	// another process.
	Starts map[string]int
	// ReuseNetwork says the environment's network may exist already, made by this owner
	// (RestServices left it), and is kept and used rather than removed and made again: a
	// place whose container is stopped still points at it.
	ReuseNetwork bool
}

// ServiceEnv is a running environment: the network, the volumes and the services of one
// place.
type ServiceEnv struct {
	cfg   ServiceEnvConfig
	d     Docker
	owner string

	mu     sync.Mutex
	starts map[string]int
	busy   map[string]bool // services being started or restarted
}

// ServiceNames are the names of the services, in the order given: the place's proxy
// bypass list takes them (Config.ServiceNames).
func (c ServiceEnvConfig) ServiceNames() []string {
	names := make([]string, len(c.Services))
	for i, s := range c.Services {
		names[i] = s.Name
	}
	return names
}

func (c ServiceEnvConfig) labels() map[string]string {
	l := maps.Clone(c.Labels)
	if l == nil {
		l = map[string]string{}
	}
	l[servicePlaceLabel] = c.Place
	return l
}

func (c ServiceEnvConfig) limitsOf(s workspace.Service) Limits {
	l := Limits{CPUs: s.Limits.CPUs, MemoryBytes: s.Limits.MemoryBytes, PIDs: int64(s.Limits.PIDs)}
	if l.CPUs <= 0 {
		l.CPUs = c.Default.CPUs
	}
	if l.MemoryBytes <= 0 {
		l.MemoryBytes = c.Default.MemoryBytes
	}
	if l.PIDs <= 0 {
		l.PIDs = c.Default.PIDs
	}
	return l
}

func (c ServiceEnvConfig) spec(s workspace.Service) ServiceSpec {
	return ServiceSpec{
		Place: c.Place, Service: s, ImageID: c.ImageIDs[s.Name], Runtime: c.Runtime, RuntimeName: c.RuntimeName,
		Limits: c.limitsOf(s), ImageVolumes: c.ImageVolumes[s.Name], VolumeBytes: c.VolumeBytes, Labels: c.labels(),
	}
}

func (c ServiceEnvConfig) service(name string) (workspace.Service, bool) {
	for _, s := range c.Services {
		if s.Name == name {
			return s, true
		}
	}
	return workspace.Service{}, false
}

// volumeUsers maps each named volume to the services that mount it, sorted.
func (c ServiceEnvConfig) volumeUsers() map[string][]string {
	users := map[string][]string{}
	for _, s := range c.Services {
		for _, v := range s.Volumes {
			if !slices.Contains(users[v.Name], s.Name) {
				users[v.Name] = append(users[v.Name], s.Name)
			}
		}
	}
	for _, u := range users {
		slices.Sort(u)
	}
	return users
}

func (c ServiceEnvConfig) check() error {
	if err := nameError(c.Place); err != nil {
		return err
	}
	if strings.Contains(c.Place, "-svc-") || strings.HasSuffix(c.Place, "-svc") || strings.Contains(c.Place, "-vol-") {
		return fmt.Errorf("container: the place name %q holds -svc- or -vol-, or ends in -svc, which would make its parts' names ambiguous", c.Place)
	}
	if c.ReadyWithin < 0 || c.ReadyWithin > MaxServiceReadyWithin {
		return fmt.Errorf("container: ReadyWithin %s is over %s or negative", c.ReadyWithin, MaxServiceReadyWithin)
	}
	if len(c.Services) == 0 {
		return errors.New("container: an environment needs a service")
	}
	if _, err := workspace.ServiceOrder(c.Services); err != nil {
		return err
	}
	if n := ServiceNetworkName(c.Place); len(n) > maxServiceObjectName {
		return fmt.Errorf("container: the network name %q is %d bytes, over %d: use a shorter place name", n, len(n), maxServiceObjectName)
	}
	for _, s := range c.Services {
		if n := ServiceContainerName(c.Place, s.Name); len(n) > maxServiceObjectName {
			return fmt.Errorf("container: service %s: its container name %q is %d bytes, over %d: use a shorter place or service name", s.Name, n, len(n), maxServiceObjectName)
		}
		for _, v := range s.Volumes {
			if n := ServiceVolumeName(c.Place, v.Name); len(n) > maxServiceObjectName {
				return fmt.Errorf("container: service %s: its volume name %q is %d bytes, over %d: use a shorter place or volume name", s.Name, n, len(n), maxServiceObjectName)
			}
		}
	}
	return nil
}

// StartServices makes the environment and waits until every service is ready, within
// ReadyWithin: the network, the volumes, then the services in dependency order, each after
// the services it depends on are started or healthy as it says. It takes the owner of the
// lock directory (WithLockDir). Leftovers of the same place that this owner made are
// cleared first; any of another owner's or of no one's is refused. When a step fails, or a
// service does not become ready, everything made is removed, and the error names the
// service, its state and the last 2 KiB of its output.
func StartServices(ctx context.Context, cfg ServiceEnvConfig, opts ...Option) (*ServiceEnv, error) {
	if err := cfg.check(); err != nil {
		return nil, err
	}
	o := newOptions(opts)
	_, owner, err := o.scope()
	if err != nil {
		return nil, err
	}
	e := &ServiceEnv{cfg: cfg, d: o.docker, owner: owner, starts: maps.Clone(cfg.Starts), busy: map[string]bool{}}
	if e.starts == nil {
		e.starts = map[string]int{}
	}
	if err := checkEngine(ctx, e.d); err != nil {
		return nil, err
	}
	if err := e.clearLeftovers(ctx); err != nil {
		return nil, err
	}
	if err := e.start(ctx); err != nil {
		return nil, errors.Join(err, e.Close(ctx))
	}
	return e, nil
}

// AttachServices is the environment of cfg as another process of the maker made it, with no
// docker call: its parts are found by name when a call needs them.
func AttachServices(cfg ServiceEnvConfig, opts ...Option) (*ServiceEnv, error) {
	if err := cfg.check(); err != nil {
		return nil, err
	}
	o := newOptions(opts)
	_, owner, err := o.scope()
	if err != nil {
		return nil, err
	}
	e := &ServiceEnv{cfg: cfg, d: o.docker, owner: owner, starts: maps.Clone(cfg.Starts), busy: map[string]bool{}}
	if e.starts == nil {
		e.starts = map[string]int{}
	}
	return e, nil
}

// Starts are the starts counted for each service.
func (e *ServiceEnv) Starts() map[string]int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return maps.Clone(e.starts)
}

// clearLeftovers removes what a crashed make left under this place's names, when this owner
// made it, and refuses anything else.
func (e *ServiceEnv) clearLeftovers(ctx context.Context) error {
	netName := ServiceNetworkName(e.cfg.Place)
	var ids []string
	for _, s := range e.cfg.Services {
		n, err := findNamed(ctx, e.d, ServiceContainerName(e.cfg.Place, s.Name))
		if err != nil {
			return err
		}
		if n == nil {
			continue
		}
		owner := n.owner
		if !n.labelled {
			owner = ""
		}
		if err := checkLeftover("container", ServiceContainerName(e.cfg.Place, s.Name), owner, e.owner); err != nil {
			return err
		}
		ids = append(ids, n.id)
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
	for v := range e.cfg.volumeUsers() {
		name := ServiceVolumeName(e.cfg.Place, v)
		owner, found, err := findVolume(ctx, e.d, name)
		if err != nil {
			return err
		}
		if found {
			if err := checkLeftover("volume", name, owner, e.owner); err != nil {
				return err
			}
		}
	}
	for _, id := range ids {
		if _, err := dockerOutput(ctx, e.d, []string{"rm", "-f", "-v", id}, nil); err != nil && !noSuchContainer(err) {
			return fmt.Errorf("container: removing a stale service container: %w", err)
		}
	}
	_ = netID
	if e.cfg.ReuseNetwork {
		return removeServiceVolumes(ctx, e.d, e.cfg.Place, e.owner, slices.Sorted(maps.Keys(e.cfg.volumeUsers())))
	}
	return e.removeNetworkAndVolumes(ctx)
}

// findVolume is the owner label of the volume docker lists under name.
func findVolume(ctx context.Context, d Docker, name string) (owner string, found bool, err error) {
	out, err := dockerOutput(ctx, d, []string{"volume", "ls", "--filter", "name=" + name, "--format", `{{.Name}}` + "\t" + `{{.Label "` + OwnerLabel + `"}}`}, nil)
	if err != nil {
		return "", false, fmt.Errorf("container: listing the volume %s: %w", name, err)
	}
	for _, row := range rows(out) {
		f := strings.Split(row, "\t")
		if len(f) == 2 && f[0] == name {
			return f[1], true, nil
		}
	}
	return "", false, nil
}

// start makes the network, the volumes and the services, and waits.
func (e *ServiceEnv) start(ctx context.Context) error {
	cfg := e.cfg
	netName := ServiceNetworkName(cfg.Place)
	have := false
	if cfg.ReuseNetwork {
		var nowner string
		if _, nowner, have, _ = findNetwork(ctx, e.d, netName); have && nowner != e.owner {
			return fmt.Errorf("container: the network %q is not this owner's", netName)
		}
	}
	if !have {
		if _, err := dockerOutput(ctx, e.d, ServiceNetworkCreateArgs(cfg.Place, e.owner, cfg.labels()), nil); err != nil {
			return fmt.Errorf("container: making the network %s: %w", netName, err)
		}
	}
	if err := checkClosedNetwork(ctx, e.d, netName); err != nil {
		return err
	}
	users := cfg.volumeUsers()
	for _, v := range slices.Sorted(maps.Keys(users)) {
		if _, err := dockerOutput(ctx, e.d, ServiceVolumeCreateArgs(cfg.Place, v, e.owner, cfg.VolumeBytes, users[v], cfg.labels()), nil); err != nil {
			return fmt.Errorf("container: making the volume %s: %w", v, err)
		}
	}
	levels, err := workspace.ServiceOrder(cfg.Services)
	if err != nil {
		return err
	}
	within := cfg.ReadyWithin
	if within <= 0 {
		within = serviceReadyWithin
	}
	wctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	for _, level := range levels {
		for _, name := range level {
			s, _ := cfg.service(name)
			for _, d := range s.DependsOn {
				if err := e.waitFor(wctx, d.Name, d.Condition == workspace.ServiceHealthy); err != nil {
					return fmt.Errorf("service %s: waiting for %s: %w", name, d.Name, err)
				}
			}
			if err := e.run(ctx, s); err != nil {
				return fmt.Errorf("service %s: %w", name, err)
			}
		}
	}
	for _, s := range cfg.Services {
		if err := e.waitFor(wctx, s.Name, true); err != nil {
			return err
		}
	}
	return nil
}

// checkClosedNetwork refuses the network name unless it is one networkCreateArgs makes:
// internal, its gateway isolated, with no IPv6.
func checkClosedNetwork(ctx context.Context, d Docker, name string) error {
	out, err := dockerOutput(ctx, d, []string{"network", "inspect", "--format", `{{index .Options "com.docker.network.bridge.gateway_mode_ipv4"}}`, name}, nil)
	if err != nil {
		return fmt.Errorf("container: the gateway mode of %s: %w", name, err)
	}
	if got := strings.TrimSpace(string(out)); got != "isolated" {
		return fmt.Errorf("container: docker did not isolate the network's gateway (its gateway mode is %q)", got)
	}
	out, err = dockerOutput(ctx, d, []string{"network", "inspect", "--format", `{{.Internal}} {{.EnableIPv6}}`, name}, nil)
	if err != nil {
		return fmt.Errorf("container: the kind of %s: %w", name, err)
	}
	if got := strings.TrimSpace(string(out)); got != "true false" {
		return fmt.Errorf("container: the network %s is not internal with IPv6 off (docker says internal and IPv6 are %q)", name, got)
	}
	return nil
}

// run makes and starts the service's container.
func (e *ServiceEnv) run(ctx context.Context, s workspace.Service) error {
	args, denv, err := e.cfg.spec(s).ServiceRunArgs(e.owner)
	if err != nil {
		return err
	}
	if _, err := dockerOutputEnv(ctx, e.d, denv, args, nil); err != nil {
		// A run that failed may have left its container; it goes with Close.
		return &workspace.ServiceError{Kind: workspace.ServiceNotReady, Service: s.Name, State: workspace.ServiceStateFailed,
			Err: fmt.Errorf("could not be started: %s", cleanText(err.Error()))}
	}
	e.mu.Lock()
	e.starts[s.Name]++
	e.mu.Unlock()
	return nil
}

// waitFor waits until the service is running, or, when ready is set, until it is ready
// (running, and healthy when it has a healthcheck). A service that ended or failed ends the
// wait at once. The error names the service, its state and its last output.
func (e *ServiceEnv) waitFor(ctx context.Context, name string, ready bool) error {
	for {
		st, err := e.state(ctx, name)
		if err != nil {
			return err
		}
		switch {
		case st.State == workspace.ServiceStateReady, !ready && st.State != workspace.ServiceStateEnded && st.State != workspace.ServiceStateFailed && e.running(ctx, name):
			return nil
		case st.State == workspace.ServiceStateEnded, st.State == workspace.ServiceStateFailed:
			return e.notReady(ctx, st)
		}
		select {
		case <-ctx.Done():
			if ctx.Err() == context.DeadlineExceeded {
				return e.notReady(context.WithoutCancel(ctx), st)
			}
			return ctx.Err()
		case <-time.After(servicePoll):
		}
	}
}

// running is whether the service's container runs.
func (e *ServiceEnv) running(ctx context.Context, name string) bool {
	in, err := e.inspectState(ctx, name)
	return err == nil && in.Running
}

// notReady is the error for a service that is not ready: its state, its health and the last
// 2 KiB of its output.
func (e *ServiceEnv) notReady(ctx context.Context, st workspace.ServiceStatus) error {
	msg := fmt.Sprintf("service %s is %s", st.Name, st.State)
	if st.ExitCode != nil {
		msg += fmt.Sprintf(" (exit %d)", *st.ExitCode)
	}
	if st.OutOfMemory {
		msg += " (out of memory)"
	}
	if st.Health != "" {
		msg += "; its healthcheck said: " + st.Health
	}
	var output string
	if l, err := e.Logs(context.WithoutCancel(ctx), st.Name, workspace.ServiceLogOptions{MaxBytes: healthClip}); err == nil && l.Text != "" {
		output = clipClean(l.Text, healthClip)
		msg += "; its output ends: " + l.Text
	}
	return &workspace.ServiceError{Kind: workspace.ServiceNotReady, Service: st.Name, State: st.State, Output: output, Err: errors.New(msg)}
}

// dockerState is docker's State of a container, as inspect reports it.
type dockerState struct {
	Status    string
	Running   bool
	ExitCode  int
	OOMKilled bool
	Error     string
	StartedAt string
	Health    *struct {
		Status string
		Log    []struct{ Output string }
	}
}

// inspectState reads a service container's State by its exact name, checking its labels.
func (e *ServiceEnv) inspectState(ctx context.Context, name string) (dockerState, error) {
	s, ok := e.cfg.service(name)
	if !ok {
		return dockerState{}, workspace.ErrNoService
	}
	cname := ServiceContainerName(e.cfg.Place, s.Name)
	out, err := dockerOutput(ctx, e.d, []string{"inspect", "--type", "container", "--format",
		`{{json .State}}` + "\t" + `{{index .Config.Labels "` + OwnerLabel + `"}}` + "\t" + `{{index .Config.Labels "` + serviceLabel + `"}}` + "\t" + `{{index .Config.Labels "` + servicePlaceLabel + `"}}`, cname}, nil)
	if err != nil {
		return dockerState{}, err
	}
	f := strings.Split(strings.TrimSpace(string(out)), "\t")
	if len(f) != 4 || f[1] != e.owner || f[2] != s.Name || f[3] != e.cfg.Place {
		return dockerState{}, fmt.Errorf("container: %q is not service %s of this owner's environment", cname, name)
	}
	var st dockerState
	if err := json.Unmarshal([]byte(f[0]), &st); err != nil {
		return dockerState{}, fmt.Errorf("container: the state of %s: %w", cname, err)
	}
	return st, nil
}

// state is the service's status as docker says it.
func (e *ServiceEnv) state(ctx context.Context, name string) (workspace.ServiceStatus, error) {
	s, ok := e.cfg.service(name)
	if !ok {
		return workspace.ServiceStatus{}, workspace.ErrNoService
	}
	e.mu.Lock()
	starts := e.starts[name]
	e.mu.Unlock()
	st := workspace.ServiceStatus{Name: name, Address: name, Expose: slices.Clone(s.Expose), Image: s.Image, Starts: starts}
	for _, o := range e.cfg.Services {
		if slices.ContainsFunc(o.DependsOn, func(d workspace.ServiceDependency) bool { return d.Name == name }) {
			st.Dependents = append(st.Dependents, o.Name)
		}
	}
	ds, err := e.inspectState(ctx, name)
	switch {
	case err != nil && noSuchContainer(err):
		st.State, st.Health = workspace.ServiceStateFailed, "container is gone"
		return st, nil
	case err != nil:
		return st, err
	}
	if t, perr := time.Parse(time.RFC3339Nano, ds.StartedAt); perr == nil && !t.IsZero() && t.Year() > 1 {
		st.Since = t
	}
	if ds.Health != nil && len(ds.Health.Log) > 0 {
		st.Health = clipClean(ds.Health.Log[len(ds.Health.Log)-1].Output, healthClip)
	}
	switch {
	case ds.OOMKilled:
		st.State, st.OutOfMemory = workspace.ServiceStateFailed, true
		code := ds.ExitCode
		st.ExitCode = &code
	case ds.Running:
		switch {
		case ds.Health == nil, ds.Health.Status == "healthy":
			st.State = workspace.ServiceStateReady
		case ds.Health.Status == "unhealthy":
			st.State = workspace.ServiceStateUnhealthy
		default:
			st.State = workspace.ServiceStateStarting
		}
	case ds.Status == "created" || ds.Status == "restarting":
		st.State = workspace.ServiceStateStarting
	case ds.Status == "exited" || ds.Status == "dead":
		st.State = workspace.ServiceStateEnded
		code := ds.ExitCode
		st.ExitCode = &code
	default:
		st.State = workspace.ServiceStateFailed
	}
	return st, nil
}

// Status lists every service's state, in the order the services were given.
func (e *ServiceEnv) Status(ctx context.Context) ([]workspace.ServiceStatus, error) {
	out := make([]workspace.ServiceStatus, 0, len(e.cfg.Services))
	for _, s := range e.cfg.Services {
		st, err := e.state(ctx, s.Name)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

// clipClean is s with control characters other than newline and tab replaced, cut to the
// last max bytes on a character boundary, and trimmed.
func clipClean(s string, max int) string {
	s = cleanText(s)
	if len(s) > max {
		cut := len(s) - max
		for cut < len(s) && !utf8.RuneStart(s[cut]) {
			cut++
		}
		s = "…" + s[cut:]
	}
	return strings.TrimSpace(s)
}

// cleanText replaces each control character other than newline and tab, each bidirectional
// control (U+200E, U+200F, U+202A to U+202E, U+2066 to U+2069), and each byte that is not
// UTF-8, with a "?".
func cleanText(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == utf8.RuneError, r != '\n' && r != '\t' && unicode.IsControl(r),
			r == '\u200e' || r == '\u200f', r >= '\u202a' && r <= '\u202e', r >= '\u2066' && r <= '\u2069':
			return '?'
		}
		return r
	}, s)
}

// Logs reads the service's output, standard output and error merged, with each line's time
// as the cursor: Next is the time of the last line, and Since asks for what follows it.
func (e *ServiceEnv) Logs(ctx context.Context, name string, opts workspace.ServiceLogOptions) (workspace.ServiceLog, error) {
	s, ok := e.cfg.service(name)
	if !ok {
		return workspace.ServiceLog{}, workspace.ErrNoService
	}
	// The container under the name must be this environment's service, as for a state.
	if _, err := e.inspectState(ctx, name); err != nil {
		return workspace.ServiceLog{}, err
	}
	limit := opts.MaxBytes
	if limit <= 0 {
		limit = DefaultServiceLogBytes
	}
	limit = min(limit, MaxServiceLogBytes)
	args := []string{"logs", "--timestamps"}
	if opts.Since != "" {
		t, err := time.Parse(time.RFC3339Nano, opts.Since)
		if err != nil {
			return workspace.ServiceLog{}, fmt.Errorf("container: the cursor %q is not one a read gave", opts.Since)
		}
		args = append(args, "--since", t.UTC().Format(time.RFC3339Nano))
	}
	args = append(args, ServiceContainerName(e.cfg.Place, s.Name))
	var buf tailBuffer
	buf.max = 4 * MaxServiceLogBytes
	w := &lockedWriter{w: &buf}
	exit, err := runEnv(ctx, e.d, nil, args, nil, w, w)
	switch {
	case err != nil:
		return workspace.ServiceLog{}, err
	case exit != 0:
		return workspace.ServiceLog{}, &dockerFailure{sub: "logs", exit: exit, msg: lastLines(buf.String(), 3)}
	}
	var text strings.Builder
	next := opts.Since
	for _, line := range strings.SplitAfter(buf.String(), "\n") {
		ts, rest, ok := strings.Cut(line, " ")
		if !ok {
			if line != "" && !strings.HasPrefix(line, "[") {
				text.WriteString(line)
			}
			continue
		}
		if _, perr := time.Parse(time.RFC3339Nano, ts); perr != nil {
			text.WriteString(line)
			continue
		}
		if opts.Since != "" && ts <= opts.Since {
			continue
		}
		text.WriteString(rest)
		next = ts
	}
	out := cleanText(text.String())
	log := workspace.ServiceLog{Next: next, Truncated: buf.cut}
	if len(out) > limit {
		cut := len(out) - limit
		for cut < len(out) && !utf8.RuneStart(out[cut]) {
			cut++
		}
		out, log.Truncated = out[cut:], true
	}
	log.Text = out
	return log, nil
}

// lockedWriter serialises writes: docker writes standard output and error on two
// goroutines.
type lockedWriter struct {
	mu sync.Mutex
	w  *tailBuffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	b   []byte
	max int
	cut bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = t.b[len(t.b)-t.max:]
		t.cut = true
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	s := string(t.b)
	if t.cut {
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[i+1:] // the first line may be a part of one
		}
	}
	return s
}

// claim marks the service busy, or refuses: a restart of a service that is
// starting, or that another call is restarting, is ErrServiceStarting.
func (e *ServiceEnv) claim(name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.busy[name] {
		return workspace.ErrServiceStarting
	}
	e.busy[name] = true
	return nil
}

func (e *ServiceEnv) release(name string) {
	e.mu.Lock()
	delete(e.busy, name)
	e.mu.Unlock()
}

// Restart ends the service's container and starts a new one from the recorded image id,
// empty: every directory a service writes is in memory, and docker drops an unused
// memory-backed volume's contents, so a restart in the same container would lose them
// anyway. The volumes only this service mounts are removed and made again; one that another
// service mounts too is left as it is, and is no reason to refuse. It returns once the
// service is ready again, within ReadyWithin, and counts the start. Dependents are not
// restarted. ErrServiceStarting when the service is starting.
func (e *ServiceEnv) Restart(ctx context.Context, name string) (workspace.ServiceStatus, error) {
	s, ok := e.cfg.service(name)
	if !ok {
		return workspace.ServiceStatus{}, workspace.ErrNoService
	}
	if err := e.claim(name); err != nil {
		return workspace.ServiceStatus{}, err
	}
	defer e.release(name)
	st, err := e.state(ctx, name)
	if err != nil {
		return st, err
	}
	if st.State == workspace.ServiceStateStarting {
		return st, workspace.ErrServiceStarting
	}
	users := e.cfg.volumeUsers()
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serviceRemoveWait)
	defer cancel()
	if err := e.removeContainer(rctx, s); err != nil {
		return st, err
	}
	done := map[string]bool{}
	for _, v := range s.Volumes {
		if done[v.Name] || len(users[v.Name]) > 1 {
			continue
		}
		done[v.Name] = true
		if err := removeOwnVolume(rctx, e.d, e.cfg.Place, e.owner, v.Name); err != nil {
			return st, err
		}
		if _, err := dockerOutput(rctx, e.d, ServiceVolumeCreateArgs(e.cfg.Place, v.Name, e.owner, e.cfg.VolumeBytes, users[v.Name], e.cfg.labels()), nil); err != nil {
			return st, fmt.Errorf("container: making the volume %s: %w", v.Name, err)
		}
	}
	if err := e.run(ctx, s); err != nil {
		return st, fmt.Errorf("service %s: %w", name, err)
	}
	return e.ready(ctx, name)
}

// ready waits for the service within ReadyWithin and returns its status.
func (e *ServiceEnv) ready(ctx context.Context, name string) (workspace.ServiceStatus, error) {
	within := e.cfg.ReadyWithin
	if within <= 0 {
		within = serviceReadyWithin
	}
	wctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	err := e.waitFor(wctx, name, true)
	st, serr := e.state(context.WithoutCancel(ctx), name)
	return st, errors.Join(err, serr)
}

// removeOwnVolume removes the volume of the place's environment named volume, after checking
// that it carries this owner's label and the place's, as the removal of the whole
// environment does. A volume that is not there counts as removed.
func removeOwnVolume(ctx context.Context, d Docker, place, owner, volume string) error {
	vn := ServiceVolumeName(place, volume)
	vowner, found, err := findVolume(ctx, d, vn)
	switch {
	case err != nil:
		return err
	case !found:
		return nil
	case vowner != owner:
		return fmt.Errorf("container: the volume %q is not this owner's; not removed", vn)
	}
	out, err := dockerOutput(ctx, d, []string{"volume", "ls", "-q", "--filter", "name=" + vn, "--filter", "label=" + servicePlaceLabel + "=" + place}, nil)
	if err != nil {
		return fmt.Errorf("container: listing the volume %s: %w", vn, err)
	}
	if !slices.Contains(lines(out), vn) {
		return fmt.Errorf("container: the volume %q is not of the place %s; not removed", vn, place)
	}
	if _, err := dockerOutput(ctx, d, []string{"volume", "rm", "-f", vn}, nil); err != nil && !missingVolume(err) {
		return fmt.Errorf("container: removing the volume %s: %w", volume, err)
	}
	return nil
}

func missingVolume(err error) bool {
	return err != nil && strings.Contains(err.Error(), "No such volume")
}

// removeContainer removes the service's container by its exact name, when it carries this
// owner's label and the service's.
func (e *ServiceEnv) removeContainer(ctx context.Context, s workspace.Service) error {
	return removeServiceContainer(ctx, e.d, ServiceContainerName(e.cfg.Place, s.Name), e.cfg.Place, e.owner)
}

// removeServiceContainer removes the container name by its id, after checking it is this
// owner's service container of the place.
func removeServiceContainer(ctx context.Context, d Docker, name, place, owner string) error {
	n, err := findNamed(ctx, d, name)
	if err != nil || n == nil {
		return err
	}
	if !n.labelled || n.owner != owner {
		return fmt.Errorf("container: %q is not a container of this owner's; not removed", name)
	}
	in, err := inspect(ctx, d, n.id)
	if err != nil {
		if noSuchContainer(err) {
			return nil
		}
		return err
	}
	if _, ok := in.Labels[serviceLabel]; !ok {
		return fmt.Errorf("container: %q is not a service container; not removed", name)
	}
	if in.Labels[servicePlaceLabel] != place {
		return fmt.Errorf("container: %q is not a service of the place %s; not removed", name, place)
	}
	if _, err := dockerOutput(ctx, d, []string{"rm", "-f", "-v", n.id}, nil); err != nil && !noSuchContainer(err) {
		return fmt.Errorf("container: removing %s: %w", name, err)
	}
	return nil
}

// removeNetworkAndVolumes removes the environment's network and volumes, each by exact name
// and only when it is this owner's.
func (e *ServiceEnv) removeNetworkAndVolumes(ctx context.Context) error {
	return removeServiceParts(ctx, e.d, e.cfg.Place, e.owner, slices.Sorted(maps.Keys(e.cfg.volumeUsers())))
}

func removeServiceParts(ctx context.Context, d Docker, place, owner string, volumes []string) error {
	return errors.Join(removeServiceNetwork(ctx, d, place, owner), removeServiceVolumes(ctx, d, place, owner, volumes))
}

// removeServiceNetwork removes the place's service network when it is this owner's.
func removeServiceNetwork(ctx context.Context, d Docker, place, owner string) error {
	var errs []error
	netName := ServiceNetworkName(place)
	if id, nowner, found, err := findNetwork(ctx, d, netName); err != nil {
		errs = append(errs, err)
	} else if found {
		if nowner != owner {
			errs = append(errs, fmt.Errorf("container: the network %q is not this owner's; not removed", netName))
		} else if _, err := dockerOutput(ctx, d, []string{"network", "rm", id}, nil); err != nil && !missingNetwork(err) {
			errs = append(errs, fmt.Errorf("container: removing the network %s: %w", netName, err))
		}
	}
	return errors.Join(errs...)
}

// removeServiceVolumes removes the named volumes of the place that are this owner's.
func removeServiceVolumes(ctx context.Context, d Docker, place, owner string, volumes []string) error {
	var errs []error
	for _, v := range volumes {
		vn := ServiceVolumeName(place, v)
		vowner, found, err := findVolume(ctx, d, vn)
		switch {
		case err != nil:
			errs = append(errs, err)
		case !found:
		case vowner != owner:
			errs = append(errs, fmt.Errorf("container: the volume %q is not this owner's; not removed", vn))
		default:
			if _, err := dockerOutput(ctx, d, []string{"volume", "rm", "-f", vn}, nil); err != nil && !missingVolume(err) {
				errs = append(errs, fmt.Errorf("container: removing the volume %s: %w", vn, err))
			}
		}
	}
	return errors.Join(errs...)
}

// Close removes the environment: the services' containers, then the network, then the
// volumes. It runs on a context of its own, so a cancelled caller still cleans up, and a
// part already gone counts as removed.
func (e *ServiceEnv) Close(ctx context.Context) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serviceRemoveWait)
	defer cancel()
	var errs []error
	for i := len(e.cfg.Services) - 1; i >= 0; i-- {
		if err := e.removeContainer(rctx, e.cfg.Services[i]); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...) // the network cannot go while a container uses it
	}
	return e.removeNetworkAndVolumes(rctx)
}

// serviceParts are the containers, network and volumes of the place named place that this
// owner made, found by label.
func serviceParts(ctx context.Context, d Docker, place, owner string) (containers []named, volumes []string, err error) {
	filter := "label=" + servicePlaceLabel + "=" + place
	out, err := dockerOutput(ctx, d, []string{"ps", "-a", "--no-trunc", "--filter", filter, "--filter", "label=" + OwnerLabel + "=" + owner,
		"--format", `{{.Names}}` + "\t" + `{{.ID}}` + "\t" + `{{.State}}` + "\t" + `{{.Label "` + label + `"}}` + "\t" + `{{.Label "` + OwnerLabel + `"}}`}, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("container: listing the services of %s: %w", place, err)
	}
	for _, row := range rows(out) {
		f := strings.Split(row, "\t")
		if len(f) == 5 {
			containers = append(containers, named{id: f[1], state: f[2], owner: f[4], labelled: f[3] == "1"})
		}
	}
	vout, err := dockerOutput(ctx, d, []string{"volume", "ls", "-q", "--filter", filter, "--filter", "label=" + OwnerLabel + "=" + owner}, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("container: listing the volumes of %s: %w", place, err)
	}
	prefix := place + "-vol-"
	for _, v := range lines(vout) {
		if rest, ok := strings.CutPrefix(v, prefix); ok && rest != "" {
			volumes = append(volumes, rest)
		}
	}
	return containers, volumes, nil
}

// removeServicesOf removes the services, network and volumes of the place named place that
// this owner made, found by label: the containers first. It is what Remove and Sweep of the
// place's own container call, and what a place's Close runs.
func removeServicesOf(ctx context.Context, d Docker, place, owner string) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serviceRemoveWait)
	defer cancel()
	cs, vols, err := serviceParts(rctx, d, place, owner)
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range cs {
		if _, err := dockerOutput(rctx, d, []string{"rm", "-f", "-v", c.id}, nil); err != nil && !noSuchContainer(err) {
			errs = append(errs, fmt.Errorf("container: removing a service of %s: %w", place, err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return removeServiceParts(rctx, d, place, owner, vols)
}

// SweepServices removes the services, networks and volumes whose place has no container and
// whose place's lock is free: what a crashed make or a place that ended without Close left.
// The lock rule is a place's own: a place whose lock another process holds, or whose
// container exists, is left alone. It returns the names of the places it cleared.
func SweepServices(ctx context.Context, opts ...Option) ([]string, error) {
	return sweepServices(ctx, nil, opts)
}

// sweepServices is SweepServices for the parts that carry every one of labels.
func sweepServices(ctx context.Context, labels map[string]string, opts []Option) ([]string, error) {
	o := newOptions(opts)
	var extra []string
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		extra = append(extra, "--filter", "label="+k+"="+labels[k])
	}
	dir, owner, err := o.scope()
	if err != nil {
		return nil, err
	}
	out, err := dockerOutput(ctx, o.docker, append([]string{"ps", "-a", "--filter", "label=" + serviceLabel, "--filter", "label=" + OwnerLabel + "=" + owner,
		"--format", `{{.Label "` + servicePlaceLabel + `"}}`}, extra...), nil)
	if err != nil {
		return nil, err
	}
	places := map[string]bool{}
	for _, p := range lines(out) {
		places[p] = true
	}
	nout, err := dockerOutput(ctx, o.docker, append([]string{"network", "ls", "--filter", "label=" + servicePlaceLabel, "--filter", "label=" + OwnerLabel + "=" + owner,
		"--format", `{{.Name}}`}, extra...), nil)
	if err != nil {
		return nil, err
	}
	for _, n := range lines(nout) {
		if p, ok := strings.CutSuffix(n, "-svc"); ok && p != "" {
			places[p] = true
		}
	}
	vout, err := dockerOutput(ctx, o.docker, append([]string{"volume", "ls", "-q", "--filter", "label=" + servicePlaceLabel, "--filter", "label=" + OwnerLabel + "=" + owner}, extra...), nil)
	if err != nil {
		return nil, err
	}
	for _, v := range lines(vout) {
		if p, _, ok := strings.Cut(v, "-vol-"); ok && p != "" {
			places[p] = true
		}
	}
	var cleared []string
	var errs []error
	for _, place := range slices.Sorted(maps.Keys(places)) {
		if place == "" || nameError(place) != nil {
			continue
		}
		f, err := tryLock(lockPath(dir, place), false)
		if errors.Is(err, ErrLocked) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		// A place with no lock file is not swept: its make may be under way, and the lock
		// is taken only when its container is made. Its leftovers go when a make by the
		// same name starts (clearLeftovers).
		if f == nil && !partsOlderThanOrphanAge(ctx, o, place, owner) {
			continue
		}
		cur, ferr := findNamed(ctx, o.docker, place)
		switch {
		case ferr != nil:
			errs = append(errs, ferr)
		case cur != nil:
		default:
			if rerr := removeServicesOf(ctx, o.docker, place, owner); rerr != nil {
				errs = append(errs, rerr)
			} else {
				cleared = append(cleared, place)
			}
		}
		if f != nil {
			errs = append(errs, unlock(f))
		}
	}
	return cleared, errors.Join(errs...)
}

// partsOlderThanOrphanAge reports whether every part of the place's services that docker lists is older than
// the orphan age, by its created time: the rule for a place with no lock file. A part whose
// time cannot be read counts as new.
func partsOlderThanOrphanAge(ctx context.Context, o options, place, owner string) bool {
	cs, vols, err := serviceParts(ctx, o.docker, place, owner)
	if err != nil {
		return false
	}
	created := func(args ...string) (time.Time, bool) {
		out, err := dockerOutput(ctx, o.docker, args, nil)
		if err != nil {
			return time.Time{}, noSuchContainer(err) || missingNetwork(err) || missingVolume(err)
		}
		t, err := time.Parse(time.RFC3339Nano, strings.Trim(strings.TrimSpace(string(out)), `"`))
		return t, err == nil
	}
	var ts []time.Time
	for _, c := range cs {
		t, ok := created("inspect", "--type", "container", "--format", "{{json .Created}}", c.id)
		if !ok {
			return false
		}
		if !t.IsZero() {
			ts = append(ts, t)
		}
	}
	if _, _, found, err := findNetwork(ctx, o.docker, ServiceNetworkName(place)); err == nil && found {
		t, ok := created("network", "inspect", "--format", "{{json .Created}}", ServiceNetworkName(place))
		if !ok {
			return false
		}
		if !t.IsZero() {
			ts = append(ts, t)
		}
	}
	for _, v := range vols {
		t, ok := created("volume", "inspect", "--format", "{{json .CreatedAt}}", ServiceVolumeName(place, v))
		if !ok {
			return false
		}
		if !t.IsZero() {
			ts = append(ts, t)
		}
	}
	for _, t := range ts {
		if time.Since(t) < o.orphanAge {
			return false
		}
	}
	return len(ts) > 0
}

// RemoveServices removes the services, network and volumes of the place named place that
// this owner made, found by label, whether or not the place's container exists. A part that
// is not there counts as removed. A maker calls it when it ends a place whose container it
// removed another way.
func RemoveServices(ctx context.Context, place string, opts ...Option) error {
	if err := nameError(place); err != nil {
		return err
	}
	o := newOptions(opts)
	_, owner, err := o.scope()
	if err != nil {
		return err
	}
	return removeServicesOf(ctx, o.docker, place, owner)
}

// RestServices removes the services' containers and volumes of the place named place that
// this owner made, found by label, and keeps the network: a place whose container is only
// stopped still points at it, and ServiceEnvConfig.ReuseNetwork starts the services again
// on it. A part that is not there counts as removed.
func RestServices(ctx context.Context, place string, opts ...Option) error {
	if err := nameError(place); err != nil {
		return err
	}
	o := newOptions(opts)
	_, owner, err := o.scope()
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serviceRemoveWait)
	defer cancel()
	cs, vols, err := serviceParts(rctx, o.docker, place, owner)
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range cs {
		if _, err := dockerOutput(rctx, o.docker, []string{"rm", "-f", "-v", c.id}, nil); err != nil && !noSuchContainer(err) {
			errs = append(errs, fmt.Errorf("container: removing a service of %s: %w", place, err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return removeServiceVolumes(rctx, o.docker, place, owner, vols)
}

// Names are the names of the environment's services, in the order given.
func (e *ServiceEnv) Names() []string { return e.cfg.ServiceNames() }
