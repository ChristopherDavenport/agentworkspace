package checkout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// testsFixture is a place whose repository a has go.mod, x_test.go, pkg/z_test.go,
// testdata/d.json and a source file at the start; the agent has edited the two test
// files (in different directories) and go.mod, added a new test file and a testdata file.
func testsFixture(t *testing.T) *deriveFixture {
	t.Helper()
	f := newDeriveFixtureWith(t, func(ws string) {
		g := testGit(t)
		a := filepath.Join(ws, "a")
		commit(t, g, a, "go.mod", "module pinned\n")
		commit(t, g, a, "x_test.go", "pinned x\n")
		commit(t, g, a, "pkg/z_test.go", "pinned z\n")
		commit(t, g, a, "pkg/z.go", "pinned source\n")
		commit(t, g, a, "testdata/d.json", "{\"pinned\":true}\n")
	})
	a := f.repo(t, "a")
	for name, body := range map[string]string{
		"go.mod":             "module edited\n",
		"x_test.go":          "agent x\n",
		"pkg/z_test.go":      "agent z\n",
		"pkg/z.go":           "agent source\n",
		"pkg/new_test.go":    "agent's new test\n",
		"testdata/d.json":    "{\"agent\":true}\n",
		"testdata/extra.txt": "agent's extra\n",
	} {
		writeFile(t, filepath.Join(a.Clone, name), body)
	}
	return f
}

