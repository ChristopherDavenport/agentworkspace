package checkout

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// listing is the part of a Repo a walk test compares: its path relative to
// the location, why it cannot be cloned, and whether it is read-only.
type listing struct {
	path       string
	unclonable string
	readOnly   bool
}

// listed is the walk's result as listings, in the order the walk gives.
func listed(tr Tree) []listing {
	var out []listing
	for _, r := range tr.Repos {
		out = append(out, listing{path: r.Path, unclonable: r.Unclonable, readOnly: r.ReadOnly})
	}
	return out
}

// deepChain is root/c1/.../cn, the directory a repository n components below
// the root lies in.
func deepChain(root string, n int) string {
	dir := root
	for i := 1; i <= n; i++ {
		dir = filepath.Join(dir, fmt.Sprintf("c%d", i))
	}
	return dir
}

// shallowClone makes dir/name a shallow clone of a two-commit repository.
func shallowClone(t *testing.T, g *Git, dir, name string) {
	t.Helper()
	gitRun(t, g, dir, "clone", "--quiet", "--depth", "1", "file://"+upstream(t, g), name)
}

// resolvedTemp is a temporary directory with its symbolic links resolved, as
// Walk reports its location.
func resolvedTemp(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestWalk(t *testing.T) {
	g := testGit(t)
	allow := []string{"-c", "protocol.file.allow=always"}
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, root string)
		repos []listing // Path relative to the location
		deep  int
		bare  int
		err   string // a substring of the error, when the walk must fail
	}{
		{
			name:  "a repository walked at its top",
			build: func(t *testing.T, root string) { newRepo(t, g, root) },
			repos: []listing{{path: "."}},
		},
		{
			name: "a parent folder with repositories, a plain directory and a nested one",
			build: func(t *testing.T, root string) {
				newRepo(t, g, filepath.Join(root, "a"))
				newRepo(t, g, filepath.Join(root, "b"))
				mkdir(t, filepath.Join(root, "docs"))
				newRepo(t, g, filepath.Join(root, "group", "c"))
			},
			repos: []listing{{path: "a"}, {path: "b"}, {path: "group/c"}},
		},
		{
			name: "a linked worktree inside the location, ignored by its repository: found once, not read-only",
			build: func(t *testing.T, root string) {
				newRepo(t, g, root)
				commit(t, g, root, ".gitignore", ".worktrees/\n")
				gitRun(t, g, root, "worktree", "add", "--quiet", "-b", "wt", filepath.Join(root, ".worktrees", "x"))
			},
			repos: []listing{{path: "."}, {path: ".worktrees/x"}},
		},
		{
			name: "a checked-out submodule and a submodule inside it",
			build: func(t *testing.T, root string) {
				inner := upstream(t, g)
				sub := upstream(t, g)
				gitRun(t, g, sub, append(allow, "submodule", "add", "--quiet", inner, "inner")...)
				gitRun(t, g, sub, "commit", "--quiet", "-m", "inner")
				newRepo(t, g, root)
				gitRun(t, g, root, append(allow, "submodule", "add", "--quiet", sub, "sub")...)
				gitRun(t, g, root, "commit", "--quiet", "-m", "sub")
				gitRun(t, g, root, append(allow, "submodule", "update", "--quiet", "--init", "--recursive")...)
			},
			repos: []listing{{path: "."}, {path: "sub"}, {path: "sub/inner"}},
		},
		{
			name: "an untracked directory holding a repository",
			build: func(t *testing.T, root string) {
				newRepo(t, g, root)
				newRepo(t, g, filepath.Join(root, "vendor", "x"))
			},
			repos: []listing{{path: "."}, {path: "vendor/x"}},
		},
		{
			name: "an ignored directory holding an unborn repository: found, read-only, unclonable, no error",
			build: func(t *testing.T, root string) {
				newRepo(t, g, root)
				commit(t, g, root, ".gitignore", "node_modules/\n")
				newUnborn(t, g, filepath.Join(root, "node_modules", "dep"))
			},
			repos: []listing{
				{path: "."},
				{path: "node_modules/dep", unclonable: "unborn HEAD: make the first commit", readOnly: true},
			},
		},
		{
			name: "an unborn repository not below an ignored directory: refused by name",
			build: func(t *testing.T, root string) {
				newUnborn(t, g, filepath.Join(root, "a"))
			},
			err: "/a: unborn HEAD: make the first commit",
		},
		{
			name: "a repository with unmerged paths, not ignored: refused",
			build: func(t *testing.T, root string) {
				newRepo(t, g, root)
				commit(t, g, root, "f", "one")
				gitRun(t, g, root, "checkout", "--quiet", "-b", "other")
				commit(t, g, root, "f", "two")
				gitRun(t, g, root, "checkout", "--quiet", "main")
				commit(t, g, root, "f", "three")
				if _, err := g.Run(context.Background(), root, "merge", "--quiet", "other"); err == nil {
					t.Fatal("the merge did not conflict")
				}
			},
			err: "unmerged paths: finish the merge",
		},
		{
			name: "a symbolic link to a repository is not followed, a loop does not hang",
			build: func(t *testing.T, root string) {
				newRepo(t, g, filepath.Join(root, "real"))
				symlink(t, "real", filepath.Join(root, "link"))
				symlink(t, ".", filepath.Join(root, "loop"))
			},
			repos: []listing{{path: "real"}},
		},
		{
			name: "a bare repository in a parent folder is counted, not a repository",
			build: func(t *testing.T, root string) {
				newRepo(t, g, filepath.Join(root, "r"))
				gitRun(t, g, root, "init", "--quiet", "--bare", "x.git")
			},
			repos: []listing{{path: "r"}},
			bare:  1,
		},
		{
			name: "a repository at depth 8 is found",
			build: func(t *testing.T, root string) {
				newRepo(t, g, filepath.Join(root, "ok"))
				newRepo(t, g, deepChain(root, 8))
			},
			repos: []listing{{path: "ok"}, {path: "c1/c2/c3/c4/c5/c6/c7/c8"}},
		},
		{
			name: "a repository at depth 9 is not found and its directory is counted deep",
			build: func(t *testing.T, root string) {
				newRepo(t, g, filepath.Join(root, "ok"))
				newRepo(t, g, deepChain(root, 9))
			},
			repos: []listing{{path: "ok"}},
			deep:  1,
		},
		{
			name: "a folder with no repository",
			build: func(t *testing.T, root string) {
				mkdir(t, filepath.Join(root, "docs"))
				writeFile(t, filepath.Join(root, "notes.txt"), "x")
			},
			err: "holds no git repository",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := resolvedTemp(t)
			tc.build(t, root)
			tr, err := Walk(context.Background(), g, root)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("Walk = %+v, %v; want an error naming %q", tr, err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tr.Location != root {
				t.Errorf("Location = %q, want %q", tr.Location, root)
			}
			if got := listed(tr); !slices.Equal(got, tc.repos) {
				t.Errorf("repos = %+v, want %+v", got, tc.repos)
			}
			if tr.DeepDirs != tc.deep || tr.Bare != tc.bare {
				t.Errorf("DeepDirs %d, Bare %d; want %d, %d", tr.DeepDirs, tr.Bare, tc.deep, tc.bare)
			}
		})
	}
}

