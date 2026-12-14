package ecosystemtest_test

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
	"github.com/ChristopherDavenport/agentworkspace/ecosystemtest"
	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// projects are a project each shipped language recognises, with the manifests its
// fetch starts from.
var projects = map[string]fstest.MapFS{
	"go":    {"go.mod": {Data: []byte("module x\n")}, "go.sum": {Data: []byte("")}},
	"npm":   {"package.json": {Data: []byte("{}\n")}, "package-lock.json": {Data: []byte("{}\n")}},
	"pnpm":  {"package.json": {Data: []byte("{}\n")}, "pnpm-lock.yaml": {Data: []byte("lockfileVersion: 9\n")}},
	"cargo": {"Cargo.toml": {Data: []byte("[package]\nname = \"x\"\n")}, "Cargo.lock": {Data: []byte("")}, "src/lib.rs": {Data: []byte("")}},
	"uv":    {"pyproject.toml": {Data: []byte("[project]\nname = \"x\"\n")}, "uv.lock": {Data: []byte("")}},
}

// TestShippedLanguagesPassTheTableWithFakes runs the conformance table over each
// shipped language, in the fake place with the fake fetch, offline.
func TestShippedLanguagesPassTheTableWithFakes(t *testing.T) {
	ds, err := ecosystem.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	for _, eco := range ds {
		project, ok := projects[eco.Name()]
		if !ok {
			t.Fatalf("no project for %s", eco.Name())
		}
		t.Run(eco.Name(), func(t *testing.T) {
			ecosystemtest.Run(t, eco, ecosystemtest.FakePlace{}, ecosystemtest.FakeFetch(), ecosystemtest.Case{
				Project: project,
				Build:   []string{"true"},
			})
		})
	}
}

// badPlace is a place that breaks one rule, named by the mode it runs in.
type badPlace struct{ mode string }

// Run answers as the bad place's mode says: from the network, by writing a shared
// cache, or by building cold.
func (b badPlace) Run(_ context.Context, c ecosystemtest.Command) (ecosystemtest.Outcome, error) {
	switch b.mode {
	case "network":
		return ecosystemtest.Outcome{Network: true}, nil
	case "shared-write":
		return ecosystemtest.Outcome{Wrote: []string{"cache"}}, nil
	case "cold-builds":
		return ecosystemtest.Outcome{}, nil
	}
	return ecosystemtest.FakePlace{}.Run(context.Background(), c)
}

// TestChildBadPlace is the table run against a bad place. It runs only in the
// subprocess TestTableRejectsBadPlaces starts, which sets the mode.
func TestChildBadPlace(t *testing.T) {
	mode := os.Getenv("ECOSYSTEMTEST_BAD_PLACE")
	if mode == "" {
		t.Skip("run by TestTableRejectsBadPlaces")
	}
	ds, err := ecosystem.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	var goEco ecosystem.Ecosystem
	for _, eco := range ds {
		if eco.Name() == "go" {
			goEco = eco
		}
	}
	ecosystemtest.Run(t, goEco, badPlace{mode: mode}, ecosystemtest.FakeFetch(), ecosystemtest.Case{
		Project: projects["go"],
		Build:   []string{"true"},
	})
}

// TestTableRejectsBadPlaces holds the table to its rules: a place that reaches the
// network, writes a shared cache, or builds cold makes it fail with the matching
// message. The table reports with t.Fatal and t.Error, so each place runs in a
// subprocess that the test reads.
func TestTableRejectsBadPlaces(t *testing.T) {
	tests := []struct {
		mode string
		want string
	}{
		{"network", "reached the network"},
		{"shared-write", "wrote the shared cache"},
		{"cold-builds", "a cold place must not build"},
	}
	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestChildBadPlace$")
			cmd.Env = append(os.Environ(), "ECOSYSTEMTEST_BAD_PLACE="+tt.mode)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("the table passed a place that %s:\n%s", tt.mode, out)
			}
			if !strings.Contains(string(out), tt.want) {
				t.Errorf("the table failed without %q:\n%s", tt.want, out)
			}
		})
	}
}

