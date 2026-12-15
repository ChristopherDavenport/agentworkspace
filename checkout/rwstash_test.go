package checkout

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// stashTwice commits tracked.txt in app with "one", then stashChanges.
func stashTwice(t *testing.T, g *Git, app string) {
	t.Helper()
	commit(t, g, app, "tracked.txt", "one\n")
	stashChanges(t, g, app)
}

// stashChanges leaves two stashes of tracked.txt, whose committed text is "one":
// stash@{0} holds "three" and stash@{1} holds "two". The tree is clean after.
func stashChanges(t *testing.T, g *Git, app string) {
	t.Helper()
	writeFile(t, filepath.Join(app, "tracked.txt"), "two\n")
	gitRun(t, g, app, "stash", "push", "-q", "-m", "two")
	writeFile(t, filepath.Join(app, "tracked.txt"), "three\n")
	gitRun(t, g, app, "stash", "push", "-q", "-m", "three")
}

// TestStashScriptNamesEachStashAndBundlesIt runs StashScript over a repository
// with two stashes: each is pointed at its refs/agentworkspace-stash/<n>, refs/stash
// is left alone, the count is reported, and a bundle of the temporary refs holds
// both.
func TestStashScriptNamesEachStashAndBundlesIt(t *testing.T) {
	g := testGit(t)
	app := filepath.Join(t.TempDir(), "app")
	newRepo(t, g, app)
	stashTwice(t, g, app)
	tip := gitRun(t, g, app, "rev-parse", "refs/stash")
	list := strings.Fields(gitRun(t, g, app, "reflog", "show", "--format=%H", "refs/stash"))
	if len(list) != 2 {
		t.Fatalf("reflog lists %d stashes, want 2", len(list))
	}

	out, status := runSh(t, scriptEnv(t), nil, StashScript, StashArgs(app)...)
	if status != 0 {
		t.Fatalf("StashScript exit %d", status)
	}
	n, err := ParseStash(out, app)
	if err != nil || n != 2 {
		t.Fatalf("ParseStash = %d, %v; want 2", n, err)
	}
	for i, want := range list {
		if got := gitRun(t, g, app, "rev-parse", stashRefPrefix+strconv.Itoa(i)); got != want {
			t.Errorf("%s%d = %s, want stash@{%d} %s", stashRefPrefix, i, got, i, want)
		}
	}
	if got := gitRun(t, g, app, "rev-parse", "refs/stash"); got != tip {
		t.Errorf("refs/stash moved from %s to %s", tip, got)
	}

	moved := []string{stashRefPrefix + "0", stashRefPrefix + "1"}
	bundle, status := runSh(t, scriptEnv(t), BundleInput(moved, nil), BundleScript, BundleArgs(app)...)
	if status != 0 {
		t.Fatalf("BundleScript exit %d", status)
	}
	path := filepath.Join(t.TempDir(), "stashes.bundle")
	if err := os.WriteFile(path, bundle, 0o600); err != nil {
		t.Fatal(err)
	}
	heads := gitRun(t, g, app, "bundle", "list-heads", path)
	for _, ref := range moved {
		if !strings.Contains(heads, " "+ref) {
			t.Errorf("the bundle does not hold %s:\n%s", ref, heads)
		}
	}
}

// TestStashScriptCountsNoStashAndReplacesAnEarlierRun: a repository with no stash
// is counted 0 and gets no temporary ref. After a stash is dropped, a second run
// names only the stash there is, so the first run's ref for the dropped one is
// gone.
func TestStashScriptCountsNoStashAndReplacesAnEarlierRun(t *testing.T) {
	g := testGit(t)
	app := filepath.Join(t.TempDir(), "app")
	newRepo(t, g, app)
	out, status := runSh(t, scriptEnv(t), nil, StashScript, StashArgs(app)...)
	if n, err := ParseStash(out, app); status != 0 || err != nil || n != 0 {
		t.Fatalf("no stash: exit %d, ParseStash = %d, %v; want 0", status, n, err)
	}
	if refs := gitRun(t, g, app, "for-each-ref", "--format=%(refname)", "refs/agentworkspace-stash/"); refs != "" {
		t.Errorf("a repository with no stash got refs %q", refs)
	}

	stashTwice(t, g, app)
	if _, status := runSh(t, scriptEnv(t), nil, StashScript, StashArgs(app)...); status != 0 {
		t.Fatalf("StashScript exit %d", status)
	}
	gitRun(t, g, app, "stash", "drop", "-q", "stash@{0}")
	out, status = runSh(t, scriptEnv(t), nil, StashScript, StashArgs(app)...)
	if n, err := ParseStash(out, app); status != 0 || err != nil || n != 1 {
		t.Fatalf("after a drop: exit %d, ParseStash = %d, %v; want 1", status, n, err)
	}
	if refs := gitRun(t, g, app, "for-each-ref", "--format=%(refname)", "refs/agentworkspace-stash/"); refs != stashRefPrefix+"0" {
		t.Errorf("after a drop the temporary refs are %q, want only %s0", refs, stashRefPrefix)
	}
}