func TestRunRestoresEveryTestFileByTheGlobAndKeepsTheNewOne(t *testing.T) {
	f := testsFixture(t)
	plan := agentworkspace.Plan{Run: []agentworkspace.PlanCommand{cmd("true")}, Restore: []string{"**/*_test.go"}}
	rp, err := f.m.prepareRun(context.Background(), f.srcID, plan)
	if err != nil {
		t.Fatal(err)
	}
	defer rp.discard(context.Background(), f.m)
	clone := (&planFixture{deriveFixture: f}).clone(rp, "a")
	for name, want := range map[string]string{
		"x_test.go": "pinned x\n", "pkg/z_test.go": "pinned z\n",
		"pkg/new_test.go": "agent's new test\n", // not in the pin: kept
		"go.mod":          "module edited\n", "pkg/z.go": "agent source\n",
	} {
		if got, _ := os.ReadFile(filepath.Join(clone, name)); string(got) != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if want := []string{"a/pkg/z_test.go", "a/x_test.go"}; !slices.Equal(rp.res.Restored, want) {
		t.Errorf("Restored = %v, want %v", rp.res.Restored, want)
	}
	for _, p := range []string{"a/pkg/new_test.go", "a/go.mod", "a/pkg/z.go"} {
		if !slices.Contains(rp.res.Changed, p) {
			t.Errorf("Changed lacks %s: %v", p, rp.res.Changed)
		}
	}
	for _, p := range []string{"a/x_test.go", "a/pkg/z_test.go"} {
		if slices.Contains(rp.res.Changed, p) {
			t.Errorf("Changed lists the restored %s", p)
		}
	}
}

func TestRunRestoresAndRemovesByDirectoryNameAtAnyDepth(t *testing.T) {
	f := testsFixture(t)
	plan := agentworkspace.Plan{
		Run:     []agentworkspace.PlanCommand{cmd("true")},
		Restore: []string{"**/testdata/**"},
		Remove:  []string{"**/new_test.go"},
	}
	rp, err := f.m.prepareRun(context.Background(), f.srcID, plan)
	if err != nil {
		t.Fatal(err)
	}
	defer rp.discard(context.Background(), f.m)
	clone := (&planFixture{deriveFixture: f}).clone(rp, "a")
	if got, _ := os.ReadFile(filepath.Join(clone, "testdata", "d.json")); string(got) != "{\"pinned\":true}\n" {
		t.Errorf("testdata/d.json = %q, want the pin's", got)
	}
	if got, _ := os.ReadFile(filepath.Join(clone, "testdata", "extra.txt")); string(got) != "agent's extra\n" {
		t.Errorf("a new file under testdata = %q, want it kept", got)
	}
	if _, err := os.Lstat(filepath.Join(clone, "pkg", "new_test.go")); err == nil {
		t.Error("pkg/new_test.go was not removed")
	}
	if want := []string{"a/pkg/new_test.go"}; !slices.Equal(rp.res.Removed, want) {
		t.Errorf("Removed = %v, want %v", rp.res.Removed, want)
	}
	if want := []string{"a/testdata/d.json"}; !slices.Equal(rp.res.Restored, want) {
		t.Errorf("Restored = %v, want %v", rp.res.Restored, want)
	}
}

func TestPinHasReadsTheHostSidePin(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixtureWith(t, func(ws string) {
		g := testGit(t)
		a := filepath.Join(ws, "a")
		commit(t, g, a, "pkg/z_test.go", "pinned\n")
		newRepo(t, g, filepath.Join(a, "inner"))
		commit(t, g, filepath.Join(a, "inner"), "deep.txt", "deep\n")
		writeFile(t, filepath.Join(a, "untracked-at-start.txt"), "mine\n")
	})
	a := f.repo(t, "a")
	// The agent's own files are not the pin's.
	writeFile(t, filepath.Join(a.Clone, "agent.txt"), "agent\n")
	rel := func(p string) string { return filepath.ToSlash(relTo(mustManifest(t, f.srcDir).Location, p)) }
	repoPath := rel(a.Path)
	paths := []string{
		repoPath + "/pkg/z_test.go", // present
		repoPath + "/agent.txt",     // absent from the pin
		repoPath + "/pkg",           // a directory
		repoPath + "/untracked-at-start.txt",
		repoPath + "/inner/deep.txt", // a nested repository's file
		repoPath + "/inner",          // a nested repository itself
		"top.txt",                    // outside every repository
	}
	got, err := f.m.PinHas(ctx, f.srcID, paths)
	if err != nil {
		t.Fatal(err)
	}
	if want := []bool{true, false, false, true, true, false, false}; !slices.Equal(got, want) {
		t.Errorf("PinHas = %v, want %v", got, want)
	}
	// Refusals.
	for _, bad := range []string{"a/../b", "/abs", "a//b", ".git/config", "a/.git/x", "", "a\nb"} {
		if _, err := f.m.PinHas(ctx, f.srcID, []string{bad}); err == nil {
			t.Errorf("PinHas took %q", bad)
		}
	}
	many := make([]string, agentworkspace.MaxPinPaths+1)
	for i := range many {
		many[i] = "a/f"
	}
	if _, err := f.m.PinHas(ctx, f.srcID, many); err == nil {
		t.Error("PinHas took more than the bound")
	}
	if got, err := f.m.PinHas(ctx, f.srcID, many[:agentworkspace.MaxPinPaths]); err != nil || len(got) != agentworkspace.MaxPinPaths {
		t.Errorf("PinHas at the bound: %d, %v", len(got), err)
	}
	// A place with no pin of the person's.
	mustUpdate(t, f.srcDir, func(m *Manifest) {
		for i := range m.Repos {
			m.Repos[i].PinFrom = true
		}
	})
	if _, err := f.m.PinHas(ctx, f.srcID, paths[:1]); !errors.Is(err, agentworkspace.ErrNoPin) {
		t.Errorf("err = %v, want ErrNoPin", err)
	}
}

func TestKeptRunsIsTheMakersBoundWithItsDefault(t *testing.T) {
	f := newDeriveFixture(t)
	if got := f.m.KeptRuns(); got != defaultMaxKeptRuns {
		t.Errorf("KeptRuns = %d, want %d", got, defaultMaxKeptRuns)
	}
	f.m.o.MaxKeptRuns = 3
	if got := f.m.KeptRuns(); got != 3 {
		t.Errorf("KeptRuns = %d, want 3", got)
	}
}
