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
	if d.Changed != 1 || d.Text != "@@ -2998,3 +2998,4 @@\n line 2997\n line 2998\n line 2999\n+appended\n" || d.Truncated || d.Full != "" {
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
	if !strings.HasPrefix(d.Text, "@@ -1,3000 +1,3000 @@\n-old 0\n") {
		t.Errorf("Text starts %q; want the hunk header and the first removed line", d.Text[:min(len(d.Text), 40)])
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
	changedLines := 0
	for _, l := range strings.Split(string(full), "\n") {
		if strings.HasPrefix(l, "-") || strings.HasPrefix(l, "+") {
			changedLines++
		}
	}
	if changedLines != 6000 {
		t.Errorf("the whole difference has %d changed lines, want 6000", changedLines)
	}
}

// TestDiffShowsTwoFarApartEditsAsTwoHunks tests that two edits far apart in a
// long file show as two hunks, each with its changed lines and three lines of
// context, and not as the whole run between them.
func TestDiffShowsTwoFarApartEditsAsTwoHunks(t *testing.T) {
	var old, cur strings.Builder
	for i := 1; i <= 5000; i++ {
		fmt.Fprintf(&old, "line %d\n", i)
		if i == 10 || i == 4990 {
			fmt.Fprintf(&cur, "changed %d\n", i)
		} else {
			fmt.Fprintf(&cur, "line %d\n", i)
		}
	}
	_, fsys := project(t, map[string]string{"go.mod": "module x\n", "go.sum": cur.String()})
	p, err := fetch.Prepare(fsys, goRequest(), head(map[string]string{"go.mod": "module x\n", "go.sum": old.String()}), mkWork(t), fetch.Options{})
	if err != nil {
		t.Fatal(err)
	}
	d := diffOf(t, p, "go.sum")
	if d.Changed != 4 || d.Truncated || d.Full != "" {
		t.Errorf("diff = %+v; want four changed lines, not truncated", d)
	}
	if n := strings.Count(d.Text, "@@ "); n != 2 {
		t.Errorf("Text has %d hunks, want 2:\n%s", n, d.Text)
	}
	for _, want := range []string{
		"@@ -7,7 +7,7 @@\n line 7\n line 8\n line 9\n-line 10\n+changed 10\n line 11\n line 12\n line 13\n",
		"@@ -4987,7 +4987,7 @@\n line 4987\n line 4988\n line 4989\n-line 4990\n+changed 4990\n line 4991\n line 4992\n line 4993\n",
	} {
		if !strings.Contains(d.Text, want) {
			t.Errorf("Text lacks the hunk\n%s\nin\n%s", want, d.Text)
		}
	}
}

// TestShowWordKeepsAPathOnOneLine tests that ShowWord escapes a newline, a
// carriage return and a tab as well as what Show escapes, so that a name holding
// them is one line.
func TestShowWordKeepsAPathOnOneLine(t *testing.T) {
	tests := []struct{ in, want string }{
		{"dir/name.go", "dir/name.go"},
		{"forged\nline", `forged\nline`},
		{"cr\r\nlf\ttab", `cr\r\nlf\ttab`},
		{"esc\x1b[31m", `esc\x1b[31m`},
		{"sep\u2028end", `sep\u{2028}end`},
		{"bad\xff\n", `bad\xff\n`},
	}
	for _, tt := range tests {
		if got := fetch.ShowWord(tt.in); got != tt.want {
			t.Errorf("ShowWord(%q) = %q, want %q", tt.in, got, tt.want)
		}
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
