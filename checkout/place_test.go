package checkout

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// TestDockerDiscardsListsTheOutsideUpper makes a place over a folder of two
// repositories, which has an outside overlay, and points that overlay's upper
// directory at a temporary one holding a file the folder does not. Discards
// lists that file, and an id the maker does not hold in the right form is
// refused before any path is made from it.
func TestDockerDiscardsListsTheOutsideUpper(t *testing.T) {
	f := newDockerFixture(t)
	ctx := context.Background()
	made, err := f.m.Make(ctx, makeRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	dir := onlyPlace(t, f.state)
	upper := filepath.Join(t.TempDir(), "upper")
	mkdir(t, upper)
	writeFile(t, filepath.Join(upper, "top.txt"), "written outside\n")
	if err := UpdateManifest(dir, func(mf *Manifest) { mf.OutsideUpper = upper }); err != nil {
		t.Fatal(err)
	}

	dl, err := f.m.Discards(ctx, made.ID)
	if err != nil {
		t.Fatalf("Discards: %v", err)
	}
	if dl.Total != 1 || len(dl.Items) != 1 || dl.Items[0].Path != "top.txt" || dl.Items[0].Kind != "file" {
		t.Errorf("Discards = %+v, want the one file top.txt", dl)
	}
	if _, err := f.m.Discards(ctx, "../x"); err == nil {
		t.Error("Discards of a place id that is not twelve hex digits did not fail")
	}
}

// TestDockerDiscardsOfAPlaceWithNoOutsideOverlay has nothing to list when the
// place's manifest names no outside upper, as for a Location that is one
// repository.
func TestDockerDiscardsOfAPlaceWithNoOutsideOverlay(t *testing.T) {
	f := newDockerFixture(t)
	made, err := f.m.Make(context.Background(), makeRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	dir := onlyPlace(t, f.state)
	if err := UpdateManifest(dir, func(mf *Manifest) { mf.OutsideUpper = "" }); err != nil {
		t.Fatal(err)
	}

	dl, err := f.m.Discards(context.Background(), made.ID)
	if err != nil {
		t.Fatalf("Discards: %v", err)
	}
	if dl.Total != 0 || len(dl.Items) != 0 || dl.Bytes != 0 {
		t.Errorf("Discards = %+v, want nothing", dl)
	}
}

// TestDockerFetchRefuses checks the refusals of Fetch: a request that does not
// Check; an ecosystem the place was not made with; and a place whose manifest
// says it is being returned or packed again, abandoning, abandoned or ended, or
// is not made, each of which
// refuses the fetch before anything runs in the place.
func TestDockerFetchRefuses(t *testing.T) {
	f := fetchFixture(t, nil, "go")
	ctx := context.Background()
	made, err := f.m.Make(ctx, makeRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	dir := onlyPlace(t, f.state)
	if _, err := f.m.Fetch(ctx, made.ID, agentworkspace.FetchRequest{}); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("Fetch of an empty request = %v, want it refused", err)
	}
	if _, err := f.m.Fetch(ctx, made.ID, agentworkspace.FetchRequest{Ecosystem: "go", Dir: "a"}); err == nil || !strings.Contains(err.Error(), "not made with ecosystem") {
		t.Errorf("Fetch of an ecosystem the place was not made with = %v, want it refused", err)
	}
	for _, tc := range []struct {
		name string
		set  func(*Manifest)
		want string
	}{
		{"returning", func(mf *Manifest) { mf.Returning = true }, "place " + made.ID + " is being returned"},
		{"abandoned", func(mf *Manifest) { mf.Abandoned, mf.Ended = true, true }, "place " + made.ID + " is abandoned"},
		{"ended", func(mf *Manifest) { mf.Ended = true }, "place " + made.ID + " has ended"},
		{"not made", func(mf *Manifest) { mf.Made = false }, "place " + made.ID + " is not made"},
		{"packed again", func(mf *Manifest) { mf.Rerun = true }, "place " + made.ID + " is being returned"},
		{"abandoning", func(mf *Manifest) { mf.Abandoning = true }, "place " + made.ID + " is abandoned"},
	} {
		if err := UpdateManifest(dir, tc.set); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.Fetch(ctx, made.ID, agentworkspace.FetchRequest{Ecosystem: "go", Dir: "a"}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Fetch of a place %s = %v, want it refused with %q", tc.name, err, tc.want)
		}
		if err := UpdateManifest(dir, func(mf *Manifest) {
			mf.Returning, mf.Rerun, mf.Abandoning, mf.Abandoned, mf.Ended, mf.Made = false, false, false, false, false, true
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// TestDockerStatusReadsEachRepository has the place's status script answer for
// a and b: a's line gives its head, branch, dirty count and ahead count, and b
// has failed. Status names each repository relative to the Location, asks the
// script for a's start head, and gives b zero values.
func TestDockerStatusReadsEachRepository(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	id := filepath.Base(dir)
	oid := strings.Repeat("2", 40)
	var call string
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		if strings.Contains(joined, StatusScript) {
			call = joined
			return 0, "status " + oid + " main 2 1 " + a.Path + "\nfailed " + b.Path + "\n", true
		}
		return 0, "", false
	}

	st, err := f.m.Status(context.Background(), id)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	want := []agentworkspace.RepoStatus{
		{Path: "a", Head: oid, Branch: "main", Dirty: 2, Ahead: 1},
		{Path: "b"},
	}
	if !slices.Equal(st.Repos, want) {
		t.Errorf("Status repos = %+v, want %+v", st.Repos, want)
	}
	if !strings.Contains(call, " "+a.Path+" 1 "+a.StartHead) || !strings.Contains(call, " "+b.Path+" 1 "+b.StartHead) {
		t.Errorf("the status script's arguments do not carry each repository's start: %s", call)
	}
}

// TestAbandonKeepsABundleAndPinsAndRemovesACleanRepo packs a place in which a
// has moved and b has not, then abandons it. a keeps its bundle and its pins
// and loses its clone, since its commit did not fail. b has nothing to keep, so
// its clone and its pins go. The container is closed, the place is no longer
// held, and the state directory stays with a manifest marked abandoned.
func TestAbandonKeepsABundleAndPinsAndRemovesACleanRepo(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	id := filepath.Base(dir)
	answerScripts(t, pd, a, b, "BUNDLE OF A", nil, b.StartHead)

	out, err := f.m.Abandon(context.Background(), id)
	if err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	if len(out.Repos) != 2 {
		t.Fatalf("Abandon repos = %+v, want two", out.Repos)
	}
	bundle := filepath.Join(dir, bundlesDir, filepath.Base(a.Clone)+".bundle")
	ra, rb := out.Repos[0], out.Repos[1]
	if ra.Path != "a" || ra.Bundle != bundle || ra.Clone != "" || ra.Err != "abandoned" || ra.Retryable {
		t.Errorf("a = %+v, want its bundle kept, no clone kept, abandoned and not retryable", ra)
	}
	if rb.Path != "b" || rb.Bundle != "" || rb.Clone != "" || rb.Err != "abandoned" {
		t.Errorf("b = %+v, want nothing kept and abandoned", rb)
	}
	if data, err := os.ReadFile(bundle); err != nil || string(data) != "BUNDLE OF A" {
		t.Errorf("a's bundle file = %q, %v; want the bytes the script wrote", data, err)
	}
	for _, c := range []string{a.Clone, b.Clone} {
		if _, err := os.Stat(c); !os.IsNotExist(err) {
			t.Errorf("the clone %s is kept: %v", c, err)
		}
	}
	if pins := gitRun(t, f.g, a.Path, "for-each-ref", "refs/workspace-pin/"+id+"/"); pins == "" {
		t.Errorf("a's pins are gone; the kept bundle needs them")
	}
	if pins := gitRun(t, f.g, b.Path, "for-each-ref", "refs/workspace-pin/"+id+"/"); pins != "" {
		t.Errorf("b's pins are left: %s", pins)
	}
	if n := len(f.docker.find("rm -f -v")); n != 1 {
		t.Errorf("container closes = %d, want one", n)
	}
	if f.m.live[id] != nil {
		t.Error("the abandoned place is still held")
	}
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatalf("the kept state directory has no readable manifest: %v", err)
	}
	if !got.Abandoned {
		t.Error("the kept manifest is not marked abandoned")
	}
}

// TestAbandonGoesOnPastAFailedPack has the kill fail, and the pack in the fresh
// containers that replace it fail too, so the place cannot be packed. Abandon notes
// that, still ends the place, and keeps both clones and their pins, since nothing
// was saved or committed.
func TestAbandonGoesOnPastAFailedPack(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	id := filepath.Base(dir)
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		if isKill(joined) {
			return killIncomplete, "checkout: processes remain after 100 passes: 77\n", true
		}
		// A fresh container's pack fails; its volume wipe does not.
		if strings.Contains(joined, "run --rm") && !strings.Contains(joined, "rm -rf /s/") {
			return 1, "checkout: the pack failed in a fresh container\n", true
		}
		return 0, "", false
	}

	out, err := f.m.Abandon(context.Background(), id)
	if err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	if !strings.Contains(strings.Join(out.Notes, "\n"), "could not be packed") {
		t.Errorf("notes = %q, want the failed pack noted", out.Notes)
	}
	for i, r := range []ManifestRepo{a, b} {
		rr := out.Repos[i]
		if rr.Clone != r.Clone || rr.Bundle != "" || rr.Err != "abandoned" {
			t.Errorf("%s = %+v, want its clone kept and abandoned", r.Path, rr)
		}
		if _, err := os.Stat(r.Clone); err != nil {
			t.Errorf("the clone of %s is gone: %v", r.Path, err)
		}
		if pins := gitRun(t, f.g, r.Path, "for-each-ref", "refs/workspace-pin/"+id+"/"); pins == "" {
			t.Errorf("the pins of %s are gone while its clone is kept", r.Path)
		}
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("the state directory is gone while clones are kept: %v", err)
	}
	if got, err := ReadManifest(dir); err != nil || !got.Abandoned {
		t.Errorf("manifest abandoned = %v, %v; want it marked", got.Abandoned, err)
	}
}

// TestAbandonKeepsOverlaysAsReturnDoes has a's bundle pass MaxBundle, so a is
// refused for good with no bundle, and its overlay holds the work. Abandon keeps
// the overlays and notes why, removes no overlay volume, and keeps a's clone, as
// Return does in the same case.
func TestAbandonKeepsOverlaysAsReturnDoes(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	id := filepath.Base(dir)
	f.m.o.MaxBundle = 4
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			return 0, "committed " + a.Path + "\nclean " + b.Path + "\n", true
		case isRefs(a.Path)(joined):
			return 0, strings.Repeat("1", 40) + " refs/heads/main\n", true
		case isRefs(b.Path)(joined):
			return 0, b.StartHead + " refs/heads/main\n", true
		case isBeyond(joined):
			return 0, "1 refs/heads/main\n", true
		case isBundle(a.Path)(joined):
			return 0, "0123456789", true
		}
		return 0, "", false
	}
	overlay := filepath.Join(dir, overlaysDir, "upper")
	if err := os.MkdirAll(overlay, 0o700); err != nil {
		t.Fatal(err)
	}
	if len(f.docker.volumesLeft()) == 0 {
		t.Fatal("the fixture made no overlay volume, so the check on volume rm means nothing")
	}

	out, err := f.m.Abandon(context.Background(), id)
	if err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	if !slices.ContainsFunc(out.Notes, func(n string) bool { return strings.Contains(n, "overlays") && strings.Contains(n, "kept") }) {
		t.Errorf("notes = %q, want a line saying the overlays were kept", out.Notes)
	}
	if _, err := os.Stat(overlay); err != nil {
		t.Errorf("the overlays are gone although a's work is in no bundle: %v", err)
	}
	requireCalls(t, f.docker, "volume rm", false)
	if _, err := os.Stat(a.Clone); err != nil {
		t.Errorf("a's clone is gone although its pack failed: %v", err)
	}
}

// overlapDocker is a container.Docker that counts the commands in flight and
// keeps the most it saw at once. Each command sleeps a moment, so two calls that
// ran at once would be seen together.
type overlapDocker struct {
	inner container.Docker
	mu    sync.Mutex
	now   int
	most  int
}

// Run counts the command in flight while the inner docker runs it.
func (o *overlapDocker) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	o.mu.Lock()
	o.now++
	o.most = max(o.most, o.now)
	o.mu.Unlock()
	defer func() {
		o.mu.Lock()
		o.now--
		o.mu.Unlock()
	}()
	time.Sleep(time.Millisecond)
	return o.inner.Run(ctx, args, stdin, stdout, stderr)
}

