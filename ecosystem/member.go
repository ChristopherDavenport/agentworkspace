package ecosystem

import (
	"maps"
	"path"
	"slices"
	"strings"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// Member is e as a made member of a place statement: its name, its caches with
// their places in the place and their access, the variables it sets, offline
// true, and its after-fetch step. A made member carries no warm flag, since warm
// is observed, so every cache is cold here.
//
// resolved maps a cache's name to its directory in the place, as the maker
// resolved it: for a cache whose Dir is a command, the command's output; for one
// mounted under a home, the home the maker gives joined with Under. A cache in
// resolved is at that place. A cache not in resolved is stated from the entry
// when the entry knows its place: a literal Dir that is absolute, or a cache
// under a place's home that is absolute (a home starting with the place's {home}
// is not known here).
// A cache with a command Dir and no entry in resolved is left out. A place that
// is not absolute and clean is left out too, so Member's result validates
// against workspace.Place.Validate.
func Member(e Ecosystem, resolved map[string]string) workspace.Ecosystem {
	out := workspace.Ecosystem{Name: e.Name(), Source: workspace.SourceMade}
	off := e.Offline()
	caches := e.Caches()
	for _, c := range caches {
		p, ok := placeOf(c, off, resolved)
		if !ok {
			continue
		}
		out.Caches = append(out.Caches, workspace.Cache{Path: p, Access: mountAccess(c)})
	}
	names := map[string]bool{}
	for k := range off {
		names[k] = true
	}
	for _, c := range caches {
		if c.Env != "" {
			names[c.Env] = true
		}
	}
	out.Env = append(out.Env, sortedKeys(names)...)
	out.Offline = true
	var steps []string
	for _, cmd := range e.AfterFetch() {
		steps = append(steps, strings.Join(cmd, " "))
	}
	out.AfterFetch = strings.Join(steps, "; ")
	return out
}

// placeOf is where a cache is in the place: resolved's place when it names the
// cache, else the place the entry states, under its absolute home or at its
// literal directory. ok is false when neither gives an absolute, clean place.
func placeOf(c Cache, off, resolved map[string]string) (string, bool) {
	p, ok := resolved[c.Name]
	if !ok {
		switch {
		case c.Under != "":
			home := off[c.Env]
			if !path.IsAbs(home) || path.Clean(home) != home {
				return "", false
			}
			p = path.Join(home, c.Under)
		case c.Dir.Command != nil:
			return "", false
		default:
			p = c.Dir.Path
		}
	}
	if !path.IsAbs(p) || path.Clean(p) != p {
		return "", false
	}
	return p, true
}

// mountAccess is how the place may use a cache: a shared cache is read-only, or
// an overlay where the language writes into it, and a place's own is writable.
func mountAccess(c Cache) workspace.MountAccess {
	switch c.Access {
	case Shared:
		if c.Overlay {
			return workspace.AccessOverlay
		}
		return workspace.AccessRO
	case PerPlace:
		return workspace.AccessRW
	}
	return ""
}

// sortedKeys is a map's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}
