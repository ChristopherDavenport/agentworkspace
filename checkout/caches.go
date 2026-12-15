package checkout

// The caches of a place's ecosystems. Make resolves each cache's host directory
// and records it in the manifest, with the place path the cache has and why it is
// not mounted when it is not; then makeCaches (cachemount.go) makes the mounts of
// the recorded ones, and the place's container takes them. A cache is never added
// to the place's Mounts, so a rerun's one-shot, which takes its mounts from the
// manifest's Mounts, never has one.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ChristopherDavenport/agentworkspace/container"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// systemDirs are the container's system trees: a cache whose place is one, or is
// inside one, is never mounted. The root is refused by its own check, since every
// path lies under it.
var systemDirs = []string{"/bin", "/sbin", "/usr", "/lib", "/lib64", "/etc", "/proc", "/sys", "/dev", "/var", "/boot", "/run"}

// cachePlan is what a place's caches are checked against: the host paths the
// place is made over and keeps, and the mounts it is about to make. The host
// paths are resolved, as Make resolves the location and the state and lock
// directories.
type cachePlan struct {
	location string
	stateDir string
	lockDir  string
	// mounts are the place's planned mounts, in the order they are made. A cache's
	// host directory may not overlap a mount's host source, and its place may not
	// overlap a mount's container target.
	mounts []container.Mount
}

// placeCaches resolves the caches of the ecosystems names, in the order given, and
// returns what the manifest records of each. It makes no mount and no container.
// A cache that does not resolve, or that the plan refuses, is recorded with its
// reason in Skipped; only a name the maker's config lacks is an error.
func (m *DockerMaker) placeCaches(ctx context.Context, names []string, plan cachePlan) ([]ManifestCache, error) {
	if len(names) == 0 {
		return nil, nil
	}
	home, homeErr := os.UserHomeDir()
	if homeErr == nil {
		home = canonicalPath(home)
	}
	var out []ManifestCache
	// taken are the places of the caches recorded so far that are not skipped: a
	// cache's place may not overlap one of them.
	var taken []string
	for _, name := range names {
		e := m.ecosystemNamed(name)
		if e == nil {
			return nil, fmt.Errorf("checkout: ecosystem %q is not in the maker's config", name)
		}
		off := placeOffline(e)
		for _, c := range e.Caches() {
			rec := m.placeCache(ctx, name, e, off, c, plan, home, homeErr)
			if rec.Skipped == "" {
				if other := overlappingPlace(rec.PlacePath, taken); other != "" {
					rec.Skipped = fmt.Sprintf("the place path %s overlaps another cache's place %s", rec.PlacePath, other)
				} else {
					taken = append(taken, rec.PlacePath)
				}
			}
			out = append(out, rec)
		}
	}
	return out, nil
}

// placeCache is the record of one cache of ecosystem eco, e. off are e's offline
// variables with the place's home expanded.
func (m *DockerMaker) placeCache(ctx context.Context, eco string, e ecosystem.Ecosystem, off map[string]string, c ecosystem.Cache, plan cachePlan, home string, homeErr error) ManifestCache {
	rec := ManifestCache{Ecosystem: eco, Name: c.Name, Access: accessName(c.Access), Overlay: c.Overlay, Env: c.Env, Under: c.Under}
	if homeErr != nil {
		rec.Skipped = fmt.Sprintf("the home directory is not known, so no cache can be checked against it: %v", homeErr)
		return rec
	}
	loc, err := m.o.ResolveCache(ctx, c, ecosystem.ResolveOptions{
		Home:      home,
		Path:      os.Getenv("PATH"),
		Environ:   os.Environ(),
		Forbidden: []string{plan.location, plan.stateDir},
	})
	if err != nil {
		rec.Skipped = err.Error()
		return rec
	}
	rec.HostDir, rec.HostMissing = loc.Path, loc.Missing
	// The place sees a command's directory at the path the command printed, and an
	// Under cache below its home. A literal one is seen at its own path, so
	// Member takes it from the entry.
	resolved := map[string]string{}
	if c.Under == "" && c.Dir.Command != nil {
		resolved[c.Name] = loc.Path
	}
	if ms := ecosystem.Member(oneCache{Ecosystem: e, c: c, off: off}, resolved); len(ms.Caches) == 1 {
		rec.PlacePath = ms.Caches[0].Path
	}
	switch reason := hostRefusal(ctx, loc, plan, home); {
	case reason != "":
		rec.Skipped = reason
	case rec.PlacePath == "":
		rec.Skipped = "the entry gives the cache no absolute place in the place"
	default:
		rec.Skipped = placeRefusal(rec.PlacePath, plan)
	}
	return rec
}

