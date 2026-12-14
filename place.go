package agentworkspace

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
)

// PlaceURI is the MCP resource an offering carries its place statement
// at (RFC 0001 §13, Place statement).
const PlaceURI = "workspace:///place"

// Place is the place statement of RFC 0001 §13: a description of the
// place where a workspace's tools act. Every member is optional, and an
// absent one says nothing about the place. Each member is an object
// carrying its Source, and a list member carries one on each item; a
// Source says who knows the fact, and so who may rely on it.
//
// Decoding ignores a member or key this type does not know, as RFC
// 0001 §13 requires, so a later draft's members are kept out of the
// way rather than refused.
type Place struct {
	Isolation  *Isolation  `json:"isolation,omitempty"`
	Network    *Network    `json:"network,omitempty"`
	Files      *Files      `json:"files,omitempty"`
	Secrets    *Secrets    `json:"secrets,omitempty"`
	Limits     *Limits     `json:"limits,omitempty"`
	Ecosystems []Ecosystem `json:"ecosystems,omitempty"`
	Toolchains []Toolchain `json:"toolchains,omitempty"`
	Notes      []Note      `json:"notes,omitempty"`
}

// Source says who knows a member of the place statement (RFC 0001 §13,
// Sources).
type Source string

const (
	// SourceMade is a fact whoever built the place knows, from what it
	// built the place with. Only a made statement from that party may
	// relax policy.
	SourceMade Source = "made"
	// SourceObserved is a fact the offering saw from inside the place
	// at start.
	SourceObserved Source = "observed"
	// SourceDeclared is a fact the project declares, from its manifests
	// and its config.
	SourceDeclared Source = "declared"
)

// Runtime is a place's isolation runtime (RFC 0001 §13, isolation).
type Runtime string

const (
	RuntimeRunsc Runtime = "runsc"
	RuntimeKata  Runtime = "kata"
	RuntimeRunc  Runtime = "runc"
	RuntimeNone  Runtime = "none"
)

// NetworkMode is a place's network (RFC 0001 §13, network).
type NetworkMode string

const (
	// NetworkNone is no network at all.
	NetworkNone NetworkMode = "none"
	// NetworkAllow is the network to the hosts a Network names.
	NetworkAllow NetworkMode = "allow"
	// NetworkHost is the user's own network.
	NetworkHost NetworkMode = "host"
)

// MountAccess is how a mount, or a cache, may be used (RFC 0001 §13,
// files and ecosystems).
type MountAccess string

const (
	AccessRW      MountAccess = "rw"
	AccessRO      MountAccess = "ro"
	AccessOverlay MountAccess = "overlay"
)

// MountRole is what a mount is for (RFC 0001 §13, files).
type MountRole string

const (
	RoleProject MountRole = "project"
	RoleCache   MountRole = "cache"
	RoleState   MountRole = "state"
	RoleTmp     MountRole = "tmp"
)

// Isolation is the place's isolation (RFC 0001 §13, isolation): made.
type Isolation struct {
	Source  Source  `json:"source"`
	Runtime Runtime `json:"runtime"`
	// User is the user the place runs as, as the maker names it.
	User string `json:"user,omitempty"`
	// Reach is how far the place's process ends reach (RFC 0001 §8). It
	// is empty when the place states none.
	Reach Reach `json:"reach,omitempty"`
}

// Network is the place's network (RFC 0001 §13, network): made.
type Network struct {
	Source Source      `json:"source"`
	Mode   NetworkMode `json:"mode"`
	// Hosts are the host names an allow network reaches, and none
	// otherwise.
	Hosts []string `json:"hosts,omitempty"`
}

// Files is the place's mounts (RFC 0001 §13, files): made.
type Files struct {
	Source Source  `json:"source"`
	Mounts []Mount `json:"mounts,omitempty"`
}

// Mount is one of a place's mounts (RFC 0001 §13, files).
type Mount struct {
	// Path is where the mount is in the place: absolute and clean.
	Path   string      `json:"path"`
	Access MountAccess `json:"access"`
	Role   MountRole   `json:"role"`
}

