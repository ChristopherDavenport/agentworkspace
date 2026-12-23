package checkout

import (
	"context"
	"errors"
	"os"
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
	if len(got.Repos) != 1 || len(got.Repos[0].Refs) != 1 || got.Repos[0].Refs[0].Name != "refs/heads/brought/peer-1/derived" {
		t.Fatalf("brought = %+v", got)
	}
	refs := gitRun(t, f.g, a.Clone, "for-each-ref", "--format=%(refname) %(objectname)")
	if strings.Contains(refs, id) {
		t.Errorf("the parent's refs name the child's id:\n%s", refs)
	}
	for _, line := range strings.Split(refs, "\n") {
		if strings.Contains(line, "derived") && !strings.HasPrefix(line, "refs/heads/brought/peer-1/derived ") {
			t.Errorf("a derived ref outside the name: %s", line)
		}
	}
	// What the child's own return said carries no id in a head name.
	for _, r := range out.Repos {
		if strings.Contains(r.Branch+r.Head, id) {
			t.Errorf("the return names the id: %+v", r)
		}
	}
	if kids, _ := f.m.Derived(ctx, f.srcID); len(kids) != 1 || kids[0].State != agentworkspace.StateGone {
		t.Errorf("Derived = %+v", kids)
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
	f.m.writeTombstone(tombstone{ID: id, Parent: f.srcID, Kind: endHeldDropped})
	kids, err := f.m.Derived(ctx, f.srcID)
	if err != nil || len(kids) != 1 || kids[0].State != agentworkspace.StateGone || kids[0].Reason != "returned work dropped" {
		t.Errorf("Derived = %+v, %v", kids, err)
	}
}
