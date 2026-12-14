package checkout

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// TestFetchDiffsAreOfTheBytesItWrote: between the bring-back and the diffs, the
// place replaces the brought file in the clone with a FIFO. The fetch's diff is
// of the bytes the bring-back wrote, so the fetch returns promptly with that diff
// and does not open the FIFO, which would block until a writer came.
func TestFetchDiffsAreOfTheBytesItWrote(t *testing.T) {
	if out, err := exec.Command("mkfifo", filepath.Join(t.TempDir(), "probe")).CombinedOutput(); err != nil {
		t.Skipf("mkfifo refuses a FIFO here: %v: %s", err, out)
	}
	runner := fetch.RunnerFunc(func(ctx context.Context, job fetch.Job) (fetch.Result, error) {
		writeFile(t, filepath.Join(job.Input, "go.sum"), "fetched\n")
		return fetch.Result{Ran: len(job.Commands)}, nil
	})
	f := fetchFixture(t, runner, "go")
	commit(t, f.g, filepath.Join(f.ws, "a"), "go.sum", "start\n")
	id := makeWithEcosystem(t, f, "go")

	prev := broughtHook
	broughtHook = func(clone string) {
		p := filepath.Join(clone, "go.sum")
		if err := os.Remove(p); err != nil {
			t.Errorf("remove the brought file: %v", err)
			return
		}
		if out, err := exec.Command("mkfifo", p).CombinedOutput(); err != nil {
			t.Errorf("mkfifo in the clone: %v: %s", err, out)
		}
	}
	t.Cleanup(func() { broughtHook = prev })

	type outcome struct {
		res agentworkspace.FetchResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "go", Dir: "a"})
		done <- outcome{res, err}
	}()
	var got outcome
	select {
	case got = <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("Fetch did not return: its diff read the FIFO that replaced the brought file in the clone")
	}
	if got.err != nil {
		t.Fatal(got.err)
	}
	if !slices.Equal(got.res.Files, []string{"a/go.sum"}) {
		t.Fatalf("Files = %v, want a/go.sum", got.res.Files)
	}
	if len(got.res.Diffs) != 1 || got.res.Diffs[0].Path != "a/go.sum" {
		t.Fatalf("Diffs = %+v, want one diff, of a/go.sum", got.res.Diffs)
	}
	if d := got.res.Diffs[0].Diff; !strings.Contains(d, "-start\n+fetched\n") {
		t.Errorf("the diff = %q, want the start content's line replaced by the bytes the fetch wrote", d)
	}
}
