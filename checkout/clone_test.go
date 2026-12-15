package checkout

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

const testRemote = "https://example.invalid/me/app.git"

// isolatedGit is the host's git runner with HOME and XDG_CONFIG_HOME pointing
// at empty directories, so no configuration of the machine's user is read.
func isolatedGit(t *testing.T) *Git {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	return testGit(t)
}

// commitHead commits file with content in dir and returns the commit it made.
func commitHead(t *testing.T, g *Git, dir, file, content string) string {
	t.Helper()
	commit(t, g, dir, file, content)
	return gitRun(t, g, dir, "rev-parse", "HEAD")
}

// hostAlternates points a clone's alternates back at the host's object
// directories, so git in the clone can read them: Clone leaves the place's
// paths in that file.
func hostAlternates(t *testing.T, rc ManifestRepo) {
	t.Helper()
	alt := filepath.Join(rc.Clone, ".git", "objects", "info", "alternates")
	if err := os.WriteFile(alt, []byte(strings.Join(rc.Objects, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// statusLines is git status in dir, one trimmed line per path, with each
// untracked file listed on its own.
func statusLines(t *testing.T, g *Git, dir string) []string {
	t.Helper()
	out := gitRun(t, g, dir, "status", "--porcelain", "--untracked-files=all")
	if out == "" {
		return nil
	}
	lines := strings.Split(out, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return lines
}

// writeAlternates writes lines to objDir/info/alternates.
func writeAlternates(t *testing.T, objDir string, lines ...string) {
	t.Helper()
	writeFile(t, filepath.Join(objDir, "info", "alternates"), strings.Join(lines, "\n")+"\n")
}

// relPath is to as a path relative to from.
func relPath(t *testing.T, from, to string) string {
	t.Helper()
	rel, err := filepath.Rel(from, to)
	if err != nil {
		t.Fatal(err)
	}
	return rel
}

// slotsAt is object slots whose first n slots are other directories, so the
// next directory taken is slot n.
func slotsAt(n int) *ObjectSlots {
	s := &ObjectSlots{}
	for i := range n {
		s.Slot(filepath.Join("/elsewhere", strconv.Itoa(i)))
	}
	return s
}

func TestDirtyTrackedAndUntrackedFilesReachTheClone(t *testing.T) {
	g := isolatedGit(t)
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "app")
	newRepo(t, g, repo)
	commit(t, g, repo, "a.txt", "one")
	commit(t, g, repo, "gone.txt", "bye")
	commit(t, g, repo, ".gitignore", "ignored.log\n")
	head := gitRun(t, g, repo, "rev-parse", "HEAD")
	gitRun(t, g, repo, "branch", "feature")
	gitRun(t, g, repo, "tag", "v1")
	gitRun(t, g, repo, "remote", "add", "origin", testRemote)
	gitRun(t, g, repo, "update-ref", "refs/remotes/origin/main", head)

	// The dirty state: a modified file, a deleted file, untracked files (one in
	// a subdirectory, a link, an executable), and files that are ignored by the
	// repository and by its info/exclude.
	writeFile(t, filepath.Join(repo, "a.txt"), "three")
	if err := os.Remove(filepath.Join(repo, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "sub", "new.txt"), "untracked")
	symlink(t, "a.txt", filepath.Join(repo, "link"))
	writeFile(t, filepath.Join(repo, "run.sh"), "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(repo, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "ignored.log"), "log")
	writeFile(t, filepath.Join(repo, "local.only"), "local")
	writeFile(t, filepath.Join(repo, ".git", "info", "exclude"), "local.only\n")

	beforeStatus := statusLines(t, g, repo)
	beforeHead := gitRun(t, g, repo, "rev-parse", "HEAD")
	beforeIndex := gitRun(t, g, repo, "ls-files", "-s")

	cloneDir := filepath.Join(root, "clones", "p1", "app")
	rc, err := Clone(ctx, g, "p1", repo, cloneDir, slotsAt(2), "")
	if err != nil {
		t.Fatal(err)
	}

	if want := gitRun(t, g, repo, "rev-parse", "--show-toplevel"); rc.Path != want {
		t.Errorf("Path = %q, want %q", rc.Path, want)
	}
	if rc.Clone != cloneDir {
		t.Errorf("Clone = %q, want %q", rc.Clone, cloneDir)
	}
	if want := []string{filepath.Join(repo, ".git", "objects")}; !reflect.DeepEqual(rc.Objects, want) {
		t.Errorf("Objects = %q, want %q", rc.Objects, want)
	}
	if rc.StartBranch != "refs/heads/main" || rc.StartHead != head || rc.Stash == "" {
		t.Errorf("StartBranch %q, StartHead %q, Stash %q; want refs/heads/main, %s, and a stash", rc.StartBranch, rc.StartHead, rc.Stash, head)
	}
	if rc.From != "" {
		t.Errorf("From = %q, want none", rc.From)
	}

	// The alternates hold the place's mount for the one object directory.
	alt, err := os.ReadFile(filepath.Join(cloneDir, ".git", "objects", "info", "alternates"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(alt)); got != ObjectsMount+"/2" {
		t.Errorf("alternates = %q, want %q", got, ObjectsMount+"/2")
	}

	hostAlternates(t, rc)
	wantStatus := []string{"M a.txt", "D gone.txt", "?? link", "?? run.sh", "?? sub/new.txt"}
	if got := statusLines(t, g, cloneDir); !reflect.DeepEqual(got, wantStatus) {
		t.Errorf("clone status = %q, want %q", got, wantStatus)
	}
	if got, err := os.ReadFile(filepath.Join(cloneDir, "a.txt")); err != nil || string(got) != "three" {
		t.Errorf("a.txt = %q, %v; want the modified text", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(cloneDir, "sub", "new.txt")); err != nil || string(got) != "untracked" {
		t.Errorf("sub/new.txt = %q, %v; want the untracked text", got, err)
	}
	if target, err := os.Readlink(filepath.Join(cloneDir, "link")); err != nil || target != "a.txt" {
		t.Errorf("link = %q, %v; want a link to a.txt", target, err)
	}
	if fi, err := os.Stat(filepath.Join(cloneDir, "run.sh")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("run.sh mode = %v, %v; want 0755", fi, err)
	}
	// The deleted file stays deleted, and the ignored files are not copied.
	for _, name := range []string{"gone.txt", "ignored.log", "local.only"} {
		if _, err := os.Lstat(filepath.Join(cloneDir, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is in the clone", name)
		}
	}

	if got := gitRun(t, g, cloneDir, "rev-parse", "--symbolic-full-name", "HEAD"); got != "refs/heads/main" {
		t.Errorf("clone HEAD = %q, want refs/heads/main", got)
	}
	wantRefs := map[string]string{
		"refs/heads/main":          head,
		"refs/heads/feature":       head,
		"refs/tags/v1":             head,
		"refs/remotes/origin/main": head,
	}
	if !reflect.DeepEqual(rc.StartRefs, wantRefs) {
		t.Errorf("StartRefs = %q, want %q", rc.StartRefs, wantRefs)
	}
	for key, want := range map[string]string{
		"remote.origin.url": testRemote,
		"core.hooksPath":    "/dev/null",
		"user.name":         "Test",
		"user.email":        "test@example.com",
	} {
		if got := gitRun(t, g, cloneDir, "config", "--get", key); got != want {
			t.Errorf("clone %s = %q, want %q", key, got, want)
		}
	}
	excl, err := os.ReadFile(filepath.Join(cloneDir, ".git", "info", "exclude"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(excl), "local.only\n") {
		t.Errorf("the clone's info/exclude lacks local.only")
	}
	if got, err := TreeOf(ctx, g, cloneDir); err != nil || got != rc.StartTree {
		t.Errorf("TreeOf(clone) = %q, %v; want the start tree %q", got, err, rc.StartTree)
	}

	if err := Unpin(ctx, g, repo, "p1"); err != nil {
		t.Fatal(err)
	}
	if got := statusLines(t, g, repo); !reflect.DeepEqual(got, beforeStatus) {
		t.Errorf("repository status changed: %q, was %q", got, beforeStatus)
	}
	if got := gitRun(t, g, repo, "rev-parse", "HEAD"); got != beforeHead {
		t.Errorf("repository HEAD changed: %s, was %s", got, beforeHead)
	}
	if got := gitRun(t, g, repo, "ls-files", "-s"); got != beforeIndex {
		t.Errorf("repository index changed")
	}
	if got, err := os.ReadFile(filepath.Join(repo, "a.txt")); err != nil || string(got) != "three" {
		t.Errorf("repository a.txt = %q, %v; want its own modified text", got, err)
	}
}

// TestAGloballyExcludedFileNeverReachesTheClone sets the person's global
// excludes file to list secret.txt. The file is untracked in the repository,
// and the clone must not hold it.
func TestAGloballyExcludedFileNeverReachesTheClone(t *testing.T) {
	home := t.TempDir()
	excludes := filepath.Join(home, "excludes")
	writeFile(t, excludes, "secret.txt\n")
	writeFile(t, filepath.Join(home, ".gitconfig"), "[core]\n\texcludesFile = "+excludes+"\n")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	g := testGit(t)

	root := t.TempDir()
	repo := filepath.Join(root, "app")
	newRepo(t, g, repo)
	writeFile(t, filepath.Join(repo, "secret.txt"), "token")
	writeFile(t, filepath.Join(repo, "open.txt"), "visible")

	cloneDir := filepath.Join(root, "clones", "p1", "app")
	if _, err := Clone(context.Background(), g, "p1", repo, cloneDir, &ObjectSlots{}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(cloneDir, "secret.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("secret.txt reached the clone: %v", err)
	}
	if _, err := os.ReadFile(filepath.Join(cloneDir, "open.txt")); err != nil {
		t.Errorf("open.txt did not reach the clone: %v", err)
	}
	excl, err := os.ReadFile(filepath.Join(cloneDir, ".git", "info", "exclude"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(excl), "secret.txt\n") {
		t.Errorf("the clone's info/exclude lacks the global pattern")
	}
}

// TestTheDefaultGlobalIgnoreFileReachesTheClone checks the global ignore file
// git reads when core.excludesFile is unset: $XDG_CONFIG_HOME/git/ignore, or
// $HOME/.config/git/ignore when XDG_CONFIG_HOME is unset. Its patterns must
// reach the clone's excludes. The place's git has another home, so the check
// runs there with that home, where only the clone's own excludes can name the
// file.
func TestTheDefaultGlobalIgnoreFileReachesTheClone(t *testing.T) {
	for _, tc := range []struct {
		name string
		xdg  bool // XDG_CONFIG_HOME is set, to a directory of its own
	}{
		{name: "XDG_CONFIG_HOME set", xdg: true},
		{name: "XDG_CONFIG_HOME unset", xdg: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			configDir := filepath.Join(home, ".config")
			if tc.xdg {
				configDir = filepath.Join(home, "xdg")
				t.Setenv("XDG_CONFIG_HOME", configDir)
			}
			writeFile(t, filepath.Join(configDir, "git", "ignore"), "secret.env\n")
			g := testGit(t)
			if !tc.xdg {
				g.Env = withoutVar(g.Env, "XDG_CONFIG_HOME")
			}

			ctx := context.Background()
			root := t.TempDir()
			repo := filepath.Join(root, "app")
			newRepo(t, g, repo)
			secret := filepath.Join(repo, "secret.env")
			writeFile(t, secret, "token")
			writeFile(t, filepath.Join(repo, "open.txt"), "visible")

			cloneDir := filepath.Join(root, "clones", "p-ign", "app")
			if _, err := Clone(ctx, g, "p-ign", repo, cloneDir, &ObjectSlots{}, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(filepath.Join(cloneDir, "secret.env")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("secret.env reached the clone: %v", err)
			}
			place := &Git{Path: g.Path, Env: setEnv(setEnv(g.Env, "HOME="+t.TempDir()), "XDG_CONFIG_HOME=")}
			if _, err := place.Run(ctx, cloneDir, "check-ignore", "-q", "secret.env"); err != nil {
				t.Errorf("the clone's excludes do not name secret.env: %v", err)
			}
		})
	}
}

// withoutVar is env without the entry for name.
func withoutVar(env []string, name string) []string {
	var out []string
	for _, kv := range env {
		if !strings.HasPrefix(kv, name+"=") {
			out = append(out, kv)
		}
	}
	return out
}

// TestCloneRedactsRemoteCredentials checks that a remote's URL and push URL
// reach the clone's config without the credentials in them, and that a remote
// whose URL cannot be redacted is left out of the clone whole.
func TestCloneRedactsRemoteCredentials(t *testing.T) {
	g := isolatedGit(t)
	root := t.TempDir()
	repo := filepath.Join(root, "app")
	newRepo(t, g, repo)
	gitRun(t, g, repo, "remote", "add", "origin", "https://u:tok@example.invalid/me/app.git")
	gitRun(t, g, repo, "config", "remote.origin.pushurl", "https://u:tok@example.invalid/me/push.git")
	gitRun(t, g, repo, "remote", "add", "odd", "https://example.invalid/a b")

	cloneDir := filepath.Join(root, "clones", "p-cred", "app")
	if _, err := Clone(context.Background(), g, "p-cred", repo, cloneDir, &ObjectSlots{}, ""); err != nil {
		t.Fatal(err)
	}
	cfg, err := os.ReadFile(filepath.Join(cloneDir, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(cfg)
	if strings.Contains(text, "tok") {
		t.Errorf("the clone's .git/config holds a credential:\n%s", text)
	}
	for _, want := range []string{"https://example.invalid/me/app.git", "https://example.invalid/me/push.git"} {
		if !strings.Contains(text, want) {
			t.Errorf("the clone's .git/config lacks %s:\n%s", want, text)
		}
	}
	if strings.Contains(text, `[remote "odd"]`) {
		t.Errorf("the remote whose URL cannot be redacted reached the clone:\n%s", text)
	}
}

func TestCloneOfADetachedHead(t *testing.T) {
	g := isolatedGit(t)
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "app")
	newRepo(t, g, repo)
	first := commitHead(t, g, repo, "a.txt", "one")
	commit(t, g, repo, "a.txt", "two")
	gitRun(t, g, repo, "checkout", "--quiet", "--detach", first)

	cloneDir := filepath.Join(root, "clone")
	rc, err := Clone(ctx, g, "p-d", repo, cloneDir, &ObjectSlots{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if rc.StartBranch != "" || rc.StartHead != first || rc.Stash != "" {
		t.Errorf("StartBranch %q, StartHead %q, Stash %q; want detached at %s with no stash", rc.StartBranch, rc.StartHead, rc.Stash, first)
	}
	hostAlternates(t, rc)
	if got := gitRun(t, g, cloneDir, "rev-parse", "--symbolic-full-name", "HEAD"); got != "HEAD" {
		t.Errorf("clone HEAD names %q, want a detached HEAD", got)
	}
	if got := gitRun(t, g, cloneDir, "rev-parse", "HEAD"); got != first {
		t.Errorf("clone HEAD = %s, want %s", got, first)
	}
	// Untouched, the repository's own tree and the clone's start tree match.
	if got, err := TreeOf(ctx, g, repo); err != nil || got != rc.StartTree {
		t.Errorf("TreeOf(repository) = %q, %v; want the start tree %q", got, err, rc.StartTree)
	}
	if pins := gitRun(t, g, repo, "for-each-ref", "--format=%(refname)", "refs/workspace-pin/p-d/"); pins != "refs/workspace-pin/p-d/clone/start" {
		t.Errorf("pins = %q, want only the start pin", pins)
	}
}

// TestWorktreesOfOneRepositoryKeepTheirOwnPins clones a repository and its
// linked worktree, both dirty, into one place: each clone's start and stash
// stay pinned, since the two share the repository's refs.
func TestWorktreesOfOneRepositoryKeepTheirOwnPins(t *testing.T) {
	g := isolatedGit(t)
	ctx := context.Background()
	root := t.TempDir()
	main := filepath.Join(root, "main")
	newRepo(t, g, main)
	commit(t, g, main, "a.txt", "one")
	wt := filepath.Join(root, "wt")
	gitRun(t, g, main, "worktree", "add", "--quiet", "-b", "feat", wt)
	writeFile(t, filepath.Join(main, "a.txt"), "dirty main")
	writeFile(t, filepath.Join(wt, "a.txt"), "dirty wt")

	slots := &ObjectSlots{}
	var stashes []string
	for i, repo := range []string{main, wt} {
		rc, err := Clone(ctx, g, "p1", repo, filepath.Join(root, "clones", strconv.Itoa(i)), slots, "")
		if err != nil {
			t.Fatal(err)
		}
		stashes = append(stashes, rc.Stash)
	}
	got := gitRun(t, g, main, "for-each-ref", "--format=%(refname) %(objectname)", "refs/workspace-pin/p1/")
	for i, stash := range stashes {
		if stash == "" {
			t.Fatalf("clone %d has no stash; the test needs both dirty", i)
		}
		if want := "refs/workspace-pin/p1/" + strconv.Itoa(i) + "/stash " + stash; !strings.Contains(got, want) {
			t.Errorf("pins = %q, want a line %q", got, want)
		}
	}
	if err := Unpin(ctx, g, main, "p1"); err != nil {
		t.Fatal(err)
	}
	if left := gitRun(t, g, wt, "for-each-ref", "refs/workspace-pin/p1/"); left != "" {
		t.Errorf("pins after Unpin = %q, want none", left)
	}
}

func TestCloneOfALinkedWorktree(t *testing.T) {
	g := isolatedGit(t)
	ctx := context.Background()
	root := t.TempDir()
	main := filepath.Join(root, "main")
	newRepo(t, g, main)
	commit(t, g, main, "a.txt", "one")
	wt := filepath.Join(root, "wt")
	gitRun(t, g, main, "worktree", "add", "--quiet", "-b", "feat", wt)
	writeFile(t, filepath.Join(wt, "a.txt"), "dirty")

	cloneDir := filepath.Join(root, "clone")
	rc, err := Clone(ctx, g, "p-w", wt, cloneDir, &ObjectSlots{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := gitRun(t, g, wt, "rev-parse", "--show-toplevel"); rc.Path != want {
		t.Errorf("Path = %q, want the worktree's top level %q", rc.Path, want)
	}
	common := gitRun(t, g, wt, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if want := []string{filepath.Join(common, "objects")}; !reflect.DeepEqual(rc.Objects, want) {
		t.Errorf("Objects = %q, want the common directory's %q", rc.Objects, want)
	}
	if rc.StartBranch != "refs/heads/feat" {
		t.Errorf("StartBranch = %q, want refs/heads/feat", rc.StartBranch)
	}
	hostAlternates(t, rc)
	if got := statusLines(t, g, cloneDir); !reflect.DeepEqual(got, []string{"M a.txt"}) {
		t.Errorf("clone status = %q, want the worktree's modified file", got)
	}
}

// TestCloneFromABranch is the clone started from a branch: its HEAD is the
// branch and its working tree the branch's tip, with nothing the host's working
// tree holds carried, no stash made, and the start pin at the tip.
func TestCloneFromABranch(t *testing.T) {
	g := isolatedGit(t)
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "app")
	newRepo(t, g, repo)
	commit(t, g, repo, "a.txt", "one")
	gitRun(t, g, repo, "checkout", "--quiet", "-b", "feat")
	tip := commitHead(t, g, repo, "a.txt", "two")
	gitRun(t, g, repo, "checkout", "--quiet", "main")
	// The host's working tree, which a clone from a branch does not carry.
	writeFile(t, filepath.Join(repo, "a.txt"), "dirty")
	writeFile(t, filepath.Join(repo, "untracked.txt"), "new")
	beforeStatus := statusLines(t, g, repo)

	cloneDir := filepath.Join(root, "clone")
	rc, err := Clone(ctx, g, "p-b", repo, cloneDir, &ObjectSlots{}, "feat")
	if err != nil {
		t.Fatal(err)
	}
	if rc.StartBranch != "refs/heads/feat" || rc.StartHead != tip || rc.Stash != "" || rc.From != "feat" {
		t.Errorf("StartBranch %q, StartHead %q, Stash %q, From %q; want refs/heads/feat, %s, no stash, and feat", rc.StartBranch, rc.StartHead, rc.Stash, rc.From, tip)
	}
	hostAlternates(t, rc)
	if got := gitRun(t, g, cloneDir, "rev-parse", "--symbolic-full-name", "HEAD"); got != "refs/heads/feat" {
		t.Errorf("clone HEAD = %q, want refs/heads/feat", got)
	}
	if got, err := os.ReadFile(filepath.Join(cloneDir, "a.txt")); err != nil || string(got) != "two" {
		t.Errorf("a.txt = %q, %v; want the branch's text", got, err)
	}
	if _, err := os.Lstat(filepath.Join(cloneDir, "untracked.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the host's untracked file is in the clone: %v", err)
	}
	if got := statusLines(t, g, cloneDir); got != nil {
		t.Errorf("clone status = %q, want nothing carried", got)
	}
	if got, err := TreeOf(ctx, g, cloneDir); err != nil || got != rc.StartTree {
		t.Errorf("TreeOf(clone) = %q, %v; want the start tree %q", got, err, rc.StartTree)
	}
	if pins := gitRun(t, g, repo, "for-each-ref", "--format=%(refname) %(objectname)", "refs/workspace-pin/p-b/"); pins != "refs/workspace-pin/p-b/clone/start "+tip {
		t.Errorf("pins = %q, want only the start pin at the branch tip %s", pins, tip)
	}
	if got := statusLines(t, g, repo); !reflect.DeepEqual(got, beforeStatus) {
		t.Errorf("repository status changed: %q, was %q", got, beforeStatus)
	}
}

// TestPinsAreSetAndUnpinRemovesThem checks that a clone's start and stash pins
// are in the person's repository, that the clone records them, and that Unpin
// removes them.
func TestPinsAreSetAndUnpinRemovesThem(t *testing.T) {
	g := isolatedGit(t)
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "app")
	newRepo(t, g, repo)
	writeFile(t, filepath.Join(repo, "README"), "changed")

	rc, err := Clone(ctx, g, "p-pin", repo, filepath.Join(root, "clone"), &ObjectSlots{}, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"refs/workspace-pin/p-pin/clone/start", "refs/workspace-pin/p-pin/clone/stash"}
	if !reflect.DeepEqual(rc.Pins, want) {
		t.Errorf("Pins = %q, want %q", rc.Pins, want)
	}
	if pins := gitRun(t, g, repo, "for-each-ref", "--format=%(refname)", "refs/workspace-pin/p-pin/"); pins != strings.Join(want, "\n") {
		t.Errorf("pins in the repository = %q, want %q", pins, want)
	}
	if err := Unpin(ctx, g, repo, "p-pin"); err != nil {
		t.Fatal(err)
	}
	if pins := gitRun(t, g, repo, "for-each-ref", "--format=%(refname)", "refs/workspace-pin/p-pin/"); pins != "" {
		t.Errorf("pins after Unpin = %q, want none", pins)
	}
}

// TestTreeOfOfAnUnchangedCloneIsTheStartTree checks that a clone of a clean
// repository has, before anything runs in it, the tree its start state names,
// and that the repository's own tree is the same.
func TestTreeOfOfAnUnchangedCloneIsTheStartTree(t *testing.T) {
	g := isolatedGit(t)
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "app")
	newRepo(t, g, repo)
	commit(t, g, repo, "more.txt", "y")

	rc, err := Clone(ctx, g, "p-t", repo, filepath.Join(root, "clone"), &ObjectSlots{}, "")
	if err != nil {
		t.Fatal(err)
	}
	hostAlternates(t, rc)
	if got, err := TreeOf(ctx, g, filepath.Join(root, "clone")); err != nil || got != rc.StartTree {
		t.Errorf("TreeOf(clone) = %q, %v; want the start tree %q", got, err, rc.StartTree)
	}
	if got, err := TreeOf(ctx, g, repo); err != nil || got != rc.StartTree {
		t.Errorf("TreeOf(repository) = %q, %v; want the start tree %q", got, err, rc.StartTree)
	}
	if err := Unpin(ctx, g, repo, "p-t"); err != nil {
		t.Fatal(err)
	}
}

// TestCloneDirName checks the clone directory's base name: the repository's
// base name made of safe characters, a root name for a base name with nothing
// left, and a -2, -3 suffix for each name taken.
func TestCloneDirName(t *testing.T) {
	for _, tc := range []struct {
		name, repo string
		taken      []string // names already taken, in order
		want       string
	}{
		{name: "a plain name", repo: "/home/me/app", want: "app"},
		{name: "a name taken", repo: "/home/me/app", taken: []string{"app"}, want: "app-2"},
		{name: "a name taken twice", repo: "/home/me/app", taken: []string{"app", "app-2"}, want: "app-3"},
		{name: "a space and a mark", repo: "/x/my app!", want: "my-app-"},
		{name: "a non-ASCII letter", repo: "/x/café", want: "caf-"},
		{name: "a dot", repo: "/x/.", want: "root"},
		{name: "an empty path", repo: "", want: "root"},
		{name: "a relative parent", repo: "..", want: "root"},
		{name: "a leading dot", repo: "/x/.hidden", want: "hidden"},
		{name: "a ref lock suffix", repo: "/x/app.lock", want: "app.lock-"},
		{name: "dashes and dots", repo: "/x/my-app.v2_b", want: "my-app.v2_b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taken := map[string]bool{}
			for _, name := range tc.taken {
				taken[name] = true
			}
			if got := CloneDirName(tc.repo, taken); got != tc.want {
				t.Errorf("CloneDirName(%q) = %q, want %q", tc.repo, got, tc.want)
			}
			if !taken[tc.want] {
				t.Errorf("CloneDirName(%q) did not mark %q taken", tc.repo, tc.want)
			}
		})
	}
}

// TestAnAheadSubmoduleCloneHasTheStartTree asks whether a clone of a repository
// whose submodule is checked out ahead of the commit the superproject records
// has the tree its start state names. Equal trees mean the pack step sees no
// change when the agent did nothing. The repository's own tree is logged, not
// asserted: its submodule moved, so it may differ.
func TestAnAheadSubmoduleCloneHasTheStartTree(t *testing.T) {
	g := isolatedGit(t)
	ctx := context.Background()
	root := t.TempDir()
	sub := filepath.Join(root, "lib")
	newRepo(t, g, sub)
	repo := filepath.Join(root, "app")
	newRepo(t, g, repo)
	gitRun(t, g, repo, "-c", "protocol.file.allow=always", "submodule", "add", sub, "lib")
	gitRun(t, g, repo, "commit", "--quiet", "-m", "add lib")
	// The submodule's checkout moves on; the superproject still records the old
	// commit. The checkout is a clone of lib, so it has no identity of its own.
	lib := filepath.Join(repo, "lib")
	gitRun(t, g, lib, "config", "user.name", "Test")
	gitRun(t, g, lib, "config", "user.email", "test@example.com")
	commit(t, g, lib, "more.txt", "y")

	cloneDir := filepath.Join(root, "clone")
	rc, err := Clone(ctx, g, "p-ahead", repo, cloneDir, &ObjectSlots{}, "")
	if err != nil {
		t.Fatal(err)
	}
	hostAlternates(t, rc)
	if got, err := TreeOf(ctx, g, cloneDir); err != nil || got != rc.StartTree {
		t.Errorf("TreeOf(clone) = %q, %v; want the start tree %q", got, err, rc.StartTree)
	}
	got, err := TreeOf(ctx, g, repo)
	t.Logf("TreeOf(repository) = %q, %v; the start tree is %q; equal: %t", got, err, rc.StartTree, got == rc.StartTree)
	if err := Unpin(ctx, g, repo, "p-ahead"); err != nil {
		t.Fatal(err)
	}
}

// TestWithHostObjectsReadsTheHostAndPutsThePlaceBack checks WithHostObjects, the
// one host git runs in a clone after Clone under: the clone's own git cannot
// read its start tree through the place's alternates, inside WithHostObjects
// TreeOf reads it, and the place's paths are back when fn returns or fails.
func TestWithHostObjectsReadsTheHostAndPutsThePlaceBack(t *testing.T) {
	g := isolatedGit(t)
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "app")
	newRepo(t, g, repo)
	commit(t, g, repo, "a.txt", "one")
	cloneDir := filepath.Join(root, "clone")
	rc, err := Clone(ctx, g, "p-h", repo, cloneDir, slotsAt(2), "")
	if err != nil {
		t.Fatal(err)
	}
	alt := filepath.Join(cloneDir, ".git", "objects", "info", "alternates")
	placed := ObjectsMount + "/2\n"
	if got, err := os.ReadFile(alt); err != nil || string(got) != placed {
		t.Fatalf("alternates = %q, %v; want %q", got, err, placed)
	}
	if _, err := gitText(ctx, g, cloneDir, "cat-file", "-e", rc.StartTree); err == nil {
		t.Fatal("the clone reads its start tree through the place's alternates: the test shows nothing")
	}
	err = WithHostObjects(cloneDir, rc.Objects, func() error {
		got, err := TreeOf(ctx, g, cloneDir)
		if err != nil {
			return err
		}
		if got != rc.StartTree {
			t.Errorf("TreeOf inside WithHostObjects = %s, want the start tree %s", got, rc.StartTree)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(alt); err != nil || string(got) != placed {
		t.Errorf("alternates after WithHostObjects = %q, %v; want the place's %q", got, err, placed)
	}
	boom := errors.New("boom")
	if err := WithHostObjects(cloneDir, rc.Objects, func() error { return boom }); !errors.Is(err, boom) {
		t.Errorf("WithHostObjects of a failing fn = %v, want %v", err, boom)
	}
	if got, err := os.ReadFile(alt); err != nil || string(got) != placed {
		t.Errorf("alternates after a failing fn = %q, %v; want the place's %q", got, err, placed)
	}
}

// TestTreeOfWithSeesANestedClonesHead checks the start tree of a superproject
// whose submodule's checkout is one commit ahead of the commit the superproject
// records. A place mounts the submodule's own clone at its path, so the
// superproject's add -A there sees the gitlink at that clone's HEAD. Before the
// mount, plain TreeOf gives the recorded commit and so differs from the place;
// TreeOfWith with the clone's start head gives the place's tree, which is what
// add -A and write-tree give once the clone is mounted.
func TestTreeOfWithSeesANestedClonesHead(t *testing.T) {
	g := isolatedGit(t)
	ctx := context.Background()
	root := t.TempDir()
	sub := filepath.Join(root, "lib")
	newRepo(t, g, sub)
	repo := filepath.Join(root, "app")
	newRepo(t, g, repo)
	gitRun(t, g, repo, "-c", "protocol.file.allow=always", "submodule", "add", sub, "lib")
	gitRun(t, g, repo, "commit", "--quiet", "-m", "add lib")
	// The checkout moves on; the superproject still records the old commit.
	checkout := filepath.Join(repo, "lib")
	gitRun(t, g, checkout, "config", "user.name", "Test")
	gitRun(t, g, checkout, "config", "user.email", "test@example.com")
	commitHead(t, g, checkout, "more.txt", "y")

	const id = "p-nested"
	cloneDir := filepath.Join(root, "clone")
	rc, err := Clone(ctx, g, id, repo, cloneDir, &ObjectSlots{}, "")
	if err != nil {
		t.Fatal(err)
	}
	hostAlternates(t, rc)
	libClone := filepath.Join(root, "libclone")
	subRC, err := Clone(ctx, g, id, checkout, libClone, &ObjectSlots{}, "")
	if err != nil {
		t.Fatal(err)
	}
	hostAlternates(t, subRC)
	defer func() {
		if err := Unpin(ctx, g, repo, id); err != nil {
			t.Error(err)
		}
		if err := Unpin(ctx, g, checkout, id); err != nil {
			t.Error(err)
		}
	}()

	// Before the mount, the clone's lib is an empty directory, as Make leaves it.
	libInClone := filepath.Join(cloneDir, "lib")
	mkdir(t, libInClone)
	plain, err := TreeOf(ctx, g, cloneDir)
	if err != nil {
		t.Fatal(err)
	}
	mine, err := TreeOfWith(ctx, g, cloneDir, map[string]string{"lib": subRC.StartHead})
	if err != nil {
		t.Fatal(err)
	}
	if mine == plain {
		t.Fatalf("TreeOfWith = plain TreeOf = %q: the submodule's head is not in the tree, so the test shows nothing", plain)
	}

	// The mount: the nested clone's content at lib, then add -A and write-tree
	// in a temporary index, as the agent's idle place would record them.
	gitRun(t, g, cloneDir, "clone", "--quiet", libClone, libInClone)
	tmp := filepath.Join(t.TempDir(), "index")
	env := []string{"GIT_INDEX_FILE=" + tmp}
	if _, err := gitTextWith(ctx, g, cloneDir, env, "read-tree", "HEAD"); err != nil {
		t.Fatal(err)
	}
	if _, err := gitTextWith(ctx, g, cloneDir, env, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	want, err := gitTextWith(ctx, g, cloneDir, env, "write-tree")
	if err != nil {
		t.Fatal(err)
	}
	if mine != want {
		t.Errorf("TreeOfWith before the mount = %q, want the mounted clone's tree %q (plain TreeOf %q)", mine, want, plain)
	}
}

// TestAnLFSRepositoryCloneHasTheStartTree asks whether an unchanged clone of a
// repository with an LFS-tracked file has the tree its start state names. The
// filter is set in the repository alone, as git lfs install --local sets it, so
// the clone has none. It is skipped unless git lfs is installed.
func TestAnLFSRepositoryCloneHasTheStartTree(t *testing.T) {
	g := isolatedGit(t)
	ctx := context.Background()
	if _, err := g.Run(ctx, t.TempDir(), "lfs", "version"); err != nil {
		t.Skipf("git lfs is not installed: %v", err)
	}
	root := t.TempDir()
	repo := filepath.Join(root, "app")
	newRepo(t, g, repo)
	for _, kv := range [][2]string{
		{"filter.lfs.clean", "git-lfs clean -- %f"},
		{"filter.lfs.smudge", "git-lfs smudge -- %f"},
		{"filter.lfs.process", "git-lfs filter-process"},
		{"filter.lfs.required", "true"},
	} {
		gitRun(t, g, repo, "config", kv[0], kv[1])
	}
	writeFile(t, filepath.Join(repo, ".gitattributes"), "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	writeFile(t, filepath.Join(repo, "data.bin"), "large content\n")
	gitRun(t, g, repo, "add", "--", ".gitattributes", "data.bin")
	gitRun(t, g, repo, "commit", "--quiet", "-m", "add data")

	rc, err := Clone(ctx, g, "p-lfs", repo, filepath.Join(root, "clone"), &ObjectSlots{}, "")
	if err != nil {
		t.Fatal(err)
	}
	hostAlternates(t, rc)
	if got, err := TreeOf(ctx, g, filepath.Join(root, "clone")); err != nil || got != rc.StartTree {
		t.Errorf("TreeOf(clone) = %q, %v; want the start tree %q", got, err, rc.StartTree)
	}
	if err := Unpin(ctx, g, repo, "p-lfs"); err != nil {
		t.Fatal(err)
	}
}

// TestResolveFrom checks the branch a place resumes from: an existing branch
// gives its tip, and a branch the repository lacks, an empty name, one with a
// leading dash, and names git does not take are all refused.
func TestResolveFrom(t *testing.T) {
	g := isolatedGit(t)
	ctx := context.Background()
	repo := filepath.Join(t.TempDir(), "app")
	newRepo(t, g, repo)
	gitRun(t, g, repo, "branch", "feat")
	tip := gitRun(t, g, repo, "rev-parse", "feat")
	for _, tc := range []struct {
		name, branch string
		want         string // the commit, when the name must resolve
	}{
		{name: "an existing branch", branch: "feat", want: tip},
		{name: "a branch the repository does not have", branch: "gone"},
		{name: "an empty name", branch: ""},
		{name: "a name with a leading dash", branch: "-x"},
		{name: "a name git cannot take", branch: "a..b"},
		{name: "a reflog expression", branch: "@{-1}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oid, err := ResolveFrom(ctx, g, repo, tc.branch)
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "checkout:") {
					t.Fatalf("ResolveFrom(%q) = %q, %v; want a refusal", tc.branch, oid, err)
				}
				return
			}
			if err != nil || oid != tc.want {
				t.Fatalf("ResolveFrom(%q) = %q, %v; want %s", tc.branch, oid, err, tc.want)
			}
		})
	}
}

// TestCloneRefusesAnIDThatIsNotOneName checks that an id which could reach
// another place's pins is refused before anything is made.
func TestCloneRefusesAnIDThatIsNotOneName(t *testing.T) {
	g := isolatedGit(t)
	root := t.TempDir()
	repo := filepath.Join(root, "app")
	newRepo(t, g, repo)
	for _, id := range []string{"", ".", "..", "a/b"} {
		cloneDir := filepath.Join(root, "clone-"+strconv.Itoa(len(id)))
		if _, err := Clone(context.Background(), g, id, repo, cloneDir, &ObjectSlots{}, ""); err == nil {
			t.Errorf("Clone with id %q succeeded", id)
		}
		if err := Unpin(context.Background(), g, repo, id); err == nil {
			t.Errorf("Unpin with id %q succeeded", id)
		}
		if _, err := os.Lstat(cloneDir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a refused clone with id %q left %s", id, cloneDir)
		}
	}
}

func TestCloneRefuses(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, want string
		// repo makes the repository to refuse and returns the path to clone.
		repo func(t *testing.T, g *Git, root string) string
	}{
		{
			name: "unborn HEAD",
			want: "make the first commit",
			repo: func(t *testing.T, g *Git, root string) string {
				repo := filepath.Join(root, "unborn")
				newUnborn(t, g, repo)
				return repo
			},
		},
		{
			name: "unmerged paths",
			want: "finish the merge",
			repo: func(t *testing.T, g *Git, root string) string {
				repo := filepath.Join(root, "conflict")
				newRepo(t, g, repo)
				commit(t, g, repo, "a.txt", "base")
				gitRun(t, g, repo, "checkout", "--quiet", "-b", "other")
				commit(t, g, repo, "a.txt", "theirs")
				gitRun(t, g, repo, "checkout", "--quiet", "main")
				commit(t, g, repo, "a.txt", "ours")
				if _, err := g.Run(ctx, repo, "merge", "--quiet", "other"); err == nil {
					t.Fatal("the merge did not conflict")
				}
				return repo
			},
		},
		{
			name: "not the top level",
			want: "top level",
			repo: func(t *testing.T, g *Git, root string) string {
				repo := filepath.Join(root, "app")
				newRepo(t, g, repo)
				commit(t, g, repo, "sub/x.txt", "x")
				return filepath.Join(repo, "sub")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := isolatedGit(t)
			root := t.TempDir()
			repo := tc.repo(t, g, root)
			cloneDir := filepath.Join(root, "clones", "p-r", "app")
			_, err := Clone(ctx, g, "p-r", repo, cloneDir, &ObjectSlots{}, "")
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), repo) {
				t.Fatalf("Clone(%s) = %v; want an error naming %s and %q", repo, err, repo, tc.want)
			}
			if _, serr := os.Lstat(cloneDir); !errors.Is(serr, fs.ErrNotExist) {
				t.Errorf("a refused clone left %s", cloneDir)
			}
		})
	}
}

func TestCloneRemovesItsCloneOnFailure(t *testing.T) {
	g := isolatedGit(t)
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "app")
	newRepo(t, g, repo)
	writeFile(t, filepath.Join(repo, "README"), "dirty")
	// A branch whose commit is missing: the clone exists when the fetch fails,
	// after git init.
	broken := "0123456789012345678901234567890123456789"
	if err := os.WriteFile(filepath.Join(repo, ".git", "refs", "heads", "broken"), []byte(broken+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cloneDir := filepath.Join(root, "clones", "p-f")
	if _, err := Clone(ctx, g, "p-f", repo, cloneDir, &ObjectSlots{}, ""); err == nil {
		t.Fatal("Clone took a repository with a branch whose commit is missing")
	}
	if _, err := os.Lstat(cloneDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the failed clone is still at %s", cloneDir)
	}
	if pins := gitRun(t, g, repo, "for-each-ref", "--format=%(refname)", "refs/workspace-pin/p-f/"); pins != "" {
		t.Errorf("pins after a failed clone = %q, want none", pins)
	}
}

func TestCloneBorrowsEveryAlternate(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, o [3]string)
		// want indexes objs: the repository's, then the directories it borrows,
		// in order.
		want []int
	}{
		{
			name:  "absolute",
			setup: func(t *testing.T, o [3]string) { writeAlternates(t, o[0], o[1]) },
			want:  []int{0, 1},
		},
		{
			name: "relative",
			setup: func(t *testing.T, o [3]string) {
				writeAlternates(t, o[0], relPath(t, o[0], o[1]))
			},
			want: []int{0, 1},
		},
		{
			name: "followed",
			setup: func(t *testing.T, o [3]string) {
				writeAlternates(t, o[0], relPath(t, o[0], o[1]))
				writeAlternates(t, o[1], relPath(t, o[1], o[2]))
			},
			want: []int{0, 1, 2},
		},
		{
			name:  "its own directory listed twice",
			setup: func(t *testing.T, o [3]string) { writeAlternates(t, o[0], o[0], o[1], o[1]) },
			want:  []int{0, 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := isolatedGit(t)
			root := t.TempDir()
			var objs [3]string
			for i, name := range []string{"repo", "other", "third"} {
				dir := filepath.Join(root, name)
				if i == 0 {
					newRepo(t, g, dir)
				} else {
					gitRun(t, g, root, "init", "--quiet", dir)
				}
				objs[i] = filepath.Join(dir, ".git", "objects")
			}
			repo := filepath.Join(root, "repo")
			tc.setup(t, objs)
			var want []string
			var mounts []string
			for i, o := range tc.want {
				want = append(want, objs[o])
				mounts = append(mounts, ObjectsMount+"/"+strconv.Itoa(i))
			}

			cloneDir := filepath.Join(root, "clone")
			rc, err := Clone(ctx, g, "p-b", repo, cloneDir, &ObjectSlots{}, "")
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(rc.Objects, want) {
				t.Errorf("Objects = %q, want %q", rc.Objects, want)
			}
			alt, err := os.ReadFile(filepath.Join(cloneDir, ".git", "objects", "info", "alternates"))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(string(alt)); got != strings.Join(mounts, "\n") {
				t.Errorf("alternates = %q, want %q", got, strings.Join(mounts, "\n"))
			}
			if err := Unpin(ctx, g, repo, "p-b"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestCloneStatChecks checks the clone's own config for the place: git
// compares only the whole-second mtime and size and does not trust ctime, so
// the place's first status does not rehash every file. The repository's config
// is left as it was.
func TestCloneStatChecks(t *testing.T) {
	g := isolatedGit(t)
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "app")
	newRepo(t, g, repo)
	cloneDir := filepath.Join(root, "clone")
	if _, err := Clone(ctx, g, "p-s", repo, cloneDir, &ObjectSlots{}, ""); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key, want string
	}{
		{key: "core.checkStat", want: "minimal"},
		{key: "core.trustctime", want: "false"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			if got := gitRun(t, g, cloneDir, "config", "--get", tc.key); got != tc.want {
				t.Errorf("clone %s = %q, want %q", tc.key, got, tc.want)
			}
			if _, err := g.Run(ctx, repo, "config", "--get", tc.key); err == nil {
				t.Errorf("the repository's own config has %s", tc.key)
			}
		})
	}
}

// TestTreeOf compares TreeOf with what git add -A and write-tree give on the
// repository's own index, for a worktree with a change, a deletion, an
// untracked file, and a file marked assume-unchanged or skip-worktree that
// changed all the same: the mark must not hide the change.
func TestTreeOf(t *testing.T) {
	g := isolatedGit(t)
	ctx := context.Background()
	cases := []struct {
		name string
		mark string // update-index flag set on b.txt before it changes
	}{
		{name: "plain"},
		{name: "assume unchanged", mark: "--assume-unchanged"},
		{name: "skip worktree", mark: "--skip-worktree"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "r")
			newUnborn(t, g, repo)
			commit(t, g, repo, "a.txt", "one")
			commit(t, g, repo, "b.txt", "two")
			commit(t, g, repo, "c.txt", "three")
			if tc.mark != "" {
				gitRun(t, g, repo, "update-index", tc.mark, "b.txt")
			}
			writeFile(t, filepath.Join(repo, "a.txt"), "changed")
			writeFile(t, filepath.Join(repo, "b.txt"), "changed too")
			if err := os.Remove(filepath.Join(repo, "c.txt")); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(repo, "d.txt"), "new")
			before := gitRun(t, g, repo, "ls-files", "-v", "-s")

			got, err := TreeOf(ctx, g, repo)
			if err != nil {
				t.Fatal(err)
			}
			if after := gitRun(t, g, repo, "ls-files", "-v", "-s"); after != before {
				t.Errorf("TreeOf changed the repository's own index:\n%s\nwant\n%s", after, before)
			}
			for file, want := range map[string]string{"a.txt": "changed", "b.txt": "changed too", "d.txt": "new"} {
				if blob := gitRun(t, g, repo, "cat-file", "-p", got+":"+file); blob != want {
					t.Errorf("%s in the tree = %q, want %q", file, blob, want)
				}
			}
			if names := gitRun(t, g, repo, "ls-tree", "--name-only", got); names != "a.txt\nb.txt\nd.txt" {
				t.Errorf("tree names = %q, want a.txt, b.txt and d.txt", names)
			}
		})
	}
}

// TestBorrowedDirsMatchTheClone checks that the object directories borrowedDirs
// lists are the ones Clone records for the same repository.
func TestBorrowedDirsMatchTheClone(t *testing.T) {
	g := isolatedGit(t)
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "app")
	newRepo(t, g, repo)
	other := filepath.Join(root, "other")
	gitRun(t, g, root, "init", "--quiet", other)
	writeAlternates(t, filepath.Join(repo, ".git", "objects"), relPath(t, filepath.Join(repo, ".git", "objects"), filepath.Join(other, ".git", "objects")))
	got, err := borrowedDirs(ctx, g, repo)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := Clone(ctx, g, "p-o", repo, filepath.Join(root, "clone"), &ObjectSlots{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, rc.Objects) || len(got) != 2 {
		t.Errorf("borrowedDirs = %q, Clone's Objects = %q; want the same two", got, rc.Objects)
	}
	if err := Unpin(ctx, g, repo, "p-o"); err != nil {
		t.Fatal(err)
	}
}

// TestCopyUntrackedHoldsAgainstAParentSwappedForALink checks the window between
// the check of a file's parent directories and the copy: a directory swapped
// for a link in it is not followed, so the file is not copied from outside.
func TestCopyUntrackedHoldsAgainstAParentSwappedForALink(t *testing.T) {
	base := t.TempDir()
	from := filepath.Join(base, "from")
	to := filepath.Join(base, "to")
	mkdir(t, to)
	outside := filepath.Join(base, "outside")
	writeFile(t, filepath.Join(from, "d", "f.txt"), "inside")
	writeFile(t, filepath.Join(outside, "f.txt"), "outside")
	old := copyUntrackedHook
	t.Cleanup(func() { copyUntrackedHook = old })
	copyUntrackedHook = func() {
		if err := os.RemoveAll(filepath.Join(from, "d")); err != nil {
			t.Fatal(err)
		}
		symlink(t, outside, filepath.Join(from, "d"))
	}

	err := copyUntracked(from, to, "d/f.txt")
	if err == nil {
		got, _ := os.ReadFile(filepath.Join(to, "d", "f.txt"))
		t.Fatalf("copyUntracked followed a link swapped in after its check: the clone holds %q", got)
	}
	if _, err := os.Lstat(filepath.Join(to, "d")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a refused copy made %s", filepath.Join(to, "d"))
	}
}

// TestCopyUntrackedNeverFollowsALink checks the guard on the copy: a file under
// a link in the working tree is refused, and a link is copied as a link to the
// same target, never followed.
func TestCopyUntrackedNeverFollowsALink(t *testing.T) {
	base := t.TempDir()
	from := filepath.Join(base, "from")
	to := filepath.Join(base, "to")
	mkdir(t, from)
	mkdir(t, to)
	outside := filepath.Join(base, "outside")
	writeFile(t, filepath.Join(outside, "secret.txt"), "x")
	symlink(t, outside, filepath.Join(from, "linkdir"))
	symlink(t, filepath.Join(outside, "secret.txt"), filepath.Join(from, "linkfile"))

	err := copyUntracked(from, to, "linkdir/secret.txt")
	if err == nil || !strings.Contains(err.Error(), "not followed") {
		t.Fatalf("copyUntracked under a link = %v; want a refusal naming the link", err)
	}
	if _, err := os.Lstat(filepath.Join(to, "linkdir")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a refused copy made %s", filepath.Join(to, "linkdir"))
	}
	if err := copyUntracked(from, to, "linkfile"); err != nil {
		t.Fatal(err)
	}
	target, err := os.Readlink(filepath.Join(to, "linkfile"))
	if err != nil || target != filepath.Join(outside, "secret.txt") {
		t.Errorf("linkfile = %q, %v; want a link to the same target", target, err)
	}
}
