package checkout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// scriptEnv is the environment a script runs in under test: PATH, and a HOME
// and XDG_CONFIG_HOME of their own, both empty, so no global or system
// configuration, and no identity, reaches the script's git calls.
func scriptEnv(t *testing.T) []string {
	t.Helper()
	home := t.TempDir()
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + home,
		"GIT_CONFIG_NOSYSTEM=1",
		"LC_ALL=C",
	}
}

// runSh runs script under /bin/sh with args and stdin, in env, as production
// runs a place's scripts, and returns its standard output and exit status. It
// skips the test when /bin/sh is not there.
func runSh(t *testing.T, env []string, stdin []byte, script string, args ...string) ([]byte, int) {
	t.Helper()
	const sh = "/bin/sh"
	if _, err := os.Stat(sh); err != nil {
		t.Skipf("%s is not available: %v", sh, err)
	}
	cmd := exec.Command(sh, append([]string{"-c", script, "sh"}, args...)...)
	cmd.Env = env
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.Bytes(), 0
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatal(err)
	}
	t.Logf("stderr: %s", stderr.String())
	return stdout.Bytes(), exit.ExitCode()
}

// commitRepos runs CommitScript in clone mode over repos, and returns its lines
// and exit status. It fails the test when the output does not parse.
func commitRepos(t *testing.T, repos ...CommitRepo) ([]CommitLine, int) {
	t.Helper()
	return commitReposIn(t, false, "", repos...)
}

// commitReposRW is commitRepos in rw mode, with loc the person's mounted path.
func commitReposRW(t *testing.T, loc string, repos ...CommitRepo) ([]CommitLine, int) {
	t.Helper()
	return commitReposIn(t, true, loc, repos...)
}

// commitReposIn runs CommitScript over repos in the given mode and location, and
// returns its lines and exit status. It fails the test when the output does not
// parse.
func commitReposIn(t *testing.T, rw bool, loc string, repos ...CommitRepo) ([]CommitLine, int) {
	t.Helper()
	out, status := runSh(t, scriptEnv(t), nil, CommitScript, CommitArgs(rw, loc, repos)...)
	lines, err := ParseCommitOutput(out)
	if err != nil {
		t.Fatalf("%v (output %q)", err, out)
	}
	return lines, status
}

// headSHA is the commit dir's HEAD names.
func headSHA(t *testing.T, g *Git, dir string) string {
	t.Helper()
	return gitRun(t, g, dir, "rev-parse", "HEAD")
}

// refsOf runs RefsScript over dir and returns the refs it prints, by name.
func refsOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	out, status := runSh(t, scriptEnv(t), nil, RefsScript, RefsArgs(dir)...)
	if status != 0 {
		t.Fatalf("RefsScript exit %d", status)
	}
	refs := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		oid, name, ok := strings.Cut(line, " ")
		if !ok {
			t.Fatalf("RefsScript line %q has no refname", line)
		}
		refs[name] = oid
	}
	return refs
}

