package checkout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// failVolumeRemoval makes every overlay volume removal of the fixture's docker fail.
func failVolumeRemoval(f *dockerFixture) {
	f.docker.rules = append([]fakeRule{{has: "volume rm -f", err: errors.New("docker cannot remove the volume")}}, f.docker.rules...)
}

// TestAPlaceEndsOnlyWhenItsCleanupDid has a return's overlay removal fail, with
// nothing kept and with a refused repository's bundle kept. The state directory
// and its manifest stay, unmarked as ended, and the maker holds the place. A
// return that runs again, with the docker fixed, finishes the cleanup: the
// directory goes when nothing was kept, and is marked ended when work was kept.
func TestAPlaceEndsOnlyWhenItsCleanupDid(t *testing.T) {
	cases := []struct {
		name    string
		refused bool // the pack's bundle is not a bundle, so the landing refuses it
	}{
		{name: "nothing kept"},
		{name: "work kept", refused: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f, pd, dir, _, mf := packFixture(t)
			id := filepath.Base(dir)
			a, b := mf.Repos[0], mf.Repos[1]
			newA, answers := agentWork(t, f, a, b)
			pd.answer = answers
			if tc.refused {
				pd.answer = packAnswers(a, b, newA, "not a bundle")
			}
			failVolumeRemoval(f)

			if _, err := f.m.Return(ctx, id); err == nil {
				t.Fatal("Return: want the cleanup's error")
			}
			if _, err := os.Stat(dir); err != nil {
				t.Fatalf("the place's directory is gone after its cleanup failed: %v", err)
			}
			if mustManifest(t, dir).Ended {
				t.Error("the place is marked ended with its cleanup failed")
			}
			if !f.m.holds(id) {
				t.Error("the place is not held after its cleanup failed")
			}

			// The docker is fixed, and the return runs again.
			f.docker.rules = f.docker.rules[1:]
			if _, err := f.m.Return(ctx, id); err != nil {
				t.Fatalf("second Return: %v", err)
			}
			if f.m.holds(id) {
				t.Error("the place is still held after its cleanup finished")
			}
			if tc.refused {
				if mf := mustManifest(t, dir); !mf.Ended {
					t.Error("the place with work kept is not marked ended")
				}
				return
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Errorf("the place's directory is kept after its cleanup finished: %v", err)
			}
		})
	}
}
