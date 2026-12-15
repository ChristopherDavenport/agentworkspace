package checkout

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestUnpinOfARepositoryThatIsGoneCountsAsUnpinned has a repository whose path
// does not exist, and one that is a plain directory and not a git repository: Unpin
// finds no pins to delete in either, and returns no error.
func TestUnpinOfARepositoryThatIsGoneCountsAsUnpinned(t *testing.T) {
	g := testGit(t)
	dir := t.TempDir()
	plain := filepath.Join(dir, "plain")
	mkdir(t, plain)
	cases := map[string]string{
		"a path that does not exist":           filepath.Join(dir, "gone"),
		"a directory that is not a repository": plain,
	}
	for name, repo := range cases {
		if err := Unpin(context.Background(), g, repo, "0123456789ab"); err != nil {
			t.Errorf("Unpin of %s: %v; want it counted as unpinned", name, err)
		}
	}
}

// TestAnUnfinishedMakeWhoseRepositoryWasDeletedIsRemoved has a Make that did not
// finish, over a place whose repository the person has deleted since. The sweep
// unmakes it: its pins are no longer to be found, so they do not stop the removal.
func TestAnUnfinishedMakeWhoseRepositoryWasDeletedIsRemoved(t *testing.T) {
	ctx := context.Background()
	f, _, sd := newSweepFixture(t)
	id, dir := madePlace(t, f)
	mf := mustManifest(t, dir)
	crashed(t, f, id)
	if err := UpdateManifest(dir, func(d *Manifest) { d.Made = false }); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(mf.Repos[0].Path); err != nil {
		t.Fatal(err)
	}

	out, err := f.m.Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(out) != 1 || out[0].ID != id || out[0].Action != sweepUnmade {
		t.Fatalf("Sweep = %+v, want the place unmade", out)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the unmade place's directory is kept: %v", err)
	}
	if sd.has(mf.ContainerName) {
		t.Error("the unmade place's container is kept")
	}
}
