package ecosystem_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// rootWith is a project directory under t.TempDir() holding files, each relative
// path mapped to its content, opened as the *os.Root the project is read through.
func rootWith(t *testing.T, files map[string]string) *os.Root {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return root
}

// shipped returns the shipped languages by name, failing the test when they do
// not build.
func shipped(t *testing.T) map[string]ecosystem.Ecosystem {
	t.Helper()
	ds, err := ecosystem.Defaults()
	if err != nil {
		t.Fatalf("Defaults: %v", err)
	}
	out := map[string]ecosystem.Ecosystem{}
	for _, d := range ds {
		out[d.Name()] = d
	}
	return out
}

// base is a valid config with a fetch section, which the refusal table changes.
func base() ecosystem.Config {
	return ecosystem.Config{
		Detect: []string{"tool.toml"},
		Caches: []ecosystem.Cache{{
			Name:   "store",
			Env:    "TOOL_STORE",
			Access: ecosystem.Shared,
			Dir:    ecosystem.CacheDir{Path: "/var/cache/tool"},
		}},
		Env:     map[string]string{"TOOL_OFFLINE": "1"},
		Version: []string{"tool", "--version"},
		Fetch: &ecosystem.FetchConfig{
			Hosts:     []string{"packages.example.com"},
			Manifests: []string{"tool.toml"},
			Env:       map[string]string{"TOOL_STORE": "{staging}/store"},
			Run:       []ecosystem.Step{{Alternatives: [][]string{{"tool", "add", "--", "{add}"}, {"tool", "lock"}}}},
			Back:      ecosystem.BackConfig{Whole: []string{"tool.lock"}},
		},
	}
}

func TestBaseConfigIsValid(t *testing.T) {
	if _, err := ecosystem.FromConfig("tool", base()); err != nil {
		t.Fatalf("the base config: %v", err)
	}
}

func TestShippedEntriesAreValidAndNamed(t *testing.T) {
	got := shipped(t)
	var names []string
	for n := range got {
		names = append(names, n)
	}
	slices.Sort(names)
	if want := []string{"cargo", "go", "npm", "pnpm", "uv"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("shipped = %v, want %v", names, want)
	}
}

// TestShippedRecipesRunNoPackageCode holds each shipped recipe to the rule: a
// fetch runs no package's code. An npm or pnpm install runs with
// --ignore-scripts; uv builds no source distribution; nothing is an ingest.
func TestShippedRecipesRunNoPackageCode(t *testing.T) {
	for name, e := range shipped(t) {
		t.Run(name, func(t *testing.T) {
			req, err := e.Dependencies(".", []string{"pkg"})
			if err != nil {
				t.Fatalf("Dependencies: %v", err)
			}
			for _, cmd := range req.Commands {
				prog, sub := cmd[0], ""
				if len(cmd) > 1 {
					sub = cmd[1]
				}
				switch {
				case prog == "npm" || prog == "pnpm":
					// Every npm and pnpm command of a fetch, fetch included, runs no
					// install script: by its flag, or by the fetch's environment.
					if !scriptsOff(cmd, req.Env) {
						t.Errorf("%v may run install scripts; want --ignore-scripts or npm_config_ignore_scripts=true in the fetch", cmd)
					}
				case prog == "uv":
					if sub == "sync" || sub == "lock" || sub == "add" {
						if !slices.Contains(cmd, "--no-build") {
							t.Errorf("%v may build a source distribution; want --no-build", cmd)
						}
					}
				}
			}
			if name == "uv" && req.Env["UV_NO_BUILD"] != "1" {
				t.Errorf("uv's fetch env UV_NO_BUILD = %q, want 1", req.Env["UV_NO_BUILD"])
			}
			for _, cmd := range req.Commands {
				if strings.Contains(strings.Join(cmd, " "), "ingest") {
					t.Errorf("%v is an ingest command", cmd)
				}
			}
		})
	}
}

