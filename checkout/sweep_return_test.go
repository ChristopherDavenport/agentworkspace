package checkout

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
)

// TestAReturnThatFailsInSweepIsFailedAndTriedAgain has the commit script of a
// running place fail retryably (exit 3). The sweep reports the place failed with
// the error, keeps the place's state, and holds it. A sweep after the process
// went away tries the return again, and it lands.
func TestAReturnThatFailsInSweepIsFailedAndTriedAgain(t *testing.T) {
	ctx := context.Background()
	f, pd, sd := newSweepFixture(t)
	id, dir := madePlace(t, f)
	mf := mustManifest(t, dir)
	a, b := mf.Repos[0], mf.Repos[1]

	// The agent commits in a's clone, so the second return has work to land.
	hostAlternates(t, a)
	gitRun(t, f.g, a.Clone, "config", "commit.gpgsign", "false")
	commit(t, f.g, a.Clone, "agent.txt", "the agent's work\n")
	newA := gitRun(t, f.g, a.Clone, "rev-parse", "HEAD")
	bundleBytes, err := os.ReadFile(bundleOf(t, f.g, a, "refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	answers := packAnswers(a, b, newA, string(bundleBytes))
	pd.answer = func(joined string, stdin io.Reader) (int, string, bool) {
		if isCommit(joined) {
			return 3, "", true
		}
		return answers(joined, stdin)
	}
	crashed(t, f, id)

	out, err := f.m.Sweep(ctx)
	if err == nil || !strings.Contains(err.Error(), "exited 3") {
		t.Fatalf("Sweep error = %v, want the commit's failure", err)
	}
	if len(out) != 1 || out[0].ID != id || out[0].Action != sweepFailed || !strings.Contains(out[0].Err, "exited 3") {
		t.Fatalf("Sweep = %+v, want the place failed with the commit's error", out)
	}
	if !f.m.holds(id) {
		t.Error("the place whose return failed is not held by the maker")
	}
	if !sd.has(placePrefix + id) {
		t.Error("the container of the place whose return failed is gone")
	}
	if mf := mustManifest(t, dir); !mf.Returning {
		t.Error("the manifest does not say the return began")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("the place's directory: %v", err)
	}

	// The process went away; the next one sweeps again, and the commit runs.
	crashed(t, f, id)
	pd.answer = answers
	out, err = f.m.Sweep(ctx)
	if err != nil {
		t.Fatalf("the second Sweep: %v", err)
	}
	if len(out) != 1 || out[0].Action != sweepReturned {
		t.Fatalf("the second Sweep = %+v, want the place returned", out)
	}
	if head := gitRun(t, f.g, a.Path, "rev-parse", "--verify", "workspace/"+id+"/main"); head != newA {
		t.Errorf("workspace/%s/main = %s, want the agent's commit %s", id, head, newA)
	}
}
