package container

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// Runtime is the isolation runtime a container runs under, named as what it
// is. docker's runtime name may differ (Config.RuntimeName).
type Runtime string

const (
	// RuntimeRunsc is gVisor's runsc: a sandbox with its own kernel.
	RuntimeRunsc Runtime = "runsc"
	// RuntimeKata is Kata Containers: a sandbox in a lightweight virtual
	// machine, with its own kernel.
	RuntimeKata Runtime = "kata"
	// RuntimeRunc is runc: the containers share this machine's kernel.
	RuntimeRunc Runtime = "runc"
)

// Network is a container's network mode. Only NetworkNone exists so far.
type Network string

// NetworkNone is no network at all: the container has no route out.
const NetworkNone Network = "none"

// Mount is a host path or a named volume mounted in the container.
type Mount struct {
	// Source is an absolute host path for a bind mount, or the name of a
	// volume when Volume is set.
	Source string
	// Target is where the mount is in the container: an absolute, clean
	// path.
	Target string
	// ReadOnly mounts it read-only; otherwise it is read-write.
	ReadOnly bool
	// Volume says Source is a named volume, not a host path.
	Volume bool
	// Role is what the mount is for in the place statement. Empty is
	// project.
	Role workspace.MountRole
}

// Limits are a container's resource limits. Each must be positive: a
// container with no limit is not one this package makes.
type Limits struct {
	// CPUs is the number of CPUs the container may use.
	CPUs float64
	// MemoryBytes is the memory the container may use, in bytes. The
	// container gets no swap beyond it.
	MemoryBytes int64
	// PIDs is the number of processes the container may run.
	PIDs int64
}

// Config is a container's configuration: what docker is asked to make, and
// the command lines that make and run it.
type Config struct {
	// Image is the image reference the container runs.
	Image string
	// Runtime is the isolation runtime, named as what it is.
	Runtime Runtime
	// RuntimeName is docker's runtime name when it is not Runtime's own,
	// such as a Kata runtime configured as "kata-qemu". Empty means
	// Runtime.
	RuntimeName string
	// User is the uid:gid the container's processes run as.
	User string
	// Name is the container's name, which docker's exec names it by.
	Name string
	// WorkDir is the absolute directory the container's commands start in.
	WorkDir string
	// Env is the environment the container is started with, as NAME=value
	// entries.
	Env []string
	// Mounts are the host paths and volumes mounted in the container.
	Mounts []Mount
	// Tmpfs are the absolute paths of writable memory mounts, each with
	// exec allowed.
	Tmpfs []string
	// Network is the container's network mode.
	Network Network
	// Limits are the container's resource limits.
	Limits Limits
	// Labels are docker labels the container carries, beside the one every
	// container this package makes carries.
	Labels map[string]string
}

var (
	// token is a word docker takes as one argument: not empty, not
	// starting with a dash, and with no white space.
	token = regexp.MustCompile(`^[^-\s]\S*$`)
	// userPattern is uid:gid, in decimal.
	userPattern = regexp.MustCompile(`^\d+:\d+$`)
	// envName is an environment variable name.
	envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// containerName is a name docker accepts for a container.
	containerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	// volumeName is a name docker accepts for a volume; a name it would
	// read as a path (one with a slash or a leading dot) is refused.
	volumeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
)

