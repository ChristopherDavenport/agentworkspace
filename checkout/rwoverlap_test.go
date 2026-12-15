package checkout

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// overlapMaker is a maker over the fixture app, on a fake docker that keeps its
// containers the way Sweep's tests do, with no place made yet. It returns the
// app's and the deeper directory's paths as Make resolves them, and the state
// directory.
func overlapMaker(t *testing.T) (m *DockerMaker, app, deep, state string) {
	t.Helper()
	g := testGit(t)
	root := t.TempDir()
	app, deep = rwFixtureRepo(t, g, root)
	d := newFakeDocker()
	m = makerIn(t, g, root, d)
	m.o.Docker = newSweepDocker(&packDocker{fakeDocker: d})
	app, deep = resolved(t, app), resolved(t, deep)
	return m, app, deep, filepath.Join(root, "state")
}

// resolved is p with its symbolic links resolved, as Make names a location.
func resolved(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestRWOverlappingPlacesAreRefused: one rw place per tree. A second rw place over
// the same tree, an rw place inside a clone-mode place, and a clone-mode place over
// a live rw place are refused before anything is made. A clone-mode place over an
// ended rw place's tree is allowed.
func TestRWOverlappingPlacesAreRefused(t *testing.T) {
	ctx := context.Background()
	rwReq := func(loc string) agentworkspace.MakeRequest {
		req := makeRequest(loc)
		req.Mode = agentworkspace.ModeRW
		return req
	}
	t.Run("a second rw place over the same tree", func(t *testing.T) {
		m, app, _, state := overlapMaker(t)
		made, err := m.Make(ctx, rwReq(app))
		if err != nil {
			t.Fatal(err)
		}
		_, err = m.Make(ctx, rwReq(app))
		want := fmt.Sprintf("checkout: %s overlaps rw place %s at %s; one rw place per tree; Return, Abandon or Sweep place %s to clear it", strconv.Quote(app), made.ID, strconv.Quote(app), made.ID)
		requireOverlap(t, err, want)
		if ents, err := os.ReadDir(state); err != nil || len(ents) != 1 {
			t.Errorf("the refused Make left %d entries in the state directory (%v), want the first place alone", len(ents), err)
		}
	})
	t.Run("an rw place inside a clone-mode place", func(t *testing.T) {
		m, app, deep, _ := overlapMaker(t)
		made, err := m.Make(ctx, makeRequest(app))
		if err != nil {
			t.Fatal(err)
		}
		_, err = m.Make(ctx, rwReq(deep))
		want := fmt.Sprintf("checkout: %s overlaps place %s at %s; an rw place takes its tree alone; Return, Abandon or Sweep place %s to clear it", strconv.Quote(deep), made.ID, strconv.Quote(app), made.ID)
		requireOverlap(t, err, want)
	})
	t.Run("a clone-mode place over a live rw place", func(t *testing.T) {
		m, app, _, _ := overlapMaker(t)
		made, err := m.Make(ctx, rwReq(app))
		if err != nil {
			t.Fatal(err)
		}
		_, err = m.Make(ctx, makeRequest(app))
		want := fmt.Sprintf("checkout: %s overlaps rw place %s at %s; one rw place per tree; Return, Abandon or Sweep place %s to clear it", strconv.Quote(app), made.ID, strconv.Quote(app), made.ID)
		requireOverlap(t, err, want)
	})
	t.Run("a clone-mode place over an ended rw place is allowed", func(t *testing.T) {
		m, app, _, state := overlapMaker(t)
		if _, err := m.Make(ctx, rwReq(app)); err != nil {
			t.Fatal(err)
		}
		dir := onlyPlace(t, state)
		if err := UpdateManifest(dir, func(d *Manifest) { d.Ended = true }); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Make(ctx, makeRequest(app)); err != nil {
			t.Fatalf("Make over an ended rw place's tree = %v, want it allowed", err)
		}
	})
}

// requireOverlap checks that err is the overlap refusal want.
func requireOverlap(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || err.Error() != want {
		t.Fatalf("Make = %v, want the refusal %q", err, want)
	}
}
