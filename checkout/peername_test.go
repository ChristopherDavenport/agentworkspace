package checkout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

func TestBringAsWritesOnlyUnderTheNameAndNoRefHoldsTheChildsID(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	id, out := f.deriveWork(t)
	for _, bad := range []string{"", "A", "-x", "x_y", "x/y", "..", strings.Repeat("a", 33)} {
		if _, err := f.m.BringAs(ctx, f.srcID, id, bad); err == nil {
			t.Errorf("BringAs took the name %q", bad)
		}
	}
	got, err := f.m.BringAs(ctx, f.srcID, id, "peer-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Repos) != 1 || len(got.Repos[0].Refs) != 1 || got.Repos[0].Refs[0].Name != "refs/remotes/derived/peer-1/derived" {
		t.Fatalf("brought = %+v", got)
	}
	refs := gitRun(t, f.g, a.Clone, "for-each-ref", "--format=%(refname) %(objectname)")
	if strings.Contains(refs, id) {
		t.Errorf("the parent's refs name the child's id:\n%s", refs)
	}
	for _, line := range strings.Split(refs, "\n") {
		if strings.Contains(line, "derived") && !strings.HasPrefix(line, "refs/remotes/derived/peer-1/derived ") {
			t.Errorf("a derived ref outside the name: %s", line)
		}
	}
	// What the child's own return said carries no id in a head name.
	for _, r := range out.Repos {
		if strings.Contains(r.Branch+r.Head, id) {
			t.Errorf("the return names the id: %+v", r)
		}
	}
	if kids, _ := f.m.Derived(ctx, f.srcID); len(kids) != 1 || strings.Contains(kids[0].Held[0].Refs[0].Name, id) {
		t.Errorf("Derived = %+v", kids)
	}
}

func TestARepeatedBringWritesBackARefTheParentLost(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	id, _ := f.deriveWork(t)
	first, err := f.m.BringAs(ctx, f.srcID, id, "p1")
	if err != nil {
		t.Fatal(err)
	}
	dir := f.childDir(id)
	if _, err := os.Stat(filepath.Join(dir, returnedDir)); err != nil {
		t.Errorf("the held repositories were freed at the first bring: %v", err)
	}
	mf := mustManifest(t, dir)
	if !mf.Brought || mf.BroughtAs != "p1" || mf.BroughtInto != f.srcID || len(mf.BroughtRefs) != 1 || mf.BroughtAt.IsZero() || mf.Freed {
		t.Fatalf("manifest: %+v", mf.BroughtRefs)
	}
	kids, _ := f.m.Derived(ctx, f.srcID)
	if len(kids) != 1 || kids[0].State != agentworkspace.StateBrought || !kids[0].Refetchable || kids[0].Held[0].Refs[0].OID != first.Repos[0].Refs[0].OID {
		t.Fatalf("Derived = %+v", kids)
	}
	// Nothing lost: nothing written again.
	again, err := f.m.BringAs(ctx, f.srcID, id, "p1")
	if err != nil || len(again.Missing) != 0 || len(again.Rewritten) != 0 || again.Repos[0].Refs[0] != first.Repos[0].Refs[0] {
		t.Fatalf("repeated = %+v, %v", again, err)
	}
	// The model deleted the ref: it is written again, at the same oid.
	const ref = "refs/remotes/derived/p1/derived"
	gitRun(t, f.g, a.Clone, "update-ref", "-d", ref)
	back, err := f.m.BringAs(ctx, f.srcID, id, "p1")
	if err != nil || len(back.Missing) != 0 || len(back.Rewritten) != 1 || back.Rewritten[0] != "a: "+ref {
		t.Fatalf("after the delete: %+v, %v", back, err)
	}
	if oid := gitRun(t, f.g, a.Clone, "rev-parse", ref); oid != first.Repos[0].Refs[0].OID {
		t.Errorf("the ref is %s, want %s", oid, first.Repos[0].Refs[0].OID)
	}
	// Moved: put back too.
	gitRun(t, f.g, a.Clone, "update-ref", ref, a.StartHead)
	if back, err = f.m.BringAs(ctx, f.srcID, id, "p1"); err != nil || len(back.Rewritten) != 1 {
		t.Fatalf("after the move: %+v, %v", back, err)
	}
	if oid := gitRun(t, f.g, a.Clone, "rev-parse", ref); oid != first.Repos[0].Refs[0].OID {
		t.Errorf("the moved ref is %s", oid)
	}
	// Another name is refused, and its text names no id.
	if _, err := f.m.BringAs(ctx, f.srcID, id, "p2"); err == nil || strings.Contains(err.Error(), id) {
		t.Errorf("another name: %v", err)
	}
	if _, err := f.m.Bring(ctx, f.srcID, id); err == nil {
		t.Error("Bring after BringAs with another name succeeded")
	}
}

