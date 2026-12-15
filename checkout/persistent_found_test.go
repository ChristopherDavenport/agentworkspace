package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// wholeMade is m as JSON, so two Mades compare as a caller sees them.
func wholeMade(t *testing.T, m agentworkspace.Made) string {
	t.Helper()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// hasRWNote is whether the place statement carries the not-isolated note.
func hasRWNote(p agentworkspace.Place) bool {
	return slices.ContainsFunc(p.Notes, func(n agentworkspace.Note) bool { return n.Text == rwNotIsolated })
}

// TestAPersistentPlaceFoundIsTheMadeAtMake makes a clone-mode persistent place,
// leaves the person's repository in an unfinished merge, and finds the place. The
// Made found is the one Make returned, and no git command runs for it.
func TestAPersistentPlaceFoundIsTheMadeAtMake(t *testing.T) {
	ctx := context.Background()
	f, _, _ := newSweepFixture(t)
	made, err := f.m.Make(ctx, persistentRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	mf := mustManifest(t, filepath.Join(f.state, made.ID))
	crashed(t, f, made.ID)
	writeFile(t, filepath.Join(mf.Repos[0].Path, ".git", "MERGE_HEAD"), strings.Repeat("0", 40)+"\n")
	before := dockerCalls(f)

	got, found, err := f.m.Persistent(ctx, f.ws)
	if err != nil || !found {
		t.Fatalf("Persistent over an unfinished merge = found %v, %v; want the place", found, err)
	}
	for _, c := range dockerCallsFrom(f, before) {
		if strings.Contains(c, "git") {
			t.Errorf("Persistent ran a git command: %q", c)
		}
	}
	if !got.Persistent || !f.m.holds(made.ID) {
		t.Errorf("the found place is not persistent or not held: %+v", got)
	}
	if wholeMade(t, got) != wholeMade(t, made) {
		t.Errorf("the found place differs from the Made at Make:\nfound %s\nmade  %s", wholeMade(t, got), wholeMade(t, made))
	}
}

// TestAPersistentRWPlaceFoundKeepsItsNotIsolatedNote makes an rw persistent place,
// leaves the person's repository in an unfinished merge, and finds the place. The
// found place carries the not-isolated note and is the Made Make returned.
func TestAPersistentRWPlaceFoundKeepsItsNotIsolatedNote(t *testing.T) {
	ctx := context.Background()
	g := testGit(t)
	root := t.TempDir()
	app, _ := rwFixtureRepo(t, g, root)
	d := newFakeDocker()
	m := makerIn(t, g, root, d)
	sd := newSweepDocker(&packDocker{fakeDocker: d})
	m.o.Docker = sd
	req := persistentRequest(app)
	req.Mode = agentworkspace.ModeRW
	made, err := m.Make(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if !hasRWNote(made.Place) {
		t.Fatal("the rw place made at Make has no not-isolated note")
	}
	dir := onlyPlace(t, filepath.Join(root, "state"))
	p := &rwPlaced{g: g, m: m, sd: sd, root: root, app: app, dir: dir, id: made.ID}
	p.release(t)
	writeFile(t, filepath.Join(app, ".git", "MERGE_HEAD"), strings.Repeat("0", 40)+"\n")
	before := len(fakeCalls(d))

	got, found, err := m.Persistent(ctx, app)
	if err != nil || !found {
		t.Fatalf("Persistent over an rw place in an unfinished merge = found %v, %v; want the place", found, err)
	}
	for _, c := range fakeCalls(d)[before:] {
		if strings.Contains(c, "git") {
			t.Errorf("Persistent ran a git command: %q", c)
		}
	}
	if !hasRWNote(got.Place) {
		t.Errorf("the found rw place lacks the not-isolated note: %+v", got.Place.Notes)
	}
	if wholeMade(t, got) != wholeMade(t, made) {
		t.Errorf("the found rw place differs from the Made at Make:\nfound %s\nmade  %s", wholeMade(t, got), wholeMade(t, made))
	}
}

// TestPersistentRefusesAPlaceReturnedBetweenFindAndTake marks the place Returning in
// the window between finding it and taking it. Persistent finds nothing and holds
// nothing, and the place's lock is free again.
func TestPersistentRefusesAPlaceReturnedBetweenFindAndTake(t *testing.T) {
	ctx := context.Background()
	f, _, _ := newSweepFixture(t)
	made, err := f.m.Make(ctx, persistentRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	crashed(t, f, made.ID)
	dir := filepath.Join(f.state, made.ID)
	old := persistentHook
	persistentHook = func(id string) {
		if err := UpdateManifest(filepath.Join(f.state, id), func(mf *Manifest) { mf.Returning = true }); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { persistentHook = old })

	got, found, err := f.m.Persistent(ctx, f.ws)
	if err != nil || found {
		t.Fatalf("Persistent of a place marked Returning = %+v, found %v, %v; want none and no error", got, found, err)
	}
	if f.m.holds(made.ID) {
		t.Error("the maker holds a place it refused")
	}
	lock, err := LockDir(dir)
	if err != nil {
		t.Fatalf("the refused place's lock is not free: %v", err)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
}

// TestPersistentIsLockedForOneHolder finds a place a second process holds: the
// state directory's lock is taken, so Persistent returns ErrLocked and holds nothing.
func TestPersistentIsLockedForOneHolder(t *testing.T) {
	ctx := context.Background()
	f, _, _ := newSweepFixture(t)
	made, err := f.m.Make(ctx, persistentRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	crashed(t, f, made.ID)
	other, err := LockDir(filepath.Join(f.state, made.ID))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Unlock()

	_, found, err := f.m.Persistent(ctx, f.ws)
	if found || !errors.Is(err, ErrLocked) {
		t.Errorf("Persistent of a place another process holds = found %v, %v; want ErrLocked", found, err)
	}
	if f.m.holds(made.ID) {
		t.Error("the maker holds a place another process holds")
	}
}

// TestAnOverlapNamesSweepOnlyForAStoppedPersistentPlace checks that a persistent
// place refusing a Make says Sweep clears it when its container is stopped, and
// does not when it runs.
func TestAnOverlapNamesSweepOnlyForAStoppedPersistentPlace(t *testing.T) {
	ctx := context.Background()
	f, _, sd := newSweepFixture(t)
	made, err := f.m.Make(ctx, persistentRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	mf := mustManifest(t, filepath.Join(f.state, made.ID))
	crashed(t, f, made.ID)
	other := filepath.Join(f.ws, "a")

	_, err = f.m.Make(ctx, makeRequest(other))
	if err == nil || strings.Contains(err.Error(), "Sweep place") || !strings.Contains(err.Error(), "Return or Abandon place") {
		t.Errorf("an overlap with a running persistent place = %v; want Return or Abandon and no Sweep", err)
	}

	sd.setRunning(mf.ContainerName, false)
	_, err = f.m.Make(ctx, makeRequest(other))
	if err == nil || !strings.Contains(err.Error(), "Return, Abandon or Sweep") {
		t.Errorf("an overlap with a stopped persistent place = %v; want Return, Abandon or Sweep", err)
	}
}
