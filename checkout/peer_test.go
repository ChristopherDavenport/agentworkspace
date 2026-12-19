package checkout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
)

// derivedChild derives a place from the fixture's source and returns its id.
func (f *deriveFixture) derivedChild(t *testing.T) string {
	t.Helper()
	made, err := f.m.Derive(context.Background(), f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return made.ID
}

func (f *deriveFixture) childDir(id string) string { return filepath.Join(filepath.Dir(f.srcDir), id) }

func (f *deriveFixture) running(t *testing.T, id string) bool {
	t.Helper()
	mf := mustManifest(t, f.childDir(id))
	f.ld.sweepDocker.mu.Lock()
	defer f.ld.sweepDocker.mu.Unlock()
	b := f.ld.sweepDocker.boxes[mf.ContainerID]
	return b != nil && b.running
}

func TestRestStopsTheContainerAndReopenStartsItAgain(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	id := f.derivedChild(t)
	da := repoNamed(t, mustManifest(t, f.childDir(id)), "a")
	writeFile(t, filepath.Join(da.Clone, "kept.txt"), "written before the rest\n")
	if _, err := f.m.Reopen(ctx, id); !errors.Is(err, agentworkspace.ErrNotResting) || !strings.Contains(err.Error(), "here") {
		t.Fatalf("Reopen of a working place: %v", err)
	}
	if err := f.m.Rest(ctx, id); err != nil {
		t.Fatal(err)
	}
	mf := mustManifest(t, f.childDir(id))
	if mf.RestingSince.IsZero() || !mf.Stopped || f.running(t, id) || f.m.holds(id) {
		t.Fatalf("after Rest: resting %v, stopped %t, running %t, held %t", mf.RestingSince, mf.Stopped, f.running(t, id), f.m.holds(id))
	}
	if err := f.m.Rest(ctx, id); err != nil {
		t.Errorf("a second Rest: %v", err)
	}
	// It still counts against the cap, and the parent lists it resting.
	f.m.o.MaxPlaces = 2
	if _, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{}); !errors.Is(err, agentworkspace.ErrTooManyPlaces) {
		t.Errorf("a resting place does not hold its slot: %v", err)
	}
	kids, err := f.m.Derived(ctx, f.srcID)
	if err != nil || len(kids) != 1 || kids[0].State != agentworkspace.StateResting || kids[0].Since.IsZero() {
		t.Fatalf("Derived = %+v, %v", kids, err)
	}
	// The work tree is untouched, and Reopen gives the statement it was made with.
	if got, _ := os.ReadFile(filepath.Join(da.Clone, "kept.txt")); string(got) != "written before the rest\n" {
		t.Errorf("kept.txt = %q", got)
	}
	made, err := f.m.Reopen(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if made.ID != id || !f.running(t, id) || !f.m.holds(id) {
		t.Errorf("after Reopen: id %s, running %t, held %t", made.ID, f.running(t, id), f.m.holds(id))
	}
	if mf := mustManifest(t, f.childDir(id)); !mf.RestingSince.IsZero() || mf.Stopped || mf.SleepPID == 0 {
		t.Errorf("manifest after Reopen: %+v", mf.RestingSince)
	}
	if _, err := f.m.Reopen(ctx, id); !errors.Is(err, agentworkspace.ErrNotResting) {
		t.Errorf("Reopen of a place reopened: %v", err)
	}
	// It returns as any derived place.
	if _, err := f.m.Return(ctx, id); err != nil {
		t.Errorf("Return after Reopen: %v", err)
	}
}

func TestReopenRefusals(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	if _, err := f.m.Reopen(ctx, f.srcID); !errors.Is(err, agentworkspace.ErrNotResting) {
		t.Errorf("Reopen of an ordinary place: %v", err)
	}
	id, _ := f.deriveWork(t) // returned: held
	if _, err := f.m.Reopen(ctx, id); !errors.Is(err, agentworkspace.ErrNotResting) || !strings.Contains(err.Error(), "held") {
		t.Errorf("Reopen of a returned place: %v", err)
	}
	if _, err := f.m.Reopen(ctx, "0123456789ab"); err == nil {
		t.Error("Reopen of an unknown place succeeded")
	}
	// Working elsewhere: its directory lock is held by another process.
	other := f.derivedChild(t)
	f.m.mu.Lock()
	lp := f.m.live[other]
	delete(f.m.live, other)
	f.m.mu.Unlock()
	if err := UpdateManifest(f.childDir(other), func(m *Manifest) { m.RestingSince = time.Now() }); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Reopen(ctx, other); !errors.Is(err, agentworkspace.ErrNotResting) || !strings.Contains(err.Error(), "elsewhere") {
		t.Errorf("Reopen of a place held elsewhere: %v", err)
	}
	lp.lock.Unlock()
}

func TestTheParentsEndEndsEachChildAndTellsTheirHolders(t *testing.T) {
	for _, end := range []string{"returned", "abandoned"} {
		t.Run(end, func(t *testing.T) {
			ctx := context.Background()
			f := newDeriveFixture(t)
			working := f.derivedChild(t)
			resting := f.derivedChild(t)
			if err := f.m.Rest(ctx, resting); err != nil {
				t.Fatal(err)
			}
			held, _ := f.deriveWork(t)
			brought, _ := f.deriveWork(t)
			if _, err := f.m.Bring(ctx, f.srcID, brought); err != nil {
				t.Fatal(err)
			}
			var out agentworkspace.Returned
			var err error
			if end == "returned" {
				out, err = f.m.Return(ctx, f.srcID)
			} else {
				out, err = f.m.Abandon(ctx, f.srcID)
			}
			if err != nil {
				t.Fatal(err)
			}
			states := map[string]agentworkspace.DerivedState{}
			for _, c := range out.Derived {
				states[c.ID] = c.State
				if c.Reason != "parent "+end {
					t.Errorf("%s reason = %q", c.ID, c.Reason)
				}
			}
			want := map[string]agentworkspace.DerivedState{working: "working", resting: "resting", held: "held", brought: "brought"}
			for id, st := range want {
				if states[id] != st {
					t.Errorf("%s ended as %q, want %q (%+v)", id, states[id], st, out.Derived)
				}
			}
			for _, c := range out.Derived {
				if (c.ID == held || c.ID == brought) && len(c.Held) == 0 {
					t.Errorf("%s names no held heads", c.ID)
				}
			}
			if text := strings.Join(out.Notes, "\n"); strings.Contains(text, held) || !strings.Contains(text, "not brought, and is dropped") {
				t.Errorf("the notes do not name the held work dropped: %q", out.Notes)
			}
			for id := range want {
				if _, err := os.Stat(f.childDir(id)); err == nil {
					t.Errorf("%s's directory is still there", id)
				}
				if f.m.holds(id) {
					t.Errorf("%s is still held", id)
				}
			}
			// The cap is free, and the holders are told.
			if entries, _ := stateEntries(f.state); end == "returned" && len(entries) > 3 {
				t.Errorf("state directory holds %d entries", len(entries))
			}
			for _, id := range []string{working, resting} {
				for name, call := range map[string]func() error{
					"Return": func() error { _, e := f.m.Return(ctx, id); return e },
					"Status": func() error { _, e := f.m.Status(ctx, id); return e },
					"Reopen": func() error { _, e := f.m.Reopen(ctx, id); return e },
					"Rest":   func() error { return f.m.Rest(ctx, id) },
					"Exec":   func() error { _, e := f.m.ExecArgv(ctx, id, ExecRequest{Argv: []string{"true"}}); return e },
				} {
					err := call()
					var pe *agentworkspace.ParentEndedError
					if !errors.Is(err, agentworkspace.ErrParentEnded) || !errors.As(err, &pe) || pe.Kind != end || pe.Parent != f.srcID {
						t.Errorf("%s of %s after the parent %s: %v", name, id, end, err)
					}
				}
			}
		})
	}
}

func TestDropEndsAChildInAnyStateButGone(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	working := f.derivedChild(t)
	resting := f.derivedChild(t)
	if err := f.m.Rest(ctx, resting); err != nil {
		t.Fatal(err)
	}
	held, _ := f.deriveWork(t)
	f.m.o.MaxPlaces = 8
	for id, want := range map[string]agentworkspace.DerivedState{working: "working", resting: "resting", held: "held"} {
		d, err := f.m.Drop(ctx, id)
		if err != nil || d.State != want || d.ID != id {
			t.Fatalf("Drop(%s) = %+v, %v; want %s", id, d, err, want)
		}
		if id == held && (len(d.Held) != 1 || len(d.Held[0].Refs) == 0) {
			t.Errorf("Drop of a held place names no heads: %+v", d)
		}
		if _, err := os.Stat(f.childDir(id)); err == nil {
			t.Errorf("%s remains", id)
		}
	}
	if _, err := f.m.Drop(ctx, working); !errors.Is(err, agentworkspace.ErrPlaceGone) || !strings.Contains(err.Error(), "dropped") {
		t.Errorf("a second Drop: %v", err)
	}
	if _, err := f.m.Drop(ctx, f.srcID); err == nil {
		t.Error("Drop of an ordinary place succeeded")
	}
	kids, err := f.m.Derived(ctx, f.srcID)
	if err != nil || len(kids) != 3 {
		t.Fatalf("Derived = %+v, %v", kids, err)
	}
	for _, k := range kids {
		if k.State != agentworkspace.StateGone || k.Reason != "dropped" {
			t.Errorf("%+v", k)
		}
	}
	// The cap is free again: only the source counts.
	f.m.o.MaxPlaces = 2
	if _, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{}); err != nil {
		t.Errorf("Drop did not free the cap: %v", err)
	}
}

