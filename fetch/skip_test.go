package fetch_test

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// TestPrepareNamesMarkedFilesOneLevelDown tests that a skipped directory lists the
// Mark names its subdirectories hold, one level down, as "subdirectory/name", and
// not the names two levels down. A node_modules directory, named in Never, lists
// only what it holds directly.
func TestPrepareNamesMarkedFilesOneLevelDown(t *testing.T) {
	_, fsys := project(t, map[string]string{
		"go.mod":                           "module x\n",
		"go.sum":                           "a\n",
		"gen/newpkg/package.json":          "{}\n",
		"gen/plain.txt":                    "x\n",
		"gen/deep/inner/package.json":      "{}\n",
		"node_modules/lodash/package.json": "{}\n",
	})
	p, err := fetch.Prepare(fsys, goRequest(), nil, mkWork(t), fetch.Options{
		Never: []string{"node_modules"},
		Skip:  []string{"gen"},
		Mark:  []string{"package.json", "go.mod"},
	})
	if err != nil {
		t.Fatal(err)
	}
	gen, ok := skippedAt(p, "gen")
	if !ok {
		t.Fatalf("Skipped = %+v; want gen", p.Skipped)
	}
	if want := []string{"newpkg/package.json"}; !reflect.DeepEqual(gen.Holds, want) {
		t.Errorf("gen Holds = %v; want %v", gen.Holds, want)
	}
	nm, ok := skippedAt(p, "node_modules")
	if !ok {
		t.Fatalf("Skipped = %+v; want node_modules", p.Skipped)
	}
	if len(nm.Holds) != 0 {
		t.Errorf("node_modules Holds = %v; want none: its packages are not the project's", nm.Holds)
	}
}

// TestPrepareReadsAtMostAThousandEntriesBelowASkippedDirectory tests that the
// names a skipped directory's subdirectories hold are read from at most 1000 of
// its entries: a directory with more subdirectories than that lists 1000 names,
// in name order.
func TestPrepareReadsAtMostAThousandEntriesBelowASkippedDirectory(t *testing.T) {
	files := map[string]string{"go.mod": "module x\n", "go.sum": "a\n"}
	for i := range 1010 {
		files[fmt.Sprintf("gen/d%04d/package.json", i)] = "{}\n"
	}
	_, fsys := project(t, files)
	p, err := fetch.Prepare(fsys, goRequest(), nil, mkWork(t), fetch.Options{
		Skip: []string{"gen"},
		Mark: []string{"package.json"},
	})
	if err != nil {
		t.Fatal(err)
	}
	gen, ok := skippedAt(p, "gen")
	if !ok {
		t.Fatalf("Skipped = %+v; want gen", p.Skipped)
	}
	if len(gen.Holds) != 1000 {
		t.Errorf("gen Holds has %d names; want 1000, the most read", len(gen.Holds))
	}
	if !slices.IsSorted(gen.Holds) {
		t.Errorf("gen Holds = %v; want them in name order", gen.Holds)
	}
}

// TestPrepareKeepsSkippedEntriesThatHoldFirst tests that when more entries are
// skipped than MaxSkipped keeps, those whose Holds name a Mark file are kept
// first, so a link and a node_modules entry met earlier in the walk do not push
// one out. The kept entries are given in walk order.
func TestPrepareKeepsSkippedEntriesThatHoldFirst(t *testing.T) {
	dir, fsys := project(t, map[string]string{
		"go.mod":                "module x\n",
		"go.sum":                "a\n",
		"d0/x.txt":              "x\n",
		"d1/x.txt":              "x\n",
		"d2/x.txt":              "x\n",
		"node_modules/x/go.mod": "module y\n",
		"z/go.mod":              "module z\n",
	})
	if err := os.Symlink(filepath.Join(dir, "go.sum"), filepath.Join(dir, "a_link")); err != nil {
		t.Fatal(err)
	}
	p, err := fetch.Prepare(fsys, goRequest(), nil, mkWork(t), fetch.Options{
		Never:      []string{"d0", "d1", "d2", "node_modules"},
		Skip:       []string{"z"},
		Mark:       []string{"go.mod"},
		MaxSkipped: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range p.Skipped {
		got = append(got, s.Path)
	}
	// The walk met a_link, d0, d1, d2, node_modules and z, six entries. z holds
	// go.mod, so it is kept first; then the first entry without Holds, a_link.
	if want := []string{"a_link", "z"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Skipped = %v; want %v, the holding entry first, in walk order", got, want)
	}
	if p.SkippedMore != 4 {
		t.Errorf("SkippedMore = %d; want 4", p.SkippedMore)
	}
	z, _ := skippedAt(p, "z")
	if want := []string{"go.mod"}; !reflect.DeepEqual(z.Holds, want) {
		t.Errorf("z Holds = %v; want %v", z.Holds, want)
	}
}
