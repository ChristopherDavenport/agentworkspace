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
// A cache is stated only where its place is known from the ecosystem: one mounted
// under a home (Cache.Under) is the home's path joined with Under, and a cache
// with a literal Dir is at that same path inside. A cache whose Dir is a command
// is resolved by the maker, which states its place itself, so it is left out
// here. Member's result validates against workspace.Place.Validate.
func Member(e Ecosystem) workspace.Ecosystem {
	return build(e, workspace.SourceMade, nil)
}

// ObservedWarm is e as an observed member of a place statement, carrying the warm
// flag of each cache, keyed by cache name, that the place was seen to hold. It
// names the caches Member does, with the same places; MergePlace takes the warm
// flags onto the made member of the same name and place.
func ObservedWarm(e Ecosystem, warm map[string]bool) workspace.Ecosystem {
	return build(e, workspace.SourceObserved, warm)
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
func build(e Ecosystem, src workspace.Source, warm map[string]bool) workspace.Ecosystem {
	out := workspace.Ecosystem{Name: e.Name(), Source: src}
	off := e.Offline()
	caches := e.Caches()
	for _, c := range caches {
		p, ok := placeOf(c, off)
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
	for _, k := range sortedKeys(names) {
		out.Env = append(out.Env, k)
	}
	out.Offline = true
	var steps []string
	for _, cmd := range e.AfterFetch() {
		steps = append(steps, strings.Join(cmd, " "))
	}
	out.AfterFetch = strings.Join(steps, "; ")
	return out
}

// placeOf is where a cache is in the place, when the ecosystem states it: under
// its home, or at its literal directory. ok is false otherwise.
func placeOf(c Cache, off map[string]string) (string, bool) {
	var p string
	switch {
	case c.Under != "":
		p = path.Join(off[c.Env], c.Under)
	case c.Dir.Command == nil:
		p = c.Dir.Path
	default:
		return "", false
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
