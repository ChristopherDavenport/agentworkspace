package ecosystem

import (
	"path"
	"strings"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// Member is e as a made member of a place statement: its name, its caches with
// their places in the place and their access, the variables it sets, offline
// true, and its after-fetch step. A made member carries no warm flag, since warm
// is observed, so every cache is cold here; ObservedWarm states the warm ones.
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
	return build(e, resolved, workspace.SourceMade, nil)
}

// ObservedWarm is e as an observed member of a place statement, carrying the warm
// flag of each cache, keyed by cache name, that the place was seen to hold. It
// names the caches Member does, with the same places, resolved as Member takes
// them. It stands beside the made member of the same name: MergePlace keeps both,
// since a member is kept by its name and source, and the warm flags stay on this
// observed member, never on the made one.
func ObservedWarm(e Ecosystem, resolved map[string]string, warm map[string]bool) workspace.Ecosystem {
	return build(e, resolved, workspace.SourceObserved, warm)
}

// MemberNotes is e's notes for the model as made notes of a place statement, in
// the order of Context. Empty notes are left out, since a note needs text.
func MemberNotes(e Ecosystem) []workspace.Note {
	var out []workspace.Note
	for _, text := range e.Context() {
		if text != "" {
			out = append(out, workspace.Note{Source: workspace.SourceMade, Text: text})
		}
	}
	return out
}

// build is e as a member of source src. Made members state the variables, offline
// and the after-fetch step; observed ones state only their caches, with warm.
func build(e Ecosystem, resolved map[string]string, src workspace.Source, warm map[string]bool) workspace.Ecosystem {
	out := workspace.Ecosystem{Name: e.Name(), Source: src}
	off := e.Offline()
	caches := e.Caches()
	for _, c := range caches {
		p, ok := placeOf(c, off, resolved)
		if !ok {
			continue
		}
		out.Caches = append(out.Caches, workspace.Cache{
			Path:   p,
			Access: mountAccess(c),
			Warm:   src == workspace.SourceObserved && warm[c.Name],
		})
	}
	if src != workspace.SourceMade {
		return out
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
