package ecosystem_test

import (
	"reflect"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// placed is each of e's caches at a place under /place, as a maker resolves them:
// the place of the cache's name.
func placed(e ecosystem.Ecosystem) map[string]string {
	out := map[string]string{}
	for _, c := range e.Caches() {
		out[c.Name] = "/place/" + c.Name
	}
	return out
}

// TestMembersValidate holds each shipped language's made member and its observed
// warm member to workspace.Place's rules, with the caches the maker resolves and
// without: each validates alone, and so does the merge of the two.
func TestMembersValidate(t *testing.T) {
	for name, e := range shipped(t) {
		t.Run(name, func(t *testing.T) {
			for label, resolved := range map[string]map[string]string{"resolved": placed(e), "unresolved": nil} {
				made := ecosystem.Member(e, resolved)
				observed := ecosystem.ObservedWarm(e, resolved, map[string]bool{"registry": true, "cache": true, "store": true, "mod": true})
				mp := workspace.Place{Ecosystems: []workspace.Ecosystem{made}}
				op := workspace.Place{Ecosystems: []workspace.Ecosystem{observed}}
				for part, p := range map[string]workspace.Place{
					"made":     mp,
					"observed": op,
					"merged":   workspace.MergePlace(mp, op),
				} {
					if err := p.Validate(); err != nil {
						t.Errorf("%s %s: Validate: %v", label, part, err)
					}
				}
			}
		})
	}
}

// TestMemberOfCargo holds the cargo member to what the entry states and the maker
// resolves: its two caches in the place under the CARGO_HOME the maker gives, both
// overlays, the variables it sets, its offline flag and its after-fetch step, and
// no warm flag, which is observed. Without the resolved places it states no cache,
// since its home is the maker's.
func TestMemberOfCargo(t *testing.T) {
	e := shipped(t)["cargo"]
	resolved := map[string]string{"registry": "/home/dax/.cargo/registry", "git": "/home/dax/.cargo/git"}
	got := ecosystem.Member(e, resolved)
	want := workspace.Ecosystem{
		Name:       "cargo",
		Source:     workspace.SourceMade,
		Env:        []string{"CARGO_HOME", "CARGO_NET_OFFLINE"},
		Offline:    true,
		AfterFetch: "cargo fetch --offline",
		Caches: []workspace.Cache{
			{Path: "/home/dax/.cargo/registry", Access: workspace.AccessOverlay},
			{Path: "/home/dax/.cargo/git", Access: workspace.AccessOverlay},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Member(cargo) =\n %+v\nwant\n %+v", got, want)
	}
	if bare := ecosystem.Member(e, nil); len(bare.Caches) != 0 {
		t.Errorf("Member(cargo, nil) states caches %+v; its home is the maker's", bare.Caches)
	}
}

// memberConfig is a config whose caches cover each way a cache is placed and
// accessed: shared read-only, shared overlay, a place's own, a cache under a home,
// and one whose directory is a command, which the member states only when the
// maker resolves its place.
func memberConfig(t *testing.T) ecosystem.Ecosystem {
	t.Helper()
	c := base()
	c.Env["TOOL_HOME"] = "/home/tool"
	c.Caches = []ecosystem.Cache{
		{Name: "ro", Access: ecosystem.Shared, Dir: ecosystem.CacheDir{Path: "/var/cache/ro"}},
		{Name: "ov", Access: ecosystem.Shared, Overlay: true, Dir: ecosystem.CacheDir{Path: "/var/cache/ov"}},
		{Name: "rw", Access: ecosystem.PerPlace, Dir: ecosystem.CacheDir{Path: "/var/cache/rw"}},
		{Name: "under", Env: "TOOL_HOME", Under: "t", Access: ecosystem.Shared, Dir: ecosystem.CacheDir{Path: "/var/cache/under"}},
		{Name: "cmd", Access: ecosystem.Shared, Dir: ecosystem.CacheDir{Command: []string{"tool", "dir"}}},
	}
	e, err := ecosystem.FromConfig("tool", c)
	if err != nil {
		t.Fatalf("FromConfig: %v", err)
	}
	return e
}

// TestMemberPlacesAndAccess holds a member's caches to their places and accesses:
// a literal directory is at that path, a cache under a home is at the home joined
// with its Under, and a command's directory is at the place the maker resolved
// for it. The observed member carries the warm flags of the caches named, and
// only those.
func TestMemberPlacesAndAccess(t *testing.T) {
	e := memberConfig(t)
	resolved := map[string]string{"cmd": "/var/cache/cmd"}
	made := ecosystem.Member(e, resolved)
	wantMade := []workspace.Cache{
		{Path: "/var/cache/ro", Access: workspace.AccessRO},
		{Path: "/var/cache/ov", Access: workspace.AccessOverlay},
		{Path: "/var/cache/rw", Access: workspace.AccessRW},
		{Path: "/home/tool/t", Access: workspace.AccessRO},
		{Path: "/var/cache/cmd", Access: workspace.AccessRO},
	}
	if !reflect.DeepEqual(made.Caches, wantMade) {
		t.Errorf("made caches =\n %+v\nwant\n %+v", made.Caches, wantMade)
	}
	if made.Source != workspace.SourceMade || !made.Offline {
		t.Errorf("made member: source %q offline %v", made.Source, made.Offline)
	}
	if want := []string{"TOOL_HOME", "TOOL_OFFLINE"}; !reflect.DeepEqual(made.Env, want) {
		t.Errorf("made env = %v, want %v", made.Env, want)
	}

	observed := ecosystem.ObservedWarm(e, resolved, map[string]bool{"ro": true, "under": true, "cmd": true})
	wantObserved := []workspace.Cache{
		{Path: "/var/cache/ro", Access: workspace.AccessRO, Warm: true},
		{Path: "/var/cache/ov", Access: workspace.AccessOverlay},
		{Path: "/var/cache/rw", Access: workspace.AccessRW},
		{Path: "/home/tool/t", Access: workspace.AccessRO, Warm: true},
		{Path: "/var/cache/cmd", Access: workspace.AccessRO, Warm: true},
	}
	if observed.Source != workspace.SourceObserved || !reflect.DeepEqual(observed.Caches, wantObserved) {
		t.Errorf("observed member = %+v\nwant caches %+v", observed, wantObserved)
	}

	// The warm flags are observed: they stay on the observed member's caches
	// through a merge with the made statement, and the made part of the merge
	// carries none.
	merged := workspace.MergePlace(
		workspace.Place{Ecosystems: []workspace.Ecosystem{made}},
		workspace.Place{Ecosystems: []workspace.Ecosystem{observed}},
	)
	if err := merged.Validate(); err != nil {
		t.Errorf("merged: Validate: %v", err)
	}
	var warm []string
	for _, e := range merged.Ecosystems {
		for _, c := range e.Caches {
			if c.Warm {
				if e.Source != workspace.SourceObserved {
					t.Errorf("warm cache %s is in a %s member", c.Path, e.Source)
				}
				warm = append(warm, c.Path)
			}
		}
	}
	if want := []string{"/var/cache/ro", "/home/tool/t", "/var/cache/cmd"}; !reflect.DeepEqual(warm, want) {
		t.Errorf("warm caches in the merge = %v, want %v", warm, want)
	}
	for _, e := range merged.Made().Ecosystems {
		for _, c := range e.Caches {
			if c.Warm {
				t.Errorf("the made part of the merge holds warm cache %s", c.Path)
			}
		}
	}
	if got := (workspace.Place{Ecosystems: []workspace.Ecosystem{observed}}).Made().Ecosystems; len(got) != 0 {
		t.Errorf("an observed member reached Made(): %+v", got)
	}
}

// TestMemberPlacesOneCache holds one cache's place to the rule in Member's doc: a
// resolved place wins, and absent it the entry's literal directory or absolute
// home gives the place. A command's directory, a home the maker has not expanded
// and a place that is not absolute and clean give none, so the cache is left out.
func TestMemberPlacesOneCache(t *testing.T) {
	literal := ecosystem.CacheDir{Path: "/var/cache/c"}
	under := ecosystem.Cache{Name: "c", Env: "TOOL_HOME", Under: "t", Access: ecosystem.Shared, Dir: literal}
	tests := []struct {
		name     string
		cache    ecosystem.Cache
		home     string
		resolved map[string]string
		want     string
	}{
		{"a literal dir is at its path", ecosystem.Cache{Name: "c", Access: ecosystem.Shared, Dir: literal}, "", nil, "/var/cache/c"},
		{"a resolved place wins over a literal dir", ecosystem.Cache{Name: "c", Access: ecosystem.Shared, Dir: literal}, "", map[string]string{"c": "/srv/c"}, "/srv/c"},
		{"a literal dir under an unexpanded home is left out", ecosystem.Cache{Name: "c", Access: ecosystem.Shared, Dir: ecosystem.CacheDir{Path: "{home}/store"}}, "", nil, ""},
		{"a literal dir under a home the maker expanded", ecosystem.Cache{Name: "c", Access: ecosystem.Shared, Dir: ecosystem.CacheDir{Path: "{home}/store"}}, "", map[string]string{"c": "/home/dax/store"}, "/home/dax/store"},
		{"a command dir with no resolved place is left out", ecosystem.Cache{Name: "c", Access: ecosystem.Shared, Dir: ecosystem.CacheDir{Command: []string{"tool", "dir"}}}, "", nil, ""},
		{"a command dir is at its resolved place", ecosystem.Cache{Name: "c", Access: ecosystem.Shared, Dir: ecosystem.CacheDir{Command: []string{"tool", "dir"}}}, "", map[string]string{"c": "/var/cache/c"}, "/var/cache/c"},
		{"a cache under an absolute home", under, "/home/tool", nil, "/home/tool/t"},
		{"a cache under an unexpanded home is left out", under, "{home}/tool", nil, ""},
		{"a cache under an unexpanded home is at its resolved place", under, "{home}/tool", map[string]string{"c": "/home/dax/tool/t"}, "/home/dax/tool/t"},
		{"a resolved place that is relative is left out", ecosystem.Cache{Name: "c", Access: ecosystem.Shared, Dir: literal}, "", map[string]string{"c": "c/x"}, ""},
		{"a resolved place that is not clean is left out", ecosystem.Cache{Name: "c", Access: ecosystem.Shared, Dir: literal}, "", map[string]string{"c": "/var/cache/c/"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := base()
			c.Caches = []ecosystem.Cache{tt.cache}
			if tt.home != "" {
				c.Env[tt.cache.Env] = tt.home
			}
			e, err := ecosystem.FromConfig("tool", c)
			if err != nil {
				t.Fatalf("FromConfig: %v", err)
			}
			m := ecosystem.Member(e, tt.resolved)
			if tt.want == "" {
				if len(m.Caches) != 0 {
					t.Errorf("caches = %+v, want none", m.Caches)
				}
				return
			}
			if len(m.Caches) != 1 || m.Caches[0].Path != tt.want {
				t.Errorf("caches = %+v, want one at %q", m.Caches, tt.want)
			}
		})
	}
}

// TestMemberNotesAreMade holds the notes of a language to made notes, in the
// order of its context, with the empty ones left out.
func TestMemberNotesAreMade(t *testing.T) {
	e := shipped(t)["cargo"]
	notes := ecosystem.MemberNotes(e)
	ctx := e.Context()
	if len(notes) != len(ctx) {
		t.Fatalf("notes = %d, want %d", len(notes), len(ctx))
	}
	for i, n := range notes {
		if n.Source != workspace.SourceMade || n.Text != ctx[i] {
			t.Errorf("note %d = %+v, want made %q", i, n, ctx[i])
		}
	}
}