// TestTakeTurnCancelledWaitReturnsCtxErr holds a place's turn, then waits for it
// with a cancelled context: the wait ends at once with the context's error, and
// the waiter leaves no turn behind, so the holder's release empties the place.
func TestTakeTurnCancelledWaitReturnsCtxErr(t *testing.T) {
	m := &DockerMaker{}
	release, err := m.takeTurn(context.Background(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() {
		_, err := m.takeTurn(ctx, "abc")
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("a cancelled wait: err = %v; want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a cancelled wait for a turn blocked")
	}
	release()
	m.mu.Lock()
	left := len(m.turns)
	m.mu.Unlock()
	if left != 0 {
		t.Errorf("%d turns are left after the holder released and the waiter cancelled; want 0", left)
	}
}

// TestTwoCallsOnOnePlaceTakeTurns runs Return and Abandon on one place at once.
// Each call takes the place's turn, so no command of one is in flight while the
// other's is. Whichever call goes second finds the place ended and fails, as a
// call on a finished place does.
func TestTwoCallsOnOnePlaceTakeTurns(t *testing.T) {
	f := newDockerFixture(t)
	pd := &packDocker{fakeDocker: f.docker}
	od := &overlapDocker{inner: pd}
	f.m.o.Docker = od
	made, err := f.m.Make(context.Background(), makeRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	dir := onlyPlace(t, f.state)
	mf, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	a, b := mf.Repos[0], mf.Repos[1]
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			return 0, "clean " + a.Path + "\nclean " + b.Path + "\n", true
		case isRefs(a.Path)(joined):
			return 0, a.StartHead + " refs/heads/main\n", true
		case isRefs(b.Path)(joined):
			return 0, b.StartHead + " refs/heads/main\n", true
		case isBeyond(joined):
			return 0, "0 refs/heads/main\n", true
		}
		return 0, "", false
	}

	ctx := context.Background()
	var wg sync.WaitGroup
	start := make(chan struct{})
	var retErr, abErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, retErr = f.m.Return(ctx, made.ID)
	}()
	go func() {
		defer wg.Done()
		<-start
		_, abErr = f.m.Abandon(ctx, made.ID)
	}()
	close(start)
	wg.Wait()

	od.mu.Lock()
	most := od.most
	od.mu.Unlock()
	if most > 1 {
		t.Errorf("%d commands were in flight at once; two calls on one place must take turns", most)
	}
	if retErr != nil && abErr != nil {
		t.Errorf("both calls failed: Return: %v; Abandon: %v", retErr, abErr)
	}
}

