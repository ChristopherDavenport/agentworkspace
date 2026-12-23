package checkout

// A derived place depends on the place it was derived from for its snapshot alone,
// and its held work is landed rather than dropped.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
)

// derive derives a place from the place from and returns its id.
func (f *deriveFixture) derive(t *testing.T, from string) string {
	t.Helper()
	made, err := f.m.Derive(context.Background(), from, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return made.ID
}

// commitIn commits file in the clone of the repository name of the derived place id.
func (f *deriveFixture) commitIn(t *testing.T, id, name, file, content string) {
	t.Helper()
	r := repoNamed(t, mustManifest(t, f.childDir(id)), name)
	inHost(t, r, func() { commit(t, f.g, r.Clone, file, content) })
}

// pins are the refs that pin what the place id borrows from the repository repo.
func (f *deriveFixture) pins(t *testing.T, repo, id string) string {
	t.Helper()
	return gitRun(t, f.g, repo, "for-each-ref", "--format=%(refname)", "refs/workspace-pin/"+id+"/")
}

// removeSource ends the fixture's source as a lost disk would: released, its
// directory and its pins gone.
func (f *deriveFixture) removeSource(t *testing.T) {
	t.Helper()
	mf := mustManifest(t, f.srcDir)
	f.m.mu.Lock()
	lp := f.m.live[f.srcID]
	delete(f.m.live, f.srcID)
	f.m.mu.Unlock()
	if err := lp.lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := unpinPlace(context.Background(), f.g, f.srcID, mf); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(f.srcDir); err != nil {
		t.Fatal(err)
	}
}

// ends are the ways a source ends.
var ends = map[string]func(t *testing.T, f *deriveFixture){
	"returned": func(t *testing.T, f *deriveFixture) {
		if _, err := f.m.Return(context.Background(), f.srcID); err != nil {
			t.Fatal(err)
		}
	},
	"abandoned": func(t *testing.T, f *deriveFixture) {
		if _, err := f.m.Abandon(context.Background(), f.srcID); err != nil {
			t.Fatal(err)
		}
	},
	"removed": func(t *testing.T, f *deriveFixture) { f.removeSource(t) },
}

func TestDeriveFromADerivedPlaceCarriesWhatItHad(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	f.work(t)
	mid := f.derive(t, f.srcID)
	ma := repoNamed(t, mustManifest(t, f.childDir(mid)), "a")
	var midCommit string
	inHost(t, ma, func() {
		commit(t, f.g, ma.Clone, "mid.txt", "the middle's commit\n")
		midCommit = gitRun(t, f.g, ma.Clone, "rev-parse", "HEAD")
		writeFile(t, filepath.Join(ma.Clone, "README"), "the middle's edit\n")
		writeFile(t, filepath.Join(ma.Clone, "mid-untracked.txt"), "untracked in the middle\n")
	})

	leaf := f.derive(t, mid)
	lmf := mustManifest(t, f.childDir(leaf))
	la := repoNamed(t, lmf, "a")
	if lmf.DerivedFrom != mid || la.StartHead != ma.StartHead || la.StartTree != ma.StartTree {
		t.Fatalf("leaf: derived from %q, %+v", lmf.DerivedFrom, la)
	}
	for file, want := range map[string]string{
		"c.txt": "committed\n", "u.txt": "untracked\n", "mid.txt": "the middle's commit\n",
		"README": "the middle's edit\n", "mid-untracked.txt": "untracked in the middle\n",
	} {
		if got, err := os.ReadFile(filepath.Join(la.Clone, file)); err != nil || string(got) != want {
			t.Errorf("%s in the leaf = %q, %v; want %q", file, got, err, want)
		}
	}
	inHost(t, la, func() {
		// The middle's commit and the snapshot it began from are under the leaf's.
		for _, c := range []string{midCommit, ma.Snapshot} {
			gitRun(t, f.g, la.Clone, "merge-base", "--is-ancestor", c, la.Snapshot)
		}
	})

	// The middle ends; the leaf's work goes to the top place.
	if _, err := f.m.Drop(ctx, mid); err != nil {
		t.Fatal(err)
	}
	f.commitIn(t, leaf, "a", "leaf.txt", "the leaf's work\n")
	if _, err := f.m.Return(ctx, leaf); err != nil {
		t.Fatal(err)
	}
	got, err := f.m.BringAs(ctx, f.srcID, leaf, "leaf")
	if err != nil || len(got.Repos) != 1 {
		t.Fatalf("bring into the top: %+v, %v", got, err)
	}
	a := f.repo(t, "a")
	for file, want := range map[string]string{"leaf.txt": "the leaf's work", "mid.txt": "the middle's commit"} {
		if out := gitRun(t, f.g, a.Clone, "show", "refs/heads/brought/leaf/derived:"+file); out != want {
			t.Errorf("%s in the top = %q", file, out)
		}
	}
}

// Bring into a derived place and into a sibling, with the source gone.
func TestBringIntoADerivedPlaceWhoseSourceIsGone(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"a sibling", "a place derived from a derived one"} {
		t.Run(kind, func(t *testing.T) {
			f := newDeriveFixture(t)
			sibling := f.derive(t, f.srcID)
			into := sibling
			if kind != "a sibling" {
				into = f.derive(t, sibling)
			}
			id, _ := f.deriveWork(t)
			f.removeSource(t)
			got, err := f.m.Bring(ctx, into, id)
			if err != nil || len(got.Repos) != 1 {
				t.Fatalf("Bring = %+v, %v", got, err)
			}
			r := repoNamed(t, mustManifest(t, f.childDir(into)), "a")
			inHost(t, r, func() {
				if out := gitRun(t, f.g, r.Clone, "show", got.Repos[0].Refs[0].Name+":agent.txt"); out != "the agent's work" {
					t.Errorf("agent.txt = %q", out)
				}
			})
		})
	}
}

