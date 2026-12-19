package checkout

// Services beside a place: a request's compose services, checked against the maker's caps,
// started on a network of the place's own before its container is made, held in a
// registry keyed by place id, and ended with the place. The container package makes and
// ends them (container.StartServices); this file is the maker's side: what is allowed,
// what is recorded, and the agentworkspace.ServiceRunner calls.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// DefaultMaxHeldServices is how many services one maker holds across its places, unless
// ServiceOptions.MaxHeld says otherwise.
const DefaultMaxHeldServices = 16

// ServiceOptions are what a maker allows of the services a request names.
type ServiceOptions struct {
	// Caps bound a request's services. A zero numeric part (no MaxServices, MaxLimits or
	// MaxTotal) takes agentworkspace.DefaultServiceCaps(); Images and AnyImage are always
	// taken as given, so no image is allowed unless listed (fail closed).
	Caps agentworkspace.ServiceCaps
	// ReadyWithin bounds the wait for every service to be ready. Default: 120 seconds.
	ReadyWithin time.Duration
	// VolumeBytes is the size of a service's named volume and of each of its memory-backed
	// directories. Default: container.DefaultServiceVolumeBytes.
	VolumeBytes int64
	// MaxHeld is the most services this maker holds across its places. Default:
	// DefaultMaxHeldServices.
	MaxHeld int
}

// ManifestServices is what a place records of its services, so a restart or a reset, and
// a new maker over the same state directory, use the same images: the services as the
// request gave them, each image's content id and declared volumes at make, and the labels
// the services carry.
type ManifestServices struct {
	Services     []agentworkspace.Service `json:"services"`
	ImageIDs     map[string]string        `json:"image_ids"`
	ImageVolumes map[string][]string      `json:"image_volumes,omitempty"`
	Labels       map[string]string        `json:"labels,omitempty"`
	// Starts counts the times each service was started: written at make, restart and
	// reset, so a second maker reports the same counts.
	Starts map[string]int `json:"starts,omitempty"`
}

// The docker maker serves its places' services.
var _ agentworkspace.ServiceRunner = (*DockerMaker)(nil)

// serviceCaps is the caps in force: the given ones, with the defaults for a numeric part
// left zero.
func serviceCaps(c agentworkspace.ServiceCaps) agentworkspace.ServiceCaps {
	if c.MaxServices == 0 && c.MaxLimits == (agentworkspace.MakeLimits{}) && c.MaxTotal == (agentworkspace.MakeLimits{}) {
		d := agentworkspace.DefaultServiceCaps()
		d.Images, d.AnyImage = slices.Clone(c.Images), c.AnyImage
		return d
	}
	return c
}

// servicePlan is the services of one Make, checked and recorded, before anything is made.
type servicePlan struct {
	rec ManifestServices
	n   int
}

// prepareServices checks the request's services and reads their images, or returns nil for
// a request that names none. It reserves the services against MaxHeld; the caller releases
// the reservation (releaseServices) when the Make fails, and the end of the place does.
func (m *DockerMaker) prepareServices(ctx context.Context, req agentworkspace.MakeRequest) (*servicePlan, error) {
	if len(req.Services) == 0 {
		return nil, nil
	}
	if req.Persistent {
		return nil, errors.New("checkout: the request is refused: a persistent place cannot have services yet")
	}
	if err := agentworkspace.ValidateServices(req.Services, serviceCaps(m.o.Services.Caps)); err != nil {
		return nil, fmt.Errorf("checkout: the request is refused: %w", err)
	}
	rec := ManifestServices{
		Services: slices.Clone(req.Services),
		ImageIDs: map[string]string{}, ImageVolumes: map[string][]string{},
		Labels: maps.Clone(req.Labels),
	}
	for _, s := range req.Services {
		id, err := container.ImageDigest(ctx, m.o.Docker, s.Image)
		if err != nil {
			return nil, fmt.Errorf("checkout: service %s: the image %s is not on this machine, and a maker never pulls: pull it first (%w)", s.Name, s.Image, err)
		}
		vols, err := container.ImageVolumes(ctx, m.o.Docker, id)
		if err != nil {
			return nil, fmt.Errorf("checkout: service %s: the image %s: %w", s.Name, s.Image, err)
		}
		rec.ImageIDs[s.Name] = id
		if len(vols) > 0 {
			rec.ImageVolumes[s.Name] = vols
		}
	}
	return m.reserveServices(rec, "the request")
}

