package fetch_test

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// skippedAt returns the Skipped entry for rel, and whether there is one.
func skippedAt(p *fetch.Prepared, rel string) (fetch.Skip, bool) {
	for _, s := range p.Skipped {
		if s.Path == rel {
			return s, true
		}
	}
	return fetch.Skip{}, false
}

// TestPrepareSkipsTheOptionPaths tests that a directory and a file named by
// Options.Skip are left out, and named as skipped by option.
func TestPrepareSkipsTheOptionPaths(t *testing.T) {
	_, fsys := project(t, map[string]string{
		"go.mod":     "module x\n",
		"go.sum":     "a\n",
		"gen/a.txt":  "generated\n",
		"keep/b.txt": "kept\n",
	})
	p, err := fetch.Prepare(fsys, goRequest(), nil, mkWork(t), fetch.Options{Skip: []string{"gen", "go.sum"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"gen", "go.sum"} {
		s, ok := skippedAt(p, rel)
		if !ok || s.Why != "skipped by option" {
			t.Errorf("Skipped = %+v; want %s named as skipped by option", p.Skipped, rel)
		}
	}
	if _, ok := p.Files["go.sum"]; ok {
		t.Error("go.sum was copied though Options.Skip names it")
	}
	if _, ok := p.Files["go.mod"]; !ok {
		t.Error("go.mod was not copied")
	}
}

// TestPrepareRefusesABadOptionPath tests that a Skip path that is not a clean
// relative slash path, or has a .. element, fails the preparation.
func TestPrepareRefusesABadOptionPath(t *testing.T) {
	_, fsys := project(t, map[string]string{"go.mod": "module x\n", "go.sum": "a\n", "gen/a.txt": "x\n"})
	for _, bad := range []string{"", ".", "../x", "/gen", "gen/../x", "gen/", "./gen"} {
		if _, err := fetch.Prepare(fsys, goRequest(), nil, mkWork(t), fetch.Options{Skip: []string{bad}}); err == nil {
			t.Errorf("Skip %q accepted; want an error", bad)
		}
	}
	if _, err := fetch.Prepare(fsys, goRequest(), nil, mkWork(t), fetch.Options{Mark: []string{"a/b"}}); err == nil {
		t.Error("Mark with a slash accepted; want an error")
	}
}

// TestPrepareNamesTheMarkedFilesASkippedDirectoryHolds tests that a skipped
// directory lists the Mark names it directly holds as regular files, and not a
// name that is a directory.
func TestPrepareNamesTheMarkedFilesASkippedDirectoryHolds(t *testing.T) {
	_, fsys := project(t, map[string]string{
		"go.mod":                    "module x\n",
		"go.sum":                    "a\n",
		"vendored/go.mod":           "module y\n",
		"vendored/package.json/x":   "not a file\n",
		"vendored/sub/package.json": "{}\n",
		"plain/x.txt":               "x\n",
	})
	p, err := fetch.Prepare(fsys, goRequest(), nil, mkWork(t), fetch.Options{
		Never: []string{"vendored"},
		Mark:  []string{"go.mod", "package.json"},
	})
	if err != nil {
		t.Fatal(err)
	}
	s, ok := skippedAt(p, "vendored")
	if !ok {
		t.Fatalf("Skipped = %+v; want vendored", p.Skipped)
	}
	if want := []string{"go.mod"}; !reflect.DeepEqual(s.Holds, want) {
		t.Errorf("vendored Holds = %v; want %v", s.Holds, want)
	}
}

// TestPrepareKeepsOnlyMaxSkipped tests that Skipped keeps at most MaxSkipped
// entries and counts the rest.
func TestPrepareKeepsOnlyMaxSkipped(t *testing.T) {
	files := map[string]string{"go.mod": "module x\n", "go.sum": "a\n"}
	var never []string
	for i := range 5 {
		name := fmt.Sprintf("d%d", i)
		files[name+"/x.txt"] = "x\n"
		never = append(never, name)
	}
	_, fsys := project(t, files)
	p, err := fetch.Prepare(fsys, goRequest(), nil, mkWork(t), fetch.Options{Never: never, MaxSkipped: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Skipped) != 2 || p.SkippedMore != 3 {
		t.Errorf("Skipped = %d entries and SkippedMore = %d; want 2 and 3", len(p.Skipped), p.SkippedMore)
	}
	if got := []string{p.Skipped[0].Path, p.Skipped[1].Path}; !reflect.DeepEqual(got, []string{"d0", "d1"}) {
		t.Errorf("kept %v; want the first two in walk order", got)
	}
}

// TestPrepareBoundsTheDiffTextsInTotal tests that once the Text of the diffs
// would pass MaxDiffTotal, a later diff has no Text, is Truncated, and has its
// whole difference in a file.
func TestPrepareBoundsTheDiffTextsInTotal(t *testing.T) {
	files := map[string]string{}
	headFiles := map[string]string{}
	var start []string
	for k := range 6 {
		name := fmt.Sprintf("f%d.txt", k)
		var cur, old strings.Builder
		for i := range 40 {
			fmt.Fprintf(&cur, "changed %d\n", i)
			fmt.Fprintf(&old, "line %d\n", i)
		}
		files[name] = cur.String()
		headFiles[name] = old.String()
		start = append(start, name)
	}
	_, fsys := project(t, files)
	req := fetch.Request{
		Commands: [][]string{{"true"}},
		Hosts:    []string{"proxy.golang.org"},
		Start:    start,
	}
	const limit = 2000
	work := mkWork(t)
	p, err := fetch.Prepare(fsys, req, head(headFiles), work, fetch.Options{MaxDiffTotal: limit})
	if err != nil {
		t.Fatal(err)
	}
	total, dropped := 0, 0
	for _, d := range p.Diffs {
		total += len(d.Text)
		if d.Text == "" && d.Changed > 0 {
			dropped++
			if !d.Truncated || d.Full == "" {
				t.Errorf("diff %s has no Text and is not Truncated with its whole difference: %+v", d.Path, d)
				continue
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
			if !strings.HasPrefix(d.Full, work+string(filepath.Separator)) || changedLines != 80 {
				t.Errorf("Full = %s holds %d changed lines; want the whole 80 in the work directory", d.Full, changedLines)
			}
		}
	}
	if total > limit {
		t.Errorf("the Texts hold %d bytes; want at most %d", total, limit)
	}
	if dropped == 0 {
		t.Errorf("no diff was dropped past the total: %+v", p.Diffs)
	}
}