func TestADerivedPlaceGoesOnHoweverItsSourceEnds(t *testing.T) {
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			// The person's uncommitted change is in a stash commit that only pins keep.
			f := newDeriveFixtureWith(t, func(ws string) {
				writeFile(t, filepath.Join(ws, "a", "README"), "the person's change\n")
			})
			repo := f.repo(t, "a").Path
			working := f.derive(t, f.srcID)
			resting := f.derive(t, f.srcID)
			if err := f.m.Rest(ctx, resting); err != nil {
				t.Fatal(err)
			}
			held, _ := f.deriveWork(t)
			toBring, _ := f.deriveWork(t)

			end(t, f)

			swept, err := f.m.Sweep(ctx)
			if err != nil {
				t.Fatal(err)
			}
			actions := map[string]string{}
			for _, s := range swept {
				actions[s.ID] = s.Action
			}
			for _, id := range []string{resting, held} {
				if actions[id] != sweepKept {
					t.Errorf("the sweep did with %s: %q, want it listed as kept", id, actions[id])
				}
			}
			kids, err := f.m.Derived(ctx, f.srcID)
			if err != nil {
				t.Fatal(err)
			}
			states := map[string]agentworkspace.DerivedState{}
			for _, k := range kids {
				states[k.ID] = k.State
			}
			want := map[string]agentworkspace.DerivedState{working: "working", resting: "resting", held: "held"}
			for id, st := range want {
				if states[id] != st {
					t.Errorf("%s is %q, want %q", id, states[id], st)
				}
				r := repoNamed(t, mustManifest(t, f.childDir(id)), "a")
				pin := "refs/workspace-pin/" + id + "/" + filepath.Base(r.Clone) + "/stash"
				if got := gitRun(t, f.g, repo, "for-each-ref", "--format=%(objectname)", pin); r.Stash == "" || got != r.Stash {
					t.Errorf("%s (%s): the stash pin names %q, want %q", id, st, got, r.Stash)
				}
			}
			// Nothing a derived place borrows is pruned.
			gitRun(t, f.g, repo, "gc", "--prune=now", "--quiet")
			for _, id := range []string{working, resting} {
				r := repoNamed(t, mustManifest(t, f.childDir(id)), "a")
				inHost(t, r, func() { gitRun(t, f.g, r.Clone, "fsck", "--connectivity-only") })
			}
			gitRun(t, f.g, filepath.Join(f.childDir(held), returnedDir, "a.git"), "fsck", "--connectivity-only")
			if _, err := f.m.ExecArgv(ctx, working, ExecRequest{Argv: []string{"true"}}); err != nil {
				t.Errorf("ExecArgv of the working place: %v", err)
			}

			if _, err := f.m.Status(ctx, working); err != nil {
				t.Errorf("Status of the working place: %v", err)
			}
			if _, err := f.m.Reopen(ctx, resting); err != nil {
				t.Fatalf("Reopen: %v", err)
			}
			if err := f.m.Rest(ctx, resting); err != nil {
				t.Errorf("Rest: %v", err)
			}
			if _, err := f.m.Bring(ctx, working, toBring); err != nil {
				t.Errorf("Bring of the held work: %v", err)
			}
			again := f.derive(t, working)
			if _, err := f.m.Drop(ctx, again); err != nil {
				t.Errorf("Drop: %v", err)
			}
			if pins := f.pins(t, repo, again); pins != "" {
				t.Errorf("a dropped place's pins are left: %s", pins)
			}
			f.commitIn(t, working, "a", "after.txt", "after the source\n")
			if out, err := f.m.Return(ctx, working); err != nil || len(out.Repos) == 0 {
				t.Errorf("Return of the working place: %+v, %v", out, err)
			}
			if _, err := f.m.LandHeld(ctx, held); err != nil {
				t.Errorf("LandHeld: %v", err)
			}
			if got := gitRun(t, f.g, repo, "show", "workspace/"+held+"/derived:agent.txt"); got != "the agent's work" {
				t.Errorf("landed agent.txt = %q", got)
			}
		})
	}
}

func TestASourceThatEndsAfterTheSnapshotDoesNotFailTheDerive(t *testing.T) {
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newDeriveFixtureWith(t, func(ws string) {
				writeFile(t, filepath.Join(ws, "a", "README"), "the person's change\n")
			})
			writeFile(t, filepath.Join(f.repo(t, "a").Clone, "u.txt"), "untracked\n")
			repo := f.repo(t, "a").Path
			old := afterSnapshot
			defer func() { afterSnapshot = old }()
			afterSnapshot = func() {
				afterSnapshot = old
				end(t, f)
				// The source's pins are gone, and git prunes what nothing names.
				gitRun(t, f.g, repo, "gc", "--prune=now", "--quiet")
			}
			// A baseline reads the pin too, after the snapshot.
			made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{
				Baseline: &agentworkspace.Baseline{Build: []agentworkspace.PlanCommand{{Argv: []string{"true"}}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if f.ld.builds != 1 {
				t.Errorf("the baseline was built %d times", f.ld.builds)
			}
			da := repoNamed(t, mustManifest(t, f.childDir(made.ID)), "a")
			if got, err := os.ReadFile(filepath.Join(da.Clone, "u.txt")); err != nil || string(got) != "untracked\n" {
				t.Errorf("u.txt = %q, %v", got, err)
			}
			if f.pins(t, repo, made.ID) == "" {
				t.Error("the derived place has no pin")
			}
			inHost(t, da, func() { gitRun(t, f.g, da.Clone, "fsck", "--connectivity-only") })
		})
	}
}

