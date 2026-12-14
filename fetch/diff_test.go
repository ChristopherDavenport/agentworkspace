package fetch_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// diffOf returns the difference of the named copied file.
func diffOf(t *testing.T, p *fetch.Prepared, path string) fetch.Diff {
	t.Helper()
	for _, d := range p.Diffs {
		if d.Path == path {
			return d
		}
	}
	t.Fatalf("no difference for %s in %+v", path, p.Diffs)
	return fetch.Diff{}
}

// TestDiffShowsALineAppendedToALongFile tests that a long file with one line
// added shows that line, not a summary of the file.
func TestDiffShowsALineAppendedToALongFile(t *testing.T) {
	var old strings.Builder
	for i := range 3000 {
		fmt.Fprintf(&old, "line %d\n", i)
	}
	_, fsys := project(t, map[string]string{"go.mod": "module x\n", "go.sum": old.String() + "appended\n"})
	p, err := fetch.Prepare(fsys, goRequest(), head(map[string]string{"go.mod": "module x\n", "go.sum": old.String()}), mkWork(t), fetch.Options{})
	if err != nil {
		t.Fatal(err)
	}
	d := diffOf(t, p, "go.sum")
	if d.Changed != 1 || d.Text != "+appended\n" || d.Truncated || d.Full != "" {
		t.Errorf("diff = %+v; want the one added line, not truncated", d)
	}
}

// TestDiffOfAHugeChangeIsBoundedAndWholeOnDisk tests that a change every line of
// which differs shows its first lines, bounded, and that the whole difference is
// a file in the work directory.
func TestDiffOfAHugeChangeIsBoundedAndWholeOnDisk(t *testing.T) {
	var old, cur strings.Builder
	for i := range 3000 {
		fmt.Fprintf(&old, "old %d\n", i)
		fmt.Fprintf(&cur, "new %d\n", i)
	}
	_, fsys := project(t, map[string]string{"go.mod": "module x\n", "go.sum": cur.String()})
	work := mkWork(t)
	p, err := fetch.Prepare(fsys, goRequest(), head(map[string]string{"go.mod": "module x\n", "go.sum": old.String()}), work, fetch.Options{})
	if err != nil {
		t.Fatal(err)
	}
	d := diffOf(t, p, "go.sum")
	if d.Changed != 6000 {
		t.Errorf("Changed = %d, want 6000", d.Changed)
	}
	if n := strings.Count(d.Text, "\n"); n == 0 || n > 100 || len(d.Text) > 8<<10 {
		t.Errorf("Text holds %d lines and %d bytes; want at most 100 lines and 8 KiB", n, len(d.Text))
	}
	if !strings.HasPrefix(d.Text, "-old 0\n") {
		t.Errorf("Text starts %q; want the first removed line", d.Text[:min(len(d.Text), 20)])
	}
	if !d.Truncated || d.Full == "" {
		t.Fatalf("diff = %+v; want it truncated, with its whole difference in a file", d)
	}
	if !strings.HasPrefix(d.Full, work+string(filepath.Separator)) {
		t.Errorf("Full = %s; want a file in the work directory", d.Full)
	}
	full, err := os.ReadFile(d.Full)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(full), "\n"); n != 6000 {
		t.Errorf("the whole difference has %d lines, want 6000", n)
	}
}

// TestShowEscapesWhatAPersonReads tests the escaper a person's text goes through.
func TestShowEscapesWhatAPersonReads(t *testing.T) {
	tests := []struct{ in, want string }{
		{"plain text", "plain text"},
		{"tab\tand\nnewline", "tab\tand\nnewline"},
		{"esc\x1b[31m", `esc\x1b[31m`},
		{"del\x7f", `del\x7f`},
		{"c1\u0085", `c1\x85`},
		{"bidi\u202e", `bidi\u{202e}`},
		{"bad\xff", `bad\xff`},
	}
	for _, tt := range tests {
		if got := fetch.Show(tt.in); got != tt.want {
			t.Errorf("Show(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