// Validate reports every way c cannot make a container: a missing or
// malformed image, name, user, work directory, network or limit, a runtime
// that is not one of the three, an environment entry that is not NAME=value,
// a path that is not absolute and clean, a mount without a usable source,
// a label without a key, and a mount role no mount may carry. It returns nil
// for a valid configuration, and it reports all the problems it finds, joined.
func (c Config) Validate() error {
	var errs []error
	bad := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("container: "+format, args...))
	}

	switch {
	case c.Image == "":
		bad("image is required")
	case !token.MatchString(c.Image):
		bad("image %q is not an image reference", c.Image)
	}

	switch {
	case c.Name == "":
		bad("name is required")
	case !containerName.MatchString(c.Name):
		bad("name %q is not a container name: letters, digits, '.', '_' and '-', starting with a letter or a digit", c.Name)
	}

	switch c.Runtime {
	case RuntimeRunsc, RuntimeKata, RuntimeRunc:
	default:
		bad("runtime %q is not runsc, kata or runc", c.Runtime)
	}
	if c.RuntimeName != "" && !token.MatchString(c.RuntimeName) {
		bad("runtime name %q is not a docker runtime name", c.RuntimeName)
	}

	if !userPattern.MatchString(c.User) {
		bad("user %q is not uid:gid, in decimal", c.User)
	}

	if !containerPath(c.WorkDir) {
		bad("workdir %q is not an absolute, clean path without ':' or ','", c.WorkDir)
	}

	if c.Network != NetworkNone {
		bad("network %q is not none, the only network mode so far", c.Network)
	}

	for _, e := range c.Env {
		name, _, ok := strings.Cut(e, "=")
		if !ok || !envName.MatchString(name) {
			bad("environment entry %q is not NAME=value", e)
		}
	}

	for _, t := range c.Tmpfs {
		if !containerPath(t) {
			bad("tmpfs %q is not an absolute, clean path without ':' or ','", t)
		}
	}

	for _, m := range c.Mounts {
		switch {
		case m.Source == "":
			bad("mount %q has no source", m.Target)
		case m.Volume && !volumeName.MatchString(m.Source):
			bad("mount %q: volume source %q is not a volume name", m.Target, m.Source)
		case !m.Volume && (!path.IsAbs(m.Source) || strings.ContainsAny(m.Source, ":,")):
			bad("mount %q: source %q is not an absolute host path without ':' or ','; docker reads a bare name as a volume", m.Target, m.Source)
		}
		if !containerPath(m.Target) {
			bad("mount target %q is not an absolute, clean path without ':' or ','", m.Target)
		}
		switch m.Role {
		case "", workspace.RoleProject, workspace.RoleCache, workspace.RoleState:
		default:
			bad("mount %q role %q is not project, cache or state", m.Target, m.Role)
		}
	}

	if !(c.Limits.CPUs > 0) {
		bad("limits: cpus %v is not positive", c.Limits.CPUs)
	}
	if c.Limits.MemoryBytes <= 0 {
		bad("limits: memory %d bytes is not positive", c.Limits.MemoryBytes)
	}
	if c.Limits.PIDs <= 0 {
		bad("limits: pids %d is not positive", c.Limits.PIDs)
	}

	for _, k := range slices.Sorted(maps.Keys(c.Labels)) {
		switch {
		case k == "":
			bad("label key is empty")
		case strings.Contains(k, "="):
			bad("label key %q holds '='", k)
		case k == label:
			bad("label key %q is reserved for the containers this package makes", k)
		case k == configLabel:
			bad("label key %q is reserved for the containers this package makes", k)
		}
	}

	return errors.Join(errs...)
}

// containerPath reports whether p is an absolute, clean path with no ':' or
// ',' in it, the separators docker's mount and tmpfs arguments take.
func containerPath(p string) bool {
	return path.IsAbs(p) && path.Clean(p) == p && !strings.ContainsAny(p, ":,")
}

// Place is the made part of the place statement the container is: its
// isolation (the runtime, as the place names it, and the user), its network
// (none), its files (each mount at its target, each tmpfs as tmp) and its
// limits. Every member is made by this configuration, so each one carries
// workspace.SourceMade. Reach is empty, because the lifecycle, which ends
// the container's processes, is what says how far that reaches. Place does
// not validate c; call Validate first.
func (c Config) Place() workspace.Place {
	files := workspace.Files{Source: workspace.SourceMade}
	for _, m := range c.Mounts {
		role := m.Role
		if role == "" {
			role = workspace.RoleProject
		}
		access := workspace.AccessRW
		if m.ReadOnly {
			access = workspace.AccessRO
		}
		files.Mounts = append(files.Mounts, workspace.Mount{Path: m.Target, Access: access, Role: role})
	}
	for _, t := range c.Tmpfs {
		files.Mounts = append(files.Mounts, workspace.Mount{Path: t, Access: workspace.AccessRW, Role: workspace.RoleTmp})
	}
	return workspace.Place{
		Isolation: &workspace.Isolation{Source: workspace.SourceMade, Runtime: c.Runtime.place(), User: c.User},
		Network:   &workspace.Network{Source: workspace.SourceMade, Mode: workspace.NetworkNone},
		Files:     &files,
		Limits: &workspace.Limits{
			Source:      workspace.SourceMade,
			CPUs:        c.Limits.CPUs,
			MemoryBytes: c.Limits.MemoryBytes,
			PIDs:        int(c.Limits.PIDs),
		},
	}
}

// place is r as the place statement names its runtime: the same three
// names. A runtime this package does not know is empty, which the
// statement refuses.
func (r Runtime) place() workspace.Runtime {
	switch r {
	case RuntimeRunsc:
		return workspace.RuntimeRunsc
	case RuntimeKata:
		return workspace.RuntimeKata
	case RuntimeRunc:
		return workspace.RuntimeRunc
	}
	return ""
}
