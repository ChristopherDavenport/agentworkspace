package checkout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// planFixture is a place over a folder of repositories a and b, where the person's
// a holds go.mod, x_test.go and pkg/z_test.go as committed, and the agent has
// changed go.mod and x_test.go, replaced pkg with a link to a directory outside the
// place, and left runner.sh.
type planFixture struct {
	*deriveFixture
	outside string
}

func newPlanFixture(t *testing.T) *planFixture {
	t.Helper()
	f := newDeriveFixtureWith(t, func(ws string) {
		g := testGit(t)
		a := filepath.Join(ws, "a")
		commit(t, g, a, "go.mod", "module pinned\n")
		commit(t, g, a, "x_test.go", "pinned test\n")
		commit(t, g, a, "pkg/z_test.go", "pinned z\n")
	})
	a := f.repo(t, "a")
	writeFile(t, filepath.Join(a.Clone, "go.mod"), "module edited\n")
	writeFile(t, filepath.Join(a.Clone, "x_test.go"), "the agent's test\n")
	writeFile(t, filepath.Join(a.Clone, "runner.sh"), "#!/bin/sh\n")
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "z_test.go"), "outside\n")
	if err := os.RemoveAll(filepath.Join(a.Clone, "pkg")); err != nil {
		t.Fatal(err)
	}
	symlink(t, outside, filepath.Join(a.Clone, "pkg"))
	return &planFixture{deriveFixture: f, outside: outside}
}

func (f *planFixture) prepare(t *testing.T, plan agentworkspace.Plan) *runPlace {
	t.Helper()
	rp, err := f.m.prepareRun(context.Background(), f.srcID, plan)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rp.discard(context.Background(), f.m) })
	return rp
}

func (f *planFixture) clone(rp *runPlace, name string) string {
	for _, r := range rp.repos {
		if filepath.Base(r.Path) == name {
			return r.Clone
		}
	}
	return ""
}

func cmd(argv ...string) agentworkspace.PlanCommand { return agentworkspace.PlanCommand{Argv: argv} }

var runPlan = agentworkspace.Plan{Run: []agentworkspace.PlanCommand{cmd("true")}}

func TestRunLayoutRestoresThePinsTestOverTheAgentsEdit(t *testing.T) {
	f := newPlanFixture(t)
	plan := runPlan
	plan.Restore = []string{"a/x_test.go", "a/pkg/z_test.go"}
	rp := f.prepare(t, plan)
	a := f.clone(rp, "a")
	if got, _ := os.ReadFile(filepath.Join(a, "x_test.go")); string(got) != "pinned test\n" {
		t.Errorf("x_test.go = %q, want the pin's bytes", got)
	}
	if got, _ := os.ReadFile(filepath.Join(a, "go.mod")); string(got) != "module edited\n" {
		t.Errorf("go.mod = %q, want the agent's, which nothing restores", got)
	}
	if want := []string{"a/pkg/z_test.go", "a/x_test.go"}; !slices.Equal(rp.res.Restored, want) {
		t.Errorf("Restored = %v, want %v", rp.res.Restored, want)
	}
	// Changed lists what differs from the pin outside what was restored.
	if !slices.Contains(rp.res.Changed, "a/go.mod") || !slices.Contains(rp.res.Changed, "a/runner.sh") {
		t.Errorf("Changed = %v, want go.mod and runner.sh", rp.res.Changed)
	}
	for _, p := range rp.res.Changed {
		if p == "a/x_test.go" || p == "a/pkg/z_test.go" {
			t.Errorf("Changed lists the restored %s", p)
		}
	}
	if !slices.IsSorted(rp.res.Changed) {
		t.Errorf("Changed = %v is not sorted", rp.res.Changed)
	}
}

func TestRunLayoutRemovesWhatThePlanNames(t *testing.T) {
	f := newPlanFixture(t)
	plan := runPlan
	plan.Remove = []string{"**/runner.sh"}
	rp := f.prepare(t, plan)
	if _, err := os.Lstat(filepath.Join(f.clone(rp, "a"), "runner.sh")); err == nil {
		t.Error("runner.sh is still in the tree")
	}
	if want := []string{"a/runner.sh"}; !slices.Equal(rp.res.Removed, want) {
		t.Errorf("Removed = %v, want %v", rp.res.Removed, want)
	}
}

func TestRunLayoutCannotWriteThroughASymlinkedParent(t *testing.T) {
	f := newPlanFixture(t)
	plan := runPlan
	plan.Restore = []string{"a/pkg/**"}
	rp := f.prepare(t, plan)
	if got, _ := os.ReadFile(filepath.Join(f.outside, "z_test.go")); string(got) != "outside\n" {
		t.Errorf("the file outside the place was written: %q", got)
	}
	pkg := filepath.Join(f.clone(rp, "a"), "pkg")
	if fi, err := os.Lstat(pkg); err != nil || !fi.IsDir() {
		t.Fatalf("pkg is %v, %v; want a real directory", fi, err)
	}
	if got, _ := os.ReadFile(filepath.Join(pkg, "z_test.go")); string(got) != "pinned z\n" {
		t.Errorf("pkg/z_test.go = %q, want the pin's", got)
	}
}

