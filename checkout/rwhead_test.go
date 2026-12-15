package checkout

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rwHeadID is the place id the HEAD tests land work under.
const rwHeadID = "0123456789ab"

// placeHEAD writes the place's HEAD file at rel under the state directory dir.
func placeHEAD(t *testing.T, dir, rel, text string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, filepath.FromSlash(rel)), text)
}

// TestRWRefreshMainStaysWhileALinkedWorktreeMoved: the agent committed in a linked
// worktree only. The branch it moved is shared, so the main checkout's HEAD names
// main, which did not move: main's HEAD stays, and the linked worktree's moves to
// the work it landed.
func TestRWRefreshMainStaysWhileALinkedWorktreeMoved(t *testing.T) {
	ctx := context.Background()
	g := testGit(t)
	app := filepath.Join(t.TempDir(), "app")
	newRepo(t, g, app)
	start := gitRun(t, g, app, "rev-parse", "HEAD")
	wt := filepath.Join(t.TempDir(), "wt")
	gitRun(t, g, app, "worktree", "add", "-q", "-b", "wtb", wt, start)
	commit(t, g, wt, "agent.txt", "agent work\n")
	landed := gitRun(t, g, wt, "rev-parse", "HEAD")
	gitRun(t, g, wt, "reset", "-q", start) // wtb back to start, as the landing leaves it
	gitRun(t, g, app, "branch", "workspace/"+rwHeadID+"/wtb", landed)

	dir := t.TempDir()
	placeHEAD(t, dir, "gitdirs/0/HEAD", "ref: refs/heads/main\n")
	placeHEAD(t, dir, "gitdirs/0/worktrees/wt/HEAD", "ref: refs/heads/wtb\n")
	mainRepo := ManifestRepo{Path: app, StartHead: start, StartBranch: "refs/heads/main", GitDir: "gitdirs/0", GitHead: "gitdirs/0/HEAD", Landed: true}
	linked := ManifestRepo{Path: wt, StartHead: start, StartBranch: "refs/heads/wtb", GitFile: "gitfiles/0", GitOwner: "gitdirs/0",
		GitHead: "gitdirs/0/worktrees/wt/HEAD", Landed: true,
		LandedRefs: []LandedRef{{Name: "refs/heads/wtb", Branch: "workspace/" + rwHeadID + "/wtb", New: landed}}}

	if notes := rwRefresh(ctx, g, dir, mainRepo); len(notes) != 0 {
		t.Errorf("main's notes = %q, want none", notes)
	}
	if got := gitRun(t, g, app, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Errorf("main's HEAD = %s, want main", got)
	}
	notes := rwRefresh(ctx, g, dir, linked)
	if len(notes) != 1 || !strings.Contains(notes[0], "HEAD now names workspace/"+rwHeadID+"/wtb") {
		t.Fatalf("linked worktree's notes = %q", notes)
	}
	if got := gitRun(t, g, wt, "symbolic-ref", "HEAD"); got != "refs/heads/workspace/"+rwHeadID+"/wtb" {
		t.Errorf("linked worktree's HEAD = %s", got)
	}
	if got := gitRun(t, g, app, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Errorf("main's HEAD moved to %s", got)
	}
}

// TestRWRefreshStaysOnTheStartWhenTheAgentSwitchedBack: the agent committed on a
// new branch, then switched back to main. The place's HEAD names main, which did
// not move, so the person's HEAD stays on main and says nothing.
func TestRWRefreshStaysOnTheStartWhenTheAgentSwitchedBack(t *testing.T) {
	ctx := context.Background()
	g := testGit(t)
	app := filepath.Join(t.TempDir(), "app")
	newRepo(t, g, app)
	start := gitRun(t, g, app, "rev-parse", "HEAD")
	gitRun(t, g, app, "checkout", "-q", "-b", "feature")
	commit(t, g, app, "agent.txt", "agent work\n")
	landed := gitRun(t, g, app, "rev-parse", "HEAD")
	gitRun(t, g, app, "checkout", "-q", "main")

	dir := t.TempDir()
	placeHEAD(t, dir, "gitdirs/0/HEAD", "ref: refs/heads/main\n")
	mr := ManifestRepo{Path: app, StartHead: start, StartBranch: "refs/heads/main", GitDir: "gitdirs/0", GitHead: "gitdirs/0/HEAD", Landed: true,
		LandedRefs: []LandedRef{{Name: "refs/heads/feature", Branch: "workspace/" + rwHeadID + "/feature", New: landed}}}
	if notes := rwRefresh(ctx, g, dir, mr); len(notes) != 0 {
		t.Errorf("notes = %q, want none", notes)
	}
	if got := gitRun(t, g, app, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Errorf("HEAD = %s, want main", got)
	}
}