// scriptDocker runs the pack scripts of a place on this machine, over the
// person's paths, so a return's pack and landing run real git. Its kill script
// answers 0 and signals nothing. Every other command is the inner docker's.
type scriptDocker struct {
	container.Docker
	t *testing.T
}

// Run runs a pack script through runPackScript and gives any other command to the
// inner docker.
func (s scriptDocker) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	for i := 0; i+2 < len(args); i++ {
		if args[i] != "/bin/sh" || args[i+1] != "-c" {
			continue
		}
		script := args[i+2]
		if script == KillScript {
			return 0, nil
		}
		if !isPackScript(script) || i+4 > len(args) {
			break
		}
		return runPackScript(s.t, script, args[i+4:], stdin, stdout, stderr), nil
	}
	return s.Docker.Run(ctx, args, stdin, stdout, stderr)
}

// isPackScript is whether script is one of the pack's scripts scriptDocker runs.
func isPackScript(script string) bool {
	switch script {
	case StashScript, CommitScript, RefsScript, BeyondScript, BundleScript:
		return true
	}
	return false
}

// runPackScript runs script under /bin/sh with args, stdin, stdout and stderr, in
// the environment scriptEnv gives, and returns its exit status.
func runPackScript(t *testing.T, script string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	t.Helper()
	cmd := exec.Command("/bin/sh", append([]string{"-c", script, "sh"}, args...)...)
	cmd.Env = scriptEnv(t)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	if err != nil {
		t.Error(err)
		return 1
	}
	return 0
}

