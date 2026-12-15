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
// main, which did not move: main's HEAD stays. The linked worktree's start branch
// wtb fast-forwards to the work it landed, and its HEAD stays on it.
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
	if len(notes) != 1 || !strings.Contains(notes[0], "wtb moved to "+shortOID(landed)) || !strings.Contains(notes[0], "a fast-forward") {
		t.Fatalf("linked worktree's notes = %q", notes)
	}
	if got := gitRun(t, g, wt, "symbolic-ref", "HEAD"); got != "refs/heads/wtb" {
		t.Errorf("linked worktree's HEAD = %s, want wtb", got)
	}
	if got := gitRun(t, g, app, "rev-parse", "wtb"); got != landed {
		t.Errorf("wtb = %s, want the landed %s", got, landed)
	}
	if refs := gitRun(t, g, app, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/"+rwHeadID+"/wtb"); refs != "" {
		t.Errorf("the workspace branch remains: %q", refs)
	}
	if got := gitRun(t, g, app, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Errorf("main's HEAD moved to %s", got)
	}
}

// fastForwardScenario makes app on main at start, with the agent's commit landed
// as workspace/<id>/main on top of start, and the place's HEAD on main. The
// agent's file is in the person's tree too, as rw mode has it. It returns the
// repository's git, its path, the state directory, start and landed.
func fastForwardScenario(t *testing.T) (*Git, string, string, string, string) {
	t.Helper()
	g := testGit(t)
	app := filepath.Join(t.TempDir(), "app")
	newRepo(t, g, app)
	start := gitRun(t, g, app, "rev-parse", "HEAD")
	gitRun(t, g, app, "branch", "workspace/"+rwHeadID+"/main", start)
	gitRun(t, g, app, "checkout", "-q", "workspace/"+rwHeadID+"/main")
	commit(t, g, app, "agent.txt", "agent work\n")
	landed := gitRun(t, g, app, "rev-parse", "HEAD")
	gitRun(t, g, app, "checkout", "-q", "main")
	writeFile(t, filepath.Join(app, "agent.txt"), "agent work\n")
	dir := t.TempDir()
	placeHEAD(t, dir, "gitdirs/0/HEAD", "ref: refs/heads/main\n")
	return g, app, dir, start, landed
}

// fastForwardRepo is the manifest of fastForwardScenario's repository: its start
// branch main landed at landed, as workspace/<id>/main.
func fastForwardRepo(app, start, landed string) ManifestRepo {
	return ManifestRepo{Path: app, StartHead: start, StartBranch: "refs/heads/main", GitDir: "gitdirs/0", GitHead: "gitdirs/0/HEAD", Landed: true,
		LandedRefs: []LandedRef{{Name: "refs/heads/main", Branch: "workspace/" + rwHeadID + "/main", New: landed}}}
}

// TestRWRefreshFastForwardsTheStartBranch: the place ended on the start branch,
// and its landing is a fast-forward of it. main moves to the landed work and HEAD
// stays on main; the workspace branch is removed; a return tried again says
// nothing. The report names main at the landed commit.
func TestRWRefreshFastForwardsTheStartBranch(t *testing.T) {
	ctx := context.Background()
	g, app, dir, start, landed := fastForwardScenario(t)
	mr := fastForwardRepo(app, start, landed)

	notes := rwRefresh(ctx, g, dir, mr)
	if len(notes) != 1 || !strings.Contains(notes[0], "main moved to "+shortOID(landed)) || !strings.Contains(notes[0], "a fast-forward") {
		t.Fatalf("notes = %q", notes)
	}
	if got := gitRun(t, g, app, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Errorf("HEAD = %s, want main", got)
	}
	if got := gitRun(t, g, app, "rev-parse", "main"); got != landed {
		t.Errorf("main = %s, want the landed %s", got, landed)
	}
	if refs := gitRun(t, g, app, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/"+rwHeadID+"/main"); refs != "" {
		t.Errorf("the workspace branch remains: %q", refs)
	}
	if st := gitRun(t, g, app, "status", "--porcelain"); st != "" {
		t.Errorf("status = %q, want empty", st)
	}
	if notes := rwRefresh(ctx, g, dir, mr); len(notes) != 0 {
		t.Errorf("a return tried again: notes = %q, want none", notes)
	}
	if branch, head, ok := rwReportHead(ctx, g, mr); !ok || branch != "main" || head != landed {
		t.Errorf("report = %q at %q, ok %v; want main at %s", branch, head, ok, landed)
	}
}

