package checkout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
)

// TestRWMakesRaceForOneTree: two rw Makes over one tree start together, each on
// its own maker over the same state directory, as two processes would. Exactly
// one makes the place. The other is refused with the overlap error that names the
// place made, because the state lock keeps both from passing the overlap check.
func TestRWMakesRaceForOneTree(t *testing.T) {
	g := testGit(t)
	root := t.TempDir()
	app, _ := rwFixtureRepo(t, g, root)
	app = resolved(t, app)
	d := newFakeDocker()
	sd := newSweepDocker(&packDocker{fakeDocker: d})
	var makers [2]*DockerMaker
	for i := range makers {
		makers[i] = makerIn(t, g, root, d)
		makers[i].o.Docker = sd
	}
	req := makeRequest(app)
	req.Mode = agentworkspace.ModeRW

	var (
		made [2]agentworkspace.Made
		errs [2]error
		wg   sync.WaitGroup
	)
	start := make(chan struct{})
	for i := range makers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			made[i], errs[i] = makers[i].Make(context.Background(), req)
		}()
	}
	close(start)
	wg.Wait()

	winner, loser := 0, 1
	switch {
	case errs[0] == nil && errs[1] != nil:
	case errs[1] == nil && errs[0] != nil:
		winner, loser = 1, 0
	default:
		t.Fatalf("the two Makes = %v and %v, want exactly one to succeed", errs[0], errs[1])
	}
	id := made[winner].ID
	want := fmt.Sprintf("checkout: %s overlaps rw place %s at %s; one rw place per tree; Return, Abandon or Sweep place %s to clear it", strconv.Quote(app), id, strconv.Quote(app), id)
	requireOverlap(t, errs[loser], want)
	if dir := onlyPlace(t, filepath.Join(root, "state")); filepath.Base(dir) != id {
		t.Errorf("the state directory's place is %s, want the one Make made, %s", filepath.Base(dir), id)
	}
}

// TestMakeWaitsForTheStateLockUntilItsContextEnds: a Make that cannot take the
// state directory's lock waits for it. When its context ends first it returns
// that context's error and makes nothing, and once the lock is free a Make goes
// on. Clone and rw mode both take the lock before anything is made.
func TestMakeWaitsForTheStateLockUntilItsContextEnds(t *testing.T) {
	for _, mode := range []agentworkspace.MakeMode{agentworkspace.ModeClone, agentworkspace.ModeRW} {
		t.Run(string(mode), func(t *testing.T) {
			m, app, _, state := overlapMaker(t)
			mkdir(t, state)
			held, err := lockState(state)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()
			req := makeRequest(app)
			req.Mode = mode
			if _, err := m.Make(ctx, req); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Make under a held state lock = %v, want the context's deadline", err)
			}
			if ents, _ := os.ReadDir(state); len(ents) != 0 {
				t.Errorf("the state directory holds %d entries after the refused wait, want none", len(ents))
			}
			if err := held.Unlock(); err != nil {
				t.Fatal(err)
			}
			if _, err := m.Make(context.Background(), req); err != nil {
				t.Fatalf("Make after the lock is free = %v", err)
			}
		})
	}
}
