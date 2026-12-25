package fetch_test

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// pkgRequest starts from every package.json in the project, for the walk's rules.
func pkgRequest() fetch.Request {
	return fetch.Request{
		Commands: [][]string{{"true"}},
		Hosts:    []string{"proxy.golang.org"},
		Start:    []string{"**/package.json"},
	}
}

// skipOf returns the entry of skipped that names path.
func skipOf(skipped []fetch.Skip, path string) (fetch.Skip, bool) {
	for _, s := range skipped {
		if s.Path == path {
			return s, true
		}
	}
	return fetch.Skip{}, false
}

// makeLinks makes each link name in dir, pointing at its target.
func makeLinks(t *testing.T, dir string, links map[string]string) {
	t.Helper()
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(dir, filepath.FromSlash(name))); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPrepareWalkRules tests each rule of the walk: what it never enters, what
// it enters only when HEAD tracks it, what it leaves out and says so of.
func TestPrepareWalkRules(t *testing.T) {
	pkgs := map[string]string{"package.json": "{}", "node_modules/left/package.json": "{}"}
	tests := []struct {
		name    string
		files   map[string]string
		links   map[string]string // a link's name, and its target
		opt     fetch.Options
		copied  []string          // the files the copy must hold
		skipped map[string]string // a path the walk must name, and a word its reason holds
	}{
		{
			name:    "a never-entered directory is not walked",
			files:   pkgs,
			opt:     fetch.Options{Never: []string{"node_modules"}},
			copied:  []string{"package.json"},
			skipped: map[string]string{"node_modules": "never entered"},
		},
		{
			name:   "an empty Never names no directory",
			files:  pkgs,
			opt:    fetch.Options{Never: []string{}},
			copied: []string{"package.json", "node_modules/left/package.json"},
		},
		{
			name:   "no options name no directory but .git",
			files:  map[string]string{"package.json": "{}", ".git/package.json": "{}", "node_modules/left/package.json": "{}", "vendor/lib/package.json": "{}"},
			copied: []string{"package.json", "node_modules/left/package.json", "vendor/lib/package.json"},
		},
		{
			name:    "an OnlyTracked directory HEAD tracks nothing under is not walked",
			files:   map[string]string{"package.json": "{}", "vendor/lib/package.json": "{}"},
			opt:     fetch.Options{OnlyTracked: []string{"vendor"}, Tracked: func(string) (bool, error) { return false, nil }},
			copied:  []string{"package.json"},
			skipped: map[string]string{"vendor": "tracks no file"},
		},
		{
			name:  "an OnlyTracked directory HEAD tracks is walked, and Tracked is asked about it",
			files: map[string]string{"package.json": "{}", "vendor/lib/package.json": "{}"},
			opt: fetch.Options{OnlyTracked: []string{"vendor"}, Tracked: func(dir string) (bool, error) {
				return dir == "vendor", nil
			}},
			copied: []string{"package.json", "vendor/lib/package.json"},
		},
		{
			name:    "a nested repository is not walked",
			files:   map[string]string{"package.json": "{}", "pkg/.git/HEAD": "ref\n", "pkg/package.json": "{}"},
			copied:  []string{"package.json"},
			skipped: map[string]string{"pkg": "nested repository"},
		},
		{
			name:    "a link is named and not followed",
			files:   map[string]string{"package.json": "{}"},
			links:   map[string]string{"other.json": "package.json"},
			copied:  []string{"package.json"},
			skipped: map[string]string{"other.json": "a link"},
		},
		{
			name:    "a directory past MaxDepth is not walked",
			files:   map[string]string{"package.json": "{}", "a/b/package.json": "{}"},
			opt:     fetch.Options{MaxDepth: 2},
			copied:  []string{"package.json"},
			skipped: map[string]string{"a/b": "deeper than 2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, root := project(t, tt.files)
			makeLinks(t, dir, tt.links)
			p, err := fetch.Prepare(root, pkgRequest(), nil, mkWork(t), tt.opt)
			if err != nil {
				t.Fatal(err)
			}
			got := slices.Sorted(maps.Keys(p.Files))
			if want := slices.Sorted(slices.Values(tt.copied)); !slices.Equal(got, want) {
				t.Errorf("copied %v, want %v", got, want)
			}
			for path, why := range tt.skipped {
				s, ok := skipOf(p.Skipped, path)
				if !ok || !strings.Contains(s.Why, why) {
					t.Errorf("Skipped = %+v; want %q with a reason holding %q", p.Skipped, path, why)
				}
			}
		})
	}
}

// TestPrepareChecksTheRunDirectory tests the request's Dir: a real directory the
// walk would enter, made in the input even with no start file under it.
func TestPrepareChecksTheRunDirectory(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		links   map[string]string
		dir     string
		refused bool
	}{
		{
			name:  "a real directory with no start file under it is made in the input",
			files: map[string]string{"package.json": "{}", "sub/keep.txt": "x"},
			dir:   "sub",
		},
		{
			name:    "a missing directory is refused",
			files:   map[string]string{"package.json": "{}"},
			dir:     "nope",
			refused: true,
		},
		{
			name:    "a link to a directory is refused",
			files:   map[string]string{"package.json": "{}", "sub/keep.txt": "x"},
			links:   map[string]string{"lnk": "sub"},
			dir:     "lnk",
			refused: true,
		},
		{
			name:    "a file is refused",
			files:   map[string]string{"package.json": "{}", "f": "x"},
			dir:     "f",
			refused: true,
		},
		{
			name:    "a directory under node_modules is refused",
			files:   map[string]string{"package.json": "{}", "node_modules/x/keep": "x"},
			dir:     "node_modules/x",
			refused: true,
		},
		{
			name:    "a directory under a nested repository is refused",
			files:   map[string]string{"package.json": "{}", "pkg/.git/HEAD": "ref\n", "pkg/sub/keep": "x"},
			dir:     "pkg/sub",
			refused: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, root := project(t, tt.files)
			makeLinks(t, dir, tt.links)
			req := pkgRequest()
			req.Dir = tt.dir
			p, err := fetch.Prepare(root, req, nil, mkWork(t), fetch.Options{Never: []string{"node_modules"}})
			if tt.refused {
				if err == nil {
					t.Fatal("Prepare accepted the run directory; want a refusal")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			fi, err := os.Stat(filepath.Join(p.Input, filepath.FromSlash(tt.dir)))
			if err != nil || !fi.IsDir() {
				t.Errorf("the run directory %s is not a directory in the input: %v", tt.dir, err)
			}
		})
	}
}

// TestPreparedFromJSONBringsBackWithDefaults tests a Prepared decoded from JSON:
// it has none of Prepare's options, so the bring-back takes the default limits
// rather than refusing every file as over zero bytes.
func TestPreparedFromJSONBringsBackWithDefaults(t *testing.T) {
	dir, fsys := project(t, map[string]string{"go.mod": "module x\n", "go.sum": "old\n"})
	p, err := fetch.Prepare(fsys, goRequest(), nil, mkWork(t), fetch.Options{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var q fetch.Prepared
	if err := json.Unmarshal(b, &q); err != nil {
		t.Fatal(err)
	}
	run := runner(func(job fetch.Job) error { return writeInput(job, "go.sum", "new\n") })
	if _, err := fetch.Fetch(context.Background(), &q, run, dir); err != nil {
		t.Fatalf("Fetch of a decoded Prepared: %v", err)
	}
	if got := readFile(t, dir, "go.sum"); got != "new\n" {
		t.Errorf("go.sum = %q, want the fetch's copy", got)
	}
}
