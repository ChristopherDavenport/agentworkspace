package ecosystemtest_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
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
