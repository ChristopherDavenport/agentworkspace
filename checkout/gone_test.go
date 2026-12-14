package checkout

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// dockerCalls is the number of docker commands the fake has seen.
func dockerCalls(f *dockerFixture) int {
	f.docker.mu.Lock()
	defer f.docker.mu.Unlock()
	return len(f.docker.calls)
}

// dockerCallsFrom is the docker commands the fake has seen from index n on.
func dockerCallsFrom(f *dockerFixture, n int) []string {
	f.docker.mu.Lock()
	defer f.docker.mu.Unlock()
	return slices.Clone(f.docker.calls[n:])
}

// requireNoExec fails the test when a docker command from index n on runs in the
// place's container, kills its processes, or starts a one-shot container for the
// pack. The one-shot container that empties an overlay directory is cleanup, and
// is allowed.
func requireNoExec(t *testing.T, f *dockerFixture, n int) {
	t.Helper()
	for _, c := range dockerCallsFrom(f, n) {
		if strings.Contains(c, "rm -rf /s/") {
			continue
		}
		if strings.Contains(c, " exec ") || strings.Contains(c, "run --rm") || isKill(c) {
			t.Errorf("a return on a closed or gone container ran %q", c)
		}
	}
}

// lockLanding makes git unable to take the ref lock of the branch a return of place
// id lands on in repository rc, so the landing fails retryably.
func lockLanding(t *testing.T, id string, rc ManifestRepo) string {
	t.Helper()
	lock := filepath.Join(rc.Path, ".git", "refs", "heads", "workspace", id, "main.lock")
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, lock, "")
	return lock
}

// TestACleanupThatFailsAfterCloseIsFinishedWithoutExec makes the overlay removal of
// a return fail after the container is closed. The next return finishes the cleanup
// with no command run in the place's container and no one-shot container.
func TestACleanupThatFailsAfterCloseIsFinishedWithoutExec(t *testing.T) {
	ctx := context.Background()
	f, pd, sd := newSweepFixture(t)
	id, dir := madePlace(t, f)
	mf := mustManifest(t, dir)
	a, b := mf.Repos[0], mf.Repos[1]
	newA, answers := agentWork(t, f, a, b)
	pd.answer = answers
	failVolumeRemoval(f)
	if _, err := f.m.Return(ctx, id); err == nil {
		t.Fatal("first Return: want the cleanup's error")
	}
	if sd.has(mf.ContainerName) {
		t.Fatal("the container is not closed by the first return")
	}

	f.docker.rules = f.docker.rules[1:]
	from := dockerCalls(f)
	if _, err := f.m.Return(ctx, id); err != nil {
		t.Fatalf("second Return: %v", err)
	}
	requireNoExec(t, f, from)
	if head := gitRun(t, f.g, a.Path, "rev-parse", "--verify", "workspace/"+id+"/main"); head != newA {
		t.Errorf("workspace/%s/main = %s, want the agent's commit %s", id, head, newA)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the place's directory is kept after its cleanup finished: %v", err)
	}
	if f.m.holds(id) {
		t.Error("the returned place is still held")
	}
}

// TestAContainerThatDiesAfterItsBundlesAreSavedLandsThem saves a's bundle, then has
// a's landing fail retryably and the container die. The next return lands the saved
// bundle with no command run in the place and no one-shot container.
func TestAContainerThatDiesAfterItsBundlesAreSavedLandsThem(t *testing.T) {
	ctx := context.Background()
	f, pd, sd := newSweepFixture(t)
	id, dir := madePlace(t, f)
	mf := mustManifest(t, dir)
	a, b := mf.Repos[0], mf.Repos[1]
	newA, answers := agentWork(t, f, a, b)
	pd.answer = answers
	lock := lockLanding(t, id, a)
	if _, err := f.m.Return(ctx, id); err == nil || !strings.Contains(err.Error(), "can be returned again") {
		t.Fatalf("first Return = %v, want the retryable landing", err)
	}
	if mf := mustManifest(t, dir); mf.Repos[0].Bundle == "" {
		t.Fatal("the first return saved no bundle of a")
	}

	sd.drop(mf.ContainerName)
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	from := dockerCalls(f)
	if _, err := f.m.Return(ctx, id); err != nil {
		t.Fatalf("second Return: %v", err)
	}
	requireNoExec(t, f, from)
	if head := gitRun(t, f.g, a.Path, "rev-parse", "--verify", "workspace/"+id+"/main"); head != newA {
		t.Errorf("workspace/%s/main = %s, want the agent's commit %s", id, head, newA)
	}
}

// TestAContainerGoneWithAnUnbundledRepoReRunsItsPack has the container gone before
// the return, with a's work not yet packed. The return runs the pack in one-shot
// containers over the place's image, lands the work, and says the container is gone.
func TestAContainerGoneWithAnUnbundledRepoReRunsItsPack(t *testing.T) {
	ctx := context.Background()
	f, pd, sd := newSweepFixture(t)
	id, dir := madePlace(t, f)
	mf := mustManifest(t, dir)
	a, b := mf.Repos[0], mf.Repos[1]
	newA, answers := agentWork(t, f, a, b)
	pd.answer = answers
	sd.drop(mf.ContainerName)

	out, err := f.m.Return(ctx, id)
	if err != nil {
		t.Fatalf("Return: %v", err)
	}
	oneShotRuns(t, f, mf.ImageID, a.Path)
	if len(out.Notes) == 0 || !strings.Contains(out.Notes[0], "is gone") {
		t.Errorf("Notes = %q, want the gone container said", out.Notes)
	}
	if head := gitRun(t, f.g, a.Path, "rev-parse", "--verify", "workspace/"+id+"/main"); head != newA {
		t.Errorf("workspace/%s/main = %s, want the agent's commit %s", id, head, newA)
	}
	if f.m.holds(id) {
		t.Error("the returned place is still held")
	}
}