// TestShippedOfflineAndAfterFetchCarryNoCredential holds the place's side to the
// insulation rule: the offline variables and the after-fetch commands name no
// credential, and no placeholder.
func TestShippedOfflineAndAfterFetchCarryNoCredential(t *testing.T) {
	for name, e := range shipped(t) {
		t.Run(name, func(t *testing.T) {
			for k, v := range e.Offline() {
				if k2 := strings.ToLower(k); strings.Contains(k2, "token") || strings.Contains(k2, "auth") || strings.Contains(k2, "password") {
					t.Errorf("offline variable %s=%s names a credential", k, v)
				}
			}
			for _, cmd := range e.AfterFetch() {
				for _, el := range cmd {
					if strings.ContainsAny(el, "{}") {
						t.Errorf("after-fetch %v has a placeholder", cmd)
					}
					if k, _, ok := strings.Cut(el, "="); ok && (strings.Contains(strings.ToLower(k), "token") || strings.Contains(strings.ToLower(k), "auth")) {
						t.Errorf("after-fetch %v sets credential %s", cmd, k)
					}
				}
			}
		})
	}
}

// TestShippedEntriesHaveNotesAndHosts holds each shipped language to notes for
// the model, and each fetch to at least one host.
func TestShippedEntriesHaveNotesAndHosts(t *testing.T) {
	for name, e := range shipped(t) {
		t.Run(name, func(t *testing.T) {
			if len(e.Context()) == 0 {
				t.Error("no notes for the model")
			}
			req, err := e.Dependencies(".", nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(req.Hosts) == 0 {
				t.Error("no hosts")
			}
		})
	}
}

func TestFromConfigRefuses(t *testing.T) {
	tests := []struct {
		name string
		edit func(*ecosystem.Config)
	}{
		{"name not a name", nil},
		{"no detect", func(c *ecosystem.Config) { c.Detect = nil }},
		{"detect escapes", func(c *ecosystem.Config) { c.Detect = []string{"../tool.toml"} }},
		{"no version", func(c *ecosystem.Config) { c.Version = nil }},
		{"cache with no access", func(c *ecosystem.Config) { c.Caches[0].Access = 0 }},
		{"cache with an unknown access", func(c *ecosystem.Config) { c.Caches[0].Access = ecosystem.Access(9) }},
		{"cache with a path and a command", func(c *ecosystem.Config) {
			c.Caches[0].Dir.Command = []string{"tool", "dir"}
		}},
		{"cache with no directory", func(c *ecosystem.Config) { c.Caches[0].Dir = ecosystem.CacheDir{} }},
		{"cache path not absolute", func(c *ecosystem.Config) { c.Caches[0].Dir.Path = "store" }},
		{"cache name twice", func(c *ecosystem.Config) {
			c.Caches = append(c.Caches, c.Caches[0])
		}},
		{"offline credential", func(c *ecosystem.Config) { c.Env["TOOL_TOKEN"] = "x" }},
		{"offline password", func(c *ecosystem.Config) { c.Env["REGISTRY_PASSWORD"] = "x" }},
		{"offline URL with user information", func(c *ecosystem.Config) {
			c.Env["TOOL_INDEX"] = "https://user:pw@packages.example.com/simple"
		}},
		{"after-fetch with a placeholder", func(c *ecosystem.Config) {
			c.AfterFetch = [][]string{{"tool", "sync", "{staging}"}}
		}},
		{"after-fetch sets a credential", func(c *ecosystem.Config) {
			c.AfterFetch = [][]string{{"tool", "sync", "TOOL_AUTH=1"}}
		}},
		{"after-fetch with no program", func(c *ecosystem.Config) {
			c.AfterFetch = [][]string{{""}}
		}},
		{"fetch with no run", func(c *ecosystem.Config) { c.Fetch.Run = nil }},
		{"run with an unknown placeholder", func(c *ecosystem.Config) {
			c.Fetch.Run = []ecosystem.Step{{Alternatives: [][]string{{"tool", "fetch", "{home}"}}}}
		}},
		{"run with add not after --", func(c *ecosystem.Config) {
			c.Fetch.Run = []ecosystem.Step{{Alternatives: [][]string{{"tool", "add", "{add}"}}}}
		}},
		{"run with two placeholders", func(c *ecosystem.Config) {
			c.Fetch.Run = []ecosystem.Step{{Alternatives: [][]string{{"tool", "add", "--", "{add}", "{add?}"}}}}
		}},
		{"host an IP address", func(c *ecosystem.Config) { c.Fetch.Hosts = []string{"10.0.0.1"} }},
		{"manifest escapes", func(c *ecosystem.Config) { c.Fetch.Manifests = []string{"../tool.toml"} }},
		{"back escapes", func(c *ecosystem.Config) { c.Fetch.Back.Whole = []string{"../tool.lock"} }},
		{"refuse with an empty string", func(c *ecosystem.Config) {
			c.Fetch.Refuse.Contains = map[string][]string{"tool.toml": {""}}
		}},
		{"fetch env with a brace", func(c *ecosystem.Config) {
			c.Fetch.Env["TOOL_STORE"] = "{store}/x"
		}},
		{"pin with no group", func(c *ecosystem.Config) {
			c.Pins = []ecosystem.Pin{{File: "tool.toml", Match: "tool"}}
		}},
		{"offline NPM_KEY", func(c *ecosystem.Config) { c.Env["NPM_KEY"] = "x" }},
		{"offline AWS_ACCESS_KEY_ID", func(c *ecosystem.Config) { c.Env["AWS_ACCESS_KEY_ID"] = "x" }},
		{"offline ACCESS_KEY", func(c *ecosystem.Config) { c.Env["ACCESS_KEY"] = "x" }},
		{"offline KEY", func(c *ecosystem.Config) { c.Env["KEY"] = "x" }},
		{"under with no env", func(c *ecosystem.Config) {
			c.Caches[0].Under = "store"
			c.Caches[0].Env = ""
		}},
		{"under names no offline home", func(c *ecosystem.Config) { c.Caches[0].Under = "store" }},
		{"under home not absolute", func(c *ecosystem.Config) {
			c.Env["TOOL_STORE"] = "home"
			c.Caches[0].Under = "store"
		}},
		{"under home not clean", func(c *ecosystem.Config) {
			c.Env["TOOL_STORE"] = "/home/tool/"
			c.Caches[0].Under = "store"
		}},
		{"under escapes", func(c *ecosystem.Config) {
			c.Env["TOOL_STORE"] = "/home/tool"
			c.Caches[0].Under = "../store"
		}},
		{"under is the home itself", func(c *ecosystem.Config) {
			c.Env["TOOL_STORE"] = "/home/tool"
			c.Caches[0].Under = "."
		}},
		{"under is absolute", func(c *ecosystem.Config) {
			c.Env["TOOL_STORE"] = "/home/tool"
			c.Caches[0].Under = "/store"
		}},
		{"two caches under one place", func(c *ecosystem.Config) {
			c.Env["TOOL_STORE"] = "/home/tool"
			c.Caches[0].Under = "store"
			c.Caches = append(c.Caches, ecosystem.Cache{Name: "other", Env: "TOOL_STORE", Under: "store",
				Access: ecosystem.Shared, Dir: ecosystem.CacheDir{Path: "/var/cache/other"}})
		}},
		{"overlay on a place cache", func(c *ecosystem.Config) {
			c.Caches[0].Access = ecosystem.PerPlace
			c.Caches[0].Overlay = true
		}},
		{"read root on a place cache", func(c *ecosystem.Config) {
			c.Caches[0].Access = ecosystem.PerPlace
			c.Caches[0].ReadRoot = true
		}},
		{"replace escapes", func(c *ecosystem.Config) { c.Caches[0].Replace = []string{"../index/**"} }},
		{"replace absolute", func(c *ecosystem.Config) { c.Caches[0].Replace = []string{"/index"} }},
		{"cache dir is the whole cargo home", func(c *ecosystem.Config) {
			c.Caches[0].Dir = ecosystem.CacheDir{Path: "/home/dax/.cargo"}
		}},
		{"cache dir is a credentials file", func(c *ecosystem.Config) {
			c.Caches[0].Dir = ecosystem.CacheDir{Path: "/home/dax/.cargo/credentials.toml"}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := base()
			name := "tool"
			if tt.edit == nil {
				name = "Bad_Name"
			} else {
				tt.edit(&c)
			}
			if _, err := ecosystem.FromConfig(name, c); err == nil {
				t.Fatal("FromConfig accepted the config; want an error")
			}
		})
	}
}

// TestExpandHome holds the placeholder to its rule: a leading {home} is replaced
// by the home, alone or followed by /, and anywhere else it is an error, as is an
// empty or relative home.
func TestExpandHome(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		home    string
		want    string
		wantErr bool
	}{
		{"no placeholder", "/var/cache/x", "/home/dax", "/var/cache/x", false},
		{"empty value", "", "/home/dax", "", false},
		{"home alone", "{home}", "/home/dax", "/home/dax", false},
		{"home then a path", "{home}/.cargo", "/home/dax", "/home/dax/.cargo", false},
		{"home with a trailing slash", "{home}/.cargo", "/home/dax/", "/home/dax/.cargo", false},
		{"root as the home", "{home}/.cargo", "/", "/.cargo", false},
		{"root as the home, alone", "{home}", "/", "/", false},
		{"empty home, no placeholder", "/var/cache/x", "", "", true},
		{"empty home", "{home}/.cargo", "", "", true},
		{"relative home", "{home}/.cargo", "dax", "", true},
		{"placeholder not leading", "/x/{home}", "/home/dax", "", true},
		{"placeholder in the middle", "a{home}/x", "/home/dax", "", true},
		{"placeholder followed by a letter", "{home}x", "/home/dax", "", true},
		{"placeholder twice", "{home}/{home}", "/home/dax", "", true},
		{"placeholder with a relative value", "{home}x/y", "/home/dax", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ecosystem.ExpandHome(tt.value, tt.home)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ExpandHome(%q, %q) error = %v, want error %v", tt.value, tt.home, err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("ExpandHome(%q, %q) = %q, want %q", tt.value, tt.home, got, tt.want)
			}
		})
	}
}