// TestRWRefreshFastForwardFallsBackWithItsReason: when the start branch cannot
// fast-forward, the workspace branch is kept and HEAD moves to it as for any other
// branch, or stays when HEAD itself cannot move. The note gives the reason.
func TestRWRefreshFastForwardFallsBackWithItsReason(t *testing.T) {
	ctx := context.Background()
	t.Run("the person's branch moved meanwhile", func(t *testing.T) {
		g, app, dir, start, landed := fastForwardScenario(t)
		commit(t, g, app, "person.txt", "person\n")
		person := gitRun(t, g, app, "rev-parse", "main")
		notes := rwRefresh(ctx, g, dir, fastForwardRepo(app, start, landed))
		if len(notes) != 1 || !strings.Contains(notes[0], "main moved since the place was made, so the work is on workspace/"+rwHeadID+"/main") {
			t.Fatalf("notes = %q", notes)
		}
		// HEAD names main and main moved, so HEAD stays where it is, as today.
		if got := gitRun(t, g, app, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
			t.Errorf("HEAD = %s, want main", got)
		}
		if got := gitRun(t, g, app, "rev-parse", "main"); got != person {
			t.Errorf("main = %s, want the person's %s", got, person)
		}
		if got := gitRun(t, g, app, "rev-parse", "workspace/"+rwHeadID+"/main"); got != landed {
			t.Errorf("the workspace branch = %s, want the landed %s", got, landed)
		}
	})
	t.Run("not a fast-forward: the place's main is unrelated to the start", func(t *testing.T) {
		g, app, dir, start, _ := fastForwardScenario(t)
		tree := gitRun(t, g, app, "rev-parse", start+"^{tree}")
		unrelated := gitRun(t, g, app, "commit-tree", tree, "-m", "unrelated")
		gitRun(t, g, app, "branch", "-f", "workspace/"+rwHeadID+"/main", unrelated)
		notes := rwRefresh(ctx, g, dir, fastForwardRepo(app, start, unrelated))
		if len(notes) != 1 || !strings.Contains(notes[0], "the work is not a fast-forward of main, so the work is on workspace/"+rwHeadID+"/main") {
			t.Fatalf("notes = %q", notes)
		}
		if got := gitRun(t, g, app, "symbolic-ref", "HEAD"); got != "refs/heads/workspace/"+rwHeadID+"/main" {
			t.Errorf("HEAD = %s, want the workspace branch", got)
		}
		if got := gitRun(t, g, app, "rev-parse", "main"); got != start {
			t.Errorf("main = %s, want its start %s", got, start)
		}
	})
	t.Run("staged changes: HEAD stays, with the reason", func(t *testing.T) {
		g, app, dir, start, landed := fastForwardScenario(t)
		writeFile(t, filepath.Join(app, "staged.txt"), "x\n")
		gitRun(t, g, app, "add", "staged.txt")
		notes := rwRefresh(ctx, g, dir, fastForwardRepo(app, start, landed))
		if len(notes) != 1 || !strings.Contains(notes[0], "the index has staged changes") || !strings.Contains(notes[0], "left as it is") {
			t.Fatalf("notes = %q", notes)
		}
		if got := gitRun(t, g, app, "rev-parse", "main"); got != start {
			t.Errorf("main = %s, want its start %s", got, start)
		}
		if got := gitRun(t, g, app, "rev-parse", "workspace/"+rwHeadID+"/main"); got != landed {
			t.Errorf("the workspace branch = %s, want the landed %s", got, landed)
		}
	})
}

// TestRWReportHeadNamesMainAfterAFastForward: a start branch that fast-forwarded
// is reported as the branch HEAD names, at the landed commit; before the
// fast-forward the report names the workspace branch, as it did.
func TestRWReportHeadNamesMainAfterAFastForward(t *testing.T) {
	ctx := context.Background()
	g, app, _, start, landed := fastForwardScenario(t)
	mr := fastForwardRepo(app, start, landed)
	if branch, head, ok := rwReportHead(ctx, g, mr); !ok || branch != "workspace/"+rwHeadID+"/main" || head != landed {
		t.Errorf("before the fast-forward: branch %q at %q, ok %v", branch, head, ok)
	}
	gitRun(t, g, app, "update-ref", "refs/heads/main", landed, start)
	if branch, head, ok := rwReportHead(ctx, g, mr); !ok || branch != "main" || head != landed {
		t.Errorf("after the fast-forward: branch %q at %q, ok %v; want main at %s", branch, head, ok, landed)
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
	// update-index stages the new pointer on any git: a newer git's add
	// honors ignore = all and stages nothing.
	moved := gitRun(t, g, filepath.Join(app, "sub"), "rev-parse", "HEAD")
	gitRun(t, g, app, "update-index", "--cacheinfo", "160000,"+moved+",sub")
	if gitRun(t, g, app, "diff", "--cached", "--name-only", "--ignore-submodules=none") != "sub" {
		t.Fatal("the submodule's new pointer is not staged")
	}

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