// reserveServices counts the services of rec against MaxHeld, or refuses with the reason;
// what is the subject of the message ("the request", "the derived place").
func (m *DockerMaker) reserveServices(rec ManifestServices, what string) (*servicePlan, error) {
	n := len(rec.Services)
	m.mu.Lock()
	defer m.mu.Unlock()
	if max := m.o.Services.MaxHeld; m.svcHeld+n > max {
		return nil, fmt.Errorf("checkout: the request is refused: this maker holds %d services and is allowed %d, and %s names %d", m.svcHeld, max, what, n)
	}
	m.svcHeld += n
	return &servicePlan{rec: rec, n: n}, nil
}

// freshServices is the plan for a place that gets its own instances of the services
// recorded in src: the same services, image ids and image volumes, with no starts counted
// and the labels the derived place's request gives. It reserves them against MaxHeld. It
// is nil when src has none or the request wants none.
func (m *DockerMaker) freshServices(src Manifest, labels map[string]string, without bool) (*servicePlan, error) {
	if src.Services == nil || without {
		return nil, nil
	}
	rec := ManifestServices{
		Services:     slices.Clone(src.Services.Services),
		ImageIDs:     maps.Clone(src.Services.ImageIDs),
		ImageVolumes: maps.Clone(src.Services.ImageVolumes),
		Labels:       maps.Clone(labels),
	}
	return m.reserveServices(rec, "the derived place")
}

// releaseServices gives back a plan's reservation, for a Make that failed.
func (m *DockerMaker) releaseServices(p *servicePlan) {
	if p == nil {
		return
	}
	m.mu.Lock()
	m.svcHeld -= p.n
	m.mu.Unlock()
}

// manifest is the record the manifest keeps, or nil without services.
func (p *servicePlan) manifest() *ManifestServices {
	if p == nil {
		return nil
	}
	rec := p.rec
	return &rec
}

// names are the services' names, which the place reaches them by.
func (p *servicePlan) names() []string {
	if p == nil {
		return nil
	}
	out := make([]string, len(p.rec.Services))
	for i, s := range p.rec.Services {
		out[i] = s.Name
	}
	return out
}

// envConfig is the environment's configuration for the place named name.
func (m *DockerMaker) serviceEnvConfig(name, id string, rec ManifestServices, rt agentworkspace.Runtime) container.ServiceEnvConfig {
	crt, crtName := containerRuntime(rt)
	caps := serviceCaps(m.o.Services.Caps)
	labels := maps.Clone(rec.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	labels[checkoutLabel] = id
	return container.ServiceEnvConfig{
		Place: name, Services: rec.Services, ImageIDs: rec.ImageIDs, ImageVolumes: rec.ImageVolumes,
		Runtime: crt, RuntimeName: crtName,
		Default:     container.Limits{CPUs: caps.Default.CPUs, MemoryBytes: caps.Default.MemoryBytes, PIDs: int64(caps.Default.PIDs)},
		VolumeBytes: m.o.Services.VolumeBytes, ReadyWithin: m.o.Services.ReadyWithin, Labels: labels,
		Starts: maps.Clone(rec.Starts),
	}
}

// startServices starts the plan's services for the place st, records the environment in
// st (so a failed Make ends it) and the registry, and returns the services' status for the
// statement. It runs before the place's container is made.
func (m *DockerMaker) startServices(ctx context.Context, st *makeState, p *servicePlan, rt agentworkspace.Runtime) ([]agentworkspace.PlaceService, error) {
	return m.startServicesOn(ctx, st, p, rt, false)
}

// startServicesOn is startServices; reuse says the place's network exists from before
// (a place that rested), and is kept. Once the services are registered the registry holds
// what the plan reserved, and the plan's release gives back nothing more.
func (m *DockerMaker) startServicesOn(ctx context.Context, st *makeState, p *servicePlan, rt agentworkspace.Runtime, reuse bool) ([]agentworkspace.PlaceService, error) {
	if p == nil {
		return nil, nil
	}
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return nil, err
	}
	cfg := m.serviceEnvConfig(st.name, st.id, p.rec, rt)
	cfg.ReuseNetwork = reuse
	env, err := container.StartServices(ctx, cfg, container.WithDocker(m.o.Docker), container.WithLockDir(lockDir))
	if err != nil {
		return nil, fmt.Errorf("checkout: the services: %w", err)
	}
	st.services = env
	if err := UpdateManifest(st.dir, func(mf *Manifest) {
		if mf.Services != nil {
			mf.Services.Starts = env.Starts()
		}
	}); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.svc == nil {
		m.svc = map[string]*container.ServiceEnv{}
	}
	m.svc[st.id] = env
	p.n = 0 // the registry holds the reservation now
	m.mu.Unlock()
	status, err := env.Status(ctx)
	if err != nil {
		return nil, fmt.Errorf("checkout: the services: %w", err)
	}
	out := make([]agentworkspace.PlaceService, len(status))
	for i, s := range status {
		out[i] = agentworkspace.PlaceService{Name: s.Name, Expose: s.Expose, State: s.State}
	}
	return out, nil
}