// TestFakePlaceFollowsItsCaches holds the fake place to its one rule: a command
// runs when every cache it mounts is warm, and fails at once when one is cold.
func TestFakePlaceFollowsItsCaches(t *testing.T) {
	tests := []struct {
		name     string
		caches   []ecosystemtest.Mounted
		wantExit int
	}{
		{"no caches", nil, 0},
		{"all warm", []ecosystemtest.Mounted{{Name: "a", Access: ecosystem.Shared, Warm: true}, {Name: "b", Access: ecosystem.PerPlace, Warm: true}}, 0},
		{"one cold", []ecosystemtest.Mounted{{Name: "a", Access: ecosystem.Shared, Warm: true}, {Name: "b", Access: ecosystem.PerPlace}}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := ecosystemtest.FakePlace{}.Run(context.Background(), ecosystemtest.Command{
				Argv:   []string{"build"},
				Caches: tt.caches,
			})
			if err != nil {
				t.Fatal(err)
			}
			if out.Exit != tt.wantExit {
				t.Errorf("exit = %d, want %d (output %q)", out.Exit, tt.wantExit, out.Output)
			}
			if out.Network || len(out.Wrote) > 0 {
				t.Errorf("the fake place reached the network or wrote a cache: %+v", out)
			}
		})
	}
}

// TestFakePlaceRefusesACancelledRun holds the fake place to the context: a run whose
// context has ended does not run.
func TestFakePlaceRefusesACancelledRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (ecosystemtest.FakePlace{}).Run(ctx, ecosystemtest.Command{Argv: []string{"build"}}); err == nil {
		t.Fatal("a cancelled run ran")
	}
}

// recordPlace answers each command as the fake place does, and keeps it, so a test
// can see what the table gave a real runner. The directories a command names exist
// only while the table is in its run, so check, when set, looks at each command
// inside Run, and the problems it returns are kept in problems for the test to
// report afterwards.
type recordPlace struct {
	check    func(c ecosystemtest.Command) []string
	cmds     []ecosystemtest.Command
	problems []string
}

// Run keeps c, checks it while its directories exist, and answers as the fake
// place does.
func (r *recordPlace) Run(ctx context.Context, c ecosystemtest.Command) (ecosystemtest.Outcome, error) {
	r.cmds = append(r.cmds, c)
	if r.check != nil {
		r.problems = append(r.problems, r.check(c)...)
	}
	return ecosystemtest.FakePlace{}.Run(ctx, c)
}

// want is the shape a command is held to, checked while its directories exist.
type want struct {
	home     string
	manifest string            // a file the project holds at its root
	env      []string          // each must be in Env
	places   map[string]string // each cache's Place, by name
	copies   map[string]string // each warm cache's Dir, by name, or a directory the fetch staged
}

// problems is what c does not give the shape w names: Home and HOME, no {home}
// left in Env, the project on the host, each cache at its place, a warm cache
// mounted from its copy (or from the fetch's staged directory, which the fake fetch
// marks) and a cold one from an empty directory.
func (w want) problems(c ecosystemtest.Command) []string {
	var out []string
	add := func(format string, args ...any) {
		out = append(out, fmt.Sprintf("%v: ", c.Argv)+fmt.Sprintf(format, args...))
	}
	if c.Home != w.home {
		add("Home = %q, want %q", c.Home, w.home)
	}
	for _, kv := range w.env {
		if !slices.Contains(c.Env, kv) {
			add("Env = %v, want %s", c.Env, kv)
		}
	}
	for _, kv := range c.Env {
		if strings.Contains(kv, "{home}") {
			add("Env %q still holds {home}", kv)
		}
	}
	if _, err := os.Stat(filepath.Join(c.ProjectDir, w.manifest)); err != nil {
		add("ProjectDir %q does not hold the project: %v", c.ProjectDir, err)
	}
	for _, m := range c.Caches {
		if m.Place != w.places[m.Name] {
			add("cache %s Place = %q, want %q", m.Name, m.Place, w.places[m.Name])
		}
		if m.Warm {
			if _, err := os.Stat(filepath.Join(m.Dir, "fetched")); m.Dir != w.copies[m.Name] && err != nil {
				add("warm cache %s Dir = %q, want its copy %q or a staged directory", m.Name, m.Dir, w.copies[m.Name])
			}
			continue
		}
		entries, err := os.ReadDir(m.Dir)
		if err != nil || len(entries) != 0 {
			add("cold cache %s Dir = %q, want an empty directory: %v", m.Name, m.Dir, err)
		}
	}
	return out
}

// shipped is the shipped language named name.
func shipped(t *testing.T, name string) ecosystem.Ecosystem {
	t.Helper()
	ds, err := ecosystem.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	for _, eco := range ds {
		if eco.Name() == name {
			return eco
		}
	}
	t.Fatalf("no shipped language %s", name)
	return nil
}