func TestCommitLeavesACleanRepoAlone(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	start, err := TreeOf(context.Background(), g, repo)
	if err != nil {
		t.Fatal(err)
	}
	before := headSHA(t, g, repo)
	lines, status := commitRepos(t, CommitRepo{Dir: repo, StartTree: start})
	if status != 0 {
		t.Fatalf("exit %d", status)
	}
	if want := []CommitLine{{State: "clean", Dir: repo}}; !slices.Equal(lines, want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
	if after := headSHA(t, g, repo); after != before {
		t.Fatalf("HEAD moved from %s to %s", before, after)
	}
}

func TestCommitCommitsWhatTheAgentLeftWithTheDefaultIdentity(t *testing.T) {
	g := testGit(t)
	ctx := context.Background()
	repo := filepath.Join(t.TempDir(), "repo")
	mkdir(t, repo)
	// No local identity: the start commit names its author on the command line.
	gitRun(t, g, repo, "init", "--quiet", "-b", "main")
	writeFile(t, filepath.Join(repo, "README"), "x")
	gitRun(t, g, repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "add", "README")
	gitRun(t, g, repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--quiet", "-m", "start")
	start, err := TreeOf(ctx, g, repo)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "README"), "changed")
	writeFile(t, filepath.Join(repo, "new.txt"), "new")

	lines, status := commitRepos(t, CommitRepo{Dir: repo, StartTree: start})
	if status != 0 {
		t.Fatalf("exit %d", status)
	}
	if want := []CommitLine{{State: "committed", Dir: repo}}; !slices.Equal(lines, want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
	if n := gitRun(t, g, repo, "rev-list", "--count", "HEAD"); n != "2" {
		t.Fatalf("commits = %s, want 2", n)
	}
	if who := gitRun(t, g, repo, "log", "-1", "--format=%an|%ae"); who != "agentworkspace|agentworkspace@localhost" {
		t.Fatalf("author = %q", who)
	}
	if msg := gitRun(t, g, repo, "log", "-1", "--format=%s"); msg != "agentworkspace: work left uncommitted" {
		t.Fatalf("subject = %q", msg)
	}
	files := strings.Fields(gitRun(t, g, repo, "show", "--name-only", "--format=", "HEAD"))
	if want := []string{"README", "new.txt"}; !slices.Equal(slices.Sorted(slices.Values(files)), want) {
		t.Fatalf("committed files = %v, want %v", files, want)
	}
}

func TestCommitLeavesOutANestedRepoTheAgentMade(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	start, err := TreeOf(context.Background(), g, repo)
	if err != nil {
		t.Fatal(err)
	}
	gitRun(t, g, repo, "init", "--quiet", "sub")
	writeFile(t, filepath.Join(repo, "sub", "f.txt"), "in the nested repo")
	writeFile(t, filepath.Join(repo, "README"), "changed")

	lines, status := commitRepos(t, CommitRepo{Dir: repo, StartTree: start})
	if status != 0 {
		t.Fatalf("exit %d", status)
	}
	if want := []CommitLine{{State: "committed", Dir: repo}}; !slices.Equal(lines, want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
	for _, line := range strings.Split(gitRun(t, g, repo, "ls-tree", "HEAD"), "\n") {
		if strings.HasSuffix(line, "\tsub") {
			t.Fatalf("the commit has a gitlink at sub: %q", line)
		}
	}
	if got := gitRun(t, g, repo, "show", "HEAD:README"); got != "changed" {
		t.Fatalf("README in the commit = %q, want the agent's change", got)
	}
}

func TestCommitPinsADetachedWorktree(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	wt := filepath.Join(t.TempDir(), "wt")
	gitRun(t, g, repo, "worktree", "add", "--quiet", "--detach", wt, "HEAD")
	start, err := TreeOf(context.Background(), g, repo)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, "README"), "detached change")

	lines, status := commitRepos(t, CommitRepo{Dir: repo, StartTree: start})
	if status != 0 {
		t.Fatalf("exit %d", status)
	}
	want := []CommitLine{{State: "clean", Dir: repo}, {State: "committed", Dir: wt}}
	if !slices.Equal(lines, want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
	tip := headSHA(t, g, wt)
	if tip == headSHA(t, g, repo) {
		t.Fatal("the worktree's commit did not move its HEAD")
	}
	if pinned := gitRun(t, g, repo, "rev-parse", "refs/workspace-detached/0"); pinned != tip {
		t.Fatalf("refs/workspace-detached/0 = %s, want the detached commit %s", pinned, tip)
	}
}

// TestCommitPinsADetachedWorktreeThatIsGone: a detached worktree whose directory
// is gone (a /tmp the fresh container of a rerun lacks) is not committed, since
// nothing is there to commit, but its recorded HEAD is pinned so step B bundles
// the commits it had. It is reported lost.
func TestCommitPinsADetachedWorktreeThatIsGone(t *testing.T) {
	ctx := context.Background()
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	wt := filepath.Join(t.TempDir(), "wt")
	gitRun(t, g, repo, "worktree", "add", "--quiet", "--detach", wt, "HEAD")
	gitRun(t, g, wt, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--quiet", "--allow-empty", "-m", "detached work")
	tip := headSHA(t, g, wt)
	writeFile(t, filepath.Join(wt, "README"), "uncommitted, lost with the directory")
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	start, err := TreeOf(ctx, g, repo)
	if err != nil {
		t.Fatal(err)
	}

	lines, status := commitRepos(t, CommitRepo{Dir: repo, StartTree: start})
	if status != 0 {
		t.Fatalf("exit %d", status)
	}
	want := []CommitLine{{State: "clean", Dir: repo}, {State: "lost", Dir: wt}}
	if !slices.Equal(lines, want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
	if pinned := gitRun(t, g, repo, "rev-parse", "refs/workspace-detached/0"); pinned != tip {
		t.Fatalf("refs/workspace-detached/0 = %s, want the lost worktree's HEAD %s", pinned, tip)
	}
}

// TestCommitNeverOverwritesAPin: refs/workspace-detached/0 already names another
// commit, so the detached worktree is pinned at 1 and the pin at 0 is kept.
func TestCommitNeverOverwritesAPin(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	first := headSHA(t, g, repo)
	commit(t, g, repo, "more", "y")
	gitRun(t, g, repo, "update-ref", "refs/workspace-detached/0", first)
	wt := filepath.Join(t.TempDir(), "wt")
	gitRun(t, g, repo, "worktree", "add", "--quiet", "--detach", wt, "HEAD")
	start, err := TreeOf(context.Background(), g, repo)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, "README"), "detached change")

	lines, status := commitRepos(t, CommitRepo{Dir: repo, StartTree: start})
	if status != 0 {
		t.Fatalf("exit %d", status)
	}
	want := []CommitLine{{State: "clean", Dir: repo}, {State: "committed", Dir: wt}}
	if !slices.Equal(lines, want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
	if got := gitRun(t, g, repo, "rev-parse", "refs/workspace-detached/0"); got != first {
		t.Fatalf("refs/workspace-detached/0 = %s, want the pin it had, %s", got, first)
	}
	if got, tip := gitRun(t, g, repo, "rev-parse", "refs/workspace-detached/1"), headSHA(t, g, wt); got != tip {
		t.Fatalf("refs/workspace-detached/1 = %s, want the detached commit %s", got, tip)
	}
}

// TestCommitReusesAPinThatNamesItsCommit: refs/workspace-detached/0 already names
// the worktree's HEAD, which the worktree still has, so no new pin is made.
func TestCommitReusesAPinThatNamesItsCommit(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	wt := filepath.Join(t.TempDir(), "wt")
	gitRun(t, g, repo, "worktree", "add", "--quiet", "--detach", wt, "HEAD")
	start, err := TreeOf(context.Background(), g, repo)
	if err != nil {
		t.Fatal(err)
	}
	gitRun(t, g, repo, "update-ref", "refs/workspace-detached/0", headSHA(t, g, wt))

	lines, status := commitRepos(t, CommitRepo{Dir: repo, StartTree: start})
	if status != 0 {
		t.Fatalf("exit %d", status)
	}
	want := []CommitLine{{State: "clean", Dir: repo}, {State: "clean", Dir: wt}}
	if !slices.Equal(lines, want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
	if pins := gitRun(t, g, repo, "for-each-ref", "--format=%(refname)", "refs/workspace-detached/"); pins != "refs/workspace-detached/0" {
		t.Fatalf("pins = %q, want only refs/workspace-detached/0", pins)
	}
}

func TestCommitDoesNotRunAHook(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	start, err := TreeOf(context.Background(), g, repo)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "marker")
	hook := fmt.Sprintf("#!/bin/sh\n: > %s\n", marker)
	if err := os.WriteFile(filepath.Join(repo, ".git", "hooks", "pre-commit"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "README"), "changed")

	lines, status := commitRepos(t, CommitRepo{Dir: repo, StartTree: start})
	if status != 0 {
		t.Fatalf("exit %d", status)
	}
	if want := []CommitLine{{State: "committed", Dir: repo}}; !slices.Equal(lines, want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the pre-commit hook ran")
	}
}

func TestCommitClearsTheLocksAKilledGitLeft(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	start, err := TreeOf(context.Background(), g, repo)
	if err != nil {
		t.Fatal(err)
	}
	// The locks a git killed mid-write leaves: the index, a branch's ref and
	// packed-refs. The repository's own git directory holds each of them.
	// The lock of the temporary index tree_of writes is left by a commit killed
	// while it writes that index; every rerun then fails on it.
	index := filepath.Join(repo, ".git", "index.lock")
	tempIndex := filepath.Join(repo, ".git", "agentworkspace-pack.index.lock")
	writeFile(t, index, "")
	writeFile(t, tempIndex, "")
	writeFile(t, filepath.Join(repo, ".git", "refs", "heads", "main.lock"), "")
	writeFile(t, filepath.Join(repo, ".git", "packed-refs.lock"), "")
	writeFile(t, filepath.Join(repo, "README"), "changed")

	lines, status := commitRepos(t, CommitRepo{Dir: repo, StartTree: start})
	if status != 0 {
		t.Fatalf("exit %d", status)
	}
	if want := []CommitLine{{State: "committed", Dir: repo}}; !slices.Equal(lines, want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
	for _, lock := range []string{index, tempIndex, filepath.Join(repo, ".git", "refs", "heads", "main.lock"), filepath.Join(repo, ".git", "packed-refs.lock")} {
		if _, err := os.Stat(lock); !os.IsNotExist(err) {
			t.Errorf("%s is left behind: %v", lock, err)
		}
	}
}

func TestCommitTakesANestedGitlinkAsItsStart(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	nested := filepath.Join(repo, "nested")
	newRepo(t, g, nested)
	oid := headSHA(t, g, nested)
	start, err := TreeOfWith(context.Background(), g, repo, map[string]string{"nested": oid})
	if err != nil {
		t.Fatal(err)
	}

	// The start tree names the nested gitlink, which HEAD's tree does not, so
	// the repository is clean only as HEAD still at its start head.
	lines, status := commitRepos(t, CommitRepo{Dir: repo, StartTree: start, StartHead: headSHA(t, g, repo), Gitlinks: map[string]string{"nested": oid}})
	if status != 0 {
		t.Fatalf("exit %d", status)
	}
	if want := []CommitLine{{State: "clean", Dir: repo}}; !slices.Equal(lines, want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
}

// TestCommitCommitsAnUncommittedRevertToTheStart: the agent commits a change,
// then restores the files to their start content without committing. The tree
// is the start tree again, but HEAD has moved past the start, so the revert is
// committed: HEAD's tree gets the start content back.
func TestCommitCommitsAnUncommittedRevertToTheStart(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	start, err := TreeOf(context.Background(), g, repo)
	if err != nil {
		t.Fatal(err)
	}
	startHead := headSHA(t, g, repo)
	commit(t, g, repo, "README", "the agent's change")
	writeFile(t, filepath.Join(repo, "README"), "x")

	lines, status := commitRepos(t, CommitRepo{Dir: repo, StartTree: start, StartHead: startHead})
	if status != 0 {
		t.Fatalf("exit %d", status)
	}
	if want := []CommitLine{{State: "committed", Dir: repo}}; !slices.Equal(lines, want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
	if got := gitRun(t, g, repo, "show", "HEAD:README"); got != "x" {
		t.Fatalf("README in HEAD = %q, want the start content", got)
	}
	if n := gitRun(t, g, repo, "rev-list", "--count", "HEAD"); n != "3" {
		t.Fatalf("commits = %s, want 3: the start, the agent's, and the revert", n)
	}
}

// TestCommitLeavesADirtyStartAloneWhileHeadIsTheStart: a repository that was
// dirty when the place started, and whose HEAD has not moved, has a tree that
// equals its start tree and no commit for it.
func TestCommitLeavesADirtyStartAloneWhileHeadIsTheStart(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	writeFile(t, filepath.Join(repo, "README"), "dirty at the start")
	start, err := TreeOf(context.Background(), g, repo)
	if err != nil {
		t.Fatal(err)
	}
	before := headSHA(t, g, repo)

	lines, status := commitRepos(t, CommitRepo{Dir: repo, StartTree: start, StartHead: before})
	if status != 0 {
		t.Fatalf("exit %d", status)
	}
	if want := []CommitLine{{State: "clean", Dir: repo}}; !slices.Equal(lines, want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
	if after := headSHA(t, g, repo); after != before {
		t.Fatalf("HEAD moved from %s to %s", before, after)
	}
}

func TestCommitGoesOnPastAFailedRepo(t *testing.T) {
	g := testGit(t)
	missing := filepath.Join(t.TempDir(), "missing")
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	start, err := TreeOf(context.Background(), g, repo)
	if err != nil {
		t.Fatal(err)
	}

	lines, status := commitRepos(t, CommitRepo{Dir: missing, StartTree: start}, CommitRepo{Dir: repo, StartTree: start})
	if status != 4 {
		t.Fatalf("exit %d, want 4", status)
	}
	if len(lines) != 2 || lines[0].State != "failed" || lines[0].Dir != missing || lines[0].Reason == "" {
		t.Fatalf("first line = %+v, want a failure for %s", lines, missing)
	}
	if want := (CommitLine{State: "clean", Dir: repo}); lines[1] != want {
		t.Fatalf("second line = %+v, want %+v", lines[1], want)
	}
}

func TestCommitGoesOnPastAFailedWorktree(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	start, err := TreeOf(context.Background(), g, repo)
	if err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(t.TempDir(), "broken")
	good := filepath.Join(t.TempDir(), "good")
	gitRun(t, g, repo, "worktree", "add", "--quiet", "--detach", broken, "HEAD")
	gitRun(t, g, repo, "worktree", "add", "--quiet", "--detach", good, "HEAD")
	// The broken worktree's git file names no git directory, so git cannot read it.
	writeFile(t, filepath.Join(broken, ".git"), "gitdir: /nonexistent\n")
	writeFile(t, filepath.Join(good, "README"), "good change")
	before := headSHA(t, g, good)

	lines, status := commitRepos(t, CommitRepo{Dir: repo, StartTree: start})
	if status != 4 {
		t.Fatalf("exit %d, want 4", status)
	}
	failed := false
	for _, l := range lines {
		failed = failed || (l.State == "failed" && l.Dir == repo)
	}
	if !failed {
		t.Fatalf("lines = %v, want a failure of %s", lines, repo)
	}
	if headSHA(t, g, good) == before {
		t.Fatal("the worktree after the broken one did not commit")
	}
}

func TestCommitHandlesANonASCIINestedRepo(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	start, err := TreeOf(context.Background(), g, repo)
	if err != nil {
		t.Fatal(err)
	}
	// An unborn nested repository whose name is not ASCII: git would quote its
	// name in ls-files, which the script must not read as a plain name.
	gitRun(t, g, repo, "init", "--quiet", "né")
	writeFile(t, filepath.Join(repo, "né", "x"), "in the nested repo")
	writeFile(t, filepath.Join(repo, "README"), "changed")

	lines, status := commitRepos(t, CommitRepo{Dir: repo, StartTree: start})
	if status != 0 {
		t.Fatalf("exit %d", status)
	}
	if want := []CommitLine{{State: "committed", Dir: repo}}; !slices.Equal(lines, want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
	for _, line := range strings.Split(gitRun(t, g, repo, "ls-tree", "HEAD"), "\n") {
		if strings.HasPrefix(line, "160000 ") {
			t.Fatalf("the commit has a gitlink: %q", line)
		}
	}
}

func TestCommitCommitsAnEditOfAnAssumeUnchangedFile(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	start, err := TreeOf(context.Background(), g, repo)
	if err != nil {
		t.Fatal(err)
	}
	// The flag hides the edit from git status, so only a comparison of trees
	// finds it.
	gitRun(t, g, repo, "update-index", "--assume-unchanged", "README")
	writeFile(t, filepath.Join(repo, "README"), "changed")

	lines, status := commitRepos(t, CommitRepo{Dir: repo, StartTree: start})
	if status != 0 {
		t.Fatalf("exit %d", status)
	}
	if want := []CommitLine{{State: "committed", Dir: repo}}; !slices.Equal(lines, want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
	if got := gitRun(t, g, repo, "show", "HEAD:README"); got != "changed" {
		t.Fatalf("README in the commit = %q, want the edit", got)
	}
}

func TestCommitArgsGroupsEachRepo(t *testing.T) {
	repos := []CommitRepo{
		{Dir: "/w/a", StartTree: "t1", StartHead: "h1", Gitlinks: map[string]string{"z": "oz", "m": "om"}},
		{Dir: "/w/b", StartTree: "t2", StartHead: "h2"},
	}
	args := CommitArgs(false, "", repos)
	want := []string{"clone", "", "2", "/w/a", "t1", "h1", "", "", "2", "m", "om", "z", "oz", "/w/b", "t2", "h2", "", "", "0"}
	if !slices.Equal(args, want) {
		t.Fatalf("args = %q, want %q", args, want)
	}
	if got := CommitArgs(true, "/w", repos)[:2]; !slices.Equal(got, []string{"rw", "/w"}) {
		t.Fatalf("rw mode arguments = %q, want rw and the location", got)
	}
}

// TestCommitScriptRefusesAnUnknownMode checks that a mode the script does not
// know is an error, so no commit or left line is printed under it.
func TestCommitScriptRefusesAnUnknownMode(t *testing.T) {
	out, status := runSh(t, scriptEnv(t), nil, CommitScript, "both", "0")
	if status != 2 || len(out) != 0 {
		t.Fatalf("exit %d, output %q; want exit 2 and no output", status, out)
	}
}

// TestRWCommitCommitsNothingAndKeepsTheTree runs the commit step in rw mode over
// a worktree in each state a session can leave it in. Whatever the state, the
// script commits nothing, moves no HEAD and leaves the worktree and the index as
// they were. It prints left for a tree that differs from HEAD's and is not the
// start tree, and clean otherwise. The person's change from before Make is in
// the start tree.
func TestRWCommitCommitsNothingAndKeepsTheTree(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name         string
		personChange bool // a change of the person's, made before Make, in the start tree
		agentCommit  bool // the agent committed agent.txt, moving HEAD
		agentEdit    bool // the agent changed README, uncommitted
		want         string
	}{
		{name: "the person's change alone is clean", personChange: true, want: "clean"},
		{name: "an agent commit alone is clean", agentCommit: true, want: "clean"},
		{name: "an agent edit with no commit is left", agentEdit: true, want: "left"},
		{name: "an agent commit with the person's change is left", personChange: true, agentCommit: true, want: "left"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := testGit(t)
			loc := t.TempDir()
			repo := filepath.Join(loc, "repo")
			newRepo(t, g, repo)
			startHead := headSHA(t, g, repo)
			if tc.personChange {
				writeFile(t, filepath.Join(repo, "README"), "changed by the person")
			}
			start, err := TreeOf(ctx, g, repo)
			if err != nil {
				t.Fatal(err)
			}
			if tc.agentCommit {
				writeFile(t, filepath.Join(repo, "agent.txt"), "agent")
				gitRun(t, g, repo, "add", "agent.txt")
				gitRun(t, g, repo, "-c", "user.name=agent", "-c", "user.email=agent@example.test", "commit", "--quiet", "-m", "the agent work")
			}
			if tc.agentEdit {
				writeFile(t, filepath.Join(repo, "README"), "edited by the agent")
			}
			before := headSHA(t, g, repo)
			statusBefore := gitRun(t, g, repo, "status", "--porcelain")

			lines, status := commitReposRW(t, loc, CommitRepo{Dir: repo, StartTree: start, StartHead: startHead})
			if status != 0 {
				t.Fatalf("exit %d", status)
			}
			if want := []CommitLine{{State: tc.want, Dir: repo}}; !slices.Equal(lines, want) {
				t.Fatalf("lines = %v, want %v", lines, want)
			}
			if after := headSHA(t, g, repo); after != before {
				t.Fatalf("HEAD moved from %s to %s", before, after)
			}
			if statusAfter := gitRun(t, g, repo, "status", "--porcelain"); statusAfter != statusBefore {
				t.Fatalf("status changed from %q to %q", statusBefore, statusAfter)
			}
		})
	}
}

// TestRWCommitLeavesTheIndexAsThePersonStagedIt checks that the real index, which
// the person may have staged, is not read or changed by the commit step in rw
// mode, even when the tree differs from HEAD's.
func TestRWCommitLeavesTheIndexAsThePersonStagedIt(t *testing.T) {
	g := testGit(t)
	loc := t.TempDir()
	repo := filepath.Join(loc, "repo")
	newRepo(t, g, repo)
	startHead := headSHA(t, g, repo)
	start, err := TreeOf(context.Background(), g, repo)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "staged.txt"), "person")
	gitRun(t, g, repo, "add", "staged.txt")
	writeFile(t, filepath.Join(repo, "README"), "edited by the agent")

	lines, status := commitReposRW(t, loc, CommitRepo{Dir: repo, StartTree: start, StartHead: startHead})
	if status != 0 || len(lines) != 1 || lines[0].State != "left" {
		t.Fatalf("lines = %v, exit %d; want one left line and exit 0", lines, status)
	}
	if staged := gitRun(t, g, repo, "diff", "--cached", "--name-only"); staged != "staged.txt" {
		t.Fatalf("staged files = %q, want staged.txt", staged)
	}
}

// TestRWCommitLeavesTheWorktreeInsideTheLocationAndCommitsTheOneOutside: in rw
// mode a linked worktree inside the location is left with its changes and no
// commit, and a linked worktree the agent made outside it is committed as clone
// mode commits it, since the place's own files go with the place. The script
// refuses rw mode with no location.
func TestRWCommitLeavesTheWorktreeInsideTheLocationAndCommitsTheOneOutside(t *testing.T) {
	g := testGit(t)
	loc, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(loc, "repo")
	newRepo(t, g, repo)
	inside := filepath.Join(loc, "inside")
	gitRun(t, g, repo, "worktree", "add", "-q", "-b", "inside", inside)
	outside := filepath.Join(t.TempDir(), "side")
	gitRun(t, g, repo, "worktree", "add", "-q", "-b", "side", outside)
	if outside, err = filepath.EvalSymlinks(outside); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(inside, "edit.txt"), "agent")
	writeFile(t, filepath.Join(outside, "side.txt"), "agent")
	insideBefore := headSHA(t, g, inside)

	lines, status := commitReposRW(t, loc, CommitRepo{Dir: repo})
	if status != 0 {
		t.Fatalf("exit %d", status)
	}
	got := map[string]string{}
	for _, l := range lines {
		got[l.Dir] = l.State
	}
	if want := map[string]string{repo: "clean", inside: "left", outside: "committed"}; !maps.Equal(got, want) {
		t.Fatalf("states = %v, want %v", got, want)
	}
	if after := headSHA(t, g, inside); after != insideBefore {
		t.Fatalf("the worktree inside the location moved its HEAD from %s to %s", insideBefore, after)
	}
	if st := gitRun(t, g, inside, "status", "--porcelain"); !strings.Contains(st, "edit.txt") {
		t.Fatalf("the worktree inside the location lost its change: status %q", st)
	}
	if subject := gitRun(t, g, outside, "log", "-1", "--format=%s"); subject != "agentworkspace: work left uncommitted" {
		t.Fatalf("the worktree outside the location has subject %q, want the work-left commit", subject)
	}
	if files := gitRun(t, g, outside, "show", "--name-only", "--format=", "HEAD"); files != "side.txt" {
		t.Fatalf("the commit of the worktree outside the location holds %q, want side.txt", files)
	}
	if _, status := runSh(t, scriptEnv(t), nil, CommitScript, "rw", "", "0"); status != 2 {
		t.Fatalf("rw mode with no location exit %d, want 2", status)
	}
}

// TestCommitStatesAndNotesForALeftRepository checks the host's reading of a
// repository whose worktree the commit step left: not a failure, clean for
// pruning, and named in a note. It needs no docker.
func TestCommitStatesAndNotesForALeftRepository(t *testing.T) {
	const path = "/home/p/my repo"
	states := commitStates([]byte("left "+path+"\n"), []string{path})
	if !slices.Equal(states, []string{"left"}) {
		t.Fatalf("states = %q, want left", states)
	}
	// A committed worktree wins over a left one, and a clean one alone is clean.
	if got := commitStates([]byte("left "+path+"\ncommitted "+path+"\n"), []string{path}); !slices.Equal(got, []string{"committed"}) {
		t.Fatalf("committed and left states = %q, want committed", got)
	}
	if got := commitStates([]byte("clean "+path+"\n"), []string{path}); !slices.Equal(got, []string{"clean"}) {
		t.Fatalf("clean state = %q, want clean", got)
	}

	left := ManifestRepo{Path: path, Landed: true, Committed: "left"}
	if !isClean(left) {
		t.Fatal("a left repository that landed is not counted clean")
	}
	if keepsClone(left) {
		t.Fatal("a left repository that landed keeps its clone")
	}
	if isClean(ManifestRepo{Path: path, Landed: true, Committed: "failed: git could not read"}) {
		t.Fatal("a failed repository counts as clean")
	}

	want := []string{"checkout: uncommitted changes are left in " + shellQuote(path) + ", as the session left them"}
	if got := rwLeftNotes(left); !slices.Equal(got, want) {
		t.Fatalf("notes = %q, want %q", got, want)
	}
	for _, state := range []string{"", "clean", "committed"} {
		if got := rwLeftNotes(ManifestRepo{Path: path, Committed: state}); got != nil {
			t.Fatalf("notes for state %q = %q, want none", state, got)
		}
	}
}

func TestParseCommitOutput(t *testing.T) {
	got, err := ParseCommitOutput([]byte("committed /w/a\nclean /w/b\nfailed /w/c: git could not read\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []CommitLine{
		{State: "committed", Dir: "/w/a"},
		{State: "clean", Dir: "/w/b"},
		{State: "failed", Dir: "/w/c", Reason: "git could not read"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("lines = %+v, want %+v", got, want)
	}
	if _, err := ParseCommitOutput([]byte("moved /w/a\n")); err == nil {
		t.Fatal("an unknown line was accepted")
	}
}

// fakeProcs makes a process table under a new temporary directory, with one
// entry per pid. Each value is the pid's stat line; an empty value is a
// directory with no stat file, a live pid whose stat cannot be read. A pid has
// one task entry unless threads gives it more.
func fakeProcs(t *testing.T, procs map[string]string, threads map[string]int) string {
	t.Helper()
	proc := filepath.Join(t.TempDir(), "proc")
	for pid, stat := range procs {
		mkdir(t, filepath.Join(proc, pid))
		if stat == "" {
			continue
		}
		writeFile(t, filepath.Join(proc, pid, "stat"), stat+"\n")
		n := max(threads[pid], 1)
		for i := 1; i <= n; i++ {
			mkdir(t, filepath.Join(proc, pid, "task", fmt.Sprint(i)))
		}
	}
	return proc
}

// fakeKill is a kill command for a fake process table: it logs each call's
// signal and pid to $LOG, and under -KILL removes the pid's entry from the
// table, whose path is formatted in, except for the pid $STUCK names, which it
// never removes. Under -CONT it counts the calls in $LOG.conts and runs $HOOK,
// when one is set, with the count as its first argument: each pass's continue of
// the sleep process is one call, so a hook sees the pass it runs in.
const fakeKill = `#!/bin/sh
echo "$1 $2" >> "$LOG"
if [ "$1" = -CONT ] && [ -n "$HOOK" ]; then
	n=0
	if [ -f "$LOG.conts" ]; then read n < "$LOG.conts"; fi
	n=$((n + 1))
	echo "$n" > "$LOG.conts"
	sh -c "$HOOK" hook "$n"
fi
if [ "$1" = -KILL ] && [ "$2" != "$STUCK" ]; then
	rm -rf "%s/$2"
fi
`

// killRun runs KillScript over a fake process table of procs, with threads
// giving extra task entries, and sleep pid 50 spared. stuck is the pid the fake
// kill never removes. It returns the script's output and exit status, and the
// log of the signals sent.
func killRun(t *testing.T, procs map[string]string, threads map[string]int, stuck string) (out []byte, status int, proc, logFile string) {
	t.Helper()
	return runKill(t, killSetup{procs: procs, threads: threads, stuck: stuck, path: os.Getenv("PATH")})
}

// killSetup is one fake process table and the KillScript run over it: the
// procs and threads fakeProcs makes, the pid the fake kill never removes, the
// PATH the script runs with, and the pids whose stat file is made unreadable.
type killSetup struct {
	procs      map[string]string
	threads    map[string]int
	stuck      string
	path       string
	unreadable []string
	// hook is shell run on each continue of the sleep process, with the count
	// of those continues as $1 and the proc root as $PROC (see fakeKill).
	hook string
}

// runKill is killRun over the table s describes.
func runKill(t *testing.T, s killSetup) (out []byte, status int, proc, logFile string) {
	t.Helper()
	proc = fakeProcs(t, s.procs, s.threads)
	for _, pid := range s.unreadable {
		if err := os.Chmod(filepath.Join(proc, pid, "stat"), 0); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	kill := filepath.Join(dir, "kill")
	if err := os.WriteFile(kill, fmt.Appendf(nil, fakeKill, proc), 0o755); err != nil {
		t.Fatal(err)
	}
	logFile = filepath.Join(dir, "log")
	env := []string{
		"PATH=" + s.path,
		"LOG=" + logFile,
		"STUCK=" + s.stuck,
		"PROC=" + proc,
		"HOOK=" + s.hook,
	}
	// The delay is 0: no pass waits for a kill to land. KillArgs' own delay is
	// checked by TestKillArgsCarriesTheProcRootAndTheKillCommand.
	argv := KillArgs(50, proc, kill)
	argv[3] = "0"
	out, status = runSh(t, env, nil, KillScript, argv...)
	return out, status, proc, logFile
}

// TestKillNeedsNoCommandButKill runs KillScript where it can read no stat file
// and where PATH names an empty directory. It must name the unreadable live pid
// as a survivor in state U, and classify a live pid and a gone zombie as it
// does with a full PATH: the script runs on builtins and the kill command alone.
func TestKillNeedsNoCommandButKill(t *testing.T) {
	const init1 = "1 (init) S 0 1 1"
	const sleep50 = "50 (sleep) S 1 1 1"
	cases := []struct {
		name       string
		procs      map[string]string
		unreadable []string
		emptyPath  bool
		stuck      string
		survivors  []string
		gone       []string
	}{
		{
			name:       "an unreadable live pid is a survivor in state U",
			procs:      map[string]string{"1": init1, "50": sleep50, "60": "60 (lock) S 1 1 1"},
			unreadable: []string{"60"},
			stuck:      "60",
			survivors:  []string{"survivor 60 U 0 ?"},
		},
		{
			name:      "an empty PATH classifies a live pid and a gone zombie",
			procs:     map[string]string{"1": init1, "50": sleep50, "60": "60 (live) S 1 1 1", "61": "61 (gone) Z 60 1 1"},
			emptyPath: true,
			stuck:     "60",
			survivors: []string{"survivor 60 S 1 live"},
			gone:      []string{"61"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if len(tc.unreadable) > 0 && os.Geteuid() == 0 {
				t.Skip("root reads a file whose mode is 000")
			}
			path := os.Getenv("PATH")
			if tc.emptyPath {
				path = t.TempDir()
			}
			out, status, _, logFile := runKill(t, killSetup{
				procs:      tc.procs,
				stuck:      tc.stuck,
				path:       path,
				unreadable: tc.unreadable,
			})
			if status != killIncomplete {
				t.Fatalf("exit %d, want %d; output %q", status, killIncomplete, out)
			}
			err := killFailure(out)
			if !errors.Is(err, ErrKillIncomplete) {
				t.Fatalf("killFailure = %v, want ErrKillIncomplete", err)
			}
			for _, want := range tc.survivors {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err, want)
				}
			}
			signalled := signalsOf(t, logFile)
			for _, pid := range tc.gone {
				if strings.Contains(err.Error(), "survivor "+pid+" ") || len(signalled[pid]) != 0 {
					t.Errorf("pid %s was classified live or signalled: %q; signals %v", pid, err, signalled[pid])
				}
			}
		})
	}
}

func TestKillSparesThePinnedAndTheZombies(t *testing.T) {
	out, status, proc, logFile := killRun(t, map[string]string{
		"1":  "1 (init) S 0 1 1",
		"50": "50 (sleep) S 1 1 1",
		"60": "60 (sh) S 50 1 1",
		"61": "61 (defunct) Z 60 1 1",
		"62": "62 (a (weird) name) S 1 1 1",
		"63": "",
	}, nil, "")
	if status != 0 {
		t.Fatalf("exit %d, output %q", status, out)
	}
	// 63 has a directory and no readable stat: live, so it is killed.
	for pid, alive := range map[string]bool{"1": true, "50": true, "61": true, "60": false, "62": false, "63": false} {
		_, err := os.Stat(filepath.Join(proc, pid))
		if got := err == nil; got != alive {
			t.Errorf("pid %s exists = %v, want %v", pid, got, alive)
		}
	}
	signalled := signalsOf(t, logFile)
	// Each pass's freeze, kill -STOP -1 and the continue of the sleep, is not a
	// kill of a process the script found: set those aside, and check the sleep
	// got only the continue.
	if got := signalled["50"]; !maps.Equal(got, map[string]bool{"-CONT": true}) {
		t.Errorf("sleep pid 50 got %v, want only SIGCONT", got)
	}
	delete(signalled, "-1")
	delete(signalled, "50")
	if want := []string{"60", "62", "63"}; !slices.Equal(slices.Sorted(maps.Keys(signalled)), want) {
		t.Fatalf("signalled pids = %v, want %v", slices.Sorted(maps.Keys(signalled)), want)
	}
	for _, pid := range []string{"60", "62", "63"} {
		if !signalled[pid]["-STOP"] || !signalled[pid]["-KILL"] {
			t.Errorf("pid %s got %v, want SIGSTOP then SIGKILL", pid, signalled[pid])
		}
	}
}

func TestKillGivesUpAfterAHundredPasses(t *testing.T) {
	out, status, _, logFile := killRun(t, map[string]string{
		"1":   "1 (init) S 0 1 1",
		"777": "777 (stuck) S 1 1 1",
	}, nil, "777")
	if status != 3 {
		t.Fatalf("exit %d, want 3", status)
	}
	if !strings.Contains(string(out), "after 100 passes") {
		t.Fatalf("output %q does not say the passes ran out", out)
	}
	kills := strings.Count(string(mustRead(t, logFile)), "-KILL 777\n")
	if kills != 100 {
		t.Fatalf("SIGKILL to 777 sent %d times, want 100", kills)
	}
}

// TestKillFreezesBeforeEachScan keeps a stuck process alive through the 100
// passes. Each pass must open with kill -STOP -1, then continue the sleep, then
// stop and kill the stuck pid. The 101st pass, which exits 3, signals nothing
// after its freeze and its continue.
func TestKillFreezesBeforeEachScan(t *testing.T) {
	out, status, _, logFile := killRun(t, map[string]string{
		"1":   "1 (init) S 0 1 1",
		"50":  "50 (sleep) S 1 1 1",
		"777": "777 (stuck) S 1 1 1",
	}, nil, "777")
	if status != killIncomplete {
		t.Fatalf("exit %d, want %d; output %q", status, killIncomplete, out)
	}
	var want []string
	for range 100 {
		want = append(want, "-STOP -1", "-CONT 50", "-STOP 777", "-KILL 777")
	}
	want = append(want, "-STOP -1", "-CONT 50")
	got := strings.Split(strings.TrimSpace(string(mustRead(t, logFile))), "\n")
	if !slices.Equal(got, want) {
		t.Fatalf("signals = %q\nwant %q", got, want)
	}
}

// signalsOf is the signals each pid got, as the fake kill logged them.
func signalsOf(t *testing.T, logFile string) map[string]map[string]bool {
	t.Helper()
	signalled := map[string]map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(mustRead(t, logFile))), "\n") {
		sig, pid, _ := strings.Cut(line, " ")
		if signalled[pid] == nil {
			signalled[pid] = map[string]bool{}
		}
		signalled[pid][sig] = true
	}
	return signalled
}

func TestKillReadsTheWholeStat(t *testing.T) {
	// The comm holds a newline and ") Z": read line by line, the process would
	// look like a zombie and be skipped. Read whole, its state is S.
	out, status, proc, logFile := killRun(t, map[string]string{
		"1":  "1 (init) S 0 1 1",
		"50": "50 (sleep) S 1 1 1",
		"70": "70 (evil\n) Z) S 1 1 1",
	}, nil, "")
	if status != 0 {
		t.Fatalf("exit %d, output %q", status, out)
	}
	if _, err := os.Stat(filepath.Join(proc, "70")); err == nil {
		t.Error("pid 70 survived the kill")
	}
	if signalled := signalsOf(t, logFile); !signalled["70"]["-KILL"] {
		t.Errorf("pid 70 got %v, want SIGKILL", signalled["70"])
	}
}

func TestKillDoesNotCountAZombieLeaderWithTwoTasksAsGone(t *testing.T) {
	out, status, proc, logFile := killRun(t, map[string]string{
		"1":  "1 (init) S 0 1 1",
		"50": "50 (sleep) S 1 1 1",
		"80": "80 (lead) Z 1 1 1",
	}, map[string]int{"80": 2}, "")
	if status != 0 {
		t.Fatalf("exit %d, output %q", status, out)
	}
	if signalled := signalsOf(t, logFile); !signalled["80"]["-STOP"] || !signalled["80"]["-KILL"] {
		t.Errorf("pid 80 got %v, want SIGSTOP then SIGKILL", signalled["80"])
	}
	if _, err := os.Stat(filepath.Join(proc, "80")); err == nil {
		t.Error("the zombie leader with two tasks was counted gone and left running")
	}
}

// continues is how many passes KillScript made: each pass sends the sleep process
// one SIGCONT, and the fake kill logged them.
func continues(t *testing.T, logFile string) int {
	t.Helper()
	return strings.Count(string(mustRead(t, logFile)), "-CONT 50\n")
}

// TestKillWaitsForAZombieToBeReaped: a zombie is still in the table for the
// first two passes, so the script makes those passes with the delay between
// them, and exits 0 on the pass where the entry is gone. The hook reaps it on
// the third pass's continue, before that pass scans. A zombie is never signalled.
// The two zombie passes are clean too, so the reaped pass is the third clean one
// in a row, and the script exits on it.
func TestKillWaitsForAZombieToBeReaped(t *testing.T) {
	out, status, proc, logFile := runKill(t, killSetup{
		procs: map[string]string{
			"1":  "1 (init) S 0 1 1",
			"50": "50 (sleep) S 1 1 1",
			"61": "61 (gone) Z 1 1 1",
		},
		hook: `if [ "$1" -eq 3 ]; then rm -rf "$PROC/61"; fi`,
	})
	if status != 0 {
		t.Fatalf("exit %d, want 0; output %q", status, out)
	}
	if n := continues(t, logFile); n != 3 {
		t.Fatalf("passes = %d, want 3: two while the zombie was there, then the reaped pass, the third clean one", n)
	}
	if _, err := os.Stat(filepath.Join(proc, "61")); err == nil {
		t.Error("the reaped zombie is still in the table")
	}
	if signalled := signalsOf(t, logFile); len(signalled["61"]) != 0 {
		t.Errorf("zombie 61 was signalled: %v", signalled["61"])
	}
}

// TestKillGivesUpOnAZombieAfterTwentyPasses: a zombie that is never reaped holds
// the script for 20 passes past its first scan, then the script exits 0 anyway,
// since a zombie cannot write. The 21st pass is the one that exits.
func TestKillGivesUpOnAZombieAfterTwentyPasses(t *testing.T) {
	out, status, proc, logFile := runKill(t, killSetup{
		procs: map[string]string{
			"1":  "1 (init) S 0 1 1",
			"50": "50 (sleep) S 1 1 1",
			"61": "61 (gone) Z 1 1 1",
		},
	})
	if status != 0 {
		t.Fatalf("exit %d, want 0; output %q", status, out)
	}
	if n := continues(t, logFile); n != 21 {
		t.Fatalf("passes = %d, want 21: the first scan and 20 more", n)
	}
	if _, err := os.Stat(filepath.Join(proc, "61")); err != nil {
		t.Errorf("the zombie was removed by the script: %v", err)
	}
	if signalled := signalsOf(t, logFile); len(signalled["61"]) != 0 {
		t.Errorf("zombie 61 was signalled: %v", signalled["61"])
	}
}

// TestKillTakesTwoCleanPassesAfterTheZombieCap: once 20 zombie passes have gone,
// a zombie no longer holds the script, but two clean passes in a row still come
// first. A live process that appears on a pass restarts the count. The row where
// it appears on the pass right after the cap is the one that matters: the zombie
// pass after that has zpasses at 20 but only one clean pass, so the script must
// not exit there. It exits on the next pass, the second clean one.
func TestKillTakesTwoCleanPassesAfterTheZombieCap(t *testing.T) {
	cases := []struct {
		name   string
		appear int // the pass whose continue makes the live process appear
		passes int // the passes the script makes
	}{
		{name: "a live process on the pass after the zombie cap", appear: 21, passes: 23},
		{name: "a live process on the pass that reaches the cap", appear: 20, passes: 22},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hook := fmt.Sprintf(`if [ "$1" -eq %d ]; then mkdir -p "$PROC/70/task/1" && printf '%%s\n' '70 (late) S 1 1 1' > "$PROC/70/stat"; fi`, tc.appear)
			out, status, proc, logFile := runKill(t, killSetup{
				procs: map[string]string{
					"1":  "1 (init) S 0 1 1",
					"50": "50 (sleep) S 1 1 1",
					"61": "61 (gone) Z 1 1 1",
				},
				hook: hook,
			})
			if status != 0 {
				t.Fatalf("exit %d, want 0; output %q", status, out)
			}
			if n := continues(t, logFile); n != tc.passes {
				t.Fatalf("passes = %d, want %d", n, tc.passes)
			}
			signalled := signalsOf(t, logFile)
			if !signalled["70"]["-STOP"] || !signalled["70"]["-KILL"] {
				t.Errorf("pid 70 got %v, want SIGSTOP then SIGKILL", signalled["70"])
			}
			if _, err := os.Stat(filepath.Join(proc, "70")); err == nil {
				t.Error("pid 70 survived the kill")
			}
			if len(signalled["61"]) != 0 {
				t.Errorf("zombie 61 was signalled: %v", signalled["61"])
			}
		})
	}
}

