package ecosystem_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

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
				case (prog == "npm" || prog == "pnpm") && slices.Contains([]string{"install", "ci", "add"}, sub):
					if !slices.Contains(cmd, "--ignore-scripts") {
						t.Errorf("%v runs install scripts; want --ignore-scripts", cmd)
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

func TestParseConfigIsStrict(t *testing.T) {
	tests := []struct {
		name string
		json string
		ok   bool
	}{
		{"ingest in a fetch is refused", `{"tool":{"detect":["t"],"caches":[],"version":["t"],"fetch":{"hosts":["a.b"],"manifests":["t"],"run":[["t"]],"back":{},"ingest":[["cp"]]}}}`, false},
		{"an unknown top-level field is refused", `{"tool":{"detect":["t"],"caches":[],"version":["t"],"replace":["x"]}}`, false},
		{"a cache's read_root is refused", `{"tool":{"detect":["t"],"caches":[{"name":"c","dir":"/c","access":"shared","read_root":true}],"version":["t"]}}`, false},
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
		files fstest.MapFS
		want  []string
	}{
		{"go module", fstest.MapFS{"go.mod": {Data: []byte("module x\n")}}, []string{"go"}},
		{"pnpm and npm", fstest.MapFS{"package.json": {Data: []byte("{}")}, "pnpm-lock.yaml": {Data: []byte("")}}, []string{"npm", "pnpm"}},
		{"uv project", fstest.MapFS{"pyproject.toml": {Data: []byte("")}}, []string{"uv"}},
		{"cargo crate", fstest.MapFS{"Cargo.toml": {Data: []byte("")}}, []string{"cargo"}},
		{"nothing recognised", fstest.MapFS{"README": {Data: []byte("")}}, nil},
		{"a detect file in a subdirectory is not the root's", fstest.MapFS{"sub/go.mod": {Data: []byte("")}}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, e := range ecosystem.Detect(tt.files) {
				got = append(got, e.Name())
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Detect = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPinWant(t *testing.T) {
	fsys := fstest.MapFS{"go.mod": {Data: []byte("module x\n\ngo 1.26\n\ntoolchain go1.26.12\n")}}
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
			got, ok, err := tt.pin.Want(fsys)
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
