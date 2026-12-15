package checkout

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// persistentRequest is makeRequest with Persistent set.
func persistentRequest(loc string) agentworkspace.MakeRequest {
	req := makeRequest(loc)
	req.Persistent = true
	return req
}

// TestAPersistentPlaceIsRecordedInItsManifest makes one persistent place and one
// that is not, and checks each manifest and Made say which it is.
func TestAPersistentPlaceIsRecordedInItsManifest(t *testing.T) {
	ctx := context.Background()
	f, _, _ := newSweepFixture(t)
	made, err := f.m.Make(ctx, persistentRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	if !made.Persistent || !mustManifest(t, filepath.Join(f.state, made.ID)).Persistent {
		t.Error("the persistent place is not recorded as persistent")
	}

	other := filepath.Join(t.TempDir(), "other")
	newRepo(t, f.g, other)
	plain, err := f.m.Make(ctx, makeRequest(other))
	if err != nil {
		t.Fatal(err)
	}
	if plain.Persistent || mustManifest(t, filepath.Join(f.state, plain.ID)).Persistent {
		t.Error("a place made without Persistent is recorded as persistent")
	}
}

// TestSweepKeepsARunningPersistentPlace sweeps a persistent place whose container
// runs, with no maker holding it. It is kept: nothing is ended, its manifest is
// unchanged, and its container is only inspected.
func TestSweepKeepsARunningPersistentPlace(t *testing.T) {
	ctx := context.Background()
	f, _, sd := newSweepFixture(t)
	made, err := f.m.Make(ctx, persistentRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.state, made.ID)
	crashed(t, f, made.ID)
	mf := mustManifest(t, dir)
	before := manifestBytes(t, dir)
	from := dockerCalls(f)

	out, err := f.m.Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	var got *agentworkspace.Swept
	for i := range out {
		if out[i].ID == made.ID {
			got = &out[i]
		}
	}
	if got == nil {
		t.Fatalf("Sweep does not list the persistent place: %+v", out)
	}
	if got.Action != sweepKept || got.Err != "" {
		t.Errorf("persistent place: action %q (%s), want %q with no error", got.Action, got.Err, sweepKept)
	}
	if !sd.has(mf.ContainerName) {
		t.Error("the persistent place's container was ended")
	}
	for _, c := range dockerCallsFrom(f, from) {
		if strings.Contains(c, mf.ContainerID) && !strings.HasPrefix(c, "inspect") {
			t.Errorf("the persistent place's container was touched by %q", c)
		}
	}
	if after := manifestBytes(t, dir); after != before {
		t.Error("the persistent place's manifest changed")
	}
	if f.m.holds(made.ID) {
		t.Error("the sweep holds the persistent place")
	}
}

// TestSweepRerunsAPersistentPlaceWhoseContainerIsGone has the container of a
// persistent place gone, with its agent's work unpacked. Sweep reruns the pack and
// lands the work, as it does for a place that is not persistent.
func TestSweepRerunsAPersistentPlaceWhoseContainerIsGone(t *testing.T) {
	ctx := context.Background()
	f, pd, sd := newSweepFixture(t)
	made, err := f.m.Make(ctx, persistentRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	mf := mustManifest(t, filepath.Join(f.state, made.ID))
	a, b := mf.Repos[0], mf.Repos[1]
	newA, answers := agentWork(t, f, a, b)
	pd.answer = answers
	crashed(t, f, made.ID)
	sd.drop(mf.ContainerName)

	out, err := f.m.Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	for _, s := range out {
		if s.ID == made.ID && (s.Action != sweepReturned || s.Err != "") {
			t.Errorf("persistent place with its container gone: action %q (%s), want %q", s.Action, s.Err, sweepReturned)
		}
	}
	if head := gitRun(t, f.g, a.Path, "rev-parse", "--verify", "workspace/"+made.ID+"/main"); head != newA {
		t.Errorf("workspace/%s/main = %s, want the agent's commit %s", made.ID, head, newA)
	}
}

// TestPersistentFindsARunningPlaceByLocation finds the running persistent place
// over its location, and over a symlink to it, once no maker holds it.
func TestPersistentFindsARunningPlaceByLocation(t *testing.T) {
	ctx := context.Background()
	f, _, _ := newSweepFixture(t)
	made, err := f.m.Make(ctx, persistentRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	crashed(t, f, made.ID)

	got, found, err := f.m.Persistent(ctx, f.ws)
	if err != nil || !found {
		t.Fatalf("Persistent(location) = found %v, %v; want the place", found, err)
	}
	if got.ID != made.ID || !got.Persistent || got.Descriptor.Ref == "" {
		t.Errorf("Persistent(location) = %+v; want place %s, persistent, with a descriptor", got, made.ID)
	}
	if len(got.Repos) != 2 {
		t.Errorf("Persistent(location) holds %d repos, want the 2 of the location", len(got.Repos))
	}
	if !f.m.holds(made.ID) {
		t.Error("the found place is not held by the maker")
	}
	crashed(t, f, made.ID)

	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(f.ws, link); err != nil {
		t.Fatal(err)
	}
	again, found, err := f.m.Persistent(ctx, link)
	if err != nil || !found || again.ID != made.ID {
		t.Errorf("Persistent(symlink) = %+v, found %v, %v; want place %s", again, found, err, made.ID)
	}
}

// TestPersistentIsFalseForAStoppedContainer finds nothing for a persistent place
// whose container is stopped: Sweep finishes that one.
func TestPersistentIsFalseForAStoppedContainer(t *testing.T) {
	ctx := context.Background()
	f, _, sd := newSweepFixture(t)
	made, err := f.m.Make(ctx, persistentRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	mf := mustManifest(t, filepath.Join(f.state, made.ID))
	crashed(t, f, made.ID)
	sd.setRunning(mf.ContainerName, false)

	if _, found, err := f.m.Persistent(ctx, f.ws); err != nil || found {
		t.Errorf("Persistent over a stopped container = found %v, %v; want none and no error", found, err)
	}
}

// TestPersistentIsFalseForAPlaceThatIsNotPersistent finds nothing over a location
// whose place was made without Persistent.
func TestPersistentIsFalseForAPlaceThatIsNotPersistent(t *testing.T) {
	ctx := context.Background()
	f, _, _ := newSweepFixture(t)
	other := filepath.Join(t.TempDir(), "other")
	newRepo(t, f.g, other)
	made, err := f.m.Make(ctx, makeRequest(other))
	if err != nil {
		t.Fatal(err)
	}
	crashed(t, f, made.ID)

	if _, found, err := f.m.Persistent(ctx, other); err != nil || found {
		t.Errorf("Persistent over a place that is not persistent = found %v, %v; want none", found, err)
	}
}

// TestReturnEndsAPersistentPlace returns a persistent place with its agent's work:
// its container ends, the work lands, and Persistent finds nothing after it.
func TestReturnEndsAPersistentPlace(t *testing.T) {
	ctx := context.Background()
	f, pd, sd := newSweepFixture(t)
	made, err := f.m.Make(ctx, persistentRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.state, made.ID)
	mf := mustManifest(t, dir)
	a, b := mf.Repos[0], mf.Repos[1]
	newA, answers := agentWork(t, f, a, b)
	pd.answer = answers

	if _, err := f.m.Return(ctx, made.ID); err != nil {
		t.Fatalf("Return: %v", err)
	}
	if sd.has(mf.ContainerName) {
		t.Error("the persistent place's container is not ended by Return")
	}
	if head := gitRun(t, f.g, a.Path, "rev-parse", "--verify", "workspace/"+made.ID+"/main"); head != newA {
		t.Errorf("workspace/%s/main = %s, want the agent's commit %s", made.ID, head, newA)
	}
	if _, found, err := f.m.Persistent(ctx, f.ws); err != nil || found {
		t.Errorf("Persistent after Return = found %v, %v; want none", found, err)
	}
}

// TestPersistentFailsWhenTwoRunOverOneLocation writes a second running persistent
// place over the first one's location, which Make would refuse, and checks that
// finding the location names both.
func TestPersistentFailsWhenTwoRunOverOneLocation(t *testing.T) {
	ctx := context.Background()
	f, _, _ := newSweepFixture(t)
	made, err := f.m.Make(ctx, persistentRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	crashed(t, f, made.ID)
	const twin = "0123456789ab"
	twinDir := filepath.Join(f.state, twin)
	mkdir(t, twinDir)
	mf := mustManifest(t, filepath.Join(f.state, made.ID))
	mf.ID = twin
	if err := WriteManifest(twinDir, mf); err != nil {
		t.Fatal(err)
	}

	_, found, err := f.m.Persistent(ctx, f.ws)
	if err == nil || found {
		t.Fatalf("Persistent over two running places = found %v, %v; want an error", found, err)
	}
	for _, id := range []string{made.ID, twin} {
		if !strings.Contains(err.Error(), id) {
			t.Errorf("the error %q does not name place %s", err, id)
		}
	}
}

// TestAnOverlapWithAPersistentPlaceIsRefused checks Make refuses a place over a
// location a persistent place holds, and a persistent place over a location a
// place that is not persistent holds, both ways round.
func TestAnOverlapWithAPersistentPlaceIsRefused(t *testing.T) {
	ctx := context.Background()
	f, _, _ := newSweepFixture(t)
	if _, err := f.m.Make(ctx, persistentRequest(f.ws)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Make(ctx, makeRequest(filepath.Join(f.ws, "a"))); err == nil || !strings.Contains(err.Error(), "persistent place") {
		t.Errorf("a place inside a persistent place = %v; want the persistent refusal", err)
	}
	if _, err := f.m.Make(ctx, persistentRequest(f.ws)); err == nil {
		t.Error("a second persistent place over the same location is not refused")
	}

	root := t.TempDir()
	inner := filepath.Join(root, "inner")
	newRepo(t, f.g, inner)
	if _, err := f.m.Make(ctx, makeRequest(inner)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Make(ctx, persistentRequest(root)); err == nil {
		t.Error("a persistent place over a place that is not persistent is not refused")
	}
}
