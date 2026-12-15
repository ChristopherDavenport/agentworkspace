//go:build unix

package fetch_test

import (
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// TestPrepareHoldsDoesNotOpenAFIFO tests that a FIFO named as a Mark file in a
// skipped directory, or one level down, is not a name it holds and is not waited
// for: the Lstat that looks at it does not open it.
func TestPrepareHoldsDoesNotOpenAFIFO(t *testing.T) {
	dir, fsys := project(t, map[string]string{
		"go.mod":        "module x\n",
		"go.sum":        "a\n",
		"gen/sub/x.txt": "x\n",
	})
	if err := syscall.Mkfifo(filepath.Join(dir, "gen", "package.json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "gen", "sub", "package.json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "gen", "other"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "gen", "other", "package.json"), 0o600); err != nil {
		t.Fatal(err)
	}
	type result struct {
		p   *fetch.Prepared
		err error
	}
	work := mkWork(t)
	done := make(chan result, 1)
	go func() {
		p, err := fetch.Prepare(fsys, goRequest(), nil, work, fetch.Options{
			Skip: []string{"gen"},
			Mark: []string{"package.json"},
		})
		done <- result{p, err}
	}()
	var r result
	select {
	case r = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Prepare did not return: it waited on a FIFO named as a mark file")
	}
	if r.err != nil {
		t.Fatal(r.err)
	}
	gen, ok := skippedAt(r.p, "gen")
	if !ok {
		t.Fatalf("Skipped = %+v; want gen", r.p.Skipped)
	}
	// gen/package.json is a FIFO, not a file, so it is not held; gen/sub's
	// package.json is a FIFO too; gen/other's is a FIFO. None is held.
	if len(gen.Holds) != 0 {
		t.Errorf("gen Holds = %v; want none: every package.json there is a FIFO", gen.Holds)
	}
	if want := []string{"gen"}; !reflect.DeepEqual(pathsOf(r.p), want) {
		t.Errorf("Skipped paths = %v; want %v", pathsOf(r.p), want)
	}
}

// pathsOf is the Path of each entry Prepared.Skipped keeps.
func pathsOf(p *fetch.Prepared) []string {
	var out []string
	for _, s := range p.Skipped {
		out = append(out, s.Path)
	}
	return out
}