func TestDerivedListsStatesAndBroughtIsRecorded(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	working := f.derivedChild(t)
	held, _ := f.deriveWork(t)
	kids, err := f.m.Derived(ctx, f.srcID)
	if err != nil || len(kids) != 2 {
		t.Fatalf("Derived = %+v, %v", kids, err)
	}
	st := map[string]agentworkspace.DerivedChild{}
	for _, k := range kids {
		st[k.ID] = k
	}
	if st[working].State != "working" || st[held].State != "held" || len(st[held].Held) != 1 || st[held].Held[0].Path != "a" {
		t.Errorf("Derived = %+v", kids)
	}
	for range 2 { // brought, and a second Bring leaves it so
		if _, err := f.m.Bring(ctx, f.srcID, held); err != nil {
			t.Fatal(err)
		}
		kids, _ = f.m.Derived(ctx, f.srcID)
		for _, k := range kids {
			if k.ID == held && (k.State != agentworkspace.StateBrought || len(k.Held) == 0) {
				t.Errorf("after Bring: %+v", k)
			}
		}
	}
	if _, err := f.m.Derived(ctx, "0123456789ab"); !errors.Is(err, agentworkspace.ErrPlaceGone) {
		t.Errorf("Derived of an unknown place: %v", err)
	}
}

