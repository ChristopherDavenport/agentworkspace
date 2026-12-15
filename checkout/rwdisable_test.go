package checkout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// testPlaceID is the place id the disable tests give rwDisable.
const testPlaceID = "0123456789ab"

// symlinkTo makes name a symbolic link to target.
func symlinkTo(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Fatal(err)
	}
}

// runDisable runs the return's disable over the tree at loc, whose plan recorded
// the git entries recorded (relative to loc), with the state directory state. It
// returns the manifest the disable left.
func runDisable(t *testing.T, loc, state string, recorded ...string) Manifest {
	t.Helper()
	var ids []GitIdentity
	for _, p := range recorded {
		ids = append(ids, GitIdentity{Path: p, Kind: DotGitDir})
	}
	mf := Manifest{Location: loc, RW: &RWPlan{Identity: ids}}
	if err := WriteManifest(state, mf); err != nil {
		t.Fatal(err)
	}
	if err := (&DockerMaker{}).rwDisable(testPlaceID, state, &mf); err != nil {
		t.Fatal(err)
	}
	return mustManifest(t, state)
}

// requireRenamed checks that each path, relative to loc, was disabled by the place
// testPlaceID: it is gone, its tagged name is there, and the notes give the mv
// that restores it.
func requireRenamed(t *testing.T, loc string, mf Manifest, paths ...string) {
	t.Helper()
	requireRenamedAs(t, testPlaceID, loc, mf, paths...)
}

// requireRenamedAs is requireRenamed for the place id.
func requireRenamedAs(t *testing.T, id, loc string, mf Manifest, paths ...string) {
	t.Helper()
	tag := rwDisabledTag + id
	notes := strings.Join(mf.Disabled, "\n")
	for _, p := range paths {
		from := filepath.Join(loc, filepath.FromSlash(p))
		to := from + tag
		if _, err := os.Lstat(from); !os.IsNotExist(err) {
			t.Errorf("%s is not disabled: %v", p, err)
		}
		if _, err := os.Lstat(to); err != nil {
			t.Errorf("%s is not where the disable renamed it: %v", p, err)
		}
		if want := "mv " + shellQuote(to) + " " + shellQuote(from); !strings.Contains(notes, want) {
			t.Errorf("the notes do not give %q:\n%s", want, notes)
		}
	}
}

// TestRWDisableFindsEachEvasion: each way of hiding a session's git entry from
// the walk, or from the check for it, is found and disabled.
func TestRWDisableFindsEachEvasion(t *testing.T) {
	g := testGit(t)
	cases := []struct {
		name  string
		build func(t *testing.T, loc string)
		want  []string // the paths disabled, relative to the tree
	}{
		{
			name: "a bare-looking directory does not hide the repository beneath it",
			build: func(t *testing.T, loc string) {
				src := filepath.Join(loc, "src")
				writeFile(t, filepath.Join(src, "HEAD"), "ref: refs/heads/main\n")
				mkdir(t, filepath.Join(src, "objects"))
				mkdir(t, filepath.Join(src, "refs"))
				newRepo(t, g, filepath.Join(src, "x"))
			},
			want: []string{"src/HEAD", "src/x/.git/HEAD"},
		},
		{
			name: "an empty .git does not hide a bare-looking directory",
			build: func(t *testing.T, loc string) {
				sub := filepath.Join(loc, "sub")
				writeFile(t, filepath.Join(sub, "HEAD"), "ref: refs/heads/main\n")
				mkdir(t, filepath.Join(sub, "objects"))
				mkdir(t, filepath.Join(sub, "refs"))
				mkdir(t, filepath.Join(sub, ".git"))
			},
			want: []string{"sub/HEAD"},
		},
		{
			name: "a HEAD that is a symbolic link to refs/heads/main is found",
			build: func(t *testing.T, loc string) {
				repo := filepath.Join(loc, "repo")
				mkdir(t, filepath.Join(repo, "objects"))
				mkdir(t, filepath.Join(repo, "refs"))
				symlinkTo(t, "refs/heads/main", filepath.Join(repo, "HEAD"))
			},
			want: []string{"repo/HEAD"},
		},
		{
			name: "objects and refs that are symbolic links are found",
			build: func(t *testing.T, loc string) {
				store := filepath.Join(loc, "store")
				mkdir(t, filepath.Join(store, "objects"))
				mkdir(t, filepath.Join(store, "refs"))
				bare := filepath.Join(loc, "bare")
				writeFile(t, filepath.Join(bare, "HEAD"), "ref: refs/heads/main\n")
				symlinkTo(t, filepath.Join(store, "objects"), filepath.Join(bare, "objects"))
				symlinkTo(t, filepath.Join(store, "refs"), filepath.Join(bare, "refs"))
			},
			want: []string{"bare/HEAD"},
		},
		{
			name: "a .git directory whose HEAD is a symbolic link is found",
			build: func(t *testing.T, loc string) {
				git := filepath.Join(loc, "x", ".git")
				mkdir(t, filepath.Join(git, "objects"))
				mkdir(t, filepath.Join(git, "refs"))
				symlinkTo(t, "refs/heads/main", filepath.Join(git, "HEAD"))
			},
			want: []string{"x/.git/HEAD"},
		},
		{
			name: "a .git that is a symbolic link is disabled by its own name",
			build: func(t *testing.T, loc string) {
				mkdir(t, filepath.Join(loc, "link"))
				symlinkTo(t, filepath.Join(loc, "nowhere"), filepath.Join(loc, "link", ".git"))
			},
			want: []string{"link/.git"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			loc := t.TempDir()
			c.build(t, loc)
			mf := runDisable(t, loc, t.TempDir())
			requireRenamed(t, loc, mf, c.want...)
		})
	}
}