// TestHomePlaceholderInConfig holds a config's use of {home} to the rule: the
// place's home may lead an offline variable and an under home, and nothing else.
// A cache's directory on the host never holds {home}, a literal path or a
// command's argument, since the host's cache is not in the place's home.
func TestHomePlaceholderInConfig(t *testing.T) {
	tests := []struct {
		name    string
		edit    func(*ecosystem.Config)
		wantErr bool
	}{
		{"an offline variable leads with home", func(c *ecosystem.Config) { c.Env["TOOL_OFFLINE"] = "{home}/tool" }, false},
		{"an under home leads with home", func(c *ecosystem.Config) {
			c.Env["TOOL_STORE"] = "{home}/tool"
			c.Caches[0].Under = "store"
		}, false},
		{"a literal dir leads with home is refused", func(c *ecosystem.Config) { c.Caches[0].Dir.Path = "{home}/store" }, true},
		{"a literal dir that is home alone is refused", func(c *ecosystem.Config) { c.Caches[0].Dir.Path = "{home}" }, true},
		{"a command dir with home in an argument is refused", func(c *ecosystem.Config) {
			c.Caches[0].Dir = ecosystem.CacheDir{Command: []string{"tool", "dir", "{home}/store"}}
		}, true},
		{"a command dir with home as its program is refused", func(c *ecosystem.Config) {
			c.Caches[0].Dir = ecosystem.CacheDir{Command: []string{"{home}/bin/tool", "dir"}}
		}, true},
		{"an offline variable with home in the middle", func(c *ecosystem.Config) { c.Env["TOOL_OFFLINE"] = "x{home}" }, true},
		{"an offline variable with home twice", func(c *ecosystem.Config) { c.Env["TOOL_OFFLINE"] = "{home}/{home}" }, true},
		{"an offline variable with home not followed by a slash", func(c *ecosystem.Config) { c.Env["TOOL_OFFLINE"] = "{home}tool" }, true},
		{"a literal dir with home not leading", func(c *ecosystem.Config) { c.Caches[0].Dir.Path = "/x/{home}/store" }, true},
		{"a literal dir with home followed by a letter", func(c *ecosystem.Config) { c.Caches[0].Dir.Path = "{home}store" }, true},
		{"a literal dir with home twice", func(c *ecosystem.Config) { c.Caches[0].Dir.Path = "{home}/a/{home}" }, true},
		{"a literal dir with home and a relative path", func(c *ecosystem.Config) { c.Caches[0].Dir.Path = "{home}/../store" }, true},
		{"an under home with home not leading", func(c *ecosystem.Config) {
			c.Env["TOOL_STORE"] = "x{home}/tool"
			c.Caches[0].Under = "store"
		}, true},
		{"an under home that is not clean", func(c *ecosystem.Config) {
			c.Env["TOOL_STORE"] = "{home}//tool"
			c.Caches[0].Under = "store"
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := base()
			tt.edit(&c)
			_, err := ecosystem.FromConfig("tool", c)
			if (err != nil) != tt.wantErr {
				t.Fatalf("FromConfig error = %v, want error %v", err, tt.wantErr)
			}
		})
	}
}