func TestADerivedPlaceDerivesNothingAndIsNeverWider(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	id := f.derivedChild(t)
	_, err := f.m.Derive(ctx, id, agentworkspace.DeriveRequest{})
	if !errors.Is(err, agentworkspace.ErrNotDerivable) || !errors.Is(err, agentworkspace.ErrDerivedDerives) {
		t.Errorf("Derive from a derived place: %v", err)
	}
	parent, child := mustManifest(t, f.srcDir), mustManifest(t, f.childDir(id))
	if child.Limits != parent.Limits || child.Network == nil || child.Network.Mode != "none" {
		t.Errorf("limits %+v vs %+v, network %+v", child.Limits, parent.Limits, child.Network)
	}
	// A request wider than the parent is refused; narrower is taken.
	if _, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{Limits: agentworkspace.MakeLimits{PIDs: parent.Limits.PIDs + 1}}); !errors.Is(err, agentworkspace.ErrWider) {
		t.Errorf("a wider derive: %v", err)
	}
	narrow, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{Limits: agentworkspace.MakeLimits{PIDs: parent.Limits.PIDs - 1}})
	if err != nil {
		t.Fatal(err)
	}
	if got := mustManifest(t, f.childDir(narrow.ID)).Limits.PIDs; got != parent.Limits.PIDs-1 {
		t.Errorf("pids = %d", got)
	}
}