// TestASweepKeepsTheRecordOfPinsItCannotReach: a repository on a disk that is not
// mounted is away, not gone, so its pins are removed by a sweep that finds it.
func TestASweepKeepsTheRecordOfPinsItCannotReach(t *testing.T) {
	for _, tc := range []struct {
		name string
		away func(t *testing.T, repo string)
	}{
		{name: "a bare mountpoint", away: func(t *testing.T, repo string) { mkdir(t, repo) }},
		{name: "no path", away: func(*testing.T, string) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, pd, dir, _, mf := packFixture(t)
			a, b := mf.Repos[0], mf.Repos[1]
			id := filepath.Base(dir)
			answerScripts(t, pd, a, b, "BUNDLE OF A", nil, b.StartHead)
			if _, err := f.m.Abandon(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			unmounted := a.Path + ".unmounted"
			if err := os.Rename(a.Path, unmounted); err != nil {
				t.Fatal(err)
			}
			tc.away(t, a.Path)
			if _, err := f.m.Sweep(t.Context()); err != nil {
				t.Fatal(err)
			}
			record := filepath.Join(filepath.Dir(dir), pinsDir, id+".json")
			if _, err := os.Lstat(record); err != nil {
				t.Fatalf("the record went while the repository was away: %v", err)
			}
			if err := os.RemoveAll(a.Path); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(unmounted, a.Path); err != nil {
				t.Fatal(err)
			}
			if _, err := f.m.Sweep(t.Context()); err != nil {
				t.Fatal(err)
			}
			if left := gitRun(t, f.g, a.Path, "for-each-ref", "refs/workspace-pin/"+id+"/"); left != "" {
				t.Errorf("pins left once the repository is back: %s", left)
			}
			if _, err := os.Lstat(record); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the record is left: %v", err)
			}
		})
	}
}