// TestRWRefreshMovesToAnotherMovedBranch: the place ended on a branch other than
// the start, which landed. The person's HEAD moves to that branch's landing, and
// the start branch is unchanged.
func TestRWRefreshMovesToAnotherMovedBranch(t *testing.T) {
	ctx := context.Background()
	g := testGit(t)
	app := filepath.Join(t.TempDir(), "app")
	newRepo(t, g, app)
	start := gitRun(t, g, app, "rev-parse", "HEAD")
	gitRun(t, g, app, "checkout", "-q", "-b", "feature")
	commit(t, g, app, "agent.txt", "agent work\n")
	landed := gitRun(t, g, app, "rev-parse", "HEAD")
	gitRun(t, g, app, "checkout", "-q", "main")
	writeFile(t, filepath.Join(app, "agent.txt"), "agent work\n")
	gitRun(t, g, app, "branch", "workspace/"+rwHeadID+"/feature", landed)

	dir := t.TempDir()
	placeHEAD(t, dir, "gitdirs/0/HEAD", "ref: refs/heads/feature\n")
	mr := ManifestRepo{Path: app, StartHead: start, StartBranch: "refs/heads/main", GitDir: "gitdirs/0", GitHead: "gitdirs/0/HEAD", Landed: true,
		LandedRefs: []LandedRef{{Name: "refs/heads/feature", Branch: "workspace/" + rwHeadID + "/feature", New: landed}}}
	notes := rwRefresh(ctx, g, dir, mr)
	if len(notes) != 1 || !strings.Contains(notes[0], "HEAD now names workspace/"+rwHeadID+"/feature") || !strings.Contains(notes[0], "main is unchanged") {
		t.Fatalf("notes = %q", notes)
	}
	if got := gitRun(t, g, app, "symbolic-ref", "HEAD"); got != "refs/heads/workspace/"+rwHeadID+"/feature" {
		t.Errorf("HEAD = %s", got)
	}
	if st := gitRun(t, g, app, "status", "--porcelain"); st != "" {
		t.Errorf("status = %q, want empty", st)
	}
}

// TestRWRefreshPlaceBranchWithNoNewWork: the place ended on a branch that did not
// move, which is not the start. HEAD stays, and the note says the place ended
// there with no new work.
func TestRWRefreshPlaceBranchWithNoNewWork(t *testing.T) {
	ctx := context.Background()
	g := testGit(t)
	app := filepath.Join(t.TempDir(), "app")
	newRepo(t, g, app)
	start := gitRun(t, g, app, "rev-parse", "HEAD")
	gitRun(t, g, app, "branch", "idle", start)

	dir := t.TempDir()
	placeHEAD(t, dir, "gitdirs/0/HEAD", "ref: refs/heads/idle\n")
	mr := ManifestRepo{Path: app, StartHead: start, StartBranch: "refs/heads/main", GitDir: "gitdirs/0", GitHead: "gitdirs/0/HEAD", Landed: true,
		LandedRefs: []LandedRef{{Name: "refs/heads/main", Branch: "workspace/" + rwHeadID + "/main", New: start}}}
	notes := rwRefresh(ctx, g, dir, mr)
	if len(notes) != 1 || !strings.Contains(notes[0], "the place ended on idle with no new work") {
		t.Fatalf("notes = %q", notes)
	}
	if got := gitRun(t, g, app, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Errorf("HEAD = %s, want main", got)
	}
}