// TestKillNeedsTwoCleanPasses: an empty table is clean, but the script takes two
// clean passes, each begun by its own freeze of the place, before it exits 0.
func TestKillNeedsTwoCleanPasses(t *testing.T) {
	out, status, _, logFile := runKill(t, killSetup{
		procs: map[string]string{
			"1":  "1 (init) S 0 1 1",
			"50": "50 (sleep) S 1 1 1",
		},
	})
	if status != 0 {
		t.Fatalf("exit %d, want 0; output %q", status, out)
	}
	want := []string{"-STOP -1", "-CONT 50", "-STOP -1", "-CONT 50"}
	got := strings.Split(strings.TrimSpace(string(mustRead(t, logFile))), "\n")
	if !slices.Equal(got, want) {
		t.Fatalf("signals = %q, want %q", got, want)
	}
}

// TestKillFindsAProcessThatAppearsOnTheSecondScan: a process that is not in the
// table when the first scan runs, but is when the second one does (it appears
// after the second pass's freeze, as a fork can), is found by the second pass and
// killed. The script then takes two more clean passes, so it exits 0 with the
// process gone.
func TestKillFindsAProcessThatAppearsOnTheSecondScan(t *testing.T) {
	out, status, proc, logFile := runKill(t, killSetup{
		procs: map[string]string{
			"1":  "1 (init) S 0 1 1",
			"50": "50 (sleep) S 1 1 1",
		},
		hook: `if [ "$1" -eq 2 ]; then mkdir -p "$PROC/90/task/1" && printf '%s\n' '90 (late) S 1 1 1' > "$PROC/90/stat"; fi`,
	})
	if status != 0 {
		t.Fatalf("exit %d, want 0; output %q", status, out)
	}
	signalled := signalsOf(t, logFile)
	if !signalled["90"]["-STOP"] || !signalled["90"]["-KILL"] {
		t.Errorf("pid 90 got %v, want SIGSTOP then SIGKILL", signalled["90"])
	}
	if _, err := os.Stat(filepath.Join(proc, "90")); err == nil {
		t.Error("pid 90 survived the kill")
	}
	// Pass 1 clean, pass 2 finds and kills 90, passes 3 and 4 clean.
	if n := continues(t, logFile); n != 4 {
		t.Fatalf("passes = %d, want 4", n)
	}
}

