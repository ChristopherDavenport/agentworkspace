package checkout

// The mounts a place makes for its ecosystem caches, and the variables the place
// sets for them. Make calls makeCaches in both modes once the caches are recorded
// (caches.go) and before the container is made; cacheEnv gives the variables the
// container and the after-fetch steps run with.

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// cachesDir is the directory under a place's state directory where the caches the
// place makes for itself go: a per-place cache's directory, and the empty lower of
// a shared overlay whose host directory is missing.
const cachesDir = "caches"

// cacheSetup is the place the caches are mounted in.
type cacheSetup struct {
	docker   container.Docker
	lockDir  string
	id, name string
	// dir is the place's state directory; cachesDir is made under it.
	dir string
	// overlays is the directory the overlay volumes' upper and work directories go in.
	overlays string
	// next is the number of the next overlay volume, which makeCaches advances.
	next *int
	// baseline is a baseline's directory (baseline.go): a per-place cache whose
	// directory baseline/caches/<stem> exists is an overlay over it instead of a
	// directory of its own, made without metacopy, so the baseline is never written.
	baseline string
	// fetched is a directory of kept layers (fetched.go), or "": a shared overlay
	// cache that has one there, <ecosystem>-<name>, lies over it and the host's.
	fetched string
	// hostErr is why overlays are not available on this host, or nil when they are.
	hostErr error
	// mounts are the place's other mounts: a cache's place and the directory an
	// Under cache is mounted under may not overlap one of them.
	mounts []container.Mount
}

// cacheMade is what the caches add to the place: their mounts, in parent-first
// order, the tmpfs mounts their Under directories need, and a note for each cache
// that fell back or is skipped.
type cacheMade struct {
	mounts []container.Mount
	tmpfs  []container.Tmpfs
	notes  []string
}

// makeCaches makes the mounts of the caches that are not skipped, and sets each
// record's Volume, Dir, Fallback or Skipped as it goes:
//
//   - a per-place cache is a directory under dir/caches, mode 0700, bound
//     read-write, and Dir is that directory;
//   - a shared cache with Overlay is an overlay volume over its host directory, or
//     over an empty directory under dir/caches when the host directory is missing
//     (Dir). Its upper and work directories are under overlays, and it is made
//     without metacopy. It is mounted read-write, and Volume names it;
//   - when overlays are not available (hostErr), a shared cache with Overlay is
//     instead a read-only bind of its host directory, with Fallback and a note
//     saying why; one whose host directory is missing is skipped;
//   - a shared cache without Overlay is a read-only bind of its host directory, and
//     is skipped when that directory is missing.
//
// A cache under a home (Under) also gets a tmpfs at that home, mode 1777, which the
// container runs before the mounts inside it, so docker does not make the home's
// directory root-owned. An error is a host failure that stops the Make; a cache
// that cannot be mounted is skipped, not an error.
func (m *DockerMaker) makeCaches(ctx context.Context, s cacheSetup, caches []ManifestCache) (cacheMade, error) {
	var out cacheMade
	cdir := filepath.Join(s.dir, cachesDir)
	for i := range caches {
		c := &caches[i]
		if c.Skipped != "" {
			continue
		}
		var home string
		if c.Under != "" {
			e := m.ecosystemNamed(c.Ecosystem)
			if e == nil {
				return cacheMade{}, fmt.Errorf("checkout: ecosystem %q is not in the maker's config", c.Ecosystem)
			}
			home = placeOffline(e)[c.Env]
			if at := overlappingMount(home, s.mounts); at != "" {
				c.Skipped = fmt.Sprintf("the home %s, under which the cache is mounted, overlaps the place's mount at %s", home, at)
				continue
			}
		}
		stem := c.Ecosystem + "-" + c.Name
		overlay := c.Access == "shared" && c.Overlay
		if overlay && s.hostErr != nil {
			if c.HostMissing {
				c.Skipped = "the host cache does not exist, and overlays are not available: " + s.hostErr.Error()
				continue
			}
			c.Fallback = s.hostErr.Error()
			out.notes = append(out.notes, fmt.Sprintf("checkout: the %s cache %s is read-only in the place: overlays are not available on this host: %s", c.Ecosystem, c.Name, c.Fallback))
			overlay = false
		}
		basis := ""
		if s.baseline != "" && c.Access == "per-place" {
			if fi, err := os.Stat(filepath.Join(s.baseline, cachesDir, stem)); err == nil && fi.IsDir() {
				basis = filepath.Join(s.baseline, cachesDir, stem)
			}
		}
		switch {
		case basis != "":
			ov, err := makeOverlay(ctx, s.docker, s.lockDir, s.id, s.name, basis, s.overlays, *s.next, false)
			if err != nil {
				return cacheMade{}, err
			}
			*s.next++
			c.Volume = ov.Volume
			out.mounts = append(out.mounts, container.Mount{Source: ov.Volume, Target: c.PlacePath, Volume: true, Role: agentworkspace.RoleCache})
		case c.Access == "per-place":
			dir := filepath.Join(cdir, stem)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return cacheMade{}, fmt.Errorf("checkout: cache directory %s: %w", dir, err)
			}
			if err := container.CheckSource(ctx, dir, s.lockDir); err != nil {
				c.Skipped = err.Error()
				continue
			}
			c.Dir = dir
			out.mounts = append(out.mounts, container.Mount{Source: dir, Target: c.PlacePath, Role: agentworkspace.RoleCache})
		case overlay:
			lower := c.HostDir
			if c.HostMissing {
				lower = filepath.Join(cdir, stem+"-lower")
				if err := os.MkdirAll(lower, 0o700); err != nil {
					return cacheMade{}, fmt.Errorf("checkout: cache lower directory %s: %w", lower, err)
				}
				c.Dir = lower
			}
			var above []string
			if s.fetched != "" {
				layer := filepath.Join(s.fetched, stem)
				if fi, err := os.Stat(layer); err == nil && fi.IsDir() {
					above = []string{layer}
				}
			}
			ov, err := makeOverlay(ctx, s.docker, s.lockDir, s.id, s.name, lower, s.overlays, *s.next, false, above...)
			if err != nil {
				return cacheMade{}, err
			}
			*s.next++
			c.Volume = ov.Volume
			out.mounts = append(out.mounts, container.Mount{Source: ov.Volume, Target: c.PlacePath, Volume: true, Role: agentworkspace.RoleCache})
		case c.HostMissing:
			c.Skipped = "the host cache does not exist"
			continue
		default:
			out.mounts = append(out.mounts, container.Mount{Source: c.HostDir, Target: c.PlacePath, ReadOnly: true, Role: agentworkspace.RoleCache})
		}
		if home != "" && !slices.ContainsFunc(placeTmpfs(), func(t Tmpfs) bool { return t.Target == home }) &&
			!slices.ContainsFunc(out.tmpfs, func(t container.Tmpfs) bool { return t.Path == home }) {
			out.tmpfs = append(out.tmpfs, container.Tmpfs{Path: home, Mode: os.ModeSticky | 0o777})
		}
	}
	// Every cache that is skipped, here or when it was recorded, is noted.
	for _, c := range caches {
		if c.Skipped != "" {
			out.notes = append(out.notes, fmt.Sprintf("cache %s/%s is not mounted: %s", c.Ecosystem, c.Name, c.Skipped))
		}
	}
	slices.SortStableFunc(out.mounts, mountsByDepth)
	return out, nil
}

