//go:build unix

package checkout

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// needUser skips a test of a mode that root's permissions would not block.
func needUser(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("a mode test needs a user, not root: root reads and renames what a mode blocks")
	}
}

// chmodBack sets path's mode to mode, and restores 0755 when the test ends, so
// the temporary directory can be removed whatever the test did.
func chmodBack(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(path, 0o755) })
}

// requireMode checks path's permission bits are mode.
func requireMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != mode {
		t.Errorf("%s has mode %v, want %v: the mode was not restored", path, got, mode)
	}
}

// TestRWDisableTakenNameGetsASuffix: a name the tag would take is taken, and the
// disable renames to the next free one, -2, and the note names that one.
func TestRWDisableTakenNameGetsASuffix(t *testing.T) {
	loc, state := t.TempDir(), t.TempDir()
	head := filepath.Join(loc, "x", ".git", "HEAD")
	writeFile(t, head, "ref: refs/heads/main\n")
	taken := head + rwDisabledTag + testPlaceID
	writeFile(t, taken, "taken\n")

	mf := runDisable(t, loc, state)
	used := taken + "-2"
	if _, err := os.Lstat(used); err != nil {
		t.Fatalf("the disable did not rename to -2: %v", err)
	}
	if _, err := os.Lstat(head); !os.IsNotExist(err) {
		t.Errorf("HEAD is not disabled: %v", err)
	}
	if want := "mv " + shellQuote(used) + " " + shellQuote(head); !strings.Contains(strings.Join(mf.Disabled, "\n"), want) {
		t.Errorf("the notes do not give %q:\n%s", want, strings.Join(mf.Disabled, "\n"))
	}
}

// TestRWDisableRenamesThroughAReadOnlyGitDirectory: a .git directory whose mode
// blocks renaming inside it is renamed through, and its mode is restored.
func TestRWDisableRenamesThroughAReadOnlyGitDirectory(t *testing.T) {
	needUser(t)
	loc, state := t.TempDir(), t.TempDir()
	gitDir := filepath.Join(loc, "x", ".git")
	writeFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/main\n")
	chmodBack(t, gitDir, 0o500)

	mf := runDisable(t, loc, state)
	requireRenamed(t, loc, mf, "x/.git/HEAD")
	requireMode(t, gitDir, 0o500)
}

// TestRWDisableFindsARepoHiddenByAnUnreadableDirectory: a directory without read
// permission is read through, so the repository in it is found and disabled, and
// the directory's mode is restored.
func TestRWDisableFindsARepoHiddenByAnUnreadableDirectory(t *testing.T) {
	needUser(t)
	loc, state := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(loc, "x", "y", ".git", "HEAD"), "ref: refs/heads/main\n")
	chmodBack(t, filepath.Join(loc, "x"), 0o111)

	mf := runDisable(t, loc, state)
	requireRenamed(t, loc, mf, "x/y/.git/HEAD")
	requireMode(t, filepath.Join(loc, "x"), 0o111)
}

// TestRWDisableNotesAHostileNameQuoted: a directory whose name holds a newline and
// a command is noted with its name quoted, so no note has a raw newline.
func TestRWDisableNotesAHostileNameQuoted(t *testing.T) {
	loc, state := t.TempDir(), t.TempDir()
	hostile := "a\nrun: rm -rf ~"
	writeFile(t, filepath.Join(loc, hostile, ".git", "HEAD"), "ref: refs/heads/main\n")

	mf := runDisable(t, loc, state)
	if len(mf.Disabled) == 0 {
		t.Fatal("no note was given for the hostile name")
	}
	for _, n := range mf.Disabled {
		if strings.ContainsAny(n, "\n\r") {
			t.Errorf("a note has a raw newline: %q", n)
		}
	}
	requireRenamed(t, loc, mf, hostile+"/.git/HEAD")
}

// TestRWStartBareLikeChangedIsNoted: a bare-looking directory the person had at
// Make is not disabled, and a return whose HEAD changed since notes it as changed.
func TestRWStartBareLikeChangedIsNoted(t *testing.T) {
	loc, state := t.TempDir(), t.TempDir()
	app := filepath.Join(loc, "app")
	writeFile(t, filepath.Join(app, "HEAD"), "ref: refs/heads/main\n")
	mkdir(t, filepath.Join(app, "objects"))
	mkdir(t, filepath.Join(app, "refs"))
	recorded := rwStartBareState(loc, []string{"app"})

	// Unchanged: no note.
	mf := Manifest{Location: loc, RW: &RWPlan{}, StartBareLike: []string{"app"}, StartBareState: recorded}
	if err := WriteManifest(state, mf); err != nil {
		t.Fatal(err)
	}
	if err := (&DockerMaker{}).rwDisable(testPlaceID, state, &mf); err != nil {
		t.Fatal(err)
	}
	if len(mf.Disabled) != 0 {
		t.Fatalf("an unchanged directory is noted: %q", mf.Disabled)
	}

	// Changed: a note names it, and its HEAD is left alone.
	writeFile(t, filepath.Join(app, "HEAD"), "ref: refs/heads/other\n")
	mf = Manifest{Location: loc, RW: &RWPlan{}, StartBareLike: []string{"app"}, StartBareState: recorded}
	if err := WriteManifest(state, mf); err != nil {
		t.Fatal(err)
	}
	if err := (&DockerMaker{}).rwDisable(testPlaceID, state, &mf); err != nil {
		t.Fatal(err)
	}
	notes := strings.Join(mf.Disabled, "\n")
	if !strings.Contains(notes, "app is a bare-looking directory") || !strings.Contains(notes, "changed and not disabled") {
		t.Errorf("no note names app as changed and not disabled:\n%s", notes)
	}
	if _, err := os.Lstat(filepath.Join(app, "HEAD")); err != nil {
		t.Errorf("the changed HEAD was renamed: %v", err)
	}
}
