package ecosystem_test

import (
	"reflect"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// TestMembersValidate holds each shipped language's made member and its observed
// warm member to workspace.Place's rules: each validates alone, and so does the
// merge of the two.
func TestMembersValidate(t *testing.T) {
	for name, e := range shipped(t) {
		t.Run(name, func(t *testing.T) {
			made := ecosystem.Member(e)
			observed := ecosystem.ObservedWarm(e, map[string]bool{"registry": true, "cache": true, "store": true, "mod": true})
			mp := workspace.Place{Ecosystems: []workspace.Ecosystem{made}}
			op := workspace.Place{Ecosystems: []workspace.Ecosystem{observed}}
			for label, p := range map[string]workspace.Place{
				"made":     mp,
				"observed": op,
				"merged":   workspace.MergePlace(mp, op),
			} {
				if err := p.Validate(); err != nil {
					t.Errorf("%s: Validate: %v", label, err)
				}
			}
		})
	}
}

// TestMemberOfCargo holds the cargo member to what the entry states: its two
// caches in the place under its CARGO_HOME, both overlays, the variables it sets,
// its offline flag and its after-fetch step, and no warm flag, which is observed.
func TestMemberOfCargo(t *testing.T) {
	got := ecosystem.Member(shipped(t)["cargo"])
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
}

// memberConfig is a config whose caches cover each way a cache is placed and
// accessed: shared read-only, shared overlay, a place's own, a cache under a home,
// and one whose directory is a command, which the member leaves out.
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
// with its Under, and a command's directory is left out. The observed member
// carries the warm flags of the caches named, and only those.
func TestMemberPlacesAndAccess(t *testing.T) {
	e := memberConfig(t)
	made := ecosystem.Member(e)
	wantMade := []workspace.Cache{
		{Path: "/var/cache/ro", Access: workspace.AccessRO},
		{Path: "/var/cache/ov", Access: workspace.AccessOverlay},
		{Path: "/var/cache/rw", Access: workspace.AccessRW},
		{Path: "/home/tool/t", Access: workspace.AccessRO},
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

	observed := ecosystem.ObservedWarm(e, map[string]bool{"ro": true, "under": true, "cmd": true})
	wantObserved := []workspace.Cache{
		{Path: "/var/cache/ro", Access: workspace.AccessRO, Warm: true},
		{Path: "/var/cache/ov", Access: workspace.AccessOverlay},
		{Path: "/var/cache/rw", Access: workspace.AccessRW},
		{Path: "/home/tool/t", Access: workspace.AccessRO, Warm: true},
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
	if want := []string{"/var/cache/ro", "/home/tool/t"}; !reflect.DeepEqual(warm, want) {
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