func TestTheOldestBroughtPlacesAreFreedBeyondTheBound(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	var ids []string
	for i := range 5 {
		id, _ := f.deriveWork(t)
		ids = append(ids, id)
		if _, err := f.m.BringAs(ctx, f.srcID, id, "p"+strings.Repeat("x", i)); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range ids {
		_, err := os.Stat(filepath.Join(f.childDir(id), returnedDir))
		freed := mustManifest(t, f.childDir(id)).Freed
		if i == 0 && (err == nil || !freed) {
			t.Errorf("the first brought place still holds its repository (freed %t)", freed)
		}
		if i > 0 && (err != nil || freed) {
			t.Errorf("place %d lost its repository: %v", i, err)
		}
	}
	// The first keeps its record, and a repeat bring says what it cannot restore.
	gitRun(t, f.g, a.Clone, "update-ref", "-d", "refs/remotes/derived/p/derived")
	got, err := f.m.BringAs(ctx, f.srcID, ids[0], "p")
	if err != nil || len(got.Missing) != 1 || len(got.Rewritten) != 0 {
		t.Fatalf("repeat on the freed place = %+v, %v", got, err)
	}
	if _, err := f.g.Run(ctx, a.Clone, "rev-parse", "--verify", "-q", "refs/remotes/derived/p/derived"); err == nil {
		t.Error("a freed place's ref was written again")
	}
	kids, _ := f.m.Derived(ctx, f.srcID)
	refetch := map[string]bool{}
	for _, k := range kids {
		refetch[k.ID] = k.Refetchable
		if k.State != agentworkspace.StateBrought || len(k.Held) == 0 {
			t.Errorf("%+v", k)
		}
	}
	if refetch[ids[0]] || !refetch[ids[4]] {
		t.Errorf("Refetchable = %v", refetch)
	}
	// A freed place holds no pin; one that keeps its repository does.
	for i, id := range []string{ids[0], ids[4]} {
		if pins := gitRun(t, f.g, a.Path, "for-each-ref", "refs/workspace-pin/"+id+"/"); (pins == "") != (i == 0) {
			t.Errorf("pins of %s = %q", id, pins)
		}
	}
	// The source's end leaves them all: what each holds is its own.
	if _, err := f.m.Abandon(ctx, f.srcID); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if _, err := os.Stat(f.childDir(id)); err != nil {
			t.Errorf("%s is gone after the source's end: %v", id, err)
		}
	}
	if kids, err := f.m.Derived(ctx, f.srcID); err != nil || len(kids) != 5 {
		t.Errorf("Derived of the ended source = %+v, %v", kids, err)
	}
}

func TestWhatReachesTheParentNamesNoChildID(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	held, _ := f.deriveWork(t)
	working := f.derivedChild(t)
	// Errors of Bring and Drop.
	if _, err := f.m.BringAs(ctx, f.srcID, working, "x"); err == nil || strings.Contains(err.Error(), working) {
		t.Errorf("Bring of a working place: %v", err)
	}
	if _, err := f.m.Drop(ctx, "0123456789ab"); err == nil {
		t.Error("Drop of an unknown place")
	} else if strings.Contains(err.Error(), "0123456789ab") {
		t.Errorf("Drop's error names the id: %v", err)
	}
	out, err := f.m.Abandon(ctx, f.srcID)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(out.Notes, "\n")
	for _, id := range []string{held, working} {
		if strings.Contains(text, id) {
			t.Errorf("the parent's notes name a child's id %s:\n%s", id, text)
		}
	}
	kids, err := f.m.Derived(ctx, f.srcID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range kids {
		for _, h := range c.Held {
			for _, r := range h.Refs {
				if strings.Contains(r.Name, c.ID) {
					t.Errorf("held ref %s names the id", r.Name)
				}
			}
		}
	}
}

func TestAFreshProcessListsAndDropsARestingChildFromDiskAlone(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	id := f.derivedChild(t)
	if err := f.m.Rest(ctx, id); err != nil {
		t.Fatal(err)
	}
	fresh, err := NewDocker(f.m.o)
	if err != nil {
		t.Fatal(err)
	}
	kids, err := fresh.Derived(ctx, f.srcID)
	if err != nil || len(kids) != 1 || kids[0].ID != id || kids[0].State != agentworkspace.StateResting {
		t.Fatalf("Derived from a fresh maker = %+v, %v", kids, err)
	}
	d, err := fresh.Drop(ctx, id)
	if err != nil || d.State != agentworkspace.StateResting {
		t.Fatalf("Drop from a fresh maker = %+v, %v", d, err)
	}
	if _, err := os.Stat(f.childDir(id)); err == nil {
		t.Error("the place remains")
	}
	kids, _ = fresh.Derived(ctx, f.srcID)
	if len(kids) != 1 || kids[0].State != agentworkspace.StateGone || kids[0].Reason != "dropped" {
		t.Errorf("Derived after the drop = %+v", kids)
	}
	if _, err := fresh.Reopen(ctx, id); !errors.Is(err, agentworkspace.ErrPlaceGone) {
		t.Errorf("Reopen of a dropped place: %v", err)
	}
}

func TestDerivedGivesTheTombstonesReasonForAPlaceWhoseDirectoryRemains(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	id := f.derivedChild(t)
	// Ended by its parent's sweep-like end, with a directory kept (as an abandon keeps
	// what it could not pack): the tombstone says how.
	mustUpdate(t, f.childDir(id), func(m *Manifest) { m.Abandoned, m.Ended = true, true })
	f.m.writeTombstone(tombstone{ID: id, Parent: f.srcID, Kind: endRestingBound})
	kids, err := f.m.Derived(ctx, f.srcID)
	if err != nil || len(kids) != 1 || kids[0].State != agentworkspace.StateGone || kids[0].Reason != "resting bound passed" {
		t.Errorf("Derived = %+v, %v", kids, err)
	}
}
