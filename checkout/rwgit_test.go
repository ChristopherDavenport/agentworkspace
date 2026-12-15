package checkout

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFinishForPlaceNamesTheSlots: after BuildPlaceGitDir the alternates name
// the person's object directory; FinishForPlace rewrites them to the place's
// paths, one line per directory in order, and refuses a directory the place
// does not mount, writing nothing.
func TestFinishForPlaceNamesTheSlots(t *testing.T) {
	g := rwGit(t)
	ctx := context.Background()
	person := filepath.Join(t.TempDir(), "person")
	newRepo(t, g, person)
	dst := emptyPlaceDir(t)
	pg, err := BuildPlaceGitDir(ctx, g, person, dst, "p7")
	if err != nil {
		t.Fatal(err)
	}
	alt := filepath.Join(dst, "objects", "info", "alternates")
	other := "/elsewhere/objects"
	for _, tc := range []struct {
		name    string
		objects []string
		places  map[string]string
		want    string
		wantErr bool
	}{
		{name: "the person's objects at slot 0", objects: pg.Alternates,
			places: map[string]string{pg.Alternates[0]: "/checkout/objects/0"}, want: "/checkout/objects/0\n"},
		{name: "two directories in order", objects: []string{pg.Alternates[0], other},
			places: map[string]string{pg.Alternates[0]: "/checkout/objects/0", other: "/checkout/objects/1"},
			want:   "/checkout/objects/0\n/checkout/objects/1\n"},
		{name: "a directory with no place", objects: []string{pg.Alternates[0], other},
			places: map[string]string{pg.Alternates[0]: "/checkout/objects/0"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := fileText(t, alt)
			err := FinishForPlace(dst, tc.objects, tc.places)
			if (err != nil) != tc.wantErr {
				t.Fatalf("FinishForPlace = %v, want error %v", err, tc.wantErr)
			}
			if tc.wantErr {
				if got := fileText(t, alt); got != before {
					t.Errorf("alternates changed on refusal: %q", got)
				}
				return
			}
			if got := fileText(t, alt); got != tc.want {
				t.Errorf("alternates = %q, want %q", got, tc.want)
			}
		})
	}
}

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

func TestAddPlaceWorktree(t *testing.T) {
	g := rwGit(t)
	ctx := context.Background()
	person := filepath.Join(t.TempDir(), "person")
	newRepo(t, g, person)
	commit(t, g, person, "more", "y")
	wt := filepath.Join(person, "wt")
	gitRun(t, g, person, "worktree", "add", "--quiet", "-b", "wt", wt)
	wtHead := gitRun(t, g, wt, "rev-parse", "HEAD")

	dst := emptyPlaceDir(t)
	pg, err := BuildPlaceGitDir(ctx, g, person, dst, "p5")
	if err != nil {
		t.Fatal(err)
	}
	generated, err := AddPlaceWorktree(ctx, g, pg, wt, "wt", fileText(t, filepath.Join(wt, ".git")))
	if err != nil {
		t.Fatal(err)
	}
	if want := "gitdir: " + filepath.Join(person, ".git", "worktrees", "wt") + "\n"; generated != want {
		t.Errorf("generated .git = %q, want %q", generated, want)
	}
	wd := filepath.Join(dst, "worktrees", "wt")
	for file, want := range map[string]string{
		"HEAD":      "ref: refs/heads/wt\n",
		"commondir": "../..\n",
		"gitdir":    filepath.Join(wt, ".git") + "\n",
	} {
		if got := fileText(t, filepath.Join(wd, file)); got != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}

	// The worktree's status through the place's directory: its change shows,
	// and its commondir resolves to the place's git directory.
	writeFile(t, filepath.Join(wt, "README"), "changed")
	if status := gitRun(t, g, wt, "--git-dir="+wd, "--work-tree="+wt, "status", "--porcelain"); !strings.Contains(status, "M README") {
		t.Errorf("status of the worktree = %q", status)
	}
	common := gitRun(t, g, wt, "--git-dir="+wd, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if realPath(t, common) != realPath(t, dst) {
		t.Errorf("the worktree's common directory is %s, want %s", common, dst)
	}
	// The worktree's commit is pinned under its own key.
	if got := gitRun(t, g, person, "rev-parse", pinRefs("p5", filepath.Join(dst, "worktrees", "worktree-wt"))[0]); got != wtHead {
		t.Errorf("the worktree's pin is %s, want %s", got, wtHead)
	}

	// A .git file that is not the one on disk, or names another directory, is
	// refused and leaves nothing behind.
	if _, err := AddPlaceWorktree(ctx, g, pg, wt, "other", "gitdir: /elsewhere\n"); err == nil {
		t.Error("a .git file that is not on disk was accepted")
	}
	if _, err := os.Lstat(filepath.Join(dst, "worktrees", "other")); err == nil {
		t.Error("a refused worktree left its directory")
	}
}

func TestAddPlaceModule(t *testing.T) {
	g := rwGit(t)
	ctx := context.Background()
	sub := upstream(t, g)
	person := filepath.Join(t.TempDir(), "person")
	newRepo(t, g, person)
	gitRun(t, g, person, "-c", "protocol.file.allow=always", "submodule", "add", "--quiet", sub, "sub")
	subDir := filepath.Join(person, "sub")
	subHead := gitRun(t, g, subDir, "rev-parse", "HEAD")

	dst := emptyPlaceDir(t)
	pg, err := BuildPlaceGitDir(ctx, g, person, dst, "p6")
	if err != nil {
		t.Fatal(err)
	}
	generated, err := AddPlaceModule(ctx, g, pg, "sub", "sub")
	if err != nil {
		t.Fatal(err)
	}
	modPlace := filepath.Join(person, ".git", "modules", "sub")
	if want := "gitdir: " + modPlace + "\n"; generated != want {
		t.Errorf("generated .git = %q, want %q", generated, want)
	}
	md := filepath.Join(dst, "modules", "sub")
	if got := fileText(t, filepath.Join(md, "HEAD")); got != "ref: refs/heads/main\n" {
		t.Errorf("the module's HEAD = %q", got)
	}

	// The submodule's change shows through its own place directory, and its
	// history comes through the alternates to the person's module objects.
	writeFile(t, filepath.Join(subDir, "README"), "changed")
	args := []string{"--git-dir=" + md, "--work-tree=" + subDir}
	if status := gitRun(t, g, subDir, append(args, "status", "--porcelain")...); !strings.Contains(status, "M README") {
		t.Errorf("status of the submodule = %q", status)
	}
	if log := gitRun(t, g, subDir, append(args, "log", "--format=%s")...); !strings.Contains(log, "add more") {
		t.Errorf("log of the submodule = %q", log)
	}
	// Its start commit is pinned in its own repository.
	if got := gitRun(t, g, subDir, "rev-parse", pinRefs("p6", md)[0]); got != subHead {
		t.Errorf("the module's pin is %s, want %s", got, subHead)
	}

	// Not a submodule, and a path out of the tree: refused.
	for _, bad := range []string{"README", "../person", "nothere"} {
		if _, err := AddPlaceModule(ctx, g, pg, bad, "sub"); err == nil {
			t.Errorf("AddPlaceModule(%q) was accepted", bad)
		}
	}
	if _, err := os.Lstat(filepath.Join(dst, "modules", "nothere")); err == nil {
		t.Error("a refused module left its directory")
	}
}