func TestKillFailureNamesTheSurvivors(t *testing.T) {
	out, status, _, _ := killRun(t, map[string]string{
		"1":   "1 (init) S 0 1 1",
		"777": "777 (stuck) S 1 1 1",
	}, nil, "777")
	if status != killIncomplete {
		t.Fatalf("exit %d, want %d", status, killIncomplete)
	}
	err := killFailure(out)
	if !errors.Is(err, ErrKillIncomplete) {
		t.Fatalf("killFailure = %v, want ErrKillIncomplete", err)
	}
	if !strings.Contains(err.Error(), "survivor 777 S 1 stuck") {
		t.Fatalf("error %q does not name the survivor", err)
	}
}

func TestKillArgsCarriesTheProcRootAndTheKillCommand(t *testing.T) {
	want := []string{"50", "/proc", "kill", "0.1"}
	if got := KillArgs(50, productionProc, productionKill); !slices.Equal(got, want) {
		t.Fatalf("KillArgs = %q, want %q", got, want)
	}
}

func TestKillResultMapsTheExitStatus(t *testing.T) {
	if err := KillResult(0); err != nil {
		t.Fatalf("KillResult(0) = %v", err)
	}
	if err := KillResult(3); !errors.Is(err, ErrKillIncomplete) {
		t.Fatalf("KillResult(3) = %v, want ErrKillIncomplete", err)
	}
	if err := KillResult(2); err == nil || errors.Is(err, ErrKillIncomplete) {
		t.Fatalf("KillResult(2) = %v, want another error", err)
	}
}