// branches are the branches of the person's repository under workspace/.
func (f *deriveFixture) branches(t *testing.T, repo string) string {
	t.Helper()
	return gitRun(t, f.g, repo, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/")
}

func TestLandHeldLandsTheHeldWorkAsAReturnDoes(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	repo := f.repo(t, "a").Path
	id := f.derive(t, f.srcID)
	snapshot := repoNamed(t, mustManifest(t, f.childDir(id)), "a").Snapshot
	f.commitIn(t, id, "a", "lefthook.yml", "pre-commit: {}\n")
	ret, err := f.m.Return(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var head string
	for _, r := range ret.Repos {
		if r.Path == "a" {
			head = r.Head
		}
	}
	// The source's end changes nothing about it.
	if _, err := f.m.Abandon(ctx, f.srcID); err != nil {
		t.Fatal(err)
	}

	out, err := f.m.LandHeld(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var a agentworkspace.ReturnedRepo
	for _, r := range out.Repos {
		switch r.Path {
		case "a":
			a = r
		default:
			if r.Branch != "" || r.Err != "" {
				t.Errorf("%s had no work: %+v", r.Path, r)
			}
		}
	}
	branch := "workspace/" + id + "/derived"
	if a.Branch != branch || a.Head != head || a.Commits != 2 || a.Held || a.Err != "" || a.Tree == "" {
		t.Errorf("a = %+v, want %s at %s with the snapshot commit and the work", a, branch, head)
	}
	if got := gitRun(t, f.g, repo, "rev-parse", branch); got != head {
		t.Errorf("%s = %s, want %s", branch, got, head)
	}
	gitRun(t, f.g, repo, "merge-base", "--is-ancestor", snapshot, branch)
	if len(out.Review) != 1 || out.Review[0].Path != "a/lefthook.yml" {
		t.Errorf("Review = %+v, want the hook config", out.Review)
	}
	if _, err := os.Stat(f.childDir(id)); err == nil {
		t.Error("the place's directory is still there")
	}
	if pins := f.pins(t, repo, id); pins != "" {
		t.Errorf("pins left: %s", pins)
	}
	kids, err := f.m.Derived(ctx, f.srcID)
	if err != nil || len(kids) != 1 || kids[0].State != agentworkspace.StateGone || kids[0].Reason != "landed" {
		t.Errorf("Derived = %+v, %v", kids, err)
	}
	if _, err := f.m.LandHeld(ctx, id); !errors.Is(err, agentworkspace.ErrPlaceGone) || !strings.Contains(err.Error(), "landed") {
		t.Errorf("a second LandHeld: %v", err)
	}
}

// twoHeld returns a derived place that holds work in a and b.
func (f *deriveFixture) twoHeld(t *testing.T) string {
	t.Helper()
	id := f.derive(t, f.srcID)
	f.commitIn(t, id, "a", "in-a.txt", "a's work\n")
	f.commitIn(t, id, "b", "in-b.txt", "b's work\n")
	if _, err := f.m.Return(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestALandingThatFailsKeepsTheWorkAndDoesNotLandTheOthersTwice(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a, b := f.repo(t, "a").Path, f.repo(t, "b").Path
	id := f.twoHeld(t)
	// A branch in the way of workspace/<id>/derived in b.
	gitRun(t, f.g, b, "branch", "workspace/"+id)

	out, err := f.m.LandHeld(ctx, id)
	if err == nil || !strings.Contains(err.Error(), "b can be landed again") {
		t.Fatalf("LandHeld = %+v, %v; want b unfinished", out, err)
	}
	for _, r := range out.Repos {
		if r.Path == "b" && (r.Err == "" || !r.Held || !r.Retryable || r.Branch != "") {
			t.Errorf("b = %+v", r)
		}
		if r.Path == "a" && (r.Err != "" || r.Branch != "workspace/"+id+"/derived") {
			t.Errorf("a = %+v", r)
		}
	}
	mf := mustManifest(t, f.childDir(id))
	if st, _ := childState(mf); st != agentworkspace.StateHeld || len(repoNamed(t, mf, "a").Returned) == 0 || len(repoNamed(t, mf, "b").Returned) == 0 {
		t.Fatalf("the place is %s and does not hold all its work", st)
	}

	// a's branch is removed: a second landing of a would make it again.
	gitRun(t, f.g, a, "branch", "-D", "workspace/"+id+"/derived")
	gitRun(t, f.g, b, "branch", "-D", "workspace/"+id)
	out, err = f.m.LandHeld(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range out.Repos {
		if r.Branch != "workspace/"+id+"/derived" || r.Err != "" {
			t.Errorf("%+v", r)
		}
	}
	if got := f.branches(t, a); got != "" {
		t.Errorf("a was landed twice: %s", got)
	}
	if got := gitRun(t, f.g, b, "show", "workspace/"+id+"/derived:in-b.txt"); got != "b's work" {
		t.Errorf("in-b.txt = %q", got)
	}
	if _, err := os.Stat(f.childDir(id)); err == nil {
		t.Error("the place's directory is still there")
	}
}

func TestLandHeldRefusesAPlaceThatHoldsNothingAndNamesItsState(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	working := f.derive(t, f.srcID)
	resting := f.derive(t, f.srcID)
	if err := f.m.Rest(ctx, resting); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{working: "working", resting: "resting", f.srcID: "not a derived place"} {
		if _, err := f.m.LandHeld(ctx, id); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("LandHeld = %v, want one naming %q", err, want)
		}
	}
	empty := f.derive(t, f.srcID)
	if _, err := f.m.Return(ctx, empty); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.LandHeld(ctx, empty); !errors.Is(err, agentworkspace.ErrPlaceGone) {
		t.Errorf("LandHeld of a place that returned nothing: %v", err)
	}
}

func TestSweepLandsHeldWorkPastTheBound(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a, b := f.repo(t, "a").Path, f.repo(t, "b").Path
	id := f.twoHeld(t)
	f.removeSource(t)
	find := func(id string) agentworkspace.Swept {
		t.Helper()
		swept, err := f.m.Sweep(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range swept {
			if s.ID == id {
				return s
			}
		}
		t.Fatalf("the sweep did not list %s: %+v", id, swept)
		return agentworkspace.Swept{}
	}
	// Before the bound it is kept, also one that was returned before the time was
	// recorded, whose bound starts now.
	mustUpdate(t, f.childDir(id), func(m *Manifest) { m.HeldSince = time.Time{} })
	if s := find(id); s.Action != sweepKept {
		t.Fatalf("before the bound: %+v", s)
	}
	if mustManifest(t, f.childDir(id)).HeldSince.IsZero() {
		t.Error("the sweep did not record when the holding began")
	}
	if got := f.branches(t, a); got != "" {
		t.Errorf("landed before the bound: %s", got)
	}

	// Past it, a landing that fails keeps the place, with the reason.
	mustUpdate(t, f.childDir(id), func(m *Manifest) { m.HeldSince = time.Now().Add(-48 * time.Hour) })
	gitRun(t, f.g, b, "branch", "workspace/"+id)
	s := find(id)
	if s.Action != sweepKept || !strings.Contains(s.Err, "b (") || !strings.Contains(s.Why, "did not land") || s.Returned == nil {
		t.Fatalf("a failed landing: %+v", s)
	}
	if _, err := os.Stat(filepath.Join(f.childDir(id), returnedDir)); err != nil {
		t.Errorf("the held work is gone: %v", err)
	}

	gitRun(t, f.g, b, "branch", "-D", "workspace/"+id)
	s = find(id)
	if s.Action != sweepReturned || s.Err != "" || !strings.Contains(s.Why, "landed") || s.Returned == nil || len(s.Returned.Repos) != 2 {
		t.Fatalf("past the bound: %+v", s)
	}
	for _, repo := range []string{a, b} {
		if got := f.branches(t, repo); !strings.Contains(got, "workspace/"+id+"/derived") {
			t.Errorf("branches of %s = %q", repo, got)
		}
	}
	if _, err := os.Stat(f.childDir(id)); err == nil {
		t.Error("the place's directory is still there")
	}
}

// sweptOf sweeps and returns what the sweep did with the place id.
func (f *deriveFixture) sweptOf(t *testing.T, id string) agentworkspace.Swept {
	t.Helper()
	swept, err := f.m.Sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range swept {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("the sweep did not list %s: %+v", id, swept)
	return agentworkspace.Swept{}
}

// brought is the sentence a call on a place whose work was brought answers with.
func brought(into, as string) string {
	return "its work was brought into place " + into + ` as "` + as + `" on 20`
}

func TestABroughtPlaceIsOverAndASecondBringSaysWhere(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	other := f.derive(t, f.srcID)
	id, _ := f.deriveWork(t)
	if _, err := f.m.BringAs(ctx, f.srcID, id, "p1"); err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, f.g, a.Clone, "show", "refs/heads/brought/p1/derived:agent.txt"); got != "the agent's work" {
		t.Errorf("agent.txt = %q", got)
	}
	if _, err := os.Stat(f.childDir(id)); err == nil {
		t.Error("the brought place's directory is still there")
	}
	if pins := f.pins(t, a.Path, id); pins != "" {
		t.Errorf("pins left: %s", pins)
	}
	if _, err := f.m.BringAs(ctx, other, id, "p2"); !errors.Is(err, agentworkspace.ErrPlaceGone) || !strings.Contains(err.Error(), brought(f.srcID, "p1")) {
		t.Errorf("a second bring: %v", err)
	}
	for name, call := range map[string]func() error{
		"LandHeld": func() error { _, err := f.m.LandHeld(ctx, id); return err },
		"Drop":     func() error { _, err := f.m.Drop(ctx, id); return err },
	} {
		if err := call(); !errors.Is(err, agentworkspace.ErrPlaceGone) {
			t.Errorf("%s of a brought place: %v", name, err)
		}
	}
	kids, err := f.m.Derived(ctx, f.srcID)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range kids {
		if k.ID == id && (k.State != agentworkspace.StateGone || k.Reason != "brought" || len(k.Held) != 0) {
			t.Errorf("Derived = %+v", k)
		}
	}
}

func TestABringThatFailsHalfWayCanBeRunAgain(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a, b := f.repo(t, "a"), f.repo(t, "b")
	id := f.twoHeld(t)
	// A branch of that name in b with work the held one does not contain.
	const branch = "brought/p1/derived"
	gitRun(t, f.g, b.Clone, "checkout", "--quiet", "-b", branch)
	commit(t, f.g, b.Clone, "mine.txt", "the other place's own\n")
	mine := gitRun(t, f.g, b.Clone, "rev-parse", "HEAD")
	gitRun(t, f.g, b.Clone, "checkout", "--quiet", "-")

	if _, err := f.m.BringAs(ctx, f.srcID, id, "p1"); err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("BringAs over a branch with other work = %v", err)
	}
	if got := gitRun(t, f.g, b.Clone, "rev-parse", branch); got != mine {
		t.Errorf("the branch moved to %s", got)
	}
	gitRun(t, f.g, a.Clone, "rev-parse", "--verify", branch) // a's arrived
	mf := mustManifest(t, f.childDir(id))
	if st, _ := childState(mf); st != agentworkspace.StateHeld || mf.Brought {
		t.Fatalf("the place is %s, brought %t; want it held", st, mf.Brought)
	}

	gitRun(t, f.g, b.Clone, "branch", "--quiet", "-D", branch)
	if _, err := f.m.BringAs(ctx, f.srcID, id, "p1"); err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, f.g, b.Clone, "show", branch+":in-b.txt"); got != "b's work" {
		t.Errorf("in-b.txt = %q", got)
	}
	if _, err := os.Stat(f.childDir(id)); err == nil {
		t.Error("the brought place's directory is still there")
	}
}

// Work brought into a place and not merged there returns with that place.
func TestBroughtWorkAPlaceDidNotMergeReturnsWithIt(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	id, _ := f.deriveWork(t)
	second := f.derive(t, f.srcID)
	f.commitIn(t, second, "a", "second.txt", "another peer's\n")
	if _, err := f.m.Return(ctx, second); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.BringAs(ctx, f.srcID, id, "p1"); err != nil {
		t.Fatal(err)
	}
	// The same name for other work is refused, and that work stays held.
	if _, err := f.m.BringAs(ctx, f.srcID, second, "p1"); err == nil {
		t.Error("a second peer's work was brought over the first's")
	}
	if _, err := f.m.Return(ctx, f.srcID); err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, f.g, a.Path, "show", "workspace/"+f.srcID+"/brought/p1/derived:agent.txt"); got != "the agent's work" {
		t.Errorf("agent.txt = %q", got)
	}
	if _, err := f.m.LandHeld(ctx, second); err != nil {
		t.Errorf("the refused work: %v", err)
	}
}

func TestAMergedBroughtBranchTravelsWithTheHeadThatCarriesIt(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	merged, _ := f.deriveWork(t)
	left := f.derive(t, f.srcID)
	f.commitIn(t, left, "a", "left.txt", "not merged\n")
	if _, err := f.m.Return(ctx, left); err != nil {
		t.Fatal(err)
	}
	for as, id := range map[string]string{"p1": merged, "p2": left} {
		if _, err := f.m.BringAs(ctx, f.srcID, id, as); err != nil {
			t.Fatal(err)
		}
	}
	gitRun(t, f.g, a.Clone, "merge", "--no-edit", "--quiet", "brought/p1/derived")
	// Two brought branches at one commit contain each other.
	gitRun(t, f.g, a.Clone, "branch", "brought/p2/copy", "brought/p2/derived")
	ret, err := f.m.Return(ctx, f.srcID)
	if err != nil {
		t.Fatal(err)
	}
	if notes := strings.Join(ret.Notes, "\n"); !strings.Contains(notes, "refs/heads/brought/p1/derived is not landed on its own: its work is in refs/heads/main") || strings.Contains(notes, "brought/p2/") {
		t.Errorf("notes = %q", ret.Notes)
	}
	got := f.branches(t, a.Path)
	prefix := "refs/heads/workspace/" + f.srcID + "/"
	for _, want := range []string{"main", "brought/p2/derived", "brought/p2/copy"} {
		if !strings.Contains(got+"\n", prefix+want+"\n") {
			t.Errorf("no %s among %q", want, got)
		}
	}
	if strings.Contains(got, "brought/p1") {
		t.Errorf("the merged branch landed of its own: %q", got)
	}
	if out := gitRun(t, f.g, a.Path, "show", "workspace/"+f.srcID+"/main:agent.txt"); out != "the agent's work" {
		t.Errorf("agent.txt on main = %q", out)
	}
}

// A repository the return refused keeps its bundle when the rest is brought.
func TestABringKeepsARefusedBundle(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	id, bundle := f.refuse(t)
	if _, err := f.m.Bring(ctx, f.srcID, id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bundle); err != nil {
		t.Errorf("the refused bundle is gone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.childDir(id), returnedDir)); err == nil {
		t.Error("the brought work's files are still there")
	}
	if _, err := f.m.Bring(ctx, f.srcID, id); !errors.Is(err, agentworkspace.ErrPlaceGone) || !strings.Contains(err.Error(), "its work was brought") {
		t.Errorf("a second bring: %v", err)
	}
	if s := f.sweptOf(t, id); s.Action != sweepKept || !strings.Contains(s.Why, bundle) {
		t.Errorf("the sweep: %+v", s)
	}
}

// writeBrought rewrites the held place id's manifest as brought into the place
// into: with refs, as v0.0.26 wrote it, or without, as a bring of this version
// does before it removes what was held.
func (f *deriveFixture) writeBrought(t *testing.T, id, into string, refs bool) {
	t.Helper()
	file := manifestFile(f.childDir(id))
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["brought"], m["brought_into"], m["brought_as"] = true, into, "p1"
	m["brought_at"] = time.Now().Add(-48 * time.Hour)
	delete(m, "held_since")
	if refs {
		m["brought_refs"] = []any{map[string]any{"path": "a"}}
	}
	if raw, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	writeFile(t, file, string(raw))
}

// What v0.0.26 wrote for a brought place whose held files are still there: the work
// is in the target only as refs no return carries, so it is held work again.
func TestAnEarlierVersionsBroughtPlaceWithItsFilesIsHeldAgain(t *testing.T) {
	ctx := context.Background()
	t.Run("a sweep lands it", func(t *testing.T) {
		f := newDeriveFixture(t)
		a := f.repo(t, "a")
		id, _ := f.deriveWork(t)
		// An earlier version's derived place has no pins of its own.
		if err := unpinPlace(ctx, f.g, id, mustManifest(t, f.childDir(id))); err != nil {
			t.Fatal(err)
		}
		mustUpdate(t, f.childDir(id), func(m *Manifest) {
			for i := range m.Repos {
				m.Repos[i].Pins = nil
			}
		})
		f.writeBrought(t, id, f.srcID, true)
		kids, err := f.m.Derived(ctx, f.srcID)
		if err != nil || len(kids) != 1 || kids[0].State != agentworkspace.StateHeld || len(kids[0].Held) != 1 {
			t.Fatalf("Derived = %+v, %v", kids, err)
		}
		// Writing the manifest again keeps what says so.
		if err := UpdateManifest(f.childDir(id), func(*Manifest) {}); err != nil {
			t.Fatal(err)
		}
		if mf := mustManifest(t, f.childDir(id)); mf.Brought || len(mf.BroughtRefs) != 1 || mf.HeldSince.IsZero() {
			t.Fatalf("after a write: brought %t, refs %v, held since %v", mf.Brought, mf.BroughtRefs, mf.HeldSince)
		}
		if s := f.sweptOf(t, id); s.Action != sweepReturned || !strings.Contains(s.Why, "landed") {
			t.Fatalf("the sweep: %+v", s)
		}
		if got := gitRun(t, f.g, a.Path, "show", "workspace/"+id+"/derived:agent.txt"); got != "the agent's work" {
			t.Errorf("agent.txt = %q", got)
		}
	})
	t.Run("it is brought again", func(t *testing.T) {
		f := newDeriveFixture(t)
		// A refused repository keeps the directory, so the record can be read.
		id, _ := f.refuse(t)
		f.writeBrought(t, id, f.srcID, true)
		if _, err := f.m.Bring(ctx, f.srcID, id); err != nil {
			t.Fatal(err)
		}
		if mf := mustManifest(t, f.childDir(id)); !mf.Brought || len(mf.BroughtRefs) != 0 {
			t.Errorf("after the bring: brought %t, refs %v", mf.Brought, mf.BroughtRefs)
		}
	})
}

// A brought place with nothing held: v0.0.26's with its files freed, and this
// version's left by a process that died before it removed them.
func TestABroughtPlaceWithNothingToSaveIsSweptAndNeverLanded(t *testing.T) {
	for name, freed := range map[string]bool{"an earlier version's, freed": true, "left by a process that died": false} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newDeriveFixture(t)
			a := f.repo(t, "a")
			id, _ := f.deriveWork(t)
			dir := f.childDir(id)
			f.writeBrought(t, id, f.srcID, freed)
			if freed {
				if err := os.RemoveAll(filepath.Join(dir, returnedDir)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.m.Bring(ctx, f.srcID, id); !errors.Is(err, agentworkspace.ErrPlaceGone) || !strings.Contains(err.Error(), "its work was brought") {
				t.Errorf("Bring = %v", err)
			}
			if _, err := f.m.LandHeld(ctx, id); !errors.Is(err, agentworkspace.ErrPlaceGone) {
				t.Errorf("LandHeld = %v", err)
			}
			if kids, err := f.m.Derived(ctx, f.srcID); err != nil || len(kids) != 1 || kids[0].State != agentworkspace.StateGone || kids[0].Reason != "brought" {
				t.Errorf("Derived = %+v, %v", kids, err)
			}
			if s := f.sweptOf(t, id); s.Action != sweepUnmade || !strings.Contains(s.Why, "brought") {
				t.Fatalf("the sweep: %+v", s)
			}
			if _, err := os.Stat(dir); err == nil {
				t.Error("the leftover directory is still there")
			}
			if got := f.branches(t, a.Path); got != "" {
				t.Errorf("brought work was landed: %s", got)
			}
			if pins := f.pins(t, a.Path, id); pins != "" {
				t.Errorf("pins left: %s", pins)
			}
		})
	}
}

func TestABringWhoseNamesAReturnWouldNotCarryIsRefused(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	id := f.derive(t, f.srcID)
	// A branch git takes, and too long once under brought/<as>/.
	long := strings.Repeat("x", 100) + "/" + strings.Repeat("y", 130)
	r := repoNamed(t, mustManifest(t, f.childDir(id)), "a")
	inHost(t, r, func() {
		gitRun(t, f.g, r.Clone, "checkout", "--quiet", "-b", long)
		commit(t, f.g, r.Clone, "long.txt", "work\n")
	})
	if _, err := f.m.Return(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.BringAs(ctx, f.srcID, id, strings.Repeat("a", 32)); err == nil || !strings.Contains(err.Error(), "a return does not carry") {
		t.Fatalf("BringAs = %v", err)
	}
	if refs := gitRun(t, f.g, a.Clone, "for-each-ref", "refs/heads/brought/"); refs != "" {
		t.Errorf("something was written: %s", refs)
	}
	if st, _ := childState(mustManifest(t, f.childDir(id))); st != agentworkspace.StateHeld {
		t.Fatalf("the place is %s, want held", st)
	}
	if _, err := f.m.BringAs(ctx, f.srcID, id, "p1"); err != nil {
		t.Errorf("under a shorter name: %v", err)
	}
}

// The bring is done once it is recorded: a clean-up that fails is a sweep's.
func TestABringWhoseCleanUpFailsSucceeds(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	id, _ := f.deriveWork(t)
	r := repoNamed(t, mustManifest(t, f.childDir(id)), "a")
	lock := filepath.Join(a.Path, ".git", "refs", "workspace-pin", id, filepath.Base(r.Clone), "start.lock")
	writeFile(t, lock, "") // the pin cannot be deleted
	if _, err := f.m.Bring(ctx, f.srcID, id); err != nil {
		t.Fatalf("Bring = %v", err)
	}
	if _, err := os.Stat(f.childDir(id)); err != nil {
		t.Fatalf("the clean-up did not fail: %v", err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if s := f.sweptOf(t, id); s.Action != sweepUnmade {
		t.Errorf("the sweep: %+v", s)
	}
	if got := f.branches(t, a.Path); got != "" {
		t.Errorf("brought work was landed: %s", got)
	}
}

// In rw mode a brought branch is the person's own, and lands like any other.
func TestRWReturnLeavesNoBroughtBranchOut(t *testing.T) {
	p := newRWPlacedScripts(t, nil)
	gitRun(t, p.g, p.app, "checkout", "--quiet", "-b", "brought/mine")
	commit(t, p.g, p.app, "mine.txt", "mine\n")
	gitRun(t, p.g, p.app, "checkout", "--quiet", "-")
	gitRun(t, p.g, p.app, "merge", "--quiet", "brought/mine")
	p.release(t)
	if _, err := p.m.Return(context.Background(), p.id); err != nil {
		t.Fatal(err)
	}
	gitRun(t, p.g, p.app, "rev-parse", "--verify", "refs/heads/workspace/"+p.id+"/brought/mine")
}

func TestARestingPlaceBecomesABranchAfterItsAge(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	id := f.derive(t, f.srcID)
	f.commitIn(t, id, "a", "rested.txt", "never returned\n")
	if err := f.m.Rest(ctx, id); err != nil {
		t.Fatal(err)
	}
	if s := f.sweptOf(t, id); s.Action != sweepKept {
		t.Fatalf("before the age: %+v", s)
	}
	mustUpdate(t, f.childDir(id), func(m *Manifest) { m.RestingSince = time.Now().Add(-48 * time.Hour) })
	// The first sweep past it returns the place, holding the work.
	if s := f.sweptOf(t, id); s.Action != sweepReturned || s.Err != "" || s.Why != "the resting bound passed" {
		t.Fatalf("the first sweep past the age: %+v", s)
	}
	mf := mustManifest(t, f.childDir(id))
	if st, _ := childState(mf); st != agentworkspace.StateHeld || !mf.HeldSince.Equal(mf.RestingSince) {
		t.Fatalf("the place is %s, held since %v", st, mf.HeldSince)
	}
	// The second lands it.
	if s := f.sweptOf(t, id); s.Action != sweepReturned || !strings.Contains(s.Why, "landed") {
		t.Fatalf("the second sweep past the age: %+v", s)
	}
	if got := gitRun(t, f.g, a.Path, "show", "workspace/"+id+"/derived:rested.txt"); got != "never returned" {
		t.Errorf("rested.txt = %q", got)
	}
	if _, err := os.Stat(f.childDir(id)); err == nil {
		t.Error("the place's directory is still there")
	}
}

// A place an earlier version derived has no pins; a sweep makes them while the objects
// are there, and says what it could not pin without failing.
func TestSweepPinsAnEarlierVersionsDerivedPlace(t *testing.T) {
	ctx := context.Background()
	// The person's uncommitted change makes a stash, which the earlier manifest of a
	// derived place does not name.
	f := newDeriveFixtureWith(t, func(ws string) {
		writeFile(t, filepath.Join(ws, "a", "README"), "the person's change\n")
	})
	repo := f.repo(t, "a").Path
	held, _ := f.deriveWork(t)
	want := gitRun(t, f.g, repo, "for-each-ref", "--format=%(objectname)", "refs/workspace-pin/"+held+"/")
	if len(strings.Fields(want)) != 2 {
		t.Fatalf("pins = %q, want the start head and the stash", want)
	}
	unpin := func() {
		t.Helper()
		if err := unpinPlace(ctx, f.g, held, mustManifest(t, f.childDir(held))); err != nil {
			t.Fatal(err)
		}
		mustUpdate(t, f.childDir(held), func(m *Manifest) {
			for i := range m.Repos {
				m.Repos[i].Pins, m.Repos[i].Stash = nil, ""
			}
		})
	}
	unpin()
	for range 2 {
		if s := f.sweptOf(t, held); s.Action != sweepKept || strings.Contains(s.Why, "pinned") {
			t.Fatalf("sweep: %+v", s)
		}
		if got := gitRun(t, f.g, repo, "for-each-ref", "--format=%(objectname)", "refs/workspace-pin/"+held+"/"); got != want {
			t.Errorf("pins = %q, want %q", got, want)
		}
	}
	// An object that is gone is a note.
	unpin()
	mustUpdate(t, f.childDir(held), func(m *Manifest) {
		for i := range m.Repos {
			m.Repos[i].StartHead = strings.Repeat("1", 40)
		}
	})
	if s := f.sweptOf(t, held); s.Action != sweepKept || s.Err != "" || !strings.Contains(s.Why, "a could not be pinned") || !strings.Contains(s.Why, "held until") {
		t.Errorf("sweep with a start head that is gone: %+v", s)
	}
}

// A state directory an earlier version wrote: a source's manifest lists its derived
// places, and a tombstone says the parent ended one.
func TestAnEarlierVersionsManifestAndTombstoneAreRead(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	id := f.derive(t, f.srcID)
	raw, err := os.ReadFile(manifestFile(f.srcDir))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["derived"] = []string{id, "0123456789ab"}
	if raw, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	writeFile(t, manifestFile(f.srcDir), string(raw))
	const gone = "abcdefabcdef"
	mkdir(t, filepath.Join(f.state, tombstonesDir))
	writeFile(t, filepath.Join(f.state, tombstonesDir, gone+".json"),
		`{"id":"`+gone+`","parent":"`+f.srcID+`","kind":"parent-returned","reason":"parent returned","at":"`+time.Now().UTC().Format(time.RFC3339)+`"}`)

	if _, err := f.m.Status(ctx, gone); !errors.Is(err, agentworkspace.ErrPlaceGone) || !strings.Contains(err.Error(), "parent returned") {
		t.Errorf("Status of a place an earlier version ended: %v", err)
	}
	kids, err := f.m.Derived(ctx, f.srcID)
	if err != nil || len(kids) != 2 || kids[0].ID != id || kids[0].State != agentworkspace.StateWorking || kids[1].ID != gone || kids[1].Reason != "parent returned" {
		t.Errorf("Derived = %+v, %v", kids, err)
	}
	if _, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{}); err != nil {
		t.Errorf("Derive from the earlier manifest: %v", err)
	}
}

// foreignPins are the pins in the repository of the source's place a that are not the
// source's own.
func (f *deriveFixture) foreignPins(t *testing.T, repo string) []string {
	t.Helper()
	var out []string
	for _, ref := range strings.Fields(gitRun(t, f.g, repo, "for-each-ref", "--format=%(refname)", "refs/workspace-pin/")) {
		if !strings.HasPrefix(ref, "refs/workspace-pin/"+f.srcID+"/") {
			out = append(out, ref)
		}
	}
	return out
}

func TestADeriveRefusedOrDeadAfterItsPinsLeavesNone(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	f.m.o.MaxPlaces = 1 // refused after the snapshot has pinned
	if _, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{}); !errors.Is(err, agentworkspace.ErrTooManyPlaces) {
		t.Fatalf("Derive = %v", err)
	}
	if pins := f.foreignPins(t, a.Path); len(pins) != 0 {
		t.Errorf("a refused derive left %v", pins)
	}
	f.m.o.MaxPlaces = 8

	// A Derive whose process died left its record and its pins; one for a place that
	// has a manifest leaves the pins to the place.
	live := f.derive(t, f.srcID)
	const dead = "0123456789ab"
	gitRun(t, f.g, a.Path, "update-ref", "refs/workspace-pin/"+dead+"/a/start", a.StartHead)
	for _, id := range []string{dead, live} {
		tmp, err := makeDeriveTmp(f.state)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(pinRecord{ID: id, Repos: []string{a.Path}})
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(tmp.dir, pinRecordName), string(data))
		if err := tmp.lock.Unlock(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.m.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if pins := f.pins(t, a.Path, dead); pins != "" {
		t.Errorf("the dead derive's pins are left: %s", pins)
	}
	if f.pins(t, a.Path, live) == "" {
		t.Error("the sweep took a live place's pins")
	}
}

// refuse returns a derived place whose work in a the return refused, and in b holds.
func (f *deriveFixture) refuse(t *testing.T) (id, bundle string) {
	t.Helper()
	id = f.derive(t, f.srcID)
	a := repoNamed(t, mustManifest(t, f.childDir(id)), "a")
	inHost(t, a, func() {
		blob := gitInput(t, f.g, a.Clone, "x", "hash-object", "-w", "--stdin")
		inner := gitInput(t, f.g, a.Clone, "100644 blob "+blob+"\tconfig\n", "mktree")
		outer := gitInput(t, f.g, a.Clone, "040000 tree "+inner+"\t.git\n", "mktree")
		hostile := gitInput(t, f.g, a.Clone, "", "commit-tree", outer, "-p", "HEAD", "-m", "hostile")
		gitRun(t, f.g, a.Clone, "update-ref", "refs/heads/derived", hostile)
	})
	f.commitIn(t, id, "b", "in-b.txt", "b's work\n")
	out, err := f.m.Return(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range out.Repos {
		if r.Path == "a" {
			bundle = r.Bundle
		}
	}
	if bundle == "" {
		t.Fatalf("no refused bundle: %+v", out.Repos)
	}
	return id, bundle
}

func TestDropAndAbandonLeaveWhatAGonePlaceKeeps(t *testing.T) {
	ctx := context.Background()
	t.Run("a refused bundle after a landing", func(t *testing.T) {
		f := newDeriveFixture(t)
		id, bundle := f.refuse(t)
		out, err := f.m.LandHeld(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if notes := strings.Join(out.Notes, "\n"); !strings.Contains(notes, "the work of a") || !strings.Contains(notes, bundle) {
			t.Errorf("LandHeld does not name the kept bundle: %q", out.Notes)
		}
		if s := f.sweptOf(t, id); s.Action != sweepKept || !strings.Contains(s.Why, bundle) {
			t.Errorf("the sweep of a gone place: %+v", s)
		}
		if _, err := f.m.Drop(ctx, id); !errors.Is(err, agentworkspace.ErrPlaceGone) || !strings.Contains(err.Error(), "landed") {
			t.Errorf("Drop = %v", err)
		}
		if _, err := f.m.Abandon(ctx, id); err == nil {
			t.Error("Abandon of a place that is over succeeded")
		}
		if _, err := os.Stat(bundle); err != nil {
			t.Errorf("the refused bundle is gone: %v", err)
		}
	})
	for name, end := range map[string]func(f *deriveFixture, id string) ([]string, error){
		"Drop of a held place": func(f *deriveFixture, id string) ([]string, error) {
			d, err := f.m.Drop(ctx, id)
			return d.Notes, err
		},
		"Abandon of a held place": func(f *deriveFixture, id string) ([]string, error) {
			out, err := f.m.Abandon(ctx, id)
			return out.Notes, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDeriveFixture(t)
			id, bundle := f.refuse(t)
			notes, err := end(f, id)
			if err != nil {
				t.Fatal(err)
			}
			if text := strings.Join(notes, "\n"); !strings.Contains(text, "the work of a") || !strings.Contains(text, bundle) {
				t.Errorf("the kept bundle is not named: %q", notes)
			}
			if _, err := os.Stat(bundle); err != nil {
				t.Errorf("the refused bundle is gone: %v", err)
			}
			if _, err := os.Stat(filepath.Join(f.childDir(id), returnedDir)); err == nil {
				t.Error("the held work is still there")
			}
			if _, err := f.m.Drop(ctx, id); !errors.Is(err, agentworkspace.ErrPlaceGone) {
				t.Errorf("a second Drop = %v", err)
			}
		})
	}
	t.Run("what an abandon kept", func(t *testing.T) {
		f := newDeriveFixture(t)
		id := f.derive(t, f.srcID)
		f.commitIn(t, id, "a", "work.txt", "never returned\n")
		if _, err := f.m.Abandon(ctx, id); err != nil {
			t.Fatal(err)
		}
		kept := func() string {
			var files []string
			filepath.WalkDir(f.childDir(id), func(p string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() && d.Name() != lockName {
					files = append(files, p)
				}
				return nil
			})
			return strings.Join(files, "\n")
		}
		before := kept()
		if !strings.Contains(before, ".bundle") {
			t.Fatalf("the abandon kept no work: %s", before)
		}
		if _, err := f.m.Drop(ctx, id); !errors.Is(err, agentworkspace.ErrPlaceGone) || !strings.Contains(err.Error(), "abandoned") {
			t.Errorf("Drop = %v", err)
		}
		if _, err := f.m.Abandon(ctx, id); err == nil {
			t.Error("Abandon of a place that is over succeeded")
		}
		if after := kept(); after != before {
			t.Errorf("what was kept changed:\nbefore %s\nafter  %s", before, after)
		}
	})
}

func TestDropEndsTheRunsOnAPlace(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	id := f.derive(t, f.srcID)
	entered := make(chan struct{})
	f.ld.step = func(ctx context.Context, _ []string, _ map[string]buildMount, _ []string) (int, string, error) {
		close(entered)
		<-ctx.Done()
		return -1, "", ctx.Err()
	}
	ran := make(chan error, 1)
	go func() {
		_, err := f.m.Run(ctx, id, agentworkspace.Plan{Run: []agentworkspace.PlanCommand{{Argv: []string{"wait"}}}})
		ran <- err
	}()
	select {
	case <-entered:
	case err := <-ran:
		t.Fatalf("the run ended early: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the run did not start")
	}
	within(t, 30*time.Second, func() {
		if _, err := f.m.Drop(ctx, id); err != nil {
			t.Error(err)
		}
	})
	if err := <-ran; err == nil {
		t.Error("the run of a dropped place succeeded")
	}
	if _, err := os.Stat(f.childDir(id)); err == nil {
		t.Error("the place's directory is there")
	}
}

func TestAPlaceWithAManifestAndATombstoneIsListedOnce(t *testing.T) {
	f := newDeriveFixture(t)
	id := f.derive(t, f.srcID)
	f.m.writeTombstone(tombstone{ID: id, Parent: f.srcID, Kind: endDropped})
	kids, err := f.m.Derived(context.Background(), f.srcID)
	if err != nil || len(kids) != 1 || kids[0].State != agentworkspace.StateWorking {
		t.Errorf("Derived = %+v, %v", kids, err)
	}
}

func TestLandHeldAfterAProcessDiedBetweenLandingAndRecording(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	repo := f.repo(t, "a").Path
	id, _ := f.deriveWork(t)
	mf := mustManifest(t, f.childDir(id))
	for i, mr := range mf.Repos {
		if len(mr.Returned) == 0 {
			continue
		}
		landed, err := f.m.landRepo(ctx, id, f.childDir(id), mr, i)
		if err != nil || landed.Repo.Err != "" {
			t.Fatalf("land: %+v, %v", landed, err)
		}
	}
	out, err := f.m.LandHeld(ctx, id)
	if err != nil {
		t.Fatal(err, out)
	}
	if got := f.branches(t, repo); got != "refs/heads/workspace/"+id+"/derived" {
		t.Errorf("branches = %q, want the one", got)
	}
}

func TestLandHeldOfAPlaceAnotherCallHasLocked(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	repo := f.repo(t, "a").Path
	id, _ := f.deriveWork(t)
	lock, err := LockDir(f.childDir(id))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.LandHeld(ctx, id); !errors.Is(err, ErrLocked) || !strings.Contains(err.Error(), "held") {
		t.Errorf("LandHeld of a locked place: %v", err)
	}
	if got := f.branches(t, repo); got != "" {
		t.Errorf("landed: %s", got)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.LandHeld(ctx, id); err != nil {
		t.Error(err)
	}
}

func TestALeafLandsAfterTheMiddlePlaceIsDroppedAndTheRepositoryPruned(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixtureWith(t, func(ws string) {
		writeFile(t, filepath.Join(ws, "a", "README"), "the person's change\n")
	})
	repo := f.repo(t, "a").Path
	mid := f.derive(t, f.srcID)
	f.commitIn(t, mid, "a", "mid.txt", "the middle's\n")
	leaf := f.derive(t, mid)
	f.commitIn(t, leaf, "a", "leaf.txt", "the leaf's\n")
	if _, err := f.m.Drop(ctx, mid); err != nil {
		t.Fatal(err)
	}
	ends["abandoned"](t, f)
	gitRun(t, f.g, repo, "gc", "--prune=now", "--quiet")
	if _, err := f.m.Return(ctx, leaf); err != nil {
		t.Fatal(err)
	}
	gitRun(t, f.g, repo, "gc", "--prune=now", "--quiet")
	if _, err := f.m.LandHeld(ctx, leaf); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{"mid.txt": "the middle's", "leaf.txt": "the leaf's", "README": "the person's change"} {
		if got := gitRun(t, f.g, repo, "show", "workspace/"+leaf+"/derived:"+file); got != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}
	gitRun(t, f.g, repo, "fsck", "--connectivity-only")
}

func TestAHeldHeadThatDoesNotLandKeepsTheRepository(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	id, _ := f.deriveWork(t)
	// A head the bundle leaves out, since it holds nothing past the start.
	mustUpdate(t, f.childDir(id), func(m *Manifest) {
		for i := range m.Repos {
			if len(m.Repos[i].Returned) > 0 {
				m.Repos[i].Returned = append(m.Repos[i].Returned, HeldHead{Ref: heldPrefix + "heads/behind", OID: m.Repos[i].StartHead})
			}
		}
	})
	out, err := f.m.LandHeld(ctx, id)
	if err == nil || !strings.Contains(err.Error(), "a cannot be landed") {
		t.Fatalf("LandHeld = %+v, %v", out, err)
	}
	for _, r := range out.Repos {
		if r.Path == "a" && (!strings.Contains(r.Err, "heads/behind did not land") || !r.Held) {
			t.Errorf("a = %+v", r)
		}
	}
	if st, _ := childState(mustManifest(t, f.childDir(id))); st != agentworkspace.StateHeld {
		t.Errorf("the place is %s, want held", st)
	}
}

// A head that landed before another of its repository was refused is in the person's
// repository, so the partial result names what is to be reviewed of it.
func TestAPartialLandingNamesTheReviewOfTheHeadThatLanded(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	repo := f.repo(t, "a").Path
	id := f.derive(t, f.srcID)
	a := repoNamed(t, mustManifest(t, f.childDir(id)), "a")
	inHost(t, a, func() {
		gitRun(t, f.g, a.Clone, "branch", "zzz") // before the hook config
		commit(t, f.g, a.Clone, "lefthook.yml", "pre-commit: {}\n")
		gitRun(t, f.g, a.Clone, "checkout", "--quiet", "zzz")
		commit(t, f.g, a.Clone, "zzz.txt", "another head\n")
		gitRun(t, f.g, a.Clone, "checkout", "--quiet", derivedBranch)
	})
	if _, err := f.m.Return(ctx, id); err != nil {
		t.Fatal(err)
	}
	// A branch in the way of workspace/<id>/zzz, the second head to land.
	gitRun(t, f.g, repo, "branch", "workspace/"+id+"/zzz/x")

	out, err := f.m.LandHeld(ctx, id)
	if err == nil {
		t.Fatalf("LandHeld = %+v, want a unfinished", out)
	}
	gitRun(t, f.g, repo, "rev-parse", "--verify", "workspace/"+id+"/derived")
	want := agentworkspace.ReviewItem{Path: "a/lefthook.yml"}
	if len(out.Review) != 1 || out.Review[0].Path != want.Path {
		t.Errorf("Review = %+v, want the landed head's %s", out.Review, want.Path)
	}
}

func TestARefusalForGoodIsNotTriedAgain(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	repo := f.repo(t, "a").Path
	id, _ := f.deriveWork(t)
	// The held head is made to add a submodule, which no landing takes.
	held := filepath.Join(f.childDir(id), returnedDir, "a.git")
	head := repoNamed(t, mustManifest(t, f.childDir(id)), "a").Returned[0].OID
	tree := gitInput(t, f.g, held, gitRun(t, f.g, held, "ls-tree", head)+"\n160000 commit "+strings.Repeat("2", 40)+"\tsub\n", "mktree", "--missing")
	raw, err := f.g.RunWith(ctx, held, pinIdentity, "commit-tree", tree, "-p", head, "-m", "submodule")
	if err != nil {
		t.Fatal(err)
	}
	mustUpdate(t, f.childDir(id), func(m *Manifest) {
		for i := range m.Repos {
			if len(m.Repos[i].Returned) > 0 {
				m.Repos[i].Returned[0].OID = strings.TrimSpace(string(raw))
			}
		}
		m.HeldSince = time.Now().Add(-48 * time.Hour)
	})
	first := f.sweptOf(t, id)
	if first.Action != sweepKept || first.Err == "" || !strings.Contains(first.Why, "cannot be landed") || !strings.Contains(first.Why, "submodule") {
		t.Fatalf("the first sweep: %+v", first)
	}
	second := f.sweptOf(t, id)
	if second.Action != sweepKept || second.Err != "" || second.Returned != nil || second.Why != first.Why {
		t.Errorf("the second sweep: %+v", second)
	}
	out, err := f.m.LandHeld(ctx, id)
	if err == nil || !strings.Contains(err.Error(), "a cannot be landed") || strings.Contains(err.Error(), "again") {
		t.Errorf("LandHeld = %v", err)
	}
	for _, r := range out.Repos {
		if r.Path == "a" && (r.Retryable || r.Err == "" || !r.Held) {
			t.Errorf("a = %+v", r)
		}
	}
	if got := f.branches(t, repo); got != "" {
		t.Errorf("landed: %s", got)
	}
}

func TestADerivesTemporaryDirectoryASweepTookIsNotUsed(t *testing.T) {
	old := deriveTmpHook
	defer func() { deriveTmpHook = old }()
	for name, take := range map[string]func(dir string) func(){
		// The sweep is done with it.
		"removed": func(dir string) func() {
			os.RemoveAll(dir)
			return func() {}
		},
		// The sweep holds it, and removes it afterwards.
		"locked": func(dir string) func() {
			lock, err := LockDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			return func() {
				os.RemoveAll(dir)
				lock.Unlock()
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			state := t.TempDir()
			var taken string
			done := func() {}
			deriveTmpHook = func(dir string) {
				if taken == "" {
					taken, done = dir, take(dir)
				}
			}
			tmp, err := makeDeriveTmp(state)
			if err != nil {
				t.Fatal(err)
			}
			done()
			if tmp.dir == taken || !lockIsThere(tmp.lock, tmp.dir) {
				t.Errorf("it kept %s, which was taken", tmp.dir)
			}
			if err := tmp.remove(); err != nil {
				t.Fatal(err)
			}
		})
	}
	// A lock on a file that was removed under it is not the directory's.
	dir := t.TempDir()
	lock, err := LockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	if !lockIsThere(lock, dir) {
		t.Error("a held lock is not seen as there")
	}
	if err := os.Remove(filepath.Join(dir, lockName)); err != nil {
		t.Fatal(err)
	}
	if lockIsThere(lock, dir) {
		t.Error("a lock on a removed file is seen as there")
	}
}

func TestANewPlacesIDNamesNothingYet(t *testing.T) {
	state := t.TempDir()
	const taken, free = "000000000001", "000000000002"
	mkdir(t, filepath.Join(state, taken))
	ids := []string{taken, free}
	got, err := freeID(state, func() (string, error) {
		id := ids[0]
		ids = ids[1:]
		return id, nil
	})
	if err != nil || got != free {
		t.Errorf("freeID = %q, %v; want %q", got, err, free)
	}
}