// Secrets names the place's secrets (RFC 0001 §13, secrets): made. Only
// the names, never a value.
type Secrets struct {
	Source Source   `json:"source"`
	Names  []string `json:"names,omitempty"`
}

// Limits is the place's resource limits (RFC 0001 §13, limits): made.
type Limits struct {
	Source Source `json:"source"`
	// CPUs is the number of CPUs the place may use.
	CPUs float64 `json:"cpus,omitempty"`
	// MemoryBytes is the memory the place may use, in bytes.
	MemoryBytes int64 `json:"memory_bytes,omitempty"`
	// PIDs is the number of processes the place may run.
	PIDs int `json:"pids,omitempty"`
}

// Ecosystem is one language or package ecosystem in the place (RFC 0001
// §13, ecosystems). Its Source is made when a maker's config gives it,
// observed or declared otherwise.
type Ecosystem struct {
	Name   string `json:"name"`
	Source Source `json:"source"`
	// Detected says how the ecosystem was detected, such as the manifest
	// that named it.
	Detected string  `json:"detected,omitempty"`
	Caches   []Cache `json:"caches,omitempty"`
	// Env is the variable names the ecosystem sets in the place.
	Env []string `json:"env,omitempty"`
	// Offline is whether the ecosystem runs without a network.
	Offline bool `json:"offline,omitempty"`
	// AfterFetch is the step to take after a fetch, such as an offline
	// install.
	AfterFetch string `json:"after_fetch,omitempty"`
}

// Cache is a cache an ecosystem uses (RFC 0001 §13, ecosystems).
type Cache struct {
	Path   string      `json:"path"`
	Access MountAccess `json:"access"`
	// Warm says whether the cache holds content. It is observed, so a
	// made statement MUST NOT carry it, and Made clears it.
	Warm bool `json:"warm,omitempty"`
}

// Toolchain is a toolchain on the place's path (RFC 0001 §13,
// toolchains): observed.
type Toolchain struct {
	Source  Source `json:"source"`
	Name    string `json:"name"`
	Version string `json:"version"`
}

// Note is a short note from a maker's or a project's config (RFC 0001
// §13, notes): made or declared.
type Note struct {
	Source Source `json:"source"`
	Text   string `json:"text"`
}