// closeServices ends the services of a failed Make, and forgets them.
func (m *DockerMaker) closeServices(ctx context.Context, st *makeState) error {
	if st.services == nil {
		return nil
	}
	err := st.services.Close(ctx)
	m.dropServices(st.id)
	return err
}

// dropServices forgets the registry entry of the place id, once it has ended, and gives
// back what it held of MaxHeld.
func (m *DockerMaker) dropServices(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dropServicesLocked(id)
}

// dropServicesLocked is dropServices with mu held.
func (m *DockerMaker) dropServicesLocked(id string) {
	if env := m.svc[id]; env != nil {
		m.svcHeld -= len(env.Names())
		delete(m.svc, id)
	}
}

// removeServicesOf removes a place's services by label when its manifest records some and
// its container was removed another way, which would not have taken them with it.
func (m *DockerMaker) removeServicesOf(ctx context.Context, id string, mf Manifest) error {
	if mf.Services == nil {
		return nil
	}
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return err
	}
	rerr := container.RemoveServices(context.WithoutCancel(ctx), mf.ContainerName, container.WithDocker(m.o.Docker), container.WithLockDir(lockDir))
	m.dropServices(id)
	return rerr
}

// serviceEnv is the environment of place id: the registry's, or one re-attached from the
// place's record. ErrNoService for an unknown place or one with no services.
func (m *DockerMaker) serviceEnv(id string) (*container.ServiceEnv, error) {
	m.mu.Lock()
	env := m.svc[id]
	m.mu.Unlock()
	if env != nil {
		return env, nil
	}
	if !placeIDPattern.MatchString(id) {
		return nil, agentworkspace.ErrNoService
	}
	dir, err := m.placeDir(id)
	if err != nil {
		return nil, err
	}
	mf, err := ReadManifest(dir)
	if err != nil || mf.Services == nil || mf.Ended || mf.Abandoned || !mf.RestingSince.IsZero() {
		return nil, agentworkspace.ErrNoService
	}
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return nil, err
	}
	env, err = container.AttachServices(m.serviceEnvConfig(mf.ContainerName, id, *mf.Services, mf.Runtime), container.WithDocker(m.o.Docker), container.WithLockDir(lockDir))
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if have := m.svc[id]; have != nil {
		return have, nil
	}
	if m.svc == nil {
		m.svc = map[string]*container.ServiceEnv{}
	}
	m.svc[id] = env
	m.svcHeld += len(env.Names())
	return env, nil
}

// Services lists the services of the place id.
func (m *DockerMaker) Services(ctx context.Context, id string) ([]agentworkspace.ServiceStatus, error) {
	env, err := m.serviceEnv(id)
	if err != nil {
		return nil, err
	}
	return env.Status(ctx)
}

// ServiceLogs reads the output of a service of the place id.
func (m *DockerMaker) ServiceLogs(ctx context.Context, id, name string, opts agentworkspace.ServiceLogOptions) (agentworkspace.ServiceLog, error) {
	env, err := m.serviceEnv(id)
	if err != nil {
		return agentworkspace.ServiceLog{}, err
	}
	return env.Logs(ctx, name, opts)
}

