package checkout

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// emptyPlaceDir makes an empty place git directory under a new temporary
// directory, as the maker's state holds one.
func emptyPlaceDir(t *testing.T) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "state", "place-git")
	mkdir(t, dst)
	return dst
}

// realPath is p with its links resolved, so two spellings of one directory
// compare equal.
func realPath(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// fileText is the content of the file at p.
func fileText(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSubcommandSkipsRepositoryOptions(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-c", "core.x=1", "--git-dir=/d", "--work-tree=/w", "status"}, "status"},
		{[]string{"--git-dir=/d", "update-ref"}, "update-ref"},
		{[]string{"log"}, "log"},
		{nil, ""},
	} {
		if got := subcommand(tc.args); got != tc.want {
			t.Errorf("subcommand(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestBuildPlaceGitDirOfABranch(t *testing.T) {
	g := rwGit(t)
	ctx := context.Background()
	person := filepath.Join(t.TempDir(), "person")
	newRepo(t, g, person)
	commit(t, g, person, "more", "y")
	// The person's configuration that must not reach the place's config.
	gitRun(t, g, person, "config", "core.hooksPath", ".githooks")
	gitRun(t, g, person, "config", "core.fsmonitor", "true")
	gitRun(t, g, person, "config", "core.custom", "kept")
	writeFile(t, filepath.Join(person, ".git", "info", "exclude"), "ignored.log\n")
	global := filepath.Join(t.TempDir(), "global-ignore")
	writeFile(t, global, "*.tmp\n")
	gitRun(t, g, person, "config", "--global", "core.excludesFile", global)
	writeFile(t, filepath.Join(person, "README"), "changed")
	writeFile(t, filepath.Join(person, "new.txt"), "new")
	writeFile(t, filepath.Join(person, "ignored.log"), "x")
	writeFile(t, filepath.Join(person, "scratch.tmp"), "x")

	dst := emptyPlaceDir(t)
	pg, err := BuildPlaceGitDir(ctx, g, person, dst, "p1")
	if err != nil {
		t.Fatal(err)
	}
	personGit := filepath.Join(person, ".git")
	head := gitRun(t, g, person, "rev-parse", "HEAD")
	if pg.Branch != "main" || pg.Head != head || pg.StartOID != head || pg.Dir != dst || pg.PlaceDir != personGit || pg.ID != "p1" {
		t.Errorf("PlaceGitDir = %+v, want branch main, head %s, dir %s, place dir %s", pg, head, dst, personGit)
	}
	if got := fileText(t, filepath.Join(dst, "HEAD")); got != "ref: refs/heads/main\n" {
		t.Errorf("HEAD = %q", got)
	}
	if len(pg.Alternates) != 1 || realPath(t, pg.Alternates[0]) != realPath(t, filepath.Join(personGit, "objects")) {
		t.Errorf("Alternates = %v, want the person's objects", pg.Alternates)
	}
	if got := fileText(t, filepath.Join(dst, "objects", "info", "alternates")); strings.TrimSpace(got) != pg.Alternates[0] {
		t.Errorf("alternates file = %q", got)
	}

	// The config is written here: the person's hooks and fsmonitor are not in
	// it, its identity and filemode are, and the global excludes is named by
	// its place path.
	cfg := func(key string) (string, error) {
		out, err := g.Run(ctx, person, "config", "--file", filepath.Join(dst, "config"), "--get", key)
		return strings.TrimSpace(string(out)), err
	}
	want := map[string]string{
		"core.repositoryformatversion": "0",
		"core.bare":                    "false",
		"core.filemode":                "true",
		"core.hookspath":               "/dev/null",
		"core.fsmonitor":               "false",
		"core.excludesfile":            filepath.Join(personGit, "info", "exclude-global"),
		"user.name":                    "Test",
		"user.email":                   "test@example.com",
	}
	for key, value := range want {
		got, err := cfg(key)
		if err != nil || got != value {
			t.Errorf("config %s = %q (%v), want %q", key, got, err, value)
		}
	}
	if _, err := cfg("core.custom"); err == nil {
		t.Error("the person's own config reached the place's config")
	}

	// The excludes: the person's file and the global one are copied.
	if got := fileText(t, filepath.Join(dst, "info", "exclude")); !strings.Contains(got, "ignored.log") {
		t.Errorf("info/exclude = %q", got)
	}
	if got := fileText(t, filepath.Join(dst, "info", "exclude-global")); !strings.Contains(got, "*.tmp") {
		t.Errorf("info/exclude-global = %q", got)
	}

	// Simulating the place: the person's tree seen through dst. The change
	// shows as a modification, the untracked file as untracked, and the
	// excluded ones are not seen (the global file is named by its place path,
	// which is not on the host, so the run gives it by -c).
	dstArgs := []string{"--git-dir=" + dst, "--work-tree=" + person}
	status := gitRun(t, g, person, append(append([]string{"-c", "core.excludesFile=" + filepath.Join(dst, "info", "exclude-global")}, dstArgs...), "status", "--porcelain")...)
	for _, w := range []string{"M README", "?? new.txt"} {
		if !strings.Contains(status, w) {
			t.Errorf("status = %q, want %q", status, w)
		}
	}
	for _, not := range []string{"ignored.log", "scratch.tmp"} {
		if strings.Contains(status, not) {
			t.Errorf("status = %q shows the excluded %s", status, not)
		}
	}
	if log := gitRun(t, g, person, append(dstArgs, "log", "--format=%s")...); !strings.Contains(log, "add more") || !strings.Contains(log, "add README") {
		t.Errorf("log through the alternates = %q", log)
	}

	// A commit made in dst lands in dst's objects; the person's refs and
	// objects are unchanged.
	refs := gitRun(t, g, person, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads")
	writeFile(t, filepath.Join(person, "more"), "z")
	gitRun(t, g, person, append(dstArgs, "add", "--", "more")...)
	gitRun(t, g, person, append(dstArgs, "commit", "--quiet", "-m", "place work")...)
	placed := gitRun(t, g, person, append(dstArgs, "rev-parse", "HEAD")...)
	if got := gitRun(t, g, person, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads"); got != refs {
		t.Errorf("the person's refs moved: %q, was %q", got, refs)
	}
	if got := gitRun(t, g, person, append(dstArgs, "cat-file", "-t", placed)...); got != "commit" {
		t.Errorf("the place's commit is %q", got)
	}
	if _, err := g.Run(ctx, person, "--git-dir="+personGit, "cat-file", "-e", placed); err == nil {
		t.Error("the place's commit landed in the person's objects")
	}

	// The start commit is pinned in the person's repository.
	if got := gitRun(t, g, person, "rev-parse", pinRefs("p1", dst)[0]); got != pg.StartOID {
		t.Errorf("the pin is %s, want %s", got, pg.StartOID)
	}
}

func TestBuildPlaceGitDirOfADetachedHead(t *testing.T) {
	g := rwGit(t)
	ctx := context.Background()
	person := filepath.Join(t.TempDir(), "person")
	newRepo(t, g, person)
	commit(t, g, person, "more", "y")
	gitRun(t, g, person, "checkout", "--quiet", "--detach", "HEAD~1")
	first := gitRun(t, g, person, "rev-parse", "HEAD")

	dst := emptyPlaceDir(t)
	pg, err := BuildPlaceGitDir(ctx, g, person, dst, "p2")
	if err != nil {
		t.Fatal(err)
	}
	if pg.Branch != "" || pg.Head != first {
		t.Errorf("PlaceGitDir = %+v, want detached at %s", pg, first)
	}
	if got := fileText(t, filepath.Join(dst, "HEAD")); got != first+"\n" {
		t.Errorf("HEAD = %q", got)
	}
	log := gitRun(t, g, person, "--git-dir="+dst, "--work-tree="+person, "log", "--format=%s")
	if !strings.Contains(log, "add README") || strings.Contains(log, "add more") {
		t.Errorf("log of the detached place = %q", log)
	}
}

func TestBuildPlaceGitDirRefusesAnUnbornHEAD(t *testing.T) {
	g := rwGit(t)
	ctx := context.Background()
	person := filepath.Join(t.TempDir(), "person")
	newUnborn(t, g, person)
	dst := emptyPlaceDir(t)
	if _, err := BuildPlaceGitDir(ctx, g, person, dst, "p3"); err == nil {
		t.Fatal("an unborn HEAD was not refused")
	}
	if ents, err := os.ReadDir(dst); err != nil || len(ents) != 0 {
		t.Errorf("the place's git directory holds %v (%v) after a refusal", ents, err)
	}
}

func TestBuildPlaceGitDirRefusesWhatItCannotCover(t *testing.T) {
	g := rwGit(t)
	ctx := context.Background()
	person := filepath.Join(t.TempDir(), "person")
	newRepo(t, g, person)
	gitRun(t, g, person, "worktree", "add", "--quiet", "-b", "wt", filepath.Join(person, "wt"))
	// A linked worktree's .git is a file: it takes AddPlaceWorktree.
	if _, err := BuildPlaceGitDir(ctx, g, filepath.Join(person, "wt"), emptyPlaceDir(t), "p4"); err == nil {
		t.Error("a linked worktree was covered as a repository")
	}
	// A destination that holds something is not one the place can use.
	dst := emptyPlaceDir(t)
	writeFile(t, filepath.Join(dst, "stray"), "x")
	if _, err := BuildPlaceGitDir(ctx, g, person, dst, "p4"); err == nil {
		t.Error("a non-empty destination was used")
	}
	if _, err := os.Stat(filepath.Join(dst, "stray")); err != nil {
		t.Errorf("the refused destination lost its content: %v", err)
	}
}
