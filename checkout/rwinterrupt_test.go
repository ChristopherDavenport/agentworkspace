package checkout

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestRWSweepFinishesAnInterruptedAbandonOfAStoppedUnpackedPlace: a crash left an
// rw place with Abandoning set, its container stopped and its pack not done. Sweep
// finishes the abandon as Abandon does: the endpoint is checked, the container is
// removed, the state and the new repository's disable stay, the place is ended,
// and the action is abandoned with no error.
func TestRWSweepFinishesAnInterruptedAbandonOfAStoppedUnpackedPlace(t *testing.T) {
	p := newRWPlaced(t, nil)
	nested := filepath.Join(p.app, "newrepo")
	newRepo(t, p.g, nested)
	head := filepath.Join(nested, ".git", "HEAD")
	p.stop(t)
	if err := UpdateManifest(p.dir, func(d *Manifest) { d.Abandoning = true }); err != nil {
		t.Fatal(err)
	}
	p.release(t)

	s := sweepOf(t, p)
	if s == nil || s.Action != "abandoned" || s.Err != "" {
		t.Fatalf("Sweep = %+v, want the place abandoned with no error", s)
	}
	calls := fakeCalls(p.sd.packDocker.fakeDocker)
	check := callAt(calls, 0, isEndpointCheck)
	remove := callAt(calls, 0, isRemove)
	if check < 0 || remove < 0 || check > remove {
		t.Fatalf("the endpoint check (%d) does not come before the container's removal (%d); calls:\n%s", check, remove, strings.Join(calls, "\n"))
	}
	requireKept(t, p)
	requireDisabled(t, p, head)
	if s.Returned == nil {
		t.Fatal("the abandon reported no result")
	}
	requireUnpackedEnded(t, p, s.Returned.Notes)
}

// TestRWStatusOfAnUnpackedPlaceWithNoContainerSaysItIsNotPacked: a place held with
// no container because its pack did not finish has its work in no saved bundle, so
// its Status says so and names Abandon, and does not say the work is in bundles. A
// place whose work is packed keeps the saved-bundles text.
func TestRWStatusOfAnUnpackedPlaceWithNoContainerSaysItIsNotPacked(t *testing.T) {
	ctx := t.Context()
	p := newRWPlaced(t, nil)
	p.stop(t)
	p.release(t)
	// An abandon holds a stopped place whose work is not packed, with no container.
	if _, _, err := p.m.placeHeld(ctx, p.id, true); err != nil {
		t.Fatalf("placeHeld = %v, want the place held with no container", err)
	}
	_, err := p.m.Status(ctx, p.id)
	if err == nil {
		t.Fatal("Status of a place with no container gave no error")
	}
	msg := err.Error()
	if strings.Contains(msg, "in saved bundles") {
		t.Errorf("Status says the work is in saved bundles: %s", msg)
	}
	if !strings.Contains(msg, "not packed") || !strings.Contains(msg, "only Abandon") {
		t.Errorf("Status does not say the work was not packed and names Abandon: %s", msg)
	}
}

// TestRWStatusOfAPackedPlaceWithNoContainerSaysItsBundles: a stopped rw place whose
// work is all in saved bundles, held with no container, keeps the bundles text.
func TestRWStatusOfAPackedPlaceWithNoContainerSaysItsBundles(t *testing.T) {
	ctx := t.Context()
	p := newRWPlaced(t, nil)
	p.setPacked(t, false)
	p.stop(t)
	p.release(t)
	if _, _, err := p.m.placeHeld(ctx, p.id, false); err != nil {
		t.Fatalf("placeHeld = %v, want the packed place held with no container", err)
	}
	_, err := p.m.Status(ctx, p.id)
	if err == nil || !strings.Contains(err.Error(), "in saved bundles") {
		t.Fatalf("Status = %v, want the saved-bundles text", err)
	}
}
