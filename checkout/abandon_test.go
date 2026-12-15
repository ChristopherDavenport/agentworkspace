package checkout

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
)

// TestSweepFinishesAnAbandonAndLandsNothing has an Abandon begin on a crashed place
// with agent work, and the process end before the abandon finishes: the manifest
// says Abandoning and nothing more. The sweep abandons the place. It lands no branch
// in the person's repository, and every repository is reported abandoned.
func TestSweepFinishesAnAbandonAndLandsNothing(t *testing.T) {
	ctx := context.Background()
	f, pd, _ := newSweepFixture(t)
	id, dir := madePlace(t, f)
	mf := mustManifest(t, dir)
	a, b := mf.Repos[0], mf.Repos[1]
	_, answers := agentWork(t, f, a, b)
	pd.answer = answers
	if err := UpdateManifest(dir, func(d *Manifest) { d.Abandoning = true }); err != nil {
		t.Fatal(err)
	}
	crashed(t, f, id)

	out, err := f.m.Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(out) != 1 || out[0].ID != id || out[0].Action != sweepAbandoned {
		t.Fatalf("Sweep = %+v, want the place abandoned", out)
	}
	if out[0].Returned == nil {
		t.Fatal("the abandoned place carries no Returned")
	}
	for _, r := range out[0].Returned.Repos {
		if r.Err != "abandoned" {
			t.Errorf("repository %s: err %q, want abandoned", r.Path, r.Err)
		}
	}
	for _, br := range branchesOf(t, f.g, a.Path) {
		if strings.HasPrefix(br, "workspace/"+id+"/") {
			t.Errorf("an abandoned place landed %s", br)
		}
	}
	if _, err := os.Stat(dir); err == nil {
		if mf := mustManifest(t, dir); !mf.Abandoned || !mf.Ended {
			t.Errorf("the kept state says %+v, want abandoned and ended", mf)
		}
	}
	if f.m.holds(id) {
		t.Error("the abandoned place is held by the maker")
	}
}

// TestAnAbandonWhoseKillFailsReRunsItsPack has the kill of a live place exit 3. The
// abandon packs again in fresh containers over the same volumes, keeps a's bundle
// and lands nothing.
func TestAnAbandonWhoseKillFailsReRunsItsPack(t *testing.T) {
	ctx := context.Background()
	id, mf, f, _ := returnWithAFailedKill(t, killIncomplete, false)
	out, err := f.m.Abandon(ctx, id)
	if err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	oneShotRuns(t, f, mf.ImageID, mf.Repos[0].Path)
	if len(out.Notes) == 0 || !strings.Contains(out.Notes[0], "could not be stopped") {
		t.Errorf("Notes = %q, want the rerun said", out.Notes)
	}
	if out.Repos[0].Bundle == "" {
		t.Errorf("a = %+v, want its bundle kept", out.Repos[0])
	}
	if slices.ContainsFunc(branchesOf(t, f.g, mf.Repos[0].Path), func(br string) bool { return strings.HasPrefix(br, "workspace/"+id+"/") }) {
		t.Error("an abandoned place landed a branch")
	}
	if f.m.holds(id) {
		t.Error("the abandoned place is still held")
	}
}