// hostRefusal is why the cache at loc may not be mounted from its host directory,
// or "" when it may. A directory that is present is checked as a bind source is
// (container.CheckSource). Whether it is present or not, it may not be the root,
// hold the home directory, or overlap the location, the state or lock directory,
// or a mount's host source. A host directory inside the home directory, or under
// /tmp, is fine. A missing one is checked by its path alone: the place mounts an
// empty lower there.
func hostRefusal(ctx context.Context, loc ecosystem.CacheLocation, plan cachePlan, home string) string {
	host := loc.Path
	if !loc.Missing {
		if err := container.CheckSource(ctx, host, plan.lockDir); err != nil {
			return err.Error()
		}
	}
	if host == string(filepath.Separator) {
		return "the host directory is the root"
	}
	if contains(host, home) {
		return fmt.Sprintf("the host directory %s holds the home directory %s", host, home)
	}
	for _, q := range []struct{ what, path string }{
		{"the location", plan.location},
		{"the state directory", plan.stateDir},
		{"the lock directory", plan.lockDir},
	} {
		if overlaps(host, q.path) {
			return fmt.Sprintf("the host directory %s overlaps %s %s", host, q.what, q.path)
		}
	}
	for _, mt := range plan.mounts {
		if filepath.IsAbs(mt.Source) && !mt.Volume && overlaps(host, mt.Source) {
			return fmt.Sprintf("the host directory %s overlaps the place's mount of %s", host, mt.Source)
		}
	}
	return ""
}

// placeRefusal is why a cache may not be mounted at place, a path in the
// container, or "" when it may. A place inside the place's home directory is
// fine; one that holds the home, is the root, overlaps /tmp or a system tree, or
// overlaps a planned mount's container target is refused.
func placeRefusal(place string, plan cachePlan) string {
	if place == string(filepath.Separator) {
		return "the place path is the root"
	}
	if contains(place, placeHome) {
		return fmt.Sprintf("the place path %s holds the place's home %s", place, placeHome)
	}
	if overlaps(place, "/tmp") {
		return fmt.Sprintf("the place path %s overlaps /tmp", place)
	}
	for _, sys := range systemDirs {
		if overlaps(place, sys) {
			return fmt.Sprintf("the place path %s overlaps the system directory %s", place, sys)
		}
	}
	for _, mt := range plan.mounts {
		if overlaps(place, mt.Target) {
			return fmt.Sprintf("the place path %s overlaps the place's mount at %s", place, mt.Target)
		}
	}
	return ""
}

// overlappingPlace is the first of the places others that place equals, holds or
// lies under, or "" when none does.
func overlappingPlace(place string, others []string) string {
	for _, o := range others {
		if overlaps(place, o) {
			return o
		}
	}
	return ""
}

// accessName is a cache's access as the manifest states it.
func accessName(a ecosystem.Access) string {
	switch a {
	case ecosystem.Shared:
		return "shared"
	case ecosystem.PerPlace:
		return "per-place"
	}
	return ""
}

// placeOffline is e's offline variables with the place's home expanded, so
// ecosystem.Member, which reads them raw, can state an Under cache's place. A value
// that does not expand is kept as it is, and Member then states no place for it.
func placeOffline(e ecosystem.Ecosystem) map[string]string {
	off := map[string]string{}
	for k, v := range e.Offline() {
		if x, err := ecosystem.ExpandHome(v, placeHome); err == nil {
			v = x
		}
		off[k] = v
	}
	return off
}

// oneCache is the ecosystem e with only the cache c, and off as its offline
// variables, so ecosystem.Member states c's place alone.
type oneCache struct {
	ecosystem.Ecosystem
	c   ecosystem.Cache
	off map[string]string
}

// Caches is the one cache.
func (o oneCache) Caches() []ecosystem.Cache { return []ecosystem.Cache{o.c} }

// Offline is the expanded offline variables.
func (o oneCache) Offline() map[string]string { return o.off }

// canonicalPath is p with its symbolic links resolved when it exists, else p
// cleaned, so a path is compared with the resolved paths Make works with.
func canonicalPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}
