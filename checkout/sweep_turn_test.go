package checkout

import (
	"context"
	"testing"
)

// TestASweepRechecksAPlaceEndedAfterItWasRead has a crashed place with agent work,
// and a return that ends it in the window between the sweep's reading of the place
// and its taking the place again. The sweep reports the place kept, and runs no
// return: no kill, no exec, no one-shot container, and the place's container stays.
func TestASweepRechecksAPlaceEndedAfterItWasRead(t *testing.T) {
	ctx := context.Background()
	f, pd, sd := newSweepFixture(t)
	id, dir := madePlace(t, f)
	mf := mustManifest(t, dir)
	a, b := mf.Repos[0], mf.Repos[1]
	_, answers := agentWork(t, f, a, b)
	pd.answer = answers
	crashed(t, f, id)

	sweepHook = func(hid string) {
		if hid == id {
			if err := UpdateManifest(dir, func(d *Manifest) { d.Ended = true }); err != nil {
				t.Errorf("end the place in the window: %v", err)
			}
		}
	}
	t.Cleanup(func() { sweepHook = func(string) {} })

	out, err := f.m.Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(out) != 1 || out[0].ID != id || out[0].Action != sweepKept {
		t.Fatalf("Sweep = %+v, want the place kept", out)
	}
	if out[0].Returned != nil {
		t.Errorf("a kept place carries a return: %+v", out[0].Returned)
	}
	if n := len(f.docker.find("run --rm")); n != 0 {
		t.Errorf("the sweep started %d one-shot containers for a place it kept", n)
	}
	if n := len(f.docker.find("spare=$1")); n != 0 {
		t.Errorf("the sweep killed the processes of a place it kept (%d kills)", n)
	}
	if !sd.has(mf.ContainerName) {
		t.Error("the container of the kept place is gone")
	}
	if f.m.holds(id) {
		t.Error("the kept place is held by the maker")
	}
}