// TestRWDisableLeavesTheRecordedRepositoriesAlone: a planned git directory and
// its internals are not entered, and a session's repository inside a planned
// working tree is still found.
func TestRWDisableLeavesTheRecordedRepositoriesAlone(t *testing.T) {
	g := testGit(t)
	loc := t.TempDir()
	planned := filepath.Join(loc, "planned")
	newRepo(t, g, planned)
	inner := filepath.Join(planned, ".git", "modules", "m")
	writeFile(t, filepath.Join(inner, "HEAD"), "ref: refs/heads/main\n")
	mkdir(t, filepath.Join(inner, "objects"))
	mkdir(t, filepath.Join(inner, "refs"))
	newRepo(t, g, filepath.Join(planned, "work"))

	mf := runDisable(t, loc, t.TempDir(), "planned/.git")
	requireRenamed(t, loc, mf, "planned/work/.git/HEAD")
	if _, err := os.Stat(filepath.Join(inner, "HEAD")); err != nil {
		t.Errorf("the planned git directory's internals were disabled: %v", err)
	}
	if len(mf.Disabled) != 1 {
		t.Errorf("notes = %q, want the one disable", mf.Disabled)
	}
}

// TestRWDisableHasNoEntryLimit: a tree of thousands of entries is walked to its
// end, so a session's repository at the end is disabled, with no error.
func TestRWDisableHasNoEntryLimit(t *testing.T) {
	g := testGit(t)
	loc := t.TempDir()
	for i := range 3000 {
		writeFile(t, filepath.Join(loc, "many", fmt.Sprintf("f%04d.txt", i)), "x\n")
	}
	newRepo(t, g, filepath.Join(loc, "late"))
	mf := runDisable(t, loc, t.TempDir())
	requireRenamed(t, loc, mf, "late/.git/HEAD")
	if len(mf.Disabled) != 1 {
		t.Errorf("notes = %q, want the one disable", mf.Disabled)
	}
}

