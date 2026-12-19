package agentworkspace

import (
	"errors"
	"fmt"
	"math"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Service is a container that runs beside a place for as long as the place does: a
// database, a queue, a fake of something the project talks to. It is plain data. A
// reader (the compose module) makes it from a file the person wrote, a Maker is given
// it in MakeRequest.Services and decides how to run it, and nothing here names docker.
//
// A service has no network of its own to choose, no published ports, no host paths and
// no capabilities to ask for: what a Maker gives it is the Maker's. The fields are the
// ones a service may state.
type Service struct {
	// Name names the service within the environment, and is the name the place
	// reaches it by. It matches [a-z][a-z0-9-]{0,62} and is not place, box, proxy or
	// localhost.
	Name string `json:"name"`
	// Image is the image the service runs. A Maker does not pull it.
	Image string `json:"image"`
	// Command replaces the image's command. Nil is the image's.
	Command []string `json:"command,omitempty"`
	// Entrypoint replaces the image's entrypoint. Nil is the image's.
	Entrypoint []string `json:"entrypoint,omitempty"`
	// Environment is the service's environment, by name. Nothing is taken from the
	// host.
	Environment map[string]string `json:"environment,omitempty"`
	// User is the user the service runs as, name or id with an optional group. Empty
	// is the image's.
	User string `json:"user,omitempty"`
	// WorkingDir is the service's working directory, an absolute path in its
	// container. Empty is the image's.
	WorkingDir string `json:"working_dir,omitempty"`
	// Healthcheck says how the service tells that it is ready. Nil is none.
	Healthcheck *ServiceHealthcheck `json:"healthcheck,omitempty"`
	// DependsOn names the services that start before this one, and what each must be.
	DependsOn []ServiceDependency `json:"depends_on,omitempty"`
	// Tmpfs are absolute paths in the container that are memory-backed directories.
	Tmpfs []string `json:"tmpfs,omitempty"`
	// Volumes mount named volumes of the environment into the service.
	Volumes []ServiceVolume `json:"volumes,omitempty"`
	// Limits are the service's resource limits. A zero field is the Maker's default.
	Limits MakeLimits `json:"limits"`
	// Expose are the ports the service listens on, which documents them: nothing is
	// published on the host.
	Expose []int `json:"expose,omitempty"`
}

// ServiceHealthcheck says how a service tells that it is ready: a command run in
// its container, which exits 0 when it is.
type ServiceHealthcheck struct {
	// Test is the command, an argument list run as it is, never through a shell
	// unless it names one.
	Test []string `json:"test"`
	// IntervalSeconds is the time between runs, TimeoutSeconds how long one may take
	// and StartPeriodSeconds the time at the start in which a failure does not count.
	// Zero is the Maker's.
	IntervalSeconds    float64 `json:"interval_seconds,omitempty"`
	TimeoutSeconds     float64 `json:"timeout_seconds,omitempty"`
	StartPeriodSeconds float64 `json:"start_period_seconds,omitempty"`
	// Retries is the number of failures in a row after which the service is
	// unhealthy. Zero is the Maker's.
	Retries int `json:"retries,omitempty"`
}

// The conditions of a ServiceDependency.
const (
	// ServiceStarted is met when the service's container runs. It is the default.
	ServiceStarted = "service_started"
	// ServiceHealthy is met when the service's healthcheck passes. The service must
	// have one.
	ServiceHealthy = "service_healthy"
)

// ServiceDependency says a service starts after another, and when that one counts as
// ready for it.
type ServiceDependency struct {
	// Name is the service depended on.
	Name string `json:"name"`
	// Condition is ServiceStarted or ServiceHealthy. Empty is ServiceStarted.
	Condition string `json:"condition,omitempty"`
}

// ServiceVolume mounts a named volume of the environment into a service.
type ServiceVolume struct {
	// Name is the volume's name within the environment. It is named like a service.
	Name string `json:"name"`
	// Target is the absolute path in the container the volume is mounted at.
	Target string `json:"target"`
	// ReadOnly mounts it read-only.
	ReadOnly bool `json:"read_only,omitempty"`
}

// ServiceCaps are the bounds a Maker puts on the services it is given. A zero count or
// limit is no bound, so a reader can check a file's shape alone; the list of images is
// the exception, which fails closed (see Images and AnyImage).
type ServiceCaps struct {
	// MaxServices is the most services in one environment.
	MaxServices int `json:"max_services,omitempty"`
	// MaxLimits are the ceilings on one service's limits.
	MaxLimits MakeLimits `json:"max_limits"`
	// Default are the limits a service takes for each limit it leaves zero. It is what
	// a zero limit counts as in MaxTotal.
	Default MakeLimits `json:"default,omitempty"`
	// MaxTotal are the ceilings on the sum of the limits of every service, a zero
	// limit of a service counting as Default.
	MaxTotal MakeLimits `json:"max_total"`
	// MaxVolumes is the most distinct volumes in one environment.
	MaxVolumes int `json:"max_volumes,omitempty"`
	// MaxEnvBytes is the most a service's environment may hold: each entry counts its
	// name, its value and two more.
	MaxEnvBytes int `json:"max_env_bytes,omitempty"`
	// Images is the program's list of the images a service may run. An entry matches
	// the image reference exactly, or, when it ends in ":*", any tag of that
	// repository (repo:tag, no digest). A reference with a digest, repo@sha256:...,
	// must be listed exactly. There is no other wildcard. An empty list allows no image.
	Images []string `json:"images,omitempty"`
	// AnyImage skips the check of Images. It is for a reader that checks a file's
	// shape and has no list; a Maker's caps do not set it.
	AnyImage bool `json:"any_image,omitempty"`
}

// DefaultServiceCaps are the bounds a Maker takes when it names none: 8 services,
// 8 volumes, 64 KiB of environment for a service, limits of 2 CPUs, 2 GiB and 512
// processes for a service, a default of 1 CPU, 512 MiB and 256 processes, and a total
// of 4 CPUs, 4 GiB and 1024 processes. It lists no image, so it allows none: the
// program names the images it trusts.
func DefaultServiceCaps() ServiceCaps {
	return ServiceCaps{
		MaxServices: 8,
		MaxLimits:   MakeLimits{CPUs: 2, MemoryBytes: 2 << 30, PIDs: 512},
		Default:     MakeLimits{CPUs: 1, MemoryBytes: 512 << 20, PIDs: 256},
		MaxTotal:    MakeLimits{CPUs: 4, MemoryBytes: 4 << 30, PIDs: 1024},
		MaxVolumes:  8,
		MaxEnvBytes: 64 << 10,
	}
}

// imageAllowed reports whether the image reference is in the list: exactly, or by an
// entry "repo:*" for repo:tag.
func imageAllowed(list []string, image string) bool {
	for _, e := range list {
		if e == image {
			return true
		}
		repo, ok := strings.CutSuffix(e, ":*")
		if !ok || repo == "" || strings.ContainsRune(repo, '*') {
			continue
		}
		if tag, ok := strings.CutPrefix(image, repo+":"); ok && tag != "" && !strings.ContainsAny(tag, "/@:") {
			return true
		}
	}
	return false
}

var (
	serviceNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	envNamePattern     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	serviceUserPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+(:[A-Za-z0-9_.-]+)?$`)
)

// reservedServiceNames are names a service may not take: they are the environment's.
var reservedServiceNames = []string{"place", "box", "proxy", "localhost"}

// forbiddenServicePaths are the paths a service's directories and volumes may not be,
// nor lie under.
var forbiddenServicePaths = []string{"/proc", "/sys", "/dev", "/var/run/docker.sock", "/run/docker.sock"}

// ValidateServices reports every way svcs break the rules, joined, each naming the
// service and the field; it returns nil for a sound set. caps bound the set; a zero
// field of caps is no bound. The rules are in the fields' documentation and these:
// names are unique and well formed; an image is non-empty with no whitespace and no
// leading "-"; environment names are identifiers and values hold no NUL; every
// directory and mount target is absolute, clean, not "/", and not /proc, /sys, /dev
// or a docker socket or under them; no target is used twice in a service; dependencies
// name other services of the set, with no cycle, and service_healthy needs a
// healthcheck on the one depended on; a healthcheck has a command, durations of 0 to
// 300 seconds and 0 to 20 retries; ports are 1 to 65535; no argument holds a NUL.
func ValidateServices(svcs []Service, caps ServiceCaps) error {
	var errs []error
	bad := func(name, field, format string, args ...any) {
		errs = append(errs, fmt.Errorf("agentworkspace: service %s: %s: %s", name, field, fmt.Sprintf(format, args...)))
	}
	if caps.MaxServices > 0 && len(svcs) > caps.MaxServices {
		errs = append(errs, &ServiceError{Kind: ServiceTooMany, Err: fmt.Errorf("agentworkspace: %d services, at most %d", len(svcs), caps.MaxServices)})
	}
	byName := map[string]*Service{}
	volumes := map[string]bool{}
	for i := range svcs {
		s := &svcs[i]
		name := s.Name
		label := name
		if label == "" {
			label = fmt.Sprintf("#%d", i)
		}
		switch {
		case !serviceNamePattern.MatchString(name):
			bad(label, "name", "%q is not [a-z][a-z0-9-]{0,62}", name)
		case slices.Contains(reservedServiceNames, name):
			bad(label, "name", "%q is the environment's own name", name)
		case byName[name] != nil:
			bad(label, "name", "%q is used twice", name)
		default:
			byName[name] = s
		}
		if s.Image == "" || strings.IndexFunc(s.Image, func(r rune) bool { return r <= ' ' || r == 0x7f || r == ' ' }) >= 0 || strings.HasPrefix(s.Image, "-") {
			bad(label, "image", "%q is not an image name: it is empty, holds whitespace or starts with -", s.Image)
		} else if !caps.AnyImage && !imageAllowed(caps.Images, s.Image) {
			errs = append(errs, &ServiceError{Kind: ServiceImageNotListed, Service: name, Image: s.Image,
				Err: fmt.Errorf("agentworkspace: service %s: image %q: not in the program's list of service images", label, s.Image)})
		}
		for _, f := range []struct {
			field string
			argv  []string
		}{{"command", s.Command}, {"entrypoint", s.Entrypoint}} {
			for _, a := range f.argv {
				if strings.ContainsRune(a, 0) {
					bad(label, f.field, "holds a NUL")
					break
				}
			}
		}
		envBytes := 0
		for _, k := range sortedKeys(s.Environment) {
			v := s.Environment[k]
			if !envNamePattern.MatchString(k) {
				bad(label, "environment", "name %q is not an identifier", k)
			}
			if strings.ContainsRune(v, 0) {
				bad(label, "environment", "the value of %s holds a NUL", k)
			}
			envBytes += len(k) + len(v) + 2
		}
		if caps.MaxEnvBytes > 0 && envBytes > caps.MaxEnvBytes {
			bad(label, "environment", "%d bytes, at most %d", envBytes, caps.MaxEnvBytes)
		}
		if s.User != "" && !serviceUserPattern.MatchString(s.User) {
			bad(label, "user", "is not a name or id with an optional group")
		}
		if s.WorkingDir != "" {
			if why := badServicePath(s.WorkingDir); why != "" {
				bad(label, "working_dir", "a path that %s", why)
			}
		}
		targets := map[string]bool{}
		for _, t := range s.Tmpfs {
			if why := badMountPath(t); why != "" {
				bad(label, "tmpfs", "a path that %s", why)
				continue
			}
			if targets[t] {
				bad(label, "tmpfs", "a path is used twice in the service")
			}
			targets[t] = true
		}
		for _, v := range s.Volumes {
			if !serviceNamePattern.MatchString(v.Name) {
				bad(label, "volumes", "volume name %q is not [a-z][a-z0-9-]{0,62}", v.Name)
			} else {
				volumes[v.Name] = true
			}
			if why := badMountPath(v.Target); why != "" {
				bad(label, "volumes", "the target of volume %s is a path that %s", v.Name, why)
				continue
			}
			if targets[v.Target] {
				bad(label, "volumes", "a target is used twice in the service (volume %s)", v.Name)
			}
			targets[v.Target] = true
		}
		if h := s.Healthcheck; h != nil {
			switch {
			case len(h.Test) == 0 || h.Test[0] == "":
				bad(label, "healthcheck", "has no test command")
			}
			for _, a := range h.Test {
				if strings.ContainsRune(a, 0) {
					bad(label, "healthcheck", "the test holds a NUL")
					break
				}
			}
			for _, d := range []struct {
				field    string
				v        float64
				min, max float64
			}{
				{"interval", h.IntervalSeconds, 1, 300},
				{"timeout", h.TimeoutSeconds, 1, 120},
				{"start_period", h.StartPeriodSeconds, 0, 300},
			} {
				if math.IsNaN(d.v) || d.v != 0 && (d.v < d.min || d.v > d.max) || d.v < 0 {
					bad(label, "healthcheck", "%s %v seconds is not 0 (the default) or between %v and %v", d.field, d.v, d.min, d.max)
				}
			}
			if h.Retries != 0 && (h.Retries < 1 || h.Retries > 20) {
				bad(label, "healthcheck", "retries %d is not 0 (the default) or between 1 and 20", h.Retries)
			}
		}
		for _, p := range s.Expose {
			if p < 1 || p > 65535 {
				bad(label, "expose", "port %d is not between 1 and 65535", p)
			}
		}
		l := s.Limits
		switch {
		case math.IsNaN(l.CPUs) || math.IsInf(l.CPUs, 0) || l.CPUs < 0:
			bad(label, "limits", "cpus %v is not a non-negative number", l.CPUs)
		case l.MemoryBytes < 0:
			bad(label, "limits", "memory_bytes %d is negative", l.MemoryBytes)
		case l.PIDs < 0:
			bad(label, "limits", "pids %d is negative", l.PIDs)
		}
		if c := caps.MaxLimits; c.CPUs > 0 && l.CPUs > c.CPUs {
			bad(label, "limits", "cpus %v is over the %v allowed", l.CPUs, c.CPUs)
		}
		if c := caps.MaxLimits; c.MemoryBytes > 0 && l.MemoryBytes > c.MemoryBytes {
			bad(label, "limits", "memory_bytes %d is over the %d allowed", l.MemoryBytes, c.MemoryBytes)
		}
		if c := caps.MaxLimits; c.PIDs > 0 && l.PIDs > c.PIDs {
			bad(label, "limits", "pids %d is over the %d allowed", l.PIDs, c.PIDs)
		}
	}
	var total MakeLimits
	for _, s := range svcs {
		l := s.Limits
		if l.CPUs <= 0 {
			l.CPUs = caps.Default.CPUs
		}
		if l.MemoryBytes <= 0 {
			l.MemoryBytes = caps.Default.MemoryBytes
		}
		if l.PIDs <= 0 {
			l.PIDs = caps.Default.PIDs
		}
		total.CPUs += l.CPUs
		total.MemoryBytes += l.MemoryBytes
		total.PIDs += l.PIDs
	}
	if c := caps.MaxTotal; c.CPUs > 0 && total.CPUs > c.CPUs {
		errs = append(errs, fmt.Errorf("agentworkspace: the services' cpus add up to %v, at most %v", total.CPUs, c.CPUs))
	}
	if c := caps.MaxTotal; c.MemoryBytes > 0 && total.MemoryBytes > c.MemoryBytes {
		errs = append(errs, fmt.Errorf("agentworkspace: the services' memory_bytes add up to %d, at most %d", total.MemoryBytes, c.MemoryBytes))
	}
	if c := caps.MaxTotal; c.PIDs > 0 && total.PIDs > c.PIDs {
		errs = append(errs, fmt.Errorf("agentworkspace: the services' pids add up to %d, at most %d", total.PIDs, c.PIDs))
	}
	if caps.MaxVolumes > 0 && len(volumes) > caps.MaxVolumes {
		errs = append(errs, &ServiceError{Kind: ServiceTooMany, Err: fmt.Errorf("agentworkspace: %d volumes, at most %d", len(volumes), caps.MaxVolumes)})
	}
	// Dependencies, once every name is known.
	for i := range svcs {
		s := &svcs[i]
		label := s.Name
		if label == "" {
			label = fmt.Sprintf("#%d", i)
		}
		seen := map[string]bool{}
		for _, d := range s.DependsOn {
			dep := byName[d.Name]
			switch {
			case d.Name == s.Name && s.Name != "":
				bad(label, "depends_on", "%q depends on itself", d.Name)
				continue
			case dep == nil:
				bad(label, "depends_on", "%q is not a service", d.Name)
				continue
			case seen[d.Name]:
				bad(label, "depends_on", "%q is named twice", d.Name)
				continue
			}
			seen[d.Name] = true
			switch d.Condition {
			case "", ServiceStarted:
			case ServiceHealthy:
				if dep.Healthcheck == nil {
					bad(label, "depends_on", "%q must be healthy, and it has no healthcheck", d.Name)
				}
			default:
				bad(label, "depends_on", "the condition of %q is not %s or %s", d.Name, ServiceStarted, ServiceHealthy)
			}
		}
	}
	if cycle := serviceCycle(svcs, byName); cycle != nil {
		errs = append(errs, fmt.Errorf("agentworkspace: services depend on each other in a cycle: %s", strings.Join(cycle, " -> ")))
	}
	return errors.Join(errs...)
}

// badMountPath is why p cannot be a tmpfs or a volume target: as badServicePath, and it
// holds no ":" or "," (a tmpfs carries no options, its size is the maker's).
func badMountPath(p string) string {
	if strings.ContainsAny(p, ":,") {
		return "holds : or , (a tmpfs takes no options)"
	}
	return badServicePath(p)
}

// badServicePath is why p cannot be a directory of a service, or "".
func badServicePath(p string) string {
	switch {
	case !path.IsAbs(p):
		return "is not absolute"
	case strings.ContainsRune(p, 0):
		return "holds a NUL"
	case path.Clean(p) != p:
		return "is not clean"
	case p == "/":
		return "is the root"
	}
	if slices.Contains(strings.Split(p, "/"), "..") {
		return "holds .."
	}
	for _, f := range forbiddenServicePaths {
		if p == f || strings.HasPrefix(p, f+"/") {
			return "is " + f + " or under it"
		}
	}
	return ""
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// serviceCycle is the names of a dependency cycle among svcs, the first name repeated
// at the end, or nil when there is none. Only dependencies on services of the set count.
func serviceCycle(svcs []Service, byName map[string]*Service) []string {
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	const (
		white = iota
		grey
		black
	)
	color := map[string]int{}
	var stack []string
	var cycle []string
	var visit func(n string) bool
	visit = func(n string) bool {
		color[n] = grey
		stack = append(stack, n)
		deps := byName[n].DependsOn
		next := make([]string, 0, len(deps))
		for _, d := range deps {
			if byName[d.Name] != nil {
				next = append(next, d.Name)
			}
		}
		sort.Strings(next)
		for _, d := range next {
			switch color[d] {
			case grey:
				i := slices.Index(stack, d)
				cycle = append(slices.Clone(stack[i:]), d)
				return true
			case white:
				if visit(d) {
					return true
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[n] = black
		return false
	}
	for _, n := range names {
		if color[n] == white && visit(n) {
			return cycle
		}
	}
	return nil
}

// ServiceOrder is the order the services start in, as levels: every service in a level
// depends only on services of earlier levels, so a level may start together and the
// next waits for it. Names are sorted within a level, so the order is the same on every
// call. It is an error for a dependency to name a service that is not in the set, for a
// name to be used twice, and for the dependencies to have a cycle.
func ServiceOrder(svcs []Service) ([][]string, error) {
	byName := map[string]*Service{}
	for i := range svcs {
		if byName[svcs[i].Name] != nil {
			return nil, fmt.Errorf("agentworkspace: service %q is used twice", svcs[i].Name)
		}
		byName[svcs[i].Name] = &svcs[i]
	}
	for i := range svcs {
		for _, d := range svcs[i].DependsOn {
			if byName[d.Name] == nil {
				return nil, fmt.Errorf("agentworkspace: service %s depends on %q, which is not a service", svcs[i].Name, d.Name)
			}
		}
	}
	if cycle := serviceCycle(svcs, byName); cycle != nil {
		return nil, fmt.Errorf("agentworkspace: services depend on each other in a cycle: %s", strings.Join(cycle, " -> "))
	}
	placed := map[string]bool{}
	var levels [][]string
	for len(placed) < len(svcs) {
		var level []string
		for _, s := range svcs {
			if placed[s.Name] {
				continue
			}
			ready := true
			for _, d := range s.DependsOn {
				if !placed[d.Name] {
					ready = false
					break
				}
			}
			if ready {
				level = append(level, s.Name)
			}
		}
		sort.Strings(level)
		for _, n := range level {
			placed[n] = true
		}
		levels = append(levels, level)
	}
	return levels, nil
}

// ServiceNameError is the fault of n as the name of a service or of a named volume, or nil.
func ServiceNameError(n string) error {
	if !serviceNamePattern.MatchString(n) {
		return fmt.Errorf("agentworkspace: %q is not a service or volume name: a lowercase letter, then lowercase letters, digits and '-', at most 63 in all", n)
	}
	return nil
}

// ServicePathError is why p cannot be a directory of a service (a working directory, a
// tmpfs or a volume target, or a path an image declares as a volume), or nil: it must be
// absolute and clean, not "/", with no ".." and no ":" or ",", and not /proc, /sys, /dev
// or a docker socket or under them. A Maker applies it to the paths an image declares as
// volumes, which no file named.
func ServicePathError(p string) error {
	if why := badMountPath(p); why != "" {
		return fmt.Errorf("agentworkspace: a path that %s", why)
	}
	return nil
}