// overlappingMount is the target of the first of mounts that overlaps p, or "" when
// none does.
func overlappingMount(p string, mounts []container.Mount) string {
	for _, mt := range mounts {
		if overlaps(p, mt.Target) {
			return mt.Target
		}
	}
	return ""
}

// cacheOverlayErr is why overlays are not available to the caches, or nil when no
// cache is an overlay or they are. The overlay directory's path must be one an
// overlay can name, and dockerd must run as root on this machine (CheckOverlayHost).
// Clone mode checks the host before any cache, so it does not call this.
func cacheOverlayErr(ctx context.Context, d container.Docker, caches []ManifestCache, overlays string) error {
	if !slices.ContainsFunc(caches, func(c ManifestCache) bool {
		return c.Skipped == "" && c.Access == "shared" && c.Overlay
	}) {
		return nil
	}
	if err := CheckOverlayPath(overlays); err != nil {
		return err
	}
	return CheckOverlayHost(ctx, d)
}

// cacheEnv is the variables the place sets beyond the maker's environment env, for
// the container and for the after-fetch steps: each named ecosystem's offline
// variables with the place's home expanded, and each mounted cache's variable set
// to the cache's place. A cache under a home sets no variable of its own: its
// variable names the home, which the ecosystem's offline variables already set. A
// variable that two of these set to different values, or that one of them and env
// set differently, is an error naming both sources. A variable env already sets to
// the same value is left out. The entries are NAME=value, in name order.
func (m *DockerMaker) cacheEnv(names []string, caches []ManifestCache, env []string) ([]string, error) {
	maker := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		maker[k] = v
	}
	type setting struct{ value, source string }
	got := map[string]setting{}
	set := func(k, v, src string) error {
		if mv, ok := maker[k]; ok {
			if mv == v {
				return nil
			}
			return envConflict(k, mv, "the maker's environment", v, src)
		}
		if old, ok := got[k]; ok {
			if old.value == v {
				return nil
			}
			return envConflict(k, old.value, old.source, v, src)
		}
		got[k] = setting{v, src}
		return nil
	}
	for _, name := range names {
		e := m.ecosystemNamed(name)
		if e == nil {
			return nil, fmt.Errorf("checkout: ecosystem %q is not in the maker's config", name)
		}
		off := e.Offline()
		for _, k := range slices.Sorted(maps.Keys(off)) {
			v, err := ecosystem.ExpandHome(off[k], placeHome)
			if err != nil {
				return nil, fmt.Errorf("checkout: ecosystem %s: offline variable %s: %w", name, k, err)
			}
			if err := set(k, v, "ecosystem "+name); err != nil {
				return nil, err
			}
		}
	}
	for _, c := range caches {
		if c.Skipped != "" || c.Env == "" || c.Under != "" {
			continue
		}
		if err := set(c.Env, c.PlacePath, "cache "+c.Ecosystem+"/"+c.Name); err != nil {
			return nil, err
		}
	}
	var out []string
	for _, k := range slices.Sorted(maps.Keys(got)) {
		out = append(out, k+"="+got[k].value)
	}
	return out, nil
}

// envConflict is the error for a variable two sources set to different values.
func envConflict(k, v1, src1, v2, src2 string) error {
	return fmt.Errorf("checkout: environment variable %s is set to %q by %s and to %q by %s: the place's ecosystems and caches must agree", k, v1, src1, v2, src2)
}
