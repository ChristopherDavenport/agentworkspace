package checkout

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// TestDockerFetchReturnsTheDiffOfWhatItBrought: the fetch's result carries the
// diff of the file it brought, against its content at the start head, as the
// file landed in the clone.
func TestDockerFetchReturnsTheDiffOfWhatItBrought(t *testing.T) {
	runner := fetch.RunnerFunc(func(ctx context.Context, job fetch.Job) (fetch.Result, error) {
		writeFile(t, filepath.Join(job.Input, "go.sum"), "fetched\n")
		return fetch.Result{Ran: len(job.Commands)}, nil
	})
	f := fetchFixture(t, runner, "go")
	commit(t, f.g, filepath.Join(f.ws, "a"), "go.sum", "start\n")
	id := makeWithEcosystem(t, f, "go")

	res, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "go", Dir: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Diffs) != 1 || res.Diffs[0].Path != "a/go.sum" {
		t.Fatalf("Diffs = %+v, want one diff, of a/go.sum", res.Diffs)
	}
	if d := res.Diffs[0].Diff; !strings.HasPrefix(d, "@@") || !strings.Contains(d, "-start\n+fetched\n") {
		t.Errorf("the diff = %q, want the start content's line replaced by the fetched one", d)
	}
}

// TestCapDiffCutsAtTheCapWithAMarker: a text that fits is returned as it is; a
// longer one is cut to leave room for its marker line, which says how many bytes
// it shows, and the cut is made on a rune boundary.
func TestCapDiffCutsAtTheCapWithAMarker(t *testing.T) {
	short := "@@ -1 +1 @@\n-a\n+b\n"
	if got := capDiff(short); got != short {
		t.Errorf("capDiff(short) = %q, want it as it is", got)
	}

	long := strings.Repeat("x", diffCap+100)
	want := long[:16352] + "\n[diff cut at 16352 bytes]\n"
	if got := capDiff(long); got != want || len(got) > diffCap {
		t.Errorf("capDiff(long) has %d bytes, want %d bytes ending %q", len(got), len(want), want[len(want)-30:])
	}

	// A multi-byte rune straddles the cut: the cut moves back to its start.
	runes := "x" + strings.Repeat("é", diffCap)
	want = runes[:16351] + "\n[diff cut at 16351 bytes]\n"
	if got := capDiff(runes); got != want {
		t.Errorf("capDiff across a rune = %q, want the cut at 16351 bytes", got[len(got)-40:])
	}
}

// TestFetchDiffsCapEachDiffAndTheTotal: every diff is cut at diffCap, and once
// the diffs would pass diffTotal, the rest are counted by a last entry with no
// path. Ten files of 1000 changed lines each would be 160 KiB; four of them, cut,
// fit the total, and the other six are counted.
func TestFetchDiffsCapEachDiffAndTheTotal(t *testing.T) {
	const files = 10
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	head := map[string][]byte{}
	var brought []fetch.Brought
	for i := range files {
		name := fmt.Sprintf("f%d.txt", i)
		var old, cur strings.Builder
		for j := range 1000 {
			fmt.Fprintf(&old, "old %d %04d\n", i, j)
			fmt.Fprintf(&cur, "new %d %04d\n", i, j)
		}
		head[name] = []byte(old.String())
		writeFile(t, filepath.Join(dir, name), cur.String())
		brought = append(brought, fetch.Brought{Path: name, How: "whole"})
	}
	headOf := func(rel string) ([]byte, bool, error) {
		b, ok := head[rel]
		return b, ok, nil
	}

	got := fetchDiffs(root, headOf, "a", brought)
	const shown = 4
	if len(got) != shown+1 {
		t.Fatalf("got %d entries, want %d shown and the count line", len(got), shown)
	}
	total := 0
	for i, d := range got[:shown] {
		if want := fmt.Sprintf("a/f%d.txt", i); d.Path != want {
			t.Errorf("diff %d names %q, want %q", i, d.Path, want)
		}
		if len(d.Diff) > diffCap || !strings.HasSuffix(d.Diff, "[diff cut at 16352 bytes]\n") {
			t.Errorf("diff %d is %d bytes and does not end with its cut marker", i, len(d.Diff))
		}
		total += len(d.Diff)
	}
	if total > diffTotal {
		t.Errorf("the diffs total %d bytes, past the %d cap", total, diffTotal)
	}
	last := got[shown]
	if last.Path != "" || last.Diff != fmt.Sprintf("[more diffs not shown: %d files]", files-shown) {
		t.Errorf("the last entry = %+v, want the count of the %d files not shown", last, files-shown)
	}
}