// TestRWRefreshDetachedHEADOnlyAtALandedCommit: a detached start moves to the
// commit its place's HEAD is detached at only when a detached head landed there;
// a commit that did not land leaves HEAD, and a detached place beside a branch
// start leaves it too.
func TestRWRefreshDetachedHEADOnlyAtALandedCommit(t *testing.T) {
	ctx := context.Background()
	g := testGit(t)
	app := filepath.Join(t.TempDir(), "app")
	newRepo(t, g, app)
	start := gitRun(t, g, app, "rev-parse", "HEAD")
	commit(t, g, app, "agent.txt", "agent work\n")
	other := gitRun(t, g, app, "rev-parse", "HEAD")
	gitRun(t, g, app, "checkout", "-q", "--detach", start)

	dir := t.TempDir()
	placeHEAD(t, dir, "gitdirs/0/HEAD", other+"\n")
	detached := ManifestRepo{Path: app, StartHead: start, GitDir: "gitdirs/0", GitHead: "gitdirs/0/HEAD", Landed: true}
	notes := rwRefresh(ctx, g, dir, detached)
	if len(notes) != 1 || !strings.Contains(notes[0], "detached at "+other+", which did not land") {
		t.Fatalf("notes = %q", notes)
	}
	if got := testHeadOf(t, g, app); got != start {
		t.Errorf("HEAD = %s, want the start %s", got, start)
	}

	placeHEAD(t, dir, "gitdirs/0/HEAD", start+"\n")
	if notes := rwRefresh(ctx, g, dir, detached); len(notes) != 0 {
		t.Errorf("a place still at the start: notes = %q, want none", notes)
	}

	gitRun(t, g, app, "checkout", "-q", "main")
	placeHEAD(t, dir, "gitdirs/0/HEAD", other+"\n")
	onBranch := ManifestRepo{Path: app, StartHead: start, StartBranch: "refs/heads/main", GitDir: "gitdirs/0", GitHead: "gitdirs/0/HEAD", Landed: true,
		LandedRefs: []LandedRef{{Name: "HEAD", Branch: "workspace/" + rwHeadID + "/HEAD-" + other[:7], New: other}}}
	notes = rwRefresh(ctx, g, dir, onBranch)
	if len(notes) != 1 || !strings.Contains(notes[0], "detached at "+other+" and the start was on main") {
		t.Fatalf("branch start: notes = %q", notes)
	}
	if got := gitRun(t, g, app, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Errorf("HEAD = %s, want main", got)
	}
}

// TestRWRefreshLeavesHEADOnAnUnreadablePlaceHEAD: a place HEAD that is garbage, a
// link, another ref namespace, a missing file or no path recorded is no refresh,
// with a note that says why. The person's HEAD stays on the start.
func TestRWRefreshLeavesHEADOnAnUnreadablePlaceHEAD(t *testing.T) {
	ctx := context.Background()
	const wantBranch = "refs/heads/main"
	cases := []struct {
		name string
		set  func(t *testing.T, dir string) // writes the place's HEAD, or none
		head string                         // GitHead of the repository; "" for none recorded
		want string                         // a substring of the note
	}{
		{"garbage", func(t *testing.T, dir string) { placeHEAD(t, dir, "gitdirs/0/HEAD", "garbage\n") }, "gitdirs/0/HEAD", "neither a branch nor a commit"},
		{"no newline", func(t *testing.T, dir string) { placeHEAD(t, dir, "gitdirs/0/HEAD", "ref: refs/heads/feature") }, "gitdirs/0/HEAD", "not one line"},
		{"other namespace", func(t *testing.T, dir string) {
			placeHEAD(t, dir, "gitdirs/0/HEAD", "ref: refs/remotes/origin/feature\n")
		}, "gitdirs/0/HEAD", "is not a branch"},
		{"a symlink", func(t *testing.T, dir string) {
			placeHEAD(t, dir, "elsewhere", "ref: refs/heads/feature\n")
			if err := os.Symlink(filepath.Join(dir, "elsewhere"), filepath.Join(dir, "gitdirs", "0", "HEAD")); err != nil {
				t.Fatal(err)
			}
		}, "gitdirs/0/HEAD", "not a plain file"},
		{"missing", func(t *testing.T, dir string) {}, "gitdirs/0/HEAD", "cannot be read"},
		{"no path recorded", func(t *testing.T, dir string) {}, "", "no git directory"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := testGit(t)
			app := filepath.Join(t.TempDir(), "app")
			newRepo(t, g, app)
			start := gitRun(t, g, app, "rev-parse", "HEAD")
			gitRun(t, g, app, "branch", "feature", start)
			gitRun(t, g, app, "branch", "workspace/"+rwHeadID+"/feature", start)
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "gitdirs", "0"), 0o700); err != nil {
				t.Fatal(err)
			}
			tc.set(t, dir)
			mr := ManifestRepo{Path: app, StartHead: start, StartBranch: wantBranch, GitDir: "gitdirs/0", GitHead: tc.head, Landed: true,
				LandedRefs: []LandedRef{{Name: "refs/heads/feature", Branch: "workspace/" + rwHeadID + "/feature", New: start}}}
			notes := rwRefresh(ctx, g, dir, mr)
			if len(notes) != 1 || !strings.Contains(notes[0], tc.want) || !strings.Contains(notes[0], "HEAD is left as it is") {
				t.Fatalf("notes = %q, want one naming %q", notes, tc.want)
			}
			if got := gitRun(t, g, app, "symbolic-ref", "HEAD"); got != wantBranch {
				t.Errorf("HEAD = %s, want main", got)
			}
		})
	}
}