func TestSweepKeepsARestingChildWhileItsParentLivesAndEndsItAfter(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	id := f.derivedChild(t)
	f.m.mu.Lock()
	lp := f.m.live[id]
	delete(f.m.live, id) // its holder is gone, with no Rest: its locks are let go
	f.m.mu.Unlock()
	lp.lock.Unlock()
	if err := lp.c.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	find := func(sw []agentworkspace.Swept) *agentworkspace.Swept {
		for i, s := range sw {
			if s.ID == id {
				return &sw[i]
			}
		}
		return nil
	}
	sw, err := f.m.Sweep(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s := find(sw); s == nil || s.Action != sweepKept || !strings.Contains(s.Why, "rests") {
		t.Fatalf("first sweep: %+v", s)
	}
	if mf := mustManifest(t, f.childDir(id)); mf.RestingSince.IsZero() || f.running(t, id) {
		t.Fatalf("the place does not rest: %v, running %t", mf.RestingSince, f.running(t, id))
	}
	sw, _ = f.m.Sweep(ctx)
	if s := find(sw); s == nil || s.Action != sweepKept || !strings.Contains(s.Why, "parent place lives") {
		t.Fatalf("second sweep: %+v", s)
	}
	// Past the bound it is abandoned, and says why.
	f.m.o.RestingMaxAge = time.Nanosecond
	time.Sleep(2 * time.Millisecond)
	sw, err = f.m.Sweep(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s := find(sw); s == nil || s.Action != sweepAbandoned || s.Why != "the resting bound passed" {
		t.Fatalf("third sweep: %+v", s)
	}
	// Abandoning keeps what it could not pack, as it always has: the place is over.
	if mf, err := ReadManifest(f.childDir(id)); err == nil && !(mf.Abandoned && mf.Ended) {
		t.Errorf("the place remains and is not abandoned: %+v", mf.Ended)
	}
	if f.running(t, id) {
		t.Error("its container still runs")
	}
	kids, _ := f.m.Derived(ctx, f.srcID)
	if len(kids) != 1 || kids[0].Reason != "resting bound passed" {
		t.Errorf("Derived = %+v", kids)
	}
}

func TestSweepEndsARestingChildWhoseParentIsGone(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	id := f.derivedChild(t)
	if err := f.m.Rest(ctx, id); err != nil {
		t.Fatal(err)
	}
	// The parent is released and its directory gone.
	f.m.mu.Lock()
	lp := f.m.live[f.srcID]
	delete(f.m.live, f.srcID)
	f.m.mu.Unlock()
	lp.lock.Unlock()
	if err := os.RemoveAll(f.srcDir); err != nil {
		t.Fatal(err)
	}
	sw, err := f.m.Sweep(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sw {
		if s.ID == id && (s.Action != sweepAbandoned || s.Why != "its parent place is gone") {
			t.Errorf("sweep: %+v", s)
		}
	}
	if _, err := f.m.Reopen(ctx, id); !errors.Is(err, agentworkspace.ErrParentEnded) {
		t.Errorf("Reopen after the sweep: %v", err)
	}
}

func TestTombstonesAreBounded(t *testing.T) {
	f := newDeriveFixture(t)
	f.m.o.MaxTombstones = 3
	for i := range 6 {
		id := strings.Repeat(string(rune('a'+i)), 12)
		f.m.writeTombstone(tombstone{ID: id, Parent: f.srcID, Kind: endDropped})
		time.Sleep(2 * time.Millisecond)
	}
	if got := len(f.m.tombstones()); got != 3 {
		t.Errorf("tombstones = %d, want 3", got)
	}
	f.m.o.TombstoneMaxAge = time.Nanosecond
	time.Sleep(2 * time.Millisecond)
	if _, err := f.m.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.m.pruneTombstones()
	if got := len(f.m.tombstones()); got != 0 {
		t.Errorf("tombstones after their age = %d", got)
	}
}