// envName is an environment variable name, the shape every secret and
// ecosystem variable name must have. A secret is named, never valued, so
// a value that does not look like a name is refused.
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Validate reports every way p breaks RFC 0001 §13's place statement: a
// value outside its enumeration, a source its member may not carry, a
// mount or cache path that is not absolute and clean, a name that is not
// an environment variable name, a negative limit, a warm cache in a made
// ecosystem, and a missing name, version or text. It returns nil for a
// valid statement, and it reports all the problems it finds, joined.
func (p Place) Validate() error {
	var errs []error
	bad := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}
	source := func(member string, s Source, allowed ...Source) {
		if !slices.Contains(allowed, s) {
			bad("%s: source %q is not one of %v", member, s, allowed)
		}
	}

	if i := p.Isolation; i != nil {
		source("isolation", i.Source, SourceMade)
		if !slices.Contains([]Runtime{RuntimeRunsc, RuntimeKata, RuntimeRunc, RuntimeNone}, i.Runtime) {
			bad("isolation: runtime %q is not runsc, kata, runc or none", i.Runtime)
		}
		if i.Reach != "" && !slices.Contains([]Reach{ReachGroup, ReachDescendants, ReachAll}, i.Reach) {
			bad("isolation: reach %q is not group, descendants or all", i.Reach)
		}
	}

	if n := p.Network; n != nil {
		source("network", n.Source, SourceMade)
		switch n.Mode {
		case NetworkNone, NetworkHost:
			if len(n.Hosts) > 0 {
				bad("network: mode %q names hosts, which only mode allow may", n.Mode)
			}
		case NetworkAllow:
			if len(n.Hosts) == 0 {
				bad("network: mode allow names no hosts")
			}
		default:
			bad("network: mode %q is not none, allow or host", n.Mode)
		}
		for _, h := range n.Hosts {
			if h == "" {
				bad("network: a host is empty")
			}
		}
	}

	if f := p.Files; f != nil {
		source("files", f.Source, SourceMade)
		for _, m := range f.Mounts {
			if !absoluteClean(m.Path) {
				bad("files: mount path %q is not absolute and clean", m.Path)
			}
			if !slices.Contains([]MountAccess{AccessRW, AccessRO, AccessOverlay}, m.Access) {
				bad("files: mount %q access %q is not rw, ro or overlay", m.Path, m.Access)
			}
			if !slices.Contains([]MountRole{RoleProject, RoleCache, RoleState, RoleTmp}, m.Role) {
				bad("files: mount %q role %q is not project, cache, state or tmp", m.Path, m.Role)
			}
		}
	}

	if s := p.Secrets; s != nil {
		source("secrets", s.Source, SourceMade)
		for _, name := range s.Names {
			if !envName.MatchString(name) {
				bad("secrets: %q is not an environment variable name", name)
			}
		}
	}

	if l := p.Limits; l != nil {
		source("limits", l.Source, SourceMade)
		if !(l.CPUs >= 0) {
			bad("limits: cpus %v is negative", l.CPUs)
		}
		if l.MemoryBytes < 0 {
			bad("limits: memory_bytes %d is negative", l.MemoryBytes)
		}
		if l.PIDs < 0 {
			bad("limits: pids %d is negative", l.PIDs)
		}
	}

	names := map[string]bool{}
	for _, e := range p.Ecosystems {
		source("ecosystems", e.Source, SourceMade, SourceObserved, SourceDeclared)
		if e.Name == "" {
			bad("ecosystems: an ecosystem has no name")
		} else if names[e.Name] {
			bad("ecosystems: %q is listed twice", e.Name)
		}
		names[e.Name] = true
		for _, v := range e.Env {
			if !envName.MatchString(v) {
				bad("ecosystems: %q sets %q, which is not an environment variable name", e.Name, v)
			}
		}
		for _, c := range e.Caches {
			if !absoluteClean(c.Path) {
				bad("ecosystems: %q cache path %q is not absolute and clean", e.Name, c.Path)
			}
			if !slices.Contains([]MountAccess{AccessRW, AccessRO, AccessOverlay}, c.Access) {
				bad("ecosystems: %q cache %q access %q is not rw, ro or overlay", e.Name, c.Path, c.Access)
			}
			if c.Warm && e.Source == SourceMade {
				bad("ecosystems: %q cache %q is warm, which is observed and not made", e.Name, c.Path)
			}
		}
	}

	for _, t := range p.Toolchains {
		source("toolchains", t.Source, SourceObserved)
		if t.Name == "" || t.Version == "" {
			bad("toolchains: %q version %q needs a name and a version", t.Name, t.Version)
		}
	}

	for _, n := range p.Notes {
		source("notes", n.Source, SourceMade, SourceDeclared)
		if n.Text == "" {
			bad("notes: a note has no text")
		}
	}

	return errors.Join(errs...)
}

// absoluteClean reports whether a path inside the place is absolute and
// already in clean form.
func absoluteClean(p string) bool {
	return path.IsAbs(p) && path.Clean(p) == p
}

// Made returns the made part of p: each member, and each list item,
// whose source is made. A made cache loses its warm flag, which is
// observed, so the result holds only what the maker may vouch for.
// Made's result shares no slices with p.
func (p Place) Made() Place {
	var m Place
	if i := p.Isolation; i != nil && i.Source == SourceMade {
		c := *i
		m.Isolation = &c
	}
	if n := p.Network; n != nil && n.Source == SourceMade {
		c := *n
		c.Hosts = slices.Clone(n.Hosts)
		m.Network = &c
	}
	if f := p.Files; f != nil && f.Source == SourceMade {
		c := *f
		c.Mounts = slices.Clone(f.Mounts)
		m.Files = &c
	}
	if s := p.Secrets; s != nil && s.Source == SourceMade {
		c := *s
		c.Names = slices.Clone(s.Names)
		m.Secrets = &c
	}
	if l := p.Limits; l != nil && l.Source == SourceMade {
		c := *l
		m.Limits = &c
	}
	for _, e := range p.Ecosystems {
		if e.Source == SourceMade {
			m.Ecosystems = append(m.Ecosystems, withoutWarm(cloneEcosystem(e)))
		}
	}
	for _, t := range p.Toolchains {
		if t.Source == SourceMade {
			m.Toolchains = append(m.Toolchains, t)
		}
	}
	for _, n := range p.Notes {
		if n.Source == SourceMade {
			m.Notes = append(m.Notes, n)
		}
	}
	return m
}

