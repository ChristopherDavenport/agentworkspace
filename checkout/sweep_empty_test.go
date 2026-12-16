package checkout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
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

// TestSweepLeavesAPlaceWhoseMakeIsUnderWay: a Make holds the state directory's
// lock from before it makes a place's directory until the manifest is written.
// While it does, a sweep takes no lock in that directory and removes nothing.
func TestSweepLeavesAPlaceWhoseMakeIsUnderWay(t *testing.T) {
	f := newDockerFixture(t)
	if err := os.MkdirAll(f.state, 0o700); err != nil {
		t.Fatal(err)
	}
	stateLock, err := LockDir(f.state)
	if err != nil {
		t.Fatal(err)
	}
	defer stateLock.Unlock()
	dir := filepath.Join(f.state, "0123456789ab")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := f.m.Sweep(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Sweep = %v, want it to wait until its context ends", err)
	}
	if len(out) != 1 || out[0].Action != sweepFailed {
		t.Errorf("Sweep = %+v, want the place failed", out)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("the new place's directory holds %v, %v; want it there and untouched", entries, err)
	}
}

// TestSweepWaitsForAMakeUnderWay: the Make of the test above goes on while a
// sweep waits. It takes its place's lock and writes the manifest, or fails and
// removes the directory; the sweep then finds the place busy, or gone.
func TestSweepWaitsForAMakeUnderWay(t *testing.T) {
	const id = "0123456789ab"
	for _, tc := range []struct {
		name  string
		goOn  func(t *testing.T, dir string)
		want  []string // the listed actions
		there bool
	}{
		{"it writes the manifest", func(t *testing.T, dir string) {
			lock, err := LockDir(dir)
			if err != nil {
				t.Fatalf("the Make cannot lock its place: %v", err)
			}
			t.Cleanup(func() { lock.Unlock() })
			if err := WriteManifest(dir, Manifest{ID: id}); err != nil {
				t.Fatal(err)
			}
		}, []string{sweepBusy}, true},
		{"it fails", func(t *testing.T, dir string) {
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
		}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			f := newDockerFixture(t)
			if err := os.MkdirAll(f.state, 0o700); err != nil {
				t.Fatal(err)
			}
			stateLock, err := LockDir(f.state)
			if err != nil {
				t.Fatal(err)
			}
			defer stateLock.Unlock()
			dir := filepath.Join(f.state, id)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			type result struct {
				out []agentworkspace.Swept
				err error
			}
			done := make(chan result, 1)
			go func() {
				out, err := f.m.Sweep(ctx)
				done <- result{out, err}
			}()
			select {
			case r := <-done:
				t.Fatalf("Sweep = %+v, %v while the Make held the state directory", r.out, r.err)
			case <-time.After(100 * time.Millisecond):
			}
			tc.goOn(t, dir)
			if err := stateLock.Unlock(); err != nil {
				t.Fatal(err)
			}
			r := <-done
			var got []string
			for _, s := range r.out {
				got = append(got, s.Action)
			}
			if r.err != nil || !slices.Equal(got, tc.want) {
				t.Errorf("Sweep = %q, %v; want %q", got, r.err, tc.want)
			}
			if _, err := os.Stat(dir); (err == nil) != tc.there {
				t.Errorf("the place's directory: %v, want it there = %v", err, tc.there)
			}
		})
	}
}