// TestASweepRefusesAPinRecordOfAnotherPlace: a record that names another place than
// its file does would remove the pins of one that is still there.
func TestASweepRefusesAPinRecordOfAnotherPlace(t *testing.T) {
	f, _, dir, _, mf := packFixture(t)
	id, state := filepath.Base(dir), filepath.Dir(dir)
	if err := notePins(dir, mf); err != nil {
		t.Fatal(err)
	}
	forged := filepath.Join(state, pinsDir, "0123456789ab.json")
	if err := os.Rename(filepath.Join(state, pinsDir, id+".json"), forged); err != nil {
		t.Fatal(err)
	}
	if err := sweepPins(t.Context(), f.g, state); err == nil || !strings.Contains(err.Error(), forged) {
		t.Errorf("sweepPins = %v, want an error naming %s", err, forged)
	}
	if gitRun(t, f.g, mf.Repos[0].Path, "for-each-ref", "refs/workspace-pin/"+id+"/") == "" {
		t.Error("the pins of the place the record names are gone")
	}
}

// TestASweepRemovesThePinsOfAKeptPlaceThatIsGone: the pins of a kept bundle stay
// through any sweep while its directory is there, and go with the sweep after the
// person removes it. A place kept by a maker that noted no pins is noted by a sweep.
func TestASweepRemovesThePinsOfAKeptPlaceThatIsGone(t *testing.T) {
	for _, noted := range []bool{true, false} {
		t.Run(fmt.Sprintf("noted=%v", noted), func(t *testing.T) {
			f, pd, dir, _, mf := packFixture(t)
			a, b := mf.Repos[0], mf.Repos[1]
			id := filepath.Base(dir)
			answerScripts(t, pd, a, b, "BUNDLE OF A", nil, b.StartHead)
			if _, err := f.m.Abandon(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			record := filepath.Join(filepath.Dir(dir), pinsDir, id+".json")
			if !noted {
				if err := os.Remove(record); err != nil {
					t.Fatal(err)
				}
			}
			pins := func() string { return gitRun(t, f.g, a.Path, "for-each-ref", "refs/workspace-pin/"+id+"/") }
			if _, err := f.m.Sweep(t.Context()); err != nil {
				t.Fatal(err)
			}
			if pins() == "" {
				t.Fatal("the pins are gone while the bundle is kept")
			}
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			if _, err := f.m.Sweep(t.Context()); err != nil {
				t.Fatal(err)
			}
			if left := pins(); left != "" {
				t.Errorf("pins left after the directory went: %s", left)
			}
			if _, err := os.Lstat(record); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the record is left: %v", err)
			}
		})
	}
}