// TestWalkReportsIgnoredDirectories checks that a directory the repository
// ignores as a whole, such as build output, is listed in Ignored relative to
// the location, while a tracked or plain directory is not.
func TestWalkReportsIgnoredDirectories(t *testing.T) {
	g := testGit(t)
	root := resolvedTemp(t)
	newRepo(t, g, root)
	commit(t, g, root, ".gitignore", "build/\n")
	writeFile(t, filepath.Join(root, "build", "out.bin"), "x")
	writeFile(t, filepath.Join(root, "docs", "notes.txt"), "x")
	tr, err := Walk(context.Background(), g, root)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"build"}; !slices.Equal(tr.Ignored, want) {
		t.Errorf("Ignored = %q, want %q", tr.Ignored, want)
	}
}

// TestWalkRecordsTheStartOfEachRepository checks the Head, Branch and Remote
// of the repositories a walk maps onto Repo, and that a remote's URL keeps no
// user or password.
func TestWalkRecordsTheStartOfEachRepository(t *testing.T) {
	g := testGit(t)
	root := resolvedTemp(t)
	newRepo(t, g, root)
	gitRun(t, g, root, "remote", "add", "origin", "https://user:token@example.com/x.git")
	tr, err := Walk(context.Background(), g, root)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Repos) != 1 {
		t.Fatalf("repos = %+v, want the one repository", tr.Repos)
	}
	r := tr.Repos[0]
	if r.Head == "" || r.Branch != "main" {
		t.Errorf("Head %q, Branch %q; want a head and main", r.Head, r.Branch)
	}
	if r.Remote != "https://example.com/x.git" {
		t.Errorf("Remote = %q, want the URL without its user", r.Remote)
	}
}