// withOffline is a shipped language whose offline variables also hold extra, so a
// test can give a variable a value the table must replace.
type withOffline struct {
	ecosystem.Ecosystem
	extra map[string]string
}

// Offline is the language's offline variables with extra set over them.
func (w withOffline) Offline() map[string]string {
	out := w.Ecosystem.Offline()
	maps.Copy(out, w.extra)
	return out
}

// TestTheTableGivesThePlaceItsHomeEnvAndDirs holds the table to the shape a real
// runner needs, on cargo, whose offline variable is {home}-led and whose caches
// are mounted under it: the variables arrive with {home} expanded to the case's
// home, HOME is that home, the project is a host directory, and each cache is
// mounted from its host directory at its place, a cold one from an empty one.
func TestTheTableGivesThePlaceItsHomeEnvAndDirs(t *testing.T) {
	cargo := shipped(t, "cargo")
	tests := []struct {
		name string
		home string
		want string
	}{
		{"the case's home", "/srv/dax", "/srv/dax"},
		{"the default home", "", "/home/user"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			warm := map[string]string{"registry": t.TempDir(), "git": t.TempDir()}
			home := tt.want
			w := want{
				home:     home,
				manifest: "Cargo.toml",
				env:      []string{"CARGO_HOME=" + home + "/.cargo"},
				places:   map[string]string{"registry": home + "/.cargo/registry", "git": home + "/.cargo/git"},
				copies:   warm,
			}
			rec := &recordPlace{check: w.problems}
			ecosystemtest.Run(t, cargo, rec, ecosystemtest.FakeFetch(), ecosystemtest.Case{
				Project: projects["cargo"],
				Build:   []string{"true"},
				Home:    tt.home,
				Caches:  warm,
			})
			checkRun(t, rec)
		})
	}
}

// TestACommandDirCacheIsMountedUnderHome holds the table to a cache whose directory
// is a command and that has an Env variable: it is kept under the case's home at
// .cache/ecosystemtest/<name>, and its variable is set to that place, replacing the
// offline value of the same name.
func TestACommandDirCacheIsMountedUnderHome(t *testing.T) {
	goEco := withOffline{Ecosystem: shipped(t, "go"), extra: map[string]string{"GOCACHE": "/host/gocache"}}
	home := "/srv/dax"
	warm := map[string]string{"mod": t.TempDir(), "build": t.TempDir()}
	places := map[string]string{"mod": home + "/.cache/ecosystemtest/mod", "build": home + "/.cache/ecosystemtest/build"}
	w := want{
		home:     home,
		manifest: "go.mod",
		env:      []string{"GOMODCACHE=" + places["mod"], "GOCACHE=" + places["build"]},
		places:   places,
		copies:   warm,
	}
	rec := &recordPlace{check: w.problems}
	ecosystemtest.Run(t, goEco, rec, ecosystemtest.FakeFetch(), ecosystemtest.Case{
		Project: projects["go"],
		Build:   []string{"true"},
		Home:    home,
		Caches:  warm,
	})
	checkRun(t, rec)
	for _, c := range rec.cmds {
		n := 0
		for _, kv := range c.Env {
			if strings.HasPrefix(kv, "GOCACHE=") {
				n++
			}
		}
		if n != 1 || slices.Contains(c.Env, "GOCACHE=/host/gocache") {
			t.Errorf("%v: Env %v holds GOCACHE %d times, want the place alone", c.Argv, c.Env, n)
		}
	}
}

// TestTheAfterFetchBuildMountsWhatTheFetchStaged holds the fetch subtest to the
// caches the fetch filled: the build after the fetch mounts each from the directory
// the fetch staged, not from the warm copy the case names, and the warm copies
// hold no marker the fake fetch leaves in the staged ones.
func TestTheAfterFetchBuildMountsWhatTheFetchStaged(t *testing.T) {
	goEco := shipped(t, "go")
	warm := map[string]string{"mod": t.TempDir(), "build": t.TempDir()}
	var fetched []bool
	rec := &recordPlace{check: func(c ecosystemtest.Command) []string {
		all := len(c.Caches) > 0
		for _, m := range c.Caches {
			if _, err := os.Stat(filepath.Join(m.Dir, "fetched")); err != nil {
				all = false
			}
		}
		fetched = append(fetched, all)
		return nil
	}}
	ecosystemtest.Run(t, goEco, rec, ecosystemtest.FakeFetch(), ecosystemtest.Case{
		Project: projects["go"],
		Build:   []string{"true"},
		Caches:  warm,
	})
	checkRun(t, rec)
	if len(fetched) == 0 || !fetched[len(fetched)-1] {
		t.Errorf("the build after the fetch did not mount the fetch's staged caches: per command %v", fetched)
	}
	if len(fetched) > 0 && fetched[0] {
		t.Errorf("the warm build mounted the fetch's staged caches before the fetch ran")
	}
}