// TestCacheDirRefusesWholeHomes holds a literal cache directory to the rule that a
// place never mounts a credential or a whole home directory: the root, /home,
// /root, /Users, one element under /home or /Users, and the credential names. A
// directory under such a home, one element deeper, is fine. A {home} in the
// directory is refused whatever it names, since the place's home is not on the
// host.
func TestCacheDirRefusesWholeHomes(t *testing.T) {
	tests := []struct {
		dir     string
		refused bool
	}{
		{"/", true},
		{"/home", true},
		{"/root", true},
		{"/Users", true},
		{"/home/chris", true},
		{"/Users/chris", true},
		{"/home/chris/", true},
		{"/home/chris/.ssh", true},
		{"/home/chris/.cargo", true},
		{"/home/chris/cache", false},
		{"/Users/chris/cache", false},
		{"/root/cache", false},
		{"{home}", true},
		{"{home}/.cargo", true},
		{"{home}/cache", true},
		{"{home}/.cache/go-build", true},
		{"/var/cache/tool", false},
		{"/srv", false},
	}
	for _, tt := range tests {
		t.Run(tt.dir, func(t *testing.T) {
			c := base()
			c.Caches[0].Dir = ecosystem.CacheDir{Path: tt.dir}
			_, err := ecosystem.FromConfig("tool", c)
			if (err != nil) != tt.refused {
				t.Fatalf("FromConfig with dir %q: error = %v, want refused %v", tt.dir, err, tt.refused)
			}
		})
	}
}