// MergePlace returns the place statement a program acts on. Its made
// members are made.Made(), since only a made statement from the party
// that built the place may relax policy. other's observed and declared
// members are added to them. other's made members are the place's own
// word, so they only inform the model, and MergePlace leaves them out.
// An ecosystem both name is one entry: made's fields win, a field made
// leaves empty is taken from other's, and other's warm flags, which are
// observed, mark the caches made's entry names by path. Neither argument
// is changed.
func MergePlace(made, other Place) Place {
	m := made.Made()
	o := other.unmade()
	return Place{
		Isolation:  m.Isolation,
		Network:    m.Network,
		Files:      m.Files,
		Secrets:    m.Secrets,
		Limits:     m.Limits,
		Ecosystems: mergeEcosystems(m.Ecosystems, o.Ecosystems),
		Toolchains: slices.Concat(m.Toolchains, o.Toolchains),
		Notes:      slices.Concat(m.Notes, o.Notes),
	}
}

// unmade returns p's observed and declared list items, with none of its
// made members. Its singleton members are made, so none of them is
// kept.
func (p Place) unmade() Place {
	var o Place
	for _, e := range p.Ecosystems {
		if e.Source != SourceMade {
			o.Ecosystems = append(o.Ecosystems, cloneEcosystem(e))
		}
	}
	for _, t := range p.Toolchains {
		if t.Source != SourceMade {
			o.Toolchains = append(o.Toolchains, t)
		}
	}
	for _, n := range p.Notes {
		if n.Source != SourceMade {
			o.Notes = append(o.Notes, n)
		}
	}
	return o
}

// mergeEcosystems merges made's ecosystems, all made, with other's, all
// observed or declared, by name: made's entry wins, with the fields it
// leaves empty taken from other's entry of the same name. An ecosystem
// only one names is kept as it is.
func mergeEcosystems(made, other []Ecosystem) []Ecosystem {
	out := slices.Clone(made)
	for _, o := range other {
		i := slices.IndexFunc(out, func(e Ecosystem) bool { return e.Name == o.Name })
		if i < 0 {
			out = append(out, o)
			continue
		}
		out[i] = fillEcosystem(out[i], o)
	}
	return out
}

// fillEcosystem is made's entry with the fields it leaves empty taken
// from other's entry of the same name. Its caches stay made's, and
// other's warm flag is taken for each cache of the same path. Offline is
// always made's, since a bool has no empty value to fill.
func fillEcosystem(made, other Ecosystem) Ecosystem {
	if made.Detected == "" {
		made.Detected = other.Detected
	}
	if len(made.Env) == 0 {
		made.Env = slices.Clone(other.Env)
	}
	if made.AfterFetch == "" {
		made.AfterFetch = other.AfterFetch
	}
	for _, oc := range other.Caches {
		if i := slices.IndexFunc(made.Caches, func(c Cache) bool { return c.Path == oc.Path }); i >= 0 {
			made.Caches[i].Warm = oc.Warm
		}
	}
	return made
}

// cloneEcosystem is e with its own caches and variable names, so the
// copy shares no slice with it.
func cloneEcosystem(e Ecosystem) Ecosystem {
	e.Caches = slices.Clone(e.Caches)
	e.Env = slices.Clone(e.Env)
	return e
}

// withoutWarm is e with every cache's warm flag cleared.
func withoutWarm(e Ecosystem) Ecosystem {
	for i := range e.Caches {
		e.Caches[i].Warm = false
	}
	return e
}
