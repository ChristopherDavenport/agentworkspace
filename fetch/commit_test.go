package fetch

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// commitProject is a project with go.sum and a directory d holding keep, opened
// as an os.Root, and the plan that replaces go.sum and makes n/new.
func commitProject(t *testing.T) (string, *os.Root) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{"go.sum": "old\n", "d/keep": "x\n"} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return dir, root
}

// tree returns every file and directory under dir: a file's content by its
// slash-separated path, a directory with a trailing slash and empty content.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			out[rel+"/"] = ""
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// replacePlan replaces go.sum and makes n/new, the two steps every commit test
// starts from.
func replacePlan() []pending {
	return []pending{
		{path: "go.sum", how: "whole", data: []byte("new\n"), mode: 0o644, hadOld: true},
		{path: "n/new", how: "new", data: []byte("fresh\n"), mode: 0o644},
	}
}

// injectRename makes renameHook fail the renames fail reports, for the test's
// duration.
func injectRename(t *testing.T, fail func(from, to string) bool) {
	t.Helper()
	renameHook = func(from, to string) error {
		if fail(from, to) {
			return errors.New("injected failure")
		}
		return nil
	}
	t.Cleanup(func() { renameHook = nil })
}

// placing reports whether a rename puts a staged file in place of to, and not a
// replaced file's restore: a staged name holds no "fetch-old-".
func placing(from, to string, target string) bool {
	return to == target && !strings.Contains(from, "fetch-old-")
}

func TestCommitWritesReplacedAndNewFiles(t *testing.T) {
	dir, root := commitProject(t)
	if err := commit(root, replacePlan()); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"go.sum": "new\n", "d/": "", "d/keep": "x\n", "n/": "", "n/new": "fresh\n"}
	if got := tree(t, dir); !maps.Equal(got, want) {
		t.Errorf("tree = %v, want %v", got, want)
	}
}

// TestCommitUndoesANonEmptyDirectoryTarget tests a plan whose last step fails
// because its target is a non-empty directory: every step made before it is
// undone, the replaced file, the new file in a new directory, and the staged
// files, so the tree is as it was.
func TestCommitUndoesANonEmptyDirectoryTarget(t *testing.T) {
	dir, root := commitProject(t)
	before := tree(t, dir)
	plan := append(replacePlan(), pending{path: "d", how: "new", data: []byte("y\n"), mode: 0o644})
	err := commit(root, plan)
	if err == nil {
		t.Fatal("commit replaced a non-empty directory")
	}
	if !strings.Contains(err.Error(), "the bring-back was undone") {
		t.Errorf("error %q does not say the undo worked", err)
	}
	if got := tree(t, dir); !maps.Equal(got, before) {
		t.Errorf("tree after the undo = %v, want %v", got, before)
	}
}

// TestCommitUndoesAFailureAfterTheMoveToBackup tests a failure between moving a
// replaced file to its backup and renaming the staged file into its place: the
// backup is restored, and nothing is left behind.
func TestCommitUndoesAFailureAfterTheMoveToBackup(t *testing.T) {
	dir, root := commitProject(t)
	before := tree(t, dir)
	injectRename(t, func(from, to string) bool { return placing(from, to, "go.sum") })
	plan := []pending{{path: "go.sum", how: "whole", data: []byte("new\n"), mode: 0o644, hadOld: true}}
	if err := commit(root, plan); err == nil {
		t.Fatal("commit succeeded with its placement failing")
	}
	if got := tree(t, dir); !maps.Equal(got, before) {
		t.Errorf("tree after the undo = %v, want %v", got, before)
	}
}

// TestCommitSaysWhenTheUndoFailsToo tests a failure whose undo fails as well: the
// error says so, and names the backup the replaced file was kept at, so that
// nothing is lost.
func TestCommitSaysWhenTheUndoFailsToo(t *testing.T) {
	dir, root := commitProject(t)
	injectRename(t, func(from, to string) bool {
		// The placement fails, and so does the restore of the backup.
		return placing(from, to, "go.sum") || (to == "go.sum" && strings.Contains(from, "fetch-old-"))
	})
	plan := []pending{{path: "go.sum", how: "whole", data: []byte("new\n"), mode: 0o644, hadOld: true}}
	err := commit(root, plan)
	if err == nil {
		t.Fatal("commit succeeded with its placement and its undo failing")
	}
	if !strings.Contains(err.Error(), "undoing the bring-back failed as well") || !strings.Contains(err.Error(), "could not be restored") {
		t.Errorf("error %q does not say the undo failed", err)
	}
	entries, rerr := os.ReadDir(dir)
	if rerr != nil {
		t.Fatal(rerr)
	}
	var kept []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".go.sum.fetch-old-") {
			kept = append(kept, e.Name())
		}
	}
	if len(kept) != 1 || !strings.Contains(err.Error(), kept[0]) {
		t.Errorf("kept backups %v; want the one the error names (%q)", kept, err)
	}
	if _, serr := os.Stat(filepath.Join(dir, "go.sum")); !errors.Is(serr, fs.ErrNotExist) {
		t.Errorf("go.sum exists again, but its restore failed: %v", serr)
	}
}