// homeLike reports whether a value names a real home directory: under /home or
// /Users, or /root.
func homeLike(v string) bool {
	for _, p := range []string{"/home/", "/Users/", "/root/"} {
		if strings.HasPrefix(v, p) {
			return true
		}
	}
	return v == "/root"
}

// TestShippedEntriesHoldNoAbsoluteHome holds the shipped entries to the two homes'
// rules: no offline variable names an absolute home, which the maker gives as
// {home}, and no cache's host directory names a home or holds {home}, since the
// host's directory is not the place's home.
func TestShippedEntriesHoldNoAbsoluteHome(t *testing.T) {
	cfgs, err := ecosystem.Shipped()
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range cfgs {
		for k, v := range c.Env {
			if homeLike(v) {
				t.Errorf("%s: offline variable %s=%s names an absolute home; use {home}", name, k, v)
			}
		}
		for _, cache := range c.Caches {
			if homeLike(cache.Dir.Path) {
				t.Errorf("%s: cache %q dir %s names an absolute home", name, cache.Name, cache.Dir.Path)
			}
			if strings.Contains(cache.Dir.Path, "{home}") {
				t.Errorf("%s: cache %q dir %s holds {home}; a host directory does not", name, cache.Name, cache.Dir.Path)
			}
			for _, el := range cache.Dir.Command {
				if strings.Contains(el, "{home}") {
					t.Errorf("%s: cache %q dir command %q holds {home}; a host command does not", name, cache.Name, cache.Dir.Command)
				}
			}
		}
	}
}

