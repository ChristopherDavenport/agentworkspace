package checkout

import (
	"os"
	"path/filepath"
	"testing"
)

// TestRemoveTreeRemovesReadOnlyDirectories: a tree with directories that lack
// write permission (a read-only module cache, a directory without read permission)
// is removed, and a link out of the tree is not followed: the directory it names
// keeps its mode.
func TestRemoveTreeRemovesReadOnlyDirectories(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tree")
	mkdir(t, filepath.Join(root, "ro", "deep"))
	writeFile(t, filepath.Join(root, "ro", "deep", "f"), "x")
	mkdir(t, filepath.Join(root, "noread"))
	writeFile(t, filepath.Join(root, "noread", "g"), "y")

	outside := filepath.Join(t.TempDir(), "outside")
	mkdir(t, outside)
	if err := os.Chmod(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(outside, 0o700) })
	symlink(t, outside, filepath.Join(root, "link"))

	if err := os.Chmod(filepath.Join(root, "ro", "deep"), 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "ro"), 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "noread"), 0); err != nil {
		t.Fatal(err)
	}

	if err := removeTree(root); err != nil {
		t.Fatalf("removeTree: %v", err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("the tree is still there: %v", err)
	}
	fi, err := os.Stat(outside)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o500 {
		t.Fatalf("the link's target has mode %v, want it left at 0500", fi.Mode().Perm())
	}
}

// TestRemoveTreeOfNothingIsNoError: a path that is gone is not an error.
func TestRemoveTreeOfNothingIsNoError(t *testing.T) {
	if err := removeTree(filepath.Join(t.TempDir(), "gone")); err != nil {
		t.Fatalf("removeTree of a missing path: %v", err)
	}
}