// TestScriptsSetAFixedPATH: every script in a place starts by setting the fixed
// PATH, and runs under /bin/sh with a PATH of its own, so a PATH the place was
// given is not the one its programs are found on.
func TestScriptsSetAFixedPATH(t *testing.T) {
	for name, script := range map[string]string{
		"kill":   KillScript,
		"commit": CommitScript,
		"refs":   RefsScript,
		"bundle": BundleScript,
		"beyond": BeyondScript,
		"status": StatusScript,
		"sleep":  sleepScript,
	} {
		if !strings.HasPrefix(script, placePath) {
			t.Errorf("%s script does not start by setting the fixed PATH", name)
		}
	}
	out, status := runSh(t, []string{"PATH=" + t.TempDir()}, nil, placePath+`printf '%s\n' "$PATH"`)
	if status != 0 {
		t.Fatalf("exit %d", status)
	}
	if want := fixedPATH + "\n"; string(out) != want {
		t.Fatalf("PATH in the script = %q, want %q", out, want)
	}
}

// mustRead reads path, failing the test when it cannot.
func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestRefsAndBundleCarryTheMovedRefs(t *testing.T) {
	g := testGit(t)
	ctx := context.Background()
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	c1 := headSHA(t, g, repo)
	tree := gitRun(t, g, repo, "rev-parse", "HEAD^{tree}")
	gitRun(t, g, repo, "branch", "b1", c1)
	gitRun(t, g, repo, "branch", "b2", c1)
	start := refsOf(t, repo)
	if start["refs/heads/b1"] != c1 || start["refs/heads/b2"] != c1 {
		t.Fatalf("start refs = %v", start)
	}

	for _, b := range []string{"b1", "b2"} {
		n := gitRun(t, g, repo, "commit-tree", tree, "-p", c1, "-m", b)
		gitRun(t, g, repo, "update-ref", "refs/heads/"+b, n)
	}
	current := refsOf(t, repo)
	moved := MovedRefs(current, start)
	if want := []string{"refs/heads/b1", "refs/heads/b2"}; !slices.Equal(moved, want) {
		t.Fatalf("moved = %v, want %v", moved, want)
	}

	input := BundleInput(moved, slices.Collect(maps.Values(start)))
	out, status := runSh(t, scriptEnv(t), input, BundleScript, BundleArgs(repo)...)
	if status != 0 {
		t.Fatalf("BundleScript exit %d", status)
	}
	file := filepath.Join(t.TempDir(), "work.bundle")
	if err := os.WriteFile(file, out, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, repo, "bundle", "verify", file); err != nil {
		t.Fatalf("bundle verify: %v", err)
	}
	heads := gitRun(t, g, repo, "bundle", "list-heads", file)
	for _, b := range []string{"refs/heads/b1", "refs/heads/b2"} {
		if !strings.Contains(heads, " "+b) {
			t.Errorf("list-heads = %q, want %s", heads, b)
		}
	}
}