func TestParseConfigIsStrict(t *testing.T) {
	tests := []struct {
		name string
		json string
		ok   bool
	}{
		{"ingest in a fetch is refused", `{"tool":{"detect":["t"],"caches":[],"version":["t"],"fetch":{"hosts":["a.b"],"manifests":["t"],"run":[["t"]],"back":{},"ingest":[["cp"]]}}}`, false},
		{"an unknown top-level field is refused", `{"tool":{"detect":["t"],"caches":[],"version":["t"],"replace":["x"]}}`, false},
		{"a cache's read_root is a field", `{"tool":{"detect":["t"],"caches":[{"name":"c","dir":"/c","access":"shared","read_root":true}],"version":["t"]}}`, true},
		{"a cache's under and overlay are fields", `{"tool":{"detect":["t"],"caches":[{"name":"c","dir":"/c","access":"shared","under":"c","env":"H","overlay":true,"replace":["x/**"]}],"version":["t"]}}`, true},
		{"a cache's ingest is refused", `{"tool":{"detect":["t"],"caches":[{"name":"c","dir":"/c","access":"shared","ingest":true}],"version":["t"]}}`, false},
		{"a dir that is neither a string nor an array", `{"tool":{"detect":["t"],"caches":[{"name":"c","dir":3,"access":"shared"}],"version":["t"]}}`, false},
		{"access that is not shared or place", `{"tool":{"detect":["t"],"caches":[{"name":"c","dir":"/c","access":"temp"}],"version":["t"]}}`, false},
		{"trailing data", `{"tool":{"detect":["t"],"caches":[],"version":["t"]}} {}`, false},
		{"a minimal entry", `{"tool":{"detect":["t"],"caches":[{"name":"c","dir":"/c","access":"place"}],"version":["t"]}}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ecosystem.ParseConfig([]byte(tt.json))
			if (err == nil) != tt.ok {
				t.Fatalf("ParseConfig error = %v, want ok %v", err, tt.ok)
			}
		})
	}
}

func TestDependencies(t *testing.T) {
	all := shipped(t)
	tests := []struct {
		name string
		eco  string
		dir  string
		add  []string
		want [][]string
	}{
		{"go resolves with no add", "go", ".", nil,
			[][]string{{"go", "mod", "download", "all"}}},
		{"go adds a module", "go", ".", []string{"example.com/x@v1"},
			[][]string{{"go", "get", "--", "example.com/x@v1"}, {"go", "mod", "download", "all"}}},
		{"cargo fetches with no add", "cargo", ".", nil,
			[][]string{{"cargo", "fetch"}}},
		{"npm resolves with no add", "npm", ".", nil,
			[][]string{{"npm", "install", "--package-lock-only", "--ignore-scripts", "--"}, {"npm", "ci", "--ignore-scripts"}}},
		{"pnpm adds a package", "pnpm", ".", []string{"left-pad"},
			[][]string{{"pnpm", "add", "--ignore-scripts", "--ignore-pnpmfile", "--", "left-pad"}, {"pnpm", "fetch", "--ignore-pnpmfile"}}},
		{"uv adds a package", "uv", "svc", []string{"requests"},
			[][]string{{"uv", "add", "--no-sync", "--no-build", "--", "requests"}, {"uv", "sync", "--frozen", "--no-build", "--no-install-workspace", "--all-packages", "--all-extras", "--all-groups"}}},
		{"uv resolves with no add", "uv", ".", nil,
			[][]string{{"uv", "lock", "--no-build"}, {"uv", "sync", "--frozen", "--no-build", "--no-install-workspace", "--all-packages", "--all-extras", "--all-groups"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := all[tt.eco].Dependencies(tt.dir, tt.add)
			if err != nil {
				t.Fatalf("Dependencies: %v", err)
			}
			if !reflect.DeepEqual(req.Commands, tt.want) {
				t.Errorf("commands = %v\n want %v", req.Commands, tt.want)
			}
			if req.Dir != tt.dir {
				t.Errorf("dir = %q, want %q", req.Dir, tt.dir)
			}
			if len(req.Start) == 0 || len(req.Hosts) == 0 || len(req.Caches) == 0 {
				t.Errorf("request lacks start, hosts or caches: %+v", req)
			}
		})
	}
}

func TestDependenciesRefusals(t *testing.T) {
	onlyAdd := base()
	onlyAdd.Fetch.Run = []ecosystem.Step{{Alternatives: [][]string{{"tool", "add", "--", "{add}"}}}}
	noFetch := base()
	noFetch.Fetch = nil
	tests := []struct {
		name string
		c    ecosystem.Config
		dir  string
		add  []string
	}{
		{"no fetch section", noFetch, ".", nil},
		{"no command runs with no add", onlyAdd, ".", nil},
		{"dir escapes", base(), "../x", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, err := ecosystem.FromConfig("tool", tt.c)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.Dependencies(tt.dir, tt.add); err == nil {
				t.Fatal("Dependencies succeeded; want an error")
			}
		})
	}
}

func TestDetect(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"go module", map[string]string{"go.mod": "module x\n"}, []string{"go"}},
		{"pnpm and npm", map[string]string{"package.json": "{}", "pnpm-lock.yaml": ""}, []string{"npm", "pnpm"}},
		{"uv project", map[string]string{"pyproject.toml": ""}, []string{"uv"}},
		{"cargo crate", map[string]string{"Cargo.toml": ""}, []string{"cargo"}},
		{"nothing recognised", map[string]string{"README": ""}, nil},
		{"a detect file in a subdirectory is not the root's", map[string]string{"sub/go.mod": ""}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, e := range ecosystem.Detect(rootWith(t, tt.files)) {
				got = append(got, e.Name())
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Detect = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPinWant(t *testing.T) {
	root := rootWith(t, map[string]string{"go.mod": "module x\n\ngo 1.26\n\ntoolchain go1.26.12\n"})
	tests := []struct {
		name    string
		pin     ecosystem.Pin
		want    string
		wantOK  bool
		wantErr bool
	}{
		{"the toolchain line", ecosystem.Pin{File: "go.mod", Match: `(?m)^toolchain\s+go(\S+)`}, "1.26.12", true, false},
		{"no match", ecosystem.Pin{File: "go.mod", Match: `(?m)^rust\s+(\S+)`}, "", false, false},
		{"file absent", ecosystem.Pin{File: ".nvmrc", Match: `(\S+)`}, "", false, false},
		{"match does not compile", ecosystem.Pin{File: "go.mod", Match: `(`}, "", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok, err := tt.pin.Want(root)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, want error %v", err, tt.wantErr)
			}
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("Want = %q, %v; want %q, %v", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestAccessNamesInConfig(t *testing.T) {
	for _, tt := range []struct {
		a    ecosystem.Access
		name string
	}{{ecosystem.Shared, "shared"}, {ecosystem.PerPlace, "place"}} {
		b, err := json.Marshal(tt.a)
		if err != nil || string(b) != `"`+tt.name+`"` {
			t.Errorf("Marshal(%v) = %s, %v; want %q", tt.a, b, err, tt.name)
		}
		var back ecosystem.Access
		if err := json.Unmarshal(b, &back); err != nil || back != tt.a {
			t.Errorf("Unmarshal(%s) = %v, %v; want %v", b, back, err, tt.a)
		}
	}
}

// TestEcosystemReturnsCopies holds each part to a copy: a change a caller makes to
// what a part returns does not reach the next call.
func TestEcosystemReturnsCopies(t *testing.T) {
	e, err := ecosystem.FromConfig("tool", base())
	if err != nil {
		t.Fatal(err)
	}
	e.Offline()["TOOL_OFFLINE"] = "0"
	e.Caches()[0].Dir.Path = "/elsewhere"
	e.Toolchain().Version[0] = "x"
	if got := e.Offline()["TOOL_OFFLINE"]; got != "1" {
		t.Errorf("Offline changed through a returned map: %q", got)
	}
	if got := e.Caches()[0].Dir.Path; got != "/var/cache/tool" {
		t.Errorf("Caches changed through a returned value: %q", got)
	}
	if got := e.Toolchain().Version[0]; got != "tool" {
		t.Errorf("Toolchain changed through a returned slice: %q", got)
	}
}

// scriptsOff is the test's own reading of the rule: an npm or pnpm command runs
// no install script when it names --ignore-scripts, or the fetch sets
// npm_config_ignore_scripts to true. The shipped recipes are held to it above.
func scriptsOff(cmd []string, env map[string]string) bool {
	return slices.Contains(cmd, "--ignore-scripts") || env["npm_config_ignore_scripts"] == "true"
}

func TestScriptsOffCountsTheFlagOrTheEnv(t *testing.T) {
	tests := []struct {
		name string
		cmd  []string
		env  map[string]string
		want bool
	}{
		{"the flag alone", []string{"npm", "ci", "--ignore-scripts"}, nil, true},
		{"the env alone", []string{"pnpm", "fetch", "--ignore-pnpmfile"}, map[string]string{"npm_config_ignore_scripts": "true"}, true},
		{"neither", []string{"pnpm", "fetch", "--ignore-pnpmfile"}, nil, false},
		{"the env set to false", []string{"npm", "ci"}, map[string]string{"npm_config_ignore_scripts": "false"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := scriptsOff(tt.cmd, tt.env); got != tt.want {
				t.Errorf("scriptsOff(%v, %v) = %v, want %v", tt.cmd, tt.env, got, tt.want)
			}
		})
	}
}

// TestNpmAndPnpmFetchesTurnScriptsOff holds every npm and pnpm command of each
// shipped fetch, fetch included, to scriptsOff, and the fetch's environment to
// npm_config_ignore_scripts, so pnpm fetch, which takes no such flag, is covered.
func TestNpmAndPnpmFetchesTurnScriptsOff(t *testing.T) {
	for _, name := range []string{"npm", "pnpm"} {
		t.Run(name, func(t *testing.T) {
			req, err := shipped(t)[name].Dependencies(".", []string{"pkg"})
			if err != nil {
				t.Fatal(err)
			}
			if req.Env["npm_config_ignore_scripts"] != "true" {
				t.Errorf("fetch env npm_config_ignore_scripts = %q, want true", req.Env["npm_config_ignore_scripts"])
			}
			var saw bool
			for _, cmd := range req.Commands {
				if cmd[0] == name {
					saw = true
				}
				if (cmd[0] == "npm" || cmd[0] == "pnpm") && !scriptsOff(cmd, req.Env) {
					t.Errorf("%v may run install scripts", cmd)
				}
			}
			if !saw {
				t.Errorf("no %s command in the fetch", name)
			}
		})
	}
}

// TestCargoCachesHoldNoCredentials holds the cargo entry to the rule that a place
// never holds a credential: its caches are the registry and git directories under
// the place's own cargo home, never the home, whose credentials.toml holds the
// registry token. The fetch runs with CARGO_HOME at its staging directory.
func TestCargoCachesHoldNoCredentials(t *testing.T) {
	e := shipped(t)["cargo"]
	home := e.Offline()["CARGO_HOME"]
	if home != "{home}/.cargo" {
		t.Fatalf("CARGO_HOME in the place = %q, want {home}/.cargo: the maker gives the home", home)
	}
	var names []string
	for _, c := range e.Caches() {
		names = append(names, c.Name)
		if c.Under == "" || c.Env != "CARGO_HOME" {
			t.Errorf("cache %q is not mounted under the place's CARGO_HOME: under %q, env %q", c.Name, c.Under, c.Env)
		}
	}
	if want := []string{"registry", "git"}; !reflect.DeepEqual(names, want) {
		t.Errorf("cargo caches = %v, want %v", names, want)
	}
	req, err := e.Dependencies(".", nil)
	if err != nil {
		t.Fatal(err)
	}
	if req.Env["CARGO_HOME"] != "{staging}" {
		t.Errorf("fetch CARGO_HOME = %q, want {staging}", req.Env["CARGO_HOME"])
	}
	if !reflect.DeepEqual(req.Caches, names) {
		t.Errorf("fetch caches = %v, want %v", req.Caches, names)
	}
	// The maker gives the home and resolves the two caches under it. The member
	// mounts the registry and git there, never the cargo home itself.
	cargoHome, err := ecosystem.ExpandHome(home, "/home/dax")
	if err != nil {
		t.Fatal(err)
	}
	if cargoHome != "/home/dax/.cargo" {
		t.Fatalf("CARGO_HOME expanded = %q", cargoHome)
	}
	m := ecosystem.Member(e, map[string]string{"registry": cargoHome + "/registry", "git": cargoHome + "/git"})
	var paths []string
	for _, c := range m.Caches {
		paths = append(paths, c.Path)
	}
	if want := []string{cargoHome + "/registry", cargoHome + "/git"}; !reflect.DeepEqual(paths, want) {
		t.Errorf("cargo places = %v, want %v: the home itself is never mounted", paths, want)
	}
}

// TestKeyIsAWordOfACredentialName holds the credential check to KEY as a word of
// a name, so NPM_KEY and AWS_ACCESS_KEY_ID are refused, and a name that only
// contains the letters is not.
func TestKeyIsAWordOfACredentialName(t *testing.T) {
	for _, k := range []string{"NPM_KEY", "AWS_ACCESS_KEY_ID", "ACCESS_KEY", "KEY", "npm-key"} {
		c := base()
		c.Env = map[string]string{k: "x"}
		if _, err := ecosystem.FromConfig("tool", c); err == nil {
			t.Errorf("%s is set in the place: want a refusal", k)
		}
	}
	for _, k := range []string{"KEYBOARD_LAYOUT", "MONKEY_PATCH", "TURNKEYS"} {
		c := base()
		c.Env = map[string]string{k: "x"}
		if _, err := ecosystem.FromConfig("tool", c); err != nil {
			t.Errorf("%s is refused: %v", k, err)
		}
	}
}