// RestartService restarts a service of the place id.
func (m *DockerMaker) RestartService(ctx context.Context, id, name string) (agentworkspace.ServiceStatus, error) {
	env, err := m.serviceEnv(id)
	if err != nil {
		return agentworkspace.ServiceStatus{}, err
	}
	status, err := env.Restart(ctx, name)
	return status, errors.Join(err, m.recordStarts(id, env))
}

// ResetService removes a service's container and its own volumes and starts it again.
func (m *DockerMaker) ResetService(ctx context.Context, id, name string) (agentworkspace.ServiceStatus, error) {
	env, err := m.serviceEnv(id)
	if err != nil {
		return agentworkspace.ServiceStatus{}, err
	}
	status, err := env.Reset(ctx, name)
	return status, errors.Join(err, m.recordStarts(id, env))
}

// recordStarts writes the starts counted so far into the place's manifest. A place that
// has ended has none to write.
func (m *DockerMaker) recordStarts(id string, env *container.ServiceEnv) error {
	dir, err := m.placeDir(id)
	if err != nil {
		return err
	}
	err = UpdateManifest(dir, func(mf *Manifest) {
		if mf.Services != nil {
			mf.Services.Starts = env.Starts()
		}
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// restServicesOf ends the services of a derived place that rests: their containers and
// volumes go, the network stays for the place's stopped container, and what they held of
// MaxHeld is given back. What a service wrote does not survive a rest.
func (m *DockerMaker) restServicesOf(ctx context.Context, id string, mf Manifest) error {
	if mf.Services == nil {
		return nil
	}
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return err
	}
	if err := container.RestServices(ctx, mf.ContainerName, container.WithDocker(m.o.Docker), container.WithLockDir(lockDir)); err != nil {
		return err
	}
	m.dropServices(id)
	return nil
}

// runServices is the plan for the services a run names: those of the place whose
// manifest is src, with the services they depend on, as fresh instances (no starts
// counted). Nil when the plan names none. It refuses a name that is not one of the place's,
// and a place with none, and counts the services against MaxHeld.
func (m *DockerMaker) runServices(src Manifest, names []string) (*servicePlan, error) {
	if len(names) == 0 {
		return nil, nil
	}
	if src.Services == nil {
		return nil, fmt.Errorf("checkout: the plan is refused: it names services (%s) and the place has none", strings.Join(names, ", "))
	}
	byName := map[string]agentworkspace.Service{}
	for _, s := range src.Services.Services {
		byName[s.Name] = s
	}
	need := map[string]bool{}
	var add func(n string)
	add = func(n string) {
		if need[n] {
			return
		}
		need[n] = true
		for _, d := range byName[n].DependsOn {
			add(d.Name)
		}
	}
	for _, n := range names {
		if _, ok := byName[n]; !ok {
			return nil, fmt.Errorf("checkout: the plan is refused: %q is not a service of the place", n)
		}
		add(n)
	}
	rec := ManifestServices{ImageIDs: map[string]string{}, ImageVolumes: map[string][]string{}}
	for _, s := range src.Services.Services { // the place's order, so a start order is reproducible
		if !need[s.Name] {
			continue
		}
		rec.Services = append(rec.Services, s)
		rec.ImageIDs[s.Name] = src.Services.ImageIDs[s.Name]
		if v := src.Services.ImageVolumes[s.Name]; len(v) > 0 {
			rec.ImageVolumes[s.Name] = v
		}
	}
	return m.reserveServices(rec, "the plan")
}

// runServicesName is the name the services of the run rp are made under: their network,
// containers and volumes carry it, and the run's steps join its network. It holds neither
// "-svc" nor "-vol-" apart from what the services add.
func runServicesName(rp *runPlace) string { return placePrefix + rp.id + "-r" }

// startRunServices starts the run's services on a network of their own, before the run
// step. The caller ends them with the returned environment's Close. They are not in the
// registry the ServiceRunner reads, and the place's own services are not touched.
func (m *DockerMaker) startRunServices(ctx context.Context, rp *runPlace) (*container.ServiceEnv, error) {
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return nil, err
	}
	cfg := m.serviceEnvConfig(runServicesName(rp), rp.id, rp.svc.rec, rp.src.Runtime)
	env, err := container.StartServices(ctx, cfg, container.WithDocker(m.o.Docker), container.WithLockDir(lockDir))
	if err != nil {
		return nil, fmt.Errorf("checkout: the run's services: %w", err)
	}
	return env, nil
}