func TestMovedRefs(t *testing.T) {
	tests := []struct {
		name           string
		current, start map[string]string
		want           []string
	}{
		{"nothing moved", map[string]string{"refs/heads/main": "a"}, map[string]string{"refs/heads/main": "a"}, nil},
		{"a new ref", map[string]string{"refs/heads/main": "a", "refs/heads/b": "b"}, map[string]string{"refs/heads/main": "a"}, []string{"refs/heads/b"}},
		{"a moved ref", map[string]string{"refs/heads/main": "b"}, map[string]string{"refs/heads/main": "a"}, []string{"refs/heads/main"}},
		{"a ref gone", map[string]string{"refs/heads/main": "a"}, map[string]string{"refs/heads/main": "a", "refs/heads/old": "a"}, nil},
		{"sorted", map[string]string{"refs/heads/z": "1", "refs/heads/a": "1"}, map[string]string{}, []string{"refs/heads/a", "refs/heads/z"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := MovedRefs(tt.current, tt.start); !slices.Equal(got, tt.want) {
				t.Fatalf("MovedRefs = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseRefsDropsAShortOID(t *testing.T) {
	full := strings.Repeat("1", 40)
	refs, err := ParseRefs([]byte("abc123 refs/heads/short\n" + full + " refs/heads/main\n"))
	if err != nil {
		t.Fatalf("ParseRefs: %v", err)
	}
	if want := map[string]string{"refs/heads/main": full}; !maps.Equal(refs, want) {
		t.Fatalf("refs = %v, want %v", refs, want)
	}
	if _, err := ParseRefs([]byte(full + " \n")); err == nil {
		t.Fatal("a full oid with no ref name was accepted")
	}
}

// TestParseRefsRefusesACutList: container.Exec ends a stream it cut with a
// marker line, and the refs past the cut are missing, so ParseRefs refuses the
// whole list, however many refs came before the marker.
func TestParseRefsRefusesACutList(t *testing.T) {
	full := strings.Repeat("1", 40)
	for _, out := range []string{
		"[output cut at 1048512 bytes]\n",
		full + " refs/heads/main\n[output cut at 1048512 bytes]\n",
	} {
		if _, err := ParseRefs([]byte(out)); !errors.Is(err, errOutputCut) {
			t.Errorf("ParseRefs(%q) error = %v, want errOutputCut", out, err)
		}
	}
}

// TestParseCommitOutputRefusesACutOutput: a commit output the marker ends is an
// error, however many lines came before it, so no repository's line is trusted.
func TestParseCommitOutputRefusesACutOutput(t *testing.T) {
	for _, out := range []string{
		"[output cut at 1048512 bytes]\n",
		"committed /w/a\nclean /w/b\n[output cut at 1048512 bytes]\n",
	} {
		if _, err := ParseCommitOutput([]byte(out)); !errors.Is(err, errOutputCut) {
			t.Errorf("ParseCommitOutput(%q) error = %v, want errOutputCut", out, err)
		}
	}
}

// TestParseBeyondRefusesACutOutput: a beyond output the marker ends is an error,
// so a ref past the cut is never counted as having nothing to land.
func TestParseBeyondRefusesACutOutput(t *testing.T) {
	for _, out := range []string{
		"[output cut at 1048512 bytes]\n",
		"0 refs/heads/main\n[output cut at 1048512 bytes]\n",
	} {
		if _, err := ParseBeyond([]byte(out)); !errors.Is(err, errOutputCut) {
			t.Errorf("ParseBeyond(%q) error = %v, want errOutputCut", out, err)
		}
	}
}

// TestParseStatusOutputRefusesACutOutput: a status output the marker ends is an
// error, so a repository past the cut is never reported with zero values.
func TestParseStatusOutputRefusesACutOutput(t *testing.T) {
	dirs := []string{"/w/a"}
	for _, out := range []string{
		"[output cut at 1048512 bytes]\n",
		"status " + strings.Repeat("1", 40) + " main 0 0 /w/a\n[output cut at 1048512 bytes]\n",
	} {
		if _, err := ParseStatusOutput([]byte(out), dirs); !errors.Is(err, errOutputCut) {
			t.Errorf("ParseStatusOutput(%q) error = %v, want errOutputCut", out, err)
		}
	}
}

func TestBundleInput(t *testing.T) {
	got := string(BundleInput([]string{"refs/heads/a", "refs/heads/b"}, []string{"x", "x", "y"}))
	if want := "refs/heads/a\nrefs/heads/b\n^x\n^y\n"; got != want {
		t.Fatalf("BundleInput = %q, want %q", got, want)
	}
}

// TestStatusScriptCountsAheadAndDirty runs StatusScript with sh over a repository
// that has one commit past its start and one untracked file, and over a
// directory that is not a repository. The first reads its head, branch, one
// dirty path and one ahead commit; the second prints failed and nothing else.
func TestStatusScriptCountsAheadAndDirty(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	start := headSHA(t, g, repo)
	commit(t, g, repo, "more", "y")
	writeFile(t, filepath.Join(repo, "untracked.txt"), "z\n")
	missing := filepath.Join(t.TempDir(), "missing")

	args := StatusArgs([]StatusRepo{{Dir: repo, Starts: []string{start}}, {Dir: missing}})
	out, status := runSh(t, scriptEnv(t), nil, StatusScript, args...)
	if status != 0 {
		t.Fatalf("StatusScript exit %d, output %q", status, out)
	}
	got, err := ParseStatusOutput(out, []string{repo, missing})
	if err != nil {
		t.Fatalf("%v (output %q)", err, out)
	}
	want := []agentworkspace.RepoStatus{
		{Path: repo, Head: headSHA(t, g, repo), Branch: "main", Dirty: 1, Ahead: 1},
		{Path: missing},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("status = %+v, want %+v (output %q)", got, want, out)
	}
}

func TestStatusArgsCarriesEachRepoAndItsStarts(t *testing.T) {
	args := StatusArgs([]StatusRepo{{Dir: "/w/a b", Starts: []string{"x", "y"}}, {Dir: "/w/c"}})
	want := []string{"2", "/w/a b", "2", "x", "y", "/w/c", "0"}
	if !slices.Equal(args, want) {
		t.Fatalf("args = %q, want %q", args, want)
	}
}

func TestParseStatusOutput(t *testing.T) {
	oid := strings.Repeat("a", 40)
	dirs := []string{"/w/a b", "/w/c", "/w/d"}
	out := "status " + oid + " main 2 1 /w/a b\nstatus - - 0 0 /w/c\nfailed /w/d\nstatus " + oid + " main 0 0 /elsewhere\n"
	got, err := ParseStatusOutput([]byte(out), dirs)
	if err != nil {
		t.Fatal(err)
	}
	want := []agentworkspace.RepoStatus{
		{Path: "/w/a b", Head: oid, Branch: "main", Dirty: 2, Ahead: 1},
		{Path: "/w/c"},
		{Path: "/w/d"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("status = %+v, want %+v; a line for a dir not asked for is ignored", got, want)
	}
	if got, err := ParseStatusOutput(nil, []string{"/w/x"}); err != nil || got[0] != (agentworkspace.RepoStatus{Path: "/w/x"}) {
		t.Fatalf("no output = %+v, %v; want the repository with zero values", got, err)
	}

	bad := []struct{ name, out string }{
		{"a head that is not an object name", "status " + strings.Repeat("A", 40) + " main 0 0 /w/a\n"},
		{"a short head", "status abc main 0 0 /w/a\n"},
		{"a branch that starts with a dash", "status " + oid + " -x 0 0 /w/a\n"},
		{"a negative dirty count", "status " + oid + " main -1 0 /w/a\n"},
		{"a signed ahead count", "status " + oid + " main 0 +1 /w/a\n"},
		{"a count that is not a number", "status " + oid + " main 1 x /w/a\n"},
		{"a count too large for an int", "status " + oid + " main 99999999999999999999999 0 /w/a\n"},
		{"no dir", "status " + oid + " main 0 0 \n"},
		{"too few fields", "status " + oid + " main 0 0\n"},
		{"a failed line with no dir", "failed\n"},
		{"a dir named twice", "failed /w/a\nfailed /w/a\n"},
		{"an unknown line", "moved /w/a\n"},
	}
	for _, tt := range bad {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseStatusOutput([]byte(tt.out), []string{"/w/a"}); err == nil {
				t.Fatalf("output %q was accepted", tt.out)
			}
		})
	}
}

func TestCommitArgsCarryTheSuffixAndTheRules(t *testing.T) {
	args := CommitArgs(false, "", []CommitRepo{{Dir: "/w/a", StartTree: "t", StartHead: "h", Suffix: "0123456789abcdef", Rules: "x\ny\n"}})
	want := []string{"clone", "", "1", "/w/a", "t", "h", "0123456789abcdef", "x\ny\n", "0"}
	if !slices.Equal(args, want) {
		t.Errorf("args = %q, want %q", args, want)
	}
}

// TestCommitReportsTheTreeOfACleanMainWorktreeWhichEverTreeItIs has a place begin
// with an untracked file. Left as it started, the worktree is clean as the start
// tree, and the script gives that tree; with the file removed it is clean as HEAD's
// tree, and the script gives HEAD's. A repository with no recorded rules gives no
// tree line, and a worktree with work gives none either.
func TestCommitReportsTheTreeOfACleanMainWorktreeWhichEverTreeItIs(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "repo")
	newRepo(t, g, repo)
	writeFile(t, filepath.Join(repo, "untracked.txt"), "there at the start\n")
	start := nameWith(t, g, repo, "")
	head := headSHA(t, g, repo)
	headTree := gitRun(t, g, repo, "rev-parse", "HEAD^{tree}")
	if start == headTree {
		t.Fatal("the start tree is HEAD's")
	}
	// Rules "" means the place's own, so a recorded rule is needed to name the tree
	// the way a return does: any non-empty list.
	rules := func() CommitRepo {
		return CommitRepo{Dir: repo, StartTree: start, StartHead: head, Suffix: suf(t), Rules: "ignored.tmp\n"}
	}
	start = nameWith(t, g, repo, "ignored.tmp\n")

	c := rules()
	c.StartTree = start
	lines, status := commitRepos(t, c)
	if status != 0 || len(lines) != 2 || lines[0] != (CommitLine{State: "clean", Dir: repo}) || lines[1] != (CommitLine{State: "tree", Dir: repo, Tree: start}) {
		t.Fatalf("unchanged: %v, exit %d, want clean and the start tree %s", lines, status, start)
	}

	if err := os.Remove(filepath.Join(repo, "untracked.txt")); err != nil {
		t.Fatal(err)
	}
	c = rules()
	c.StartTree = start
	lines, status = commitRepos(t, c)
	if status != 0 || len(lines) != 2 || lines[1] != (CommitLine{State: "tree", Dir: repo, Tree: headTree}) {
		t.Fatalf("reverted: %v, exit %d, want clean and HEAD's tree %s", lines, status, headTree)
	}

	// no rules recorded: no tree line
	lines, _ = commitRepos(t, CommitRepo{Dir: repo, StartTree: start, StartHead: head})
	for _, l := range lines {
		if l.State == "tree" {
			t.Errorf("a tree line for a place with no recorded rules: %v", lines)
		}
	}

	writeFile(t, filepath.Join(repo, "work.txt"), "new work\n")
	c = rules()
	c.StartTree = start
	lines, _ = commitRepos(t, c)
	if len(lines) != 1 || lines[0].State != "committed" {
		t.Errorf("with work: %v, want committed alone", lines)
	}
}