// TestRWBlockedCatchesAStagedSubmoduleChangeIgnoredByConfig: a submodule whose
// pointer is staged to a new commit, where .gitmodules says ignore = all, still
// counts as a staged change. The check runs with --ignore-submodules=none.
func TestRWBlockedCatchesAStagedSubmoduleChangeIgnoredByConfig(t *testing.T) {
	ctx := context.Background()
	g := testGit(t)
	sub := filepath.Join(t.TempDir(), "sub")
	newRepo(t, g, sub)
	app := filepath.Join(t.TempDir(), "app")
	newRepo(t, g, app)
	gitRun(t, g, app, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "sub")
	gitRun(t, g, app, "config", "-f", ".gitmodules", "submodule.sub.ignore", "all")
	gitRun(t, g, app, "add", ".gitmodules")
	gitRun(t, g, app, "commit", "-q", "-m", "add the submodule")
	commit(t, g, filepath.Join(app, "sub"), "more.txt", "more\n")
	gitRun(t, g, app, "add", "sub")

	if _, err := g.Run(ctx, app, "diff", "--cached", "--quiet"); err != nil {
		t.Skipf("git shows the staged pointer without the flag here, so the config does not hide it: nothing to catch (%v)", err)
	}
	why, err := rwBlocked(ctx, g, app)
	if err != nil {
		t.Fatal(err)
	}
	if why != "the index has staged changes" {
		t.Errorf("rwBlocked = %q, want the staged change caught", why)
	}
}

// TestRWStartBareLikeLeftAloneAtReturn: a person's project holds HEAD, objects and
// refs beside its .git at Make. The plan records the project as bare-looking, and
// the return's disable scan leaves its HEAD alone. Without the record it is
// renamed, as a session's bare repository would be.
func TestRWStartBareLikeLeftAloneAtReturn(t *testing.T) {
	for _, recordIt := range []bool{true, false} {
		name := "without the record it is disabled"
		if recordIt {
			name = "with the record it is left alone"
		}
		t.Run(name, func(t *testing.T) {
			loc := t.TempDir()
			g := testGit(t)
			app := filepath.Join(loc, "app")
			newRepo(t, g, app)
			writeFile(t, filepath.Join(app, "HEAD"), "ref: refs/heads/main\n")
			writeFile(t, filepath.Join(app, "objects", "keep"), "x\n")
			writeFile(t, filepath.Join(app, "refs", "keep"), "x\n")
			plan := RWPlan{Identity: []GitIdentity{{Path: "app/.git", Kind: DotGitDir}}}

			var startBare []string
			if recordIt {
				startBare = rwStartBareLike(loc, plan)
				if len(startBare) != 1 || startBare[0] != "app" {
					t.Fatalf("StartBareLike = %q, want [app]", startBare)
				}
			}
			dir := t.TempDir()
			mf := Manifest{Location: loc, RW: &plan, StartBareLike: startBare}
			if err := WriteManifest(dir, mf); err != nil {
				t.Fatal(err)
			}
			if err := (&DockerMaker{}).rwDisable(rwHeadID, dir, &mf); err != nil {
				t.Fatal(err)
			}
			_, err := os.Lstat(filepath.Join(app, "HEAD"))
			if recordIt && err != nil {
				t.Errorf("the project's HEAD was touched: %v", err)
			}
			if !recordIt && err == nil {
				t.Errorf("without the record the project's HEAD was kept, want it disabled")
			}
		})
	}
}