// newRWPlacedScripts is newRWPlaced with the pack's scripts run on this machine
// (scriptDocker), so a return packs and lands for real.
func newRWPlacedScripts(t *testing.T, prep func(app string)) *rwPlaced {
	t.Helper()
	g := testGit(t)
	root := t.TempDir()
	app, _ := rwFixtureRepo(t, g, root)
	if prep != nil {
		prep(app)
	}
	d := newFakeDocker()
	m := makerIn(t, g, root, d)
	sd := newSweepDocker(&packDocker{fakeDocker: d})
	m.o.Docker = scriptDocker{Docker: sd, t: t}
	req := makeRequest(app)
	req.Mode = agentworkspace.ModeRW
	made, err := m.Make(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	dir := onlyPlace(t, filepath.Join(root, "state"))
	return &rwPlaced{g: g, m: m, sd: sd, root: root, app: app, dir: dir, id: made.ID}
}

// repoIndex is the index in mf of the repository at path.
func repoIndex(t *testing.T, mf Manifest, path string) int {
	t.Helper()
	for i, mr := range mf.Repos {
		if mr.Path == path {
			return i
		}
	}
	t.Fatalf("the manifest has no repository %s", path)
	return -1
}

// TestRWReturnLandsEachStashAndNotesTheApplyCommand: the person stashes two
// changes while the place runs. The return lands them as workspace/<id>/stash/0
// and /1, names the apply command for stash/0 in a note, and that command restores
// the file the newest stash holds.
func TestRWReturnLandsEachStashAndNotesTheApplyCommand(t *testing.T) {
	ctx := context.Background()
	g := testGit(t)
	p := newRWPlacedScripts(t, func(app string) { commit(t, g, app, "tracked.txt", "one\n") })
	stashChanges(t, p.g, p.app)
	p.release(t)

	out, err := p.m.Return(ctx, p.id)
	if err != nil {
		t.Fatalf("Return: %v", err)
	}
	branch0 := "workspace/" + p.id + "/stash/0"
	want := "git -C " + shellQuote(p.app) + " stash apply " + branch0
	if notes := strings.Join(out.Notes, "\n"); !strings.Contains(notes, want) {
		t.Errorf("the notes do not give %q:\n%s", want, notes)
	}
	for _, n := range []string{"0", "1"} {
		gitRun(t, p.g, p.app, "rev-parse", "--verify", "refs/heads/workspace/"+p.id+"/stash/"+n)
	}
	gitRun(t, p.g, p.app, "stash", "apply", "-q", branch0)
	got, err := os.ReadFile(filepath.Join(p.app, "tracked.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "three\n" {
		t.Errorf("after the apply tracked.txt = %q, want the newest stash's %q", got, "three\n")
	}
	if mf := mustManifest(t, p.dir); stashCount(mf.Repos[repoIndex(t, mf, p.app)]) != 2 {
		t.Errorf("the manifest does not record two stashes for %s", p.app)
	}
}

// TestRWReturnDoesNotLandAStashThatWasThereAtStart: the two stashes were in the
// person's repository before the place was made. They are the person's already:
// the return lands nothing, names no stash, and the repository is clean.
func TestRWReturnDoesNotLandAStashThatWasThereAtStart(t *testing.T) {
	ctx := context.Background()
	g := testGit(t)
	p := newRWPlacedScripts(t, func(app string) { stashTwice(t, g, app) })
	p.release(t)

	out, err := p.m.Return(ctx, p.id)
	if err != nil {
		t.Fatalf("Return: %v", err)
	}
	if notes := strings.Join(out.Notes, "\n"); strings.Contains(notes, "stashed") {
		t.Errorf("the notes name a stash the place made:\n%s", notes)
	}
	if refs := gitRun(t, p.g, p.app, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/"); refs != "" {
		t.Errorf("a stash that was there at start landed as %q", refs)
	}
}

// TestAStashedRepositoryIsNotClean: a repository that landed with no branch moved
// but with a stash is not clean, so its git directory and its pins are kept. A
// landed repository with no stash is clean.
func TestAStashedRepositoryIsNotClean(t *testing.T) {
	one := 1
	if !isClean(ManifestRepo{Landed: true}) {
		t.Error("a landed repository with no stash is not clean")
	}
	if isClean(ManifestRepo{Landed: true, Stashes: &one}) {
		t.Error("a landed repository with a stash is clean")
	}
	if !keepsClone(ManifestRepo{Landed: true, Stashes: &one, Bundle: "/b.bundle"}) {
		t.Error("a repository with a stash and a saved bundle does not keep its git directory")
	}
	zero := 0
	if !isClean(ManifestRepo{Landed: true, Stashes: &zero}) {
		t.Error("a repository whose pack counted no stash is not clean")
	}
}

// TestRWAbandonKeepsAStashedRepositoryGitDirAndNamesIt: an abandon of a place whose
// repository was packed with a stash keeps that repository's place git directory and
// bundle, and its note names the directory, the stash and the fetch command.
func TestRWAbandonKeepsAStashedRepositoryGitDirAndNamesIt(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	p.setPacked(t, false)
	mf := mustManifest(t, p.dir)
	i := repoIndex(t, mf, p.app)
	one := 1
	mf.Repos[i].Stashes = &one
	if err := WriteManifest(p.dir, mf); err != nil {
		t.Fatal(err)
	}
	gd := filepath.Join(p.dir, filepath.FromSlash(mf.Repos[i].GitDir))
	bundle := mf.Repos[i].Bundle
	p.stop(t)
	p.release(t)

	out, err := p.m.Abandon(ctx, p.id)
	if err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	if _, err := os.Stat(gd); err != nil {
		t.Errorf("the stashed repository's git directory was removed: %v", err)
	}
	if _, err := os.Stat(bundle); err != nil {
		t.Errorf("the stashed repository's bundle was removed: %v", err)
	}
	notes := strings.Join(out.Notes, "\n")
	for _, want := range []string{"stashed", shellQuote(gd), "fetch " + shellQuote(bundle) + " 'refs/agentworkspace-stash/*:refs/heads/recovered-stash/*'"} {
		if !strings.Contains(notes, want) {
			t.Errorf("the notes do not contain %q:\n%s", want, notes)
		}
	}
}

// TestRWAbandonCountsAStashTheFilesShow: a repository no pack counted, whose place
// git directory holds a refs/stash file, is kept with its directory, as a counted
// one is.
func TestRWAbandonCountsAStashTheFilesShow(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	p.setPacked(t, false)
	mf := mustManifest(t, p.dir)
	i := repoIndex(t, mf, p.app)
	gd := filepath.Join(p.dir, filepath.FromSlash(mf.Repos[i].GitDir))
	writeFile(t, filepath.Join(gd, "refs", "stash"), "0123456789abcdef0123456789abcdef01234567\n")
	p.stop(t)
	p.release(t)

	out, err := p.m.Abandon(ctx, p.id)
	if err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	if _, err := os.Stat(gd); err != nil {
		t.Errorf("the repository with a refs/stash file lost its git directory: %v", err)
	}
	if notes := strings.Join(out.Notes, "\n"); !strings.Contains(notes, "stashed") {
		t.Errorf("the notes do not say the changes were stashed:\n%s", notes)
	}
	if got := mustManifest(t, p.dir).Repos[i]; got.Stashes == nil || *got.Stashes != 1 {
		t.Errorf("the counted stashes are %v, want 1", got.Stashes)
	}
}

// TestRWAbandonKeepsAStashCountThatFailsAsUnknown: a repository no pack counted
// whose stash reflog is a FIFO cannot be counted. The abandon goes on, its git
// directory is kept, a note says the count failed, and no count is recorded.
func TestRWAbandonKeepsAStashCountThatFailsAsUnknown(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	p.setPacked(t, false)
	mf := mustManifest(t, p.dir)
	i := repoIndex(t, mf, p.app)
	gd := filepath.Join(p.dir, filepath.FromSlash(mf.Repos[i].GitDir))
	mkdir(t, filepath.Join(gd, "logs", "refs"))
	mkfifo(t, filepath.Join(gd, "logs", "refs", "stash"))
	p.stop(t)
	p.release(t)

	out, err := p.m.Abandon(ctx, p.id)
	if err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	if _, err := os.Stat(gd); err != nil {
		t.Errorf("the repository whose stashes could not be counted lost its git directory: %v", err)
	}
	if notes := strings.Join(out.Notes, "\n"); !strings.Contains(notes, "could not count the stashes of ") || !strings.Contains(notes, "its place git directory is kept") {
		t.Errorf("the notes do not say the stashes could not be counted:\n%s", notes)
	}
	if got := mustManifest(t, p.dir).Repos[i]; got.Stashes != nil {
		t.Errorf("the failed count was recorded as %d, want none", *got.Stashes)
	}
}

// TestRWAbandonWithoutAStashPrunesEveryGitDir: an abandon of a place with no
// stash anywhere removes each repository's place git directory, as before.
func TestRWAbandonWithoutAStashPrunesEveryGitDir(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	p.setPacked(t, false)
	mf := mustManifest(t, p.dir)
	p.stop(t)
	p.release(t)

	if _, err := p.m.Abandon(ctx, p.id); err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	for _, mr := range mf.Repos {
		if mr.GitDir == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(p.dir, filepath.FromSlash(mr.GitDir))); !os.IsNotExist(err) {
			t.Errorf("%s: the git directory %s is kept (%v), want it pruned", mr.Path, mr.GitDir, err)
		}
	}
}

// TestRWReportHeadNamesTheBranchHEADMovedTo: a repository whose HEAD names a landed
// branch reports that branch and its commit. Whose HEAD is on the start branch
// reports the start branch's landing, when it landed. Neither gives ok false.
func TestRWReportHeadNamesTheBranchHEADMovedTo(t *testing.T) {
	ctx := context.Background()
	g := testGit(t)
	app := filepath.Join(t.TempDir(), "app")
	newRepo(t, g, app)
	start := gitRun(t, g, app, "rev-parse", "HEAD")
	gitRun(t, g, app, "checkout", "-q", "-b", "feature")
	commit(t, g, app, "agent.txt", "agent work\n")
	landed := gitRun(t, g, app, "rev-parse", "HEAD")
	gitRun(t, g, app, "checkout", "-q", "-B", "workspace/"+rwHeadID+"/feature", landed)
	gitRun(t, g, app, "checkout", "-q", "main")
	mr := ManifestRepo{Path: app, StartHead: start, StartBranch: "refs/heads/main", Landed: true,
		LandedRefs: []LandedRef{{Name: "refs/heads/feature", Branch: "workspace/" + rwHeadID + "/feature", New: landed}}}

	if _, _, ok := rwReportHead(ctx, g, mr); ok {
		t.Error("HEAD on main, which did not land, reports a branch")
	}
	gitRun(t, g, app, "symbolic-ref", "HEAD", "refs/heads/workspace/"+rwHeadID+"/feature")
	branch, head, ok := rwReportHead(ctx, g, mr)
	if !ok || branch != "workspace/"+rwHeadID+"/feature" || head != landed {
		t.Errorf("HEAD moved to the landed branch: branch %q, head %q, ok %v; want workspace/%s/feature at %s", branch, head, ok, rwHeadID, landed)
	}

	gitRun(t, g, app, "symbolic-ref", "HEAD", "refs/heads/main")
	mr.LandedRefs = append(mr.LandedRefs, LandedRef{Name: "refs/heads/main", Branch: "workspace/" + rwHeadID + "/main", New: landed})
	branch, head, ok = rwReportHead(ctx, g, mr)
	if !ok || branch != "workspace/"+rwHeadID+"/main" || head != landed {
		t.Errorf("HEAD on the start branch that landed: branch %q, head %q, ok %v", branch, head, ok)
	}
}

// TestSummarizePicksTheFirstHeadThatIsNotAStash: with stash heads first, the
// repository's branch and head are the first head that is not a stash.
func TestSummarizePicksTheFirstHeadThatIsNotAStash(t *testing.T) {
	g := testGit(t)
	app := filepath.Join(t.TempDir(), "app")
	newRepo(t, g, app)
	start := gitRun(t, g, app, "rev-parse", "HEAD")
	commit(t, g, app, "a.txt", "a\n")
	work := gitRun(t, g, app, "rev-parse", "HEAD")
	heads := []landHead{
		{ref: stashRefPrefix + "0", oid: start, short: "stash/0", key: "agentworkspace-stash/0"},
		{ref: "refs/heads/feature", oid: work, name: "feature", short: "feature", key: "heads/feature"},
	}
	res := Landed{Refs: []LandedRef{
		{Name: heads[0].ref, Branch: "workspace/x/stash/0", New: start},
		{Name: heads[1].ref, Branch: "workspace/x/feature", New: work},
	}}
	l := &lander{ctx: context.Background(), g: g, req: LandRequest{Repo: app, StartHead: start, StartBranch: "refs/heads/main"}}
	if err := l.summarize(&res, heads, []string{start}); err != nil {
		t.Fatal(err)
	}
	if res.Repo.Branch != "workspace/x/feature" || res.Repo.Head != work {
		t.Errorf("summarize = branch %q, head %q; want workspace/x/feature at %s", res.Repo.Branch, res.Repo.Head, work)
	}
}

// TestLandTakesEachStashRefAsAStashHead: a bundle's stash refs are heads of the
// landing, named by their index; a ref that is not an index is left out with a
// note, as any other ref is.
func TestLandTakesEachStashRefAsAStashHead(t *testing.T) {
	g := testGit(t)
	app := filepath.Join(t.TempDir(), "app")
	newRepo(t, g, app)
	oid := gitRun(t, g, app, "rev-parse", "HEAD")
	l := &lander{ctx: context.Background(), g: g, req: LandRequest{Repo: app}}
	h, ok, err := l.headOf(oid, stashRefPrefix+"1")
	if err != nil || !ok || h.short != "stash/1" || h.detached {
		t.Errorf("headOf stash/1 = %+v, ok %v, err %v; want a branch named stash/1", h, ok, err)
	}
	if _, ok, _ := l.headOf(oid, stashRefPrefix+"x"); ok {
		t.Error("a stash ref that is not an index landed")
	}
	if !validRef(stashRefPrefix + "0") {
		t.Error("validRef refuses a stash ref")
	}
	if validRef(stashRefPrefix + "x") {
		t.Error("validRef accepts a stash ref that is not an index")
	}
}
