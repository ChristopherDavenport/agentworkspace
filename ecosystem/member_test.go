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

// underHome is a hand-made language whose two caches are overlays under the home
// the maker gives.
func underHome() lang {
	cache := func(name string) ecosystem.Cache {
		return ecosystem.Cache{Name: name, Env: "TOOL_HOME", Under: name, Access: ecosystem.Shared, Overlay: true,
			Dir: ecosystem.CacheDir{Command: []string{"tool", "dir", name}}}
	}
	return lang{
		name:       "tool",
		caches:     []ecosystem.Cache{cache("registry"), cache("git")},
		offline:    map[string]string{"TOOL_HOME": "{home}/.tool", "TOOL_OFFLINE": "true"},
		afterFetch: [][]string{{"tool", "fetch", "--offline"}, {"tool", "check"}},
	}
}

// TestMembersValidate holds each made member to workspace.Place's rules, with the
// caches the maker resolves and without.
func TestMembersValidate(t *testing.T) {
	for name, e := range map[string]ecosystem.Ecosystem{"under a home": underHome(), "each way": memberLang(), "no cache": lang{name: "bare"}} {
		t.Run(name, func(t *testing.T) {
			for label, resolved := range map[string]map[string]string{"resolved": placed(e), "unresolved": nil} {
				p := workspace.Place{Ecosystems: []workspace.Ecosystem{ecosystem.Member(e, resolved)}}
				if err := p.Validate(); err != nil {
					t.Errorf("%s: Validate: %v", label, err)
				}
			}
		})
	}
}

// TestMemberStatesTheWholeMadeMember holds a made member to what the language
// states and the maker resolves: its caches under the home the maker gives, the
// variables it sets, its offline flag and its after-fetch step, and no warm flag,
// which is observed. Without the resolved places it states no cache, since its
// home is the maker's.
func TestMemberStatesTheWholeMadeMember(t *testing.T) {
	e := underHome()
	resolved := map[string]string{"registry": "/home/dax/.tool/registry", "git": "/home/dax/.tool/git"}
	got := ecosystem.Member(e, resolved)
	want := workspace.Ecosystem{
		Name:       "tool",
		Source:     workspace.SourceMade,
		Env:        []string{"TOOL_HOME", "TOOL_OFFLINE"},
		Offline:    true,
		AfterFetch: "tool fetch --offline; tool check",
		Caches: []workspace.Cache{
			{Path: "/home/dax/.tool/registry", Access: workspace.AccessOverlay},
			{Path: "/home/dax/.tool/git", Access: workspace.AccessOverlay},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Member =\n %+v\nwant\n %+v", got, want)
	}
	if bare := ecosystem.Member(e, nil); len(bare.Caches) != 0 {
		t.Errorf("Member(e, nil) states caches %+v; its home is the maker's", bare.Caches)
	}
}

// memberLang is a language whose caches cover each way a cache is placed and
// accessed: shared read-only, shared overlay, a place's own, a cache under a home,
// and one whose directory is a command, which the member states only when the
// maker resolves its place.
func memberLang() lang {
	return lang{
		name:    "tool",
		offline: map[string]string{"TOOL_HOME": "/home/tool", "TOOL_OFFLINE": "1"},
		caches: []ecosystem.Cache{
			{Name: "ro", Access: ecosystem.Shared, Dir: ecosystem.CacheDir{Path: "/var/cache/ro"}},
			{Name: "ov", Access: ecosystem.Shared, Overlay: true, Dir: ecosystem.CacheDir{Path: "/var/cache/ov"}},
			{Name: "rw", Access: ecosystem.PerPlace, Dir: ecosystem.CacheDir{Path: "/var/cache/rw"}},
			{Name: "under", Env: "TOOL_HOME", Under: "t", Access: ecosystem.Shared, Dir: ecosystem.CacheDir{Path: "/var/cache/under"}},
			{Name: "cmd", Access: ecosystem.Shared, Dir: ecosystem.CacheDir{Command: []string{"tool", "dir"}}},
		},
	}
}

// TestMemberPlacesAndAccess holds a member's caches to their places and accesses:
// a literal directory is at that path, a cache under a home is at the home joined
// with its Under, and a command's directory is at the place the maker resolved
// for it.
func TestMemberPlacesAndAccess(t *testing.T) {
	e := memberLang()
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
			e := lang{name: "tool", caches: []ecosystem.Cache{tt.cache}}
			if tt.home != "" {
				e.offline = map[string]string{tt.cache.Env: tt.home}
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