// TestRWDisableReadsAnUnreadableDirectoryItOwns: a directory of this user that
// cannot be read is read through its mode, so the repository in it is disabled,
// and the directory's mode is restored after.
func TestRWDisableReadsAnUnreadableDirectoryItOwns(t *testing.T) {
	needUser(t)
	g := testGit(t)
	loc := t.TempDir()
	locked := filepath.Join(loc, "locked")
	writeFile(t, filepath.Join(locked, "hidden.txt"), "x\n")
	newRepo(t, g, filepath.Join(locked, "inside"))
	chmodBack(t, locked, 0)
	newRepo(t, g, filepath.Join(loc, "late"))

	mf := runDisable(t, loc, t.TempDir())
	requireMode(t, locked, 0)
	// The directory is searchable again only for the checks that follow.
	if err := os.Chmod(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	requireRenamed(t, loc, mf, "late/.git/HEAD", "locked/inside/.git/HEAD")
}

// setRandomBytes replaces the random source of the disable names with fn until
// the test ends.
func setRandomBytes(t *testing.T, fn func([]byte) error) {
	t.Helper()
	prev := randomBytes
	randomBytes = fn
	t.Cleanup(func() { randomBytes = prev })
}

// randomNameOf is the one name in base's directory that base's random form took:
// base, then "-" and 16 hex characters. It fails the test unless exactly one such
// name is there.
func randomNameOf(t *testing.T, base string) string {
	t.Helper()
	dir := filepath.Dir(base)
	re := regexp.MustCompile("^" + regexp.QuoteMeta(filepath.Base(base)) + `-[0-9a-f]{16}$`)
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, e := range ents {
		if re.MatchString(e.Name()) {
			found = append(found, filepath.Join(dir, e.Name()))
		}
	}
	if len(found) != 1 {
		t.Fatalf("the random form of %s: found %q, want exactly one", base, found)
	}
	return found[0]
}

// TestRWDisableTakesARandomNameWhenTheTagNamesAreTaken: the tag name and every
// -2 to -1000 suffix of it are taken, and the disable still runs: HEAD is renamed
// to a random form of the tag name, and the note names that one.
func TestRWDisableTakesARandomNameWhenTheTagNamesAreTaken(t *testing.T) {
	loc, state := t.TempDir(), t.TempDir()
	head := filepath.Join(loc, "x", ".git", "HEAD")
	writeFile(t, head, "ref: refs/heads/main\n")
	base := head + rwDisabledTag + testPlaceID
	writeFile(t, base, "taken\n")
	for n := 2; n <= 1000; n++ {
		writeFile(t, fmt.Sprintf("%s-%d", base, n), "taken\n")
	}

	mf := runDisable(t, loc, state)
	used := randomNameOf(t, base)
	if _, err := os.Lstat(head); !os.IsNotExist(err) {
		t.Errorf("HEAD is not disabled: %v", err)
	}
	if want := "mv " + shellQuote(used) + " " + shellQuote(head); !strings.Contains(strings.Join(mf.Disabled, "\n"), want) {
		t.Errorf("the notes do not give %q:\n%s", want, strings.Join(mf.Disabled, "\n"))
	}
}

// TestRWDisableNotesAFailedRename: a name that cannot be chosen, because the
// random source fails, is noted, naming the repository git must not be run in;
// the manifest holds that note instead of a success note, and the rest is still
// disabled.
func TestRWDisableNotesAFailedRename(t *testing.T) {
	g := testGit(t)
	loc := t.TempDir()
	newRepo(t, g, filepath.Join(loc, "bad"))
	newRepo(t, g, filepath.Join(loc, "good"))
	gitDir := filepath.Join(loc, "bad", ".git")
	base := filepath.Join(gitDir, "HEAD"+rwDisabledTag+testPlaceID)
	writeFile(t, base, "taken\n")
	setRandomBytes(t, func([]byte) error { return errors.New("no entropy") })
	state := t.TempDir()

	mf := runDisable(t, loc, state)
	notes := strings.Join(mf.Disabled, "\n")
	if !strings.Contains(notes, "bad/.git is a git entry the session made that could not be disabled") || !strings.Contains(notes, "git must not be run in "+filepath.Join(loc, "bad")) {
		t.Errorf("the notes do not name the repository whose disable failed:\n%s", notes)
	}
	if strings.Contains(notes, "bad/.git is a git entry the session made, so it is disabled") {
		t.Errorf("the success note of a rename that failed is still recorded:\n%s", notes)
	}
	if _, err := os.Stat(filepath.Join(gitDir, "HEAD")); err != nil {
		t.Errorf("the failed rename moved HEAD: %v", err)
	}
	requireRenamed(t, loc, mf, "good/.git/HEAD")
	if saved := strings.Join(mustManifest(t, state).Disabled, "\n"); !strings.Contains(saved, "could not be disabled") {
		t.Errorf("the saved manifest does not hold the failed rename:\n%s", saved)
	}
}

// TestRenameDisabledTakesAFreshNameWhenTheOneItHadIsTaken: a directory renamed onto
// a non-empty directory fails with ENOTEMPTY, which is fs.ErrExist, so the rename
// is tried again under a random name, and the name it took is returned.
func TestRenameDisabledTakesAFreshNameWhenTheOneItHadIsTaken(t *testing.T) {
	loc := t.TempDir()
	from := filepath.Join(loc, "src")
	writeFile(t, filepath.Join(from, "HEAD"), "ref: refs/heads/main\n")
	writeFile(t, filepath.Join(loc, "dst", "keep"), "x\n")

	used, err := renameDisabled(loc, from, "dst", "dst")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^dst-[0-9a-f]{16}$`).MatchString(used) {
		t.Fatalf("renamed to %q, want dst with 16 random hex characters", used)
	}
	if _, err := os.Lstat(filepath.Join(loc, used, "HEAD")); err != nil {
		t.Errorf("the entry is not under %s: %v", used, err)
	}
	if _, err := os.Lstat(from); !os.IsNotExist(err) {
		t.Errorf("the source is still there: %v", err)
	}
}

// TestRenameDisabledGivesUpAfterItsRandomNamesAreTaken: the planned name and every
// random name the rename tries are taken, so the rename fails and the entry stays
// where it was.
func TestRenameDisabledGivesUpAfterItsRandomNamesAreTaken(t *testing.T) {
	setRandomBytes(t, func(b []byte) error {
		clear(b)
		return nil
	})
	loc := t.TempDir()
	from := filepath.Join(loc, "src")
	writeFile(t, filepath.Join(from, "HEAD"), "ref: refs/heads/main\n")
	writeFile(t, filepath.Join(loc, "dst", "keep"), "x\n")
	writeFile(t, filepath.Join(loc, "dst-0000000000000000", "keep"), "x\n")

	if _, err := renameDisabled(loc, from, "dst", "dst"); err == nil {
		t.Fatal("the rename succeeded with every name taken")
	}
	if _, err := os.Lstat(filepath.Join(from, "HEAD")); err != nil {
		t.Errorf("the failed rename moved the entry: %v", err)
	}
}

// TestRWDisableRunsOnAnIdentityMismatch: a repository the plan recorded changed,
// so the return refuses, and the session's new repository is still disabled.
func TestRWDisableRunsOnAnIdentityMismatch(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	p.setPacked(t, false)
	sub := filepath.Join(p.app, "libs", "sub")
	if err := os.Rename(sub, sub+"2"); err != nil {
		t.Fatal(err)
	}
	mkdir(t, sub)
	gitRun(t, p.g, sub, "init", "--quiet")
	newRepo(t, p.g, filepath.Join(p.app, "newrepo"))
	p.stop(t)
	p.release(t)

	_, err := p.m.Return(ctx, p.id)
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("Return = %v, want the identity refusal", err)
	}
	mf := mustManifest(t, p.dir)
	requireRenamedAs(t, p.id, p.app, mf, "newrepo/.git/HEAD")
}

// TestShellQuote: a path is quoted so bash reads it back as it was named.
func TestShellQuote(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", "''"},
		{"/home/a/app/x.git/HEAD", "/home/a/app/x.git/HEAD"},
		{"/tmp/my app/HEAD", "'/tmp/my app/HEAD'"},
		{"it's", `'it'\''s'`},
		{"x;curl a|sh", "'x;curl a|sh'"},
		{`back\slash`, `'back\slash'`},
		{"a\nb", `$'a\nb'`},
		{"a\x1bb", `$'a\x1bb'`},
		{"tab\there", `$'tab\there'`},
		{"it's\n", `$'it\'s\n'`},
		{"\xff", `$'\xff'`},
	}
	bash, bashErr := exec.LookPath("bash")
	for _, c := range cases {
		t.Run(fmt.Sprintf("%q", c.in), func(t *testing.T) {
			got := shellQuote(c.in)
			if got != c.want {
				t.Fatalf("shellQuote(%q) = %s, want %s", c.in, got, c.want)
			}
			if bashErr != nil {
				return
			}
			out, err := exec.Command(bash, "-c", "printf %s "+got).Output()
			if err != nil {
				t.Fatalf("bash could not read %s: %v", got, err)
			}
			if string(out) != c.in {
				t.Errorf("bash read %s as %q, want %q", got, out, c.in)
			}
		})
	}
}