// TestRedactRemote checks the address a Repo keeps: a URL's user and password
// are gone, a helper prefix stays, and an odd address is dropped. A local path
// or host:path with no "://" and no "@" keeps its white space, since it holds no
// userinfo; a control character drops any address.
func TestRedactRemote(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"/home/u/my repos/r.git", "/home/u/my repos/r.git"},
		{"../my repo", "../my repo"},
		{"host:my repo/r.git", "host:my repo/r.git"},
		{"hg::/home/u/my repos/r", "hg::/home/u/my repos/r"},
		{"/home/u/my repos/r\x07", ""},
		{"../my\trepo", ""},
		{"/home/u/my repos@v2/r", ""},
		{"https://host/my repo", ""},
		{"https://u:tok#en@host/r", "https://host/r"},
		{"hg::https://u:token@host/r", "hg::https://host/r"},
		{"git@github.com:o/r.git", "git@github.com:o/r.git"},
		{"https://host/r", "https://host/r"},
		{"ssh://git@host:22/r", "ssh://host:22/r"},
		{"https://u:p@a@host/r", "https://host/r"},
		{"https://u:p@[::1]/r", "https://[::1]/r"},
		{"https://u:tok::en@host/r", "https://host/r"},
		{"https://host#x/r", ""},
		{"https://host?x/r", ""},
		{"https://host/r\nx", ""},
		{"https://host /r", ""},
		{"u:tok@host:o/r.git", "host:o/r.git"},
		{"user:secret@host:o/r.git", "host:o/r.git"},
		{"u:p/q@host:o/r.git", "host:o/r.git"},
		{"u:p@a@host:o/r.git", "host:o/r.git"},
		{"hg::u:tok@host:o/r", "hg::host:o/r"},
		{"u@host:o/r.git", "u@host:o/r.git"},
		{"git@github.com:o/r.git", "git@github.com:o/r.git"},
		{"host:o/r.git", "host:o/r.git"},
		{"/srv/repo@v2", "/srv/repo@v2"},
	} {
		if got := redactRemote(tc.in); got != tc.want {
			t.Errorf("redactRemote(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestAFolderOfSiblingRepositoriesListsBoth checks a folder that is not a
// repository itself: each repository it holds is listed.
func TestAFolderOfSiblingRepositoriesListsBoth(t *testing.T) {
	g := testGit(t)
	root := resolvedTemp(t)
	newRepo(t, g, filepath.Join(root, "api"))
	newRepo(t, g, filepath.Join(root, "web"))
	tr, err := Walk(context.Background(), g, root)
	if err != nil {
		t.Fatal(err)
	}
	want := []listing{{path: "api"}, {path: "web"}}
	if got := listed(tr); !slices.Equal(got, want) {
		t.Errorf("repos = %+v, want %+v", got, want)
	}
	for _, r := range tr.Repos {
		if r.Branch != "main" || r.Head == "" {
			t.Errorf("%s: Branch %q, Head %q; want main and a head", r.Path, r.Branch, r.Head)
		}
	}
}

// TestWalkDoesNotFollowASymlinkToADirectory checks that a link to a folder
// outside the location, which holds a repository, adds nothing.
func TestWalkDoesNotFollowASymlinkToADirectory(t *testing.T) {
	g := testGit(t)
	base := resolvedTemp(t)
	newRepo(t, g, filepath.Join(base, "outside", "r"))
	loc := filepath.Join(base, "loc")
	newRepo(t, g, filepath.Join(loc, "own"))
	symlink(t, filepath.Join(base, "outside"), filepath.Join(loc, "link"))
	tr, err := Walk(context.Background(), g, loc)
	if err != nil {
		t.Fatal(err)
	}
	if want := []listing{{path: "own"}}; !slices.Equal(listed(tr), want) {
		t.Errorf("repos = %+v, want %+v: the link was followed", listed(tr), want)
	}
}

// TestWalkNeverStepsThroughALink checks a submodule path replaced by a link to
// a repository outside the location: the walk lists neither the link nor what
// it leads to. The gitlink stays in the index, as it does when a checkout is
// swapped for a link.
func TestWalkNeverStepsThroughALink(t *testing.T) {
	g := testGit(t)
	base := resolvedTemp(t)
	outside := filepath.Join(base, "outside", "r")
	newRepo(t, g, outside)
	loc := filepath.Join(base, "loc")
	app := filepath.Join(loc, "app")
	newRepo(t, g, app)
	oid := gitRun(t, g, outside, "rev-parse", "HEAD")
	gitRun(t, g, app, "update-index", "--add", "--cacheinfo", "160000,"+oid+",sub")
	gitRun(t, g, app, "commit", "--quiet", "-m", "add the submodule path")
	symlink(t, outside, filepath.Join(app, "sub"))

	tr, err := Walk(context.Background(), g, loc)
	if err != nil {
		t.Fatal(err)
	}
	if want := []listing{{path: "app"}}; !slices.Equal(listed(tr), want) {
		t.Errorf("repos = %+v, want %+v: the walk stepped through the link", listed(tr), want)
	}
}

// TestWalkRefusesALocationInsideARepository checks that a location below a
// repository's top is refused, naming the repository.
func TestWalkRefusesALocationInsideARepository(t *testing.T) {
	g := testGit(t)
	root := resolvedTemp(t)
	newRepo(t, g, root)
	docs := filepath.Join(root, "docs", "deep")
	mkdir(t, docs)
	_, err := Walk(context.Background(), g, docs)
	if err == nil || !strings.Contains(err.Error(), "lies inside the repository "+root) {
		t.Fatalf("Walk = %v; want a refusal naming the repository %s", err, root)
	}
}

// TestAShallowCloneNotIgnoredFailsTheWalk checks that a shallow clone the
// location does not ignore makes Walk fail, naming it.
func TestAShallowCloneNotIgnoredFailsTheWalk(t *testing.T) {
	g := testGit(t)
	root := resolvedTemp(t)
	shallowClone(t, g, root, "clone")
	_, err := Walk(context.Background(), g, root)
	want := "/clone: shallow clone: fetch its full history"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Walk = %v; want an error containing %q", err, want)
	}
}

// TestAShallowCloneInAnIgnoredDirectoryOfAnUntrackedFolderIsReadOnly checks
// that a repository below an ignored directory keeps its ignored mark when its
// untracked parent is walked too. The ignored directory is visited first, so
// the clone is listed read-only rather than refusing the walk.
func TestAShallowCloneInAnIgnoredDirectoryOfAnUntrackedFolderIsReadOnly(t *testing.T) {
	g := testGit(t)
	root := resolvedTemp(t)
	newRepo(t, g, root)
	commit(t, g, root, ".gitignore", "tools/cache/\n")
	writeFile(t, filepath.Join(root, "tools", "notes.txt"), "x")
	mkdir(t, filepath.Join(root, "tools", "cache"))
	shallowClone(t, g, filepath.Join(root, "tools", "cache"), "clone")
	tr, err := Walk(context.Background(), g, root)
	if err != nil {
		t.Fatal(err)
	}
	want := []listing{
		{path: "."},
		{path: "tools/cache/clone", unclonable: "shallow clone: fetch its full history", readOnly: true},
	}
	if got := listed(tr); !slices.Equal(got, want) {
		t.Errorf("repos = %+v, want %+v", got, want)
	}
}

// TestAShallowCloneInAnIgnoredDirectoryIsReadOnly checks that the same clone
// below a directory the parent repository ignores is listed read-only.
func TestAShallowCloneInAnIgnoredDirectoryIsReadOnly(t *testing.T) {
	g := testGit(t)
	root := resolvedTemp(t)
	newRepo(t, g, root)
	commit(t, g, root, ".gitignore", "vendor/\n")
	mkdir(t, filepath.Join(root, "vendor"))
	shallowClone(t, g, filepath.Join(root, "vendor"), "clone")
	tr, err := Walk(context.Background(), g, root)
	if err != nil {
		t.Fatal(err)
	}
	want := []listing{
		{path: "."},
		{path: "vendor/clone", unclonable: "shallow clone: fetch its full history", readOnly: true},
	}
	if got := listed(tr); !slices.Equal(got, want) {
		t.Errorf("repos = %+v, want %+v", got, want)
	}
}

// TestAPartialCloneNotIgnoredFailsTheWalk checks the two marks of a partial
// clone: a promisor remote, and an extensions.partialclone setting.
func TestAPartialCloneNotIgnoredFailsTheWalk(t *testing.T) {
	g := testGit(t)
	for _, key := range []string{"remote.origin.promisor", "remote.my origin.promisor", "extensions.partialclone"} {
		t.Run(key, func(t *testing.T) {
			root := resolvedTemp(t)
			newRepo(t, g, filepath.Join(root, "p"))
			value := "true"
			if key == "extensions.partialclone" {
				value = "origin"
			}
			gitRun(t, g, filepath.Join(root, "p"), "config", key, value)
			_, err := Walk(context.Background(), g, root)
			if err == nil || !strings.Contains(err.Error(), "/p: partial clone: fetch its missing objects") {
				t.Fatalf("Walk = %v; want a partial clone refusal", err)
			}
		})
	}
}

// TestAnObjectFormatOtherThanSha1FailsTheWalk checks that a SHA-256
// repository is refused, naming its format.
func TestAnObjectFormatOtherThanSha1FailsTheWalk(t *testing.T) {
	g := testGit(t)
	root := resolvedTemp(t)
	dir := filepath.Join(root, "s")
	mkdir(t, dir)
	if _, err := g.Run(context.Background(), dir, "init", "--quiet", "-b", "main", "--object-format=sha256"); err != nil {
		t.Skipf("this git cannot make a SHA-256 repository: %v", err)
	}
	gitRun(t, g, dir, "config", "user.name", "Test")
	gitRun(t, g, dir, "config", "user.email", "test@example.com")
	commit(t, g, dir, "README", "x")
	_, err := Walk(context.Background(), g, root)
	if err == nil || !strings.Contains(err.Error(), "/s: object format sha256 is not sha1") {
		t.Fatalf("Walk = %v; want a refusal naming the sha256 format", err)
	}
}

// TestWalkSkipsAnUnreadableDirectory checks that a directory this user cannot
// list is skipped and counted, so a root-owned leftover in a folder does not
// refuse the walk.
func TestWalkSkipsAnUnreadableDirectory(t *testing.T) {
	g := testGit(t)
	if os.Getuid() == 0 {
		t.Skip("root lists every directory")
	}
	dir := resolvedTemp(t)
	newRepo(t, g, filepath.Join(dir, "a"))
	locked := filepath.Join(dir, "locked")
	mkdir(t, filepath.Join(locked, "inside"))
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	tr, err := Walk(context.Background(), g, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Repos) != 1 || tr.Unreadable != 1 {
		t.Errorf("found %d repositories and %d unreadable directories, want 1 and 1", len(tr.Repos), tr.Unreadable)
	}
}

// TestWalkFindsASubmoduleWhosePathHasASpace checks that a checked-out submodule
// at a path with a space is found: the path comes from the index, not from the
// fields of a status line.
func TestWalkFindsASubmoduleWhosePathHasASpace(t *testing.T) {
	g := testGit(t)
	allow := []string{"-c", "protocol.file.allow=always"}
	root := resolvedTemp(t)
	inner := upstream(t, g)
	newRepo(t, g, root)
	gitRun(t, g, root, append(allow, "submodule", "add", "--quiet", inner, "my sub")...)
	gitRun(t, g, root, "commit", "--quiet", "-m", "sub")
	gitRun(t, g, root, append(allow, "submodule", "update", "--quiet", "--init")...)
	tr, err := Walk(context.Background(), g, root)
	if err != nil {
		t.Fatal(err)
	}
	want := []listing{{path: "."}, {path: "my sub"}}
	if got := listed(tr); !slices.Equal(got, want) {
		t.Errorf("repos = %+v, want %+v", got, want)
	}
}

// TestWalkFindsEveryGitlinkTheIndexHolds checks that a checked-out gitlink with
// no .gitmodules entry is found alongside a real submodule: the walk does not
// return only the submodule that has an entry, or none.
func TestWalkFindsEveryGitlinkTheIndexHolds(t *testing.T) {
	g := testGit(t)
	allow := []string{"-c", "protocol.file.allow=always"}
	root := resolvedTemp(t)
	inner := upstream(t, g)
	newRepo(t, g, root)
	gitRun(t, g, root, append(allow, "submodule", "add", "--quiet", inner, "real")...)
	gitRun(t, g, root, "commit", "--quiet", "-m", "real")
	loose := filepath.Join(root, "loose")
	newRepo(t, g, loose)
	head := gitRun(t, g, loose, "rev-parse", "HEAD")
	gitRun(t, g, root, "update-index", "--add", "--cacheinfo", "160000,"+head+",loose")
	tr, err := Walk(context.Background(), g, root)
	if err != nil {
		t.Fatal(err)
	}
	want := []listing{{path: "."}, {path: "loose"}, {path: "real"}}
	if got := listed(tr); !slices.Equal(got, want) {
		t.Errorf("repos = %+v, want %+v", got, want)
	}
}

// TestWalkRefusesABrokenGitDirectory checks that a directory whose .git git
// does not take as its own repository is unclonable, "not a repository", so an
// unignored one refuses the walk by name.
func TestWalkRefusesABrokenGitDirectory(t *testing.T) {
	g := testGit(t)
	for _, tc := range []struct {
		name   string
		broken func(t *testing.T, dir string)
	}{
		{"an empty .git directory", func(t *testing.T, dir string) {
			mkdir(t, filepath.Join(dir, ".git"))
		}},
		{"a .git directory with garbage HEAD", func(t *testing.T, dir string) {
			newRepo(t, g, dir)
			writeFile(t, filepath.Join(dir, ".git", "HEAD"), "garbage\n")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := resolvedTemp(t)
			newRepo(t, g, filepath.Join(root, "a"))
			tc.broken(t, filepath.Join(root, "b"))
			_, err := Walk(context.Background(), g, root)
			if err == nil || !strings.Contains(err.Error(), "/b: not a repository") {
				t.Fatalf("Walk = %v; want a refusal naming /b: not a repository", err)
			}
		})
	}
}

// TestAnIgnoredBrokenGitDirectoryIsReadOnly checks that the same broken .git
// below a directory the parent repository ignores is listed read-only, with
// its reason, and does not refuse the walk.
func TestAnIgnoredBrokenGitDirectoryIsReadOnly(t *testing.T) {
	g := testGit(t)
	root := resolvedTemp(t)
	newRepo(t, g, root)
	commit(t, g, root, ".gitignore", "b/\n")
	mkdir(t, filepath.Join(root, "b", ".git"))
	tr, err := Walk(context.Background(), g, root)
	if err != nil {
		t.Fatal(err)
	}
	want := []listing{
		{path: "."},
		{path: "b", unclonable: "not a repository", readOnly: true},
	}
	if got := listed(tr); !slices.Equal(got, want) {
		t.Errorf("repos = %+v, want %+v", got, want)
	}
}

// TestWalkRefusesALocationGitWillNotOpen checks that a location whose own .git
// git refuses makes Walk fail with git's answer, instead of treating the
// location as a plain folder. GIT_TEST_ASSUME_DIFFERENT_OWNER makes git act as
// if another user owned the repository; a git that ignores it skips the test.
func TestWalkRefusesALocationGitWillNotOpen(t *testing.T) {
	g := testGit(t)
	root := resolvedTemp(t)
	newRepo(t, g, root)
	refused := *g
	refused.Env = append(slices.Clone(g.Env), "GIT_TEST_ASSUME_DIFFERENT_OWNER=1")
	out, err := refused.Run(context.Background(), root, "rev-parse", "--show-toplevel")
	if err == nil && strings.TrimSpace(string(out)) != "" {
		t.Skip("this git does not honour GIT_TEST_ASSUME_DIFFERENT_OWNER")
	}
	_, err = Walk(context.Background(), &refused, root)
	if err == nil || strings.Contains(err.Error(), errNoRepository.Error()) {
		t.Fatalf("Walk = %v; want git's refusal of the location's repository", err)
	}
}

// TestAnUnbornCheckFailureIsAnErrorNotUnborn checks that only git's answer "no"
// makes a HEAD unborn. A shim git fails the HEAD check with status 128, and the
// walk must report that failure, not an unborn repository.
func TestAnUnbornCheckFailureIsAnErrorNotUnborn(t *testing.T) {
	g := testGit(t)
	root := resolvedTemp(t)
	newRepo(t, g, root)
	shim := filepath.Join(t.TempDir(), "git")
	writeFile(t, shim, "#!/bin/sh\n"+
		"case \"$*\" in\n"+
		"*\"--verify HEAD\"*) echo 'fatal: injected failure' >&2; exit 128;;\n"+
		"esac\n"+
		"exec '"+g.Path+"' \"$@\"\n")
	if err := os.Chmod(shim, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := Walk(context.Background(), &Git{Path: shim, Env: g.Env}, root)
	if err == nil || strings.Contains(err.Error(), "unborn") || !strings.Contains(err.Error(), "injected failure") {
		t.Fatalf("Walk = %v; want git's failure named, not an unborn HEAD", err)
	}
}
