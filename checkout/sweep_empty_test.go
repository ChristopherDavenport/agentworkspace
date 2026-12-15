package checkout

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestSweepRemovesAPlaceDirectoryThatNeverGotItsManifest is a state directory
// whose Make stopped between its Mkdir and its manifest: it holds the lock and
// nothing else, so the sweep removes it and reports it unmade.
func TestSweepRemovesAPlaceDirectoryThatNeverGotItsManifest(t *testing.T) {
	ctx := context.Background()
	f := newDockerFixture(t)
	dir := filepath.Join(f.state, "0123456789ab")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := LockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	out, err := f.m.Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(out) != 1 || out[0].ID != "0123456789ab" || out[0].Action != sweepUnmade {
		t.Fatalf("Sweep = %+v, want the place unmade", out)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the place's directory is kept: %v", err)
	}
}

// TestSweepKeepsAPlaceDirectoryWithoutAManifestThatHoldsOtherFiles: a directory
// with no manifest that holds a file other than its lock is not one Make left
// empty, so the sweep leaves it and reports it failed.
func TestSweepKeepsAPlaceDirectoryWithoutAManifestThatHoldsOtherFiles(t *testing.T) {
	ctx := context.Background()
	f := newDockerFixture(t)
	dir := filepath.Join(f.state, "0123456789ab")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "manifest-1.tmp"), "{")
	out, err := f.m.Sweep(ctx)
	if err == nil {
		t.Error("Sweep's failed place is not in its error")
	}
	if len(out) != 1 || out[0].Action != sweepFailed {
		t.Fatalf("Sweep = %+v, want the place failed", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "manifest-1.tmp")); err != nil {
		t.Errorf("the place's file was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, lockName)); err != nil {
		t.Errorf("the place's lock was removed: %v", err)
	}
}