// checkRun reports what rec's checks found, and that the run gave the place
// commands, both warm and cold.
func checkRun(t *testing.T, rec *recordPlace) {
	t.Helper()
	if len(rec.cmds) == 0 {
		t.Fatal("the place was given no command")
	}
	for _, p := range rec.problems {
		t.Error(p)
	}
	sawWarm, sawCold := false, false
	for _, c := range rec.cmds {
		for _, m := range c.Caches {
			if m.Warm {
				sawWarm = true
			} else {
				sawCold = true
			}
		}
	}
	if !sawWarm || !sawCold {
		t.Errorf("the runs were warm %v and cold %v; want both", sawWarm, sawCold)
	}
}

// TestFakeFetchStagesEachCache holds the fake fetch to the caches it fills: a
// marker in each cache's staging directory, and every command reported ran.
func TestFakeFetchStagesEachCache(t *testing.T) {
	staging := t.TempDir()
	for _, c := range []string{"mod", "build"} {
		if err := os.Mkdir(filepath.Join(staging, c), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	res, err := ecosystemtest.FakeFetch().Run(context.Background(), fetch.Job{
		Commands: [][]string{{"go", "mod", "download"}},
		Input:    t.TempDir(),
		Staging:  staging,
		Caches:   []string{"mod", "build"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Ran != 1 || res.Failed != "" {
		t.Errorf("result = %+v, want one command ran", res)
	}
	for _, c := range []string{"mod", "build"} {
		if _, err := os.Stat(filepath.Join(staging, c, "fetched")); err != nil {
			t.Errorf("cache %s has no marker: %v", c, err)
		}
	}
}

// TestACacheTheFetchLeftEmptyKeepsItsWarmCopy holds the fetch subtest to a recipe
// that fills some of its caches: Go's fetch fills the module cache alone here, so
// the build after it mounts the staged module cache and the warm build cache, never
// an empty staged directory in place of a warm one.
func TestACacheTheFetchLeftEmptyKeepsItsWarmCopy(t *testing.T) {
	goEco := shipped(t, "go")
	warm := map[string]string{"mod": t.TempDir(), "build": t.TempDir()}
	modOnly := fetch.RunnerFunc(func(ctx context.Context, job fetch.Job) (fetch.Result, error) {
		if err := os.WriteFile(filepath.Join(job.Staging, "mod", "fetched"), []byte("fake\n"), 0o600); err != nil {
			return fetch.Result{}, err
		}
		return ecosystemtest.FakeFetch().Run(ctx, fetch.Job{Staging: job.Staging})
	})
	var last []ecosystemtest.Mounted
	rec := &recordPlace{check: func(c ecosystemtest.Command) []string {
		last = c.Caches
		return nil
	}}
	ecosystemtest.Run(t, goEco, rec, modOnly, ecosystemtest.Case{
		Project: projects["go"],
		Build:   []string{"true"},
		Caches:  warm,
	})
	checkRun(t, rec)
	dirs := map[string]string{}
	for _, m := range last {
		dirs[m.Name] = m.Dir
	}
	if dirs["build"] != warm["build"] {
		t.Errorf("the build after the fetch mounted the build cache from %q, want its warm copy %q", dirs["build"], warm["build"])
	}
	if dirs["mod"] == warm["mod"] || dirs["mod"] == "" {
		t.Errorf("the build after the fetch mounted the module cache from %q, want the fetch's staged directory", dirs["mod"])
	}
}

// TestAnOverlayCacheSaysSo holds Mounted to the cache's overlay: npm's shared cache
// is an overlay, so a runner mounts it as one and the tool may write into it.
func TestAnOverlayCacheSaysSo(t *testing.T) {
	npm := shipped(t, "npm")
	rec := &recordPlace{}
	ecosystemtest.Run(t, npm, rec, ecosystemtest.FakeFetch(), ecosystemtest.Case{
		Project: projects["npm"],
		Build:   []string{"true"},
	})
	for _, c := range rec.cmds {
		for _, m := range c.Caches {
			if m.Name == "cache" && !m.Overlay {
				t.Errorf("%v: npm's cache is not marked as an overlay", c.Argv)
			}
		}
	}
}