func TestRunRefusesAPlanBeforeAnythingRuns(t *testing.T) {
	f := newPlanFixture(t)
	tests := []struct {
		name string
		edit func(*agentworkspace.Plan)
		want string
	}{
		{"parent element", func(p *agentworkspace.Plan) { p.Restore = []string{"a/../b/x"} }, "restore"},
		{"git element", func(p *agentworkspace.Plan) { p.Restore = []string{"a/.git/config"} }, ".git"},
		{"git name at any depth", func(p *agentworkspace.Plan) { p.Remove = []string{"**/.git"} }, ".git"},
		{"other wildcard", func(p *agentworkspace.Plan) { p.Remove = []string{"a/*.go"} }, "wildcard"},
		{"outside a repository", func(p *agentworkspace.Plan) { p.Restore = []string{"top.txt"} }, "inside a repository"},
		{"out in a pattern", func(p *agentworkspace.Plan) { p.Restore = []string{"a/{out}"} }, "{out}"},
		{"out in a command's dir", func(p *agentworkspace.Plan) {
			p.Run = []agentworkspace.PlanCommand{{Argv: []string{"x"}, Dir: "{out}"}}
		}, "dir"},
		{"out in an environment name", func(p *agentworkspace.Plan) {
			p.Run = []agentworkspace.PlanCommand{{Argv: []string{"x"}, Env: map[string]string{"A{out}": "v"}}}
		}, "environment"},
		{"output over the maker's", func(p *agentworkspace.Plan) { p.MaxOutputBytes = f.m.o.MaxPlanOutput + 1 }, "max_output_bytes"},
		{"no run command", func(p *agentworkspace.Plan) { p.Run = nil }, "no run command"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plan := runPlan
			tc.edit(&plan)
			_, err := f.m.prepareRun(context.Background(), f.srcID, plan)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming %q", err, tc.want)
			}
			if entries, _ := stateEntries(f.state); len(entries) != 1 {
				t.Errorf("a refused plan left %d entries in the state directory", len(entries))
			}
			if got := mustManifest(t, f.srcDir).Runs; got != 0 {
				t.Errorf("a refused plan counted a run: %d", got)
			}
		})
	}
}

func TestRunOfASourceWithNoPinOfThePersons(t *testing.T) {
	f := newPlanFixture(t)
	mustUpdate(t, f.srcDir, func(m *Manifest) { m.Repos[0].PinFrom = true })
	plan := runPlan
	plan.Restore = []string{"a/x_test.go"}
	if _, err := f.m.prepareRun(context.Background(), f.srcID, plan); !errors.Is(err, agentworkspace.ErrNoPin) {
		t.Fatalf("err = %v, want ErrNoPin", err)
	}
	rp := f.prepare(t, runPlan)
	if !rp.res.NoPin {
		t.Error("a source with no pin of the person's did not say NoPin")
	}
}

func TestRunRefusesAPlaceThatIsNotThere(t *testing.T) {
	f := newPlanFixture(t)
	if _, err := f.m.prepareRun(context.Background(), "0123456789ab", runPlan); err == nil {
		t.Error("a place that is not there was run")
	}
}

// A plan runs over a derived place as over a made one: the run is of the derived
// place's state, the person's pin restores the test, the run is not listed under the
// derived place, and the derived place still derives nothing.
func TestRunOverADerivedPlace(t *testing.T) {
	f := newPlanFixture(t)
	ctx := context.Background()
	made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	plan := runPlan
	plan.Restore = []string{"a/x_test.go"}
	rp, err := f.m.prepareRun(ctx, made.ID, plan)
	if err != nil {
		t.Fatalf("a run over a derived place: %v", err)
	}
	t.Cleanup(func() { rp.discard(ctx, f.m) })
	if got, _ := os.ReadFile(filepath.Join(f.clone(rp, "a"), "x_test.go")); string(got) != "pinned test\n" {
		t.Errorf("x_test.go = %q, want the person's pin's bytes", got)
	}
	if want := []string{"a/x_test.go"}; !slices.Equal(rp.res.Restored, want) {
		t.Errorf("Restored = %v, want %v", rp.res.Restored, want)
	}
	if len(mustManifest(t, f.srcDir).Derived) != 1 {
		t.Errorf("the parent lists %v, want the one child", mustManifest(t, f.srcDir).Derived)
	}
	childDir, err := f.m.placeDir(made.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cm := mustManifest(t, childDir); len(cm.Derived) != 0 || cm.Runs != 1 {
		t.Errorf("the child lists %v and counts %d runs; want no listing and one run", cm.Derived, cm.Runs)
	}
	if _, err := f.m.Derive(ctx, made.ID, agentworkspace.DeriveRequest{}); !errors.Is(err, agentworkspace.ErrDerivedDerives) {
		t.Errorf("deriving from the derived place: %v, want ErrDerivedDerives", err)
	}
}

func TestEndingARunLeavesNothingButItsOutput(t *testing.T) {
	f := newPlanFixture(t)
	rp, err := f.m.prepareRun(context.Background(), f.srcID, runPlan)
	if err != nil {
		t.Fatal(err)
	}
	if rp.n != 1 || mustManifest(t, f.srcDir).Runs != 1 {
		t.Errorf("run number %d, manifest runs %d", rp.n, mustManifest(t, f.srcDir).Runs)
	}
	if err := rp.discard(context.Background(), f.m); err != nil {
		t.Fatal(err)
	}
	if entries, _ := stateEntries(f.state); len(entries) != 1 {
		t.Errorf("the state directory holds %d entries after the run, want the source alone", len(entries))
	}
	if _, err := os.Stat(rp.keep); err != nil {
		t.Errorf("the run's output directory is gone: %v", err)
	}
}
