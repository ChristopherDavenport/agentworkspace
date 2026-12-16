//go:build docker

package checkout

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// commitIn commits file, written with a line of text, in dir inside the place,
// as the agent would. dir is the place's path of a repository or worktree.
func (p *realPlace) commitIn(dir, file string) {
	p.t.Helper()
	p.run("sh", "-c", fmt.Sprintf("echo agent > %[1]s/%[2]s && git -C %[1]s add %[2]s && git -C %[1]s -c user.name=agent -c user.email=agent@example.test -c commit.gpgsign=false commit -q -m 'the agent work'", dir, file))
}

// expectLanded fails the test for each repository of a return that did not land.
func expectLanded(t *testing.T, ret agentworkspace.Returned) {
	t.Helper()
	for _, r := range ret.Repos {
		if r.Err != "" {
			t.Errorf("repository %q did not land: %s (notes %q)", r.Path, r.Err, ret.Notes)
		}
	}
}

// TestDockerRWMakeAndReturn makes an rw place over a repository with an
// uncommitted modification. Make writes no loose object into the person's object
// store. Inside the place the agent commits a file on main; the return
// fast-forwards the person's main to it, HEAD stays on main, and no
// workspace/<id>/main branch is left. Only the agent's commit lands: the return
// commits nothing in rw mode, so the person's uncommitted modification stays in
// the tree.
func TestDockerRWMakeAndReturn(t *testing.T) {
	p := newRealPlace(t, nil)
	writeFile(t, filepath.Join(p.repo, "README"), "changed by the person\n")
	start := gitRun(t, p.g, p.repo, "rev-parse", "main")
	objects := filepath.Join(p.repo, ".git", "objects")
	before := looseObjects(t, objects)

	p.make(agentworkspace.MakeRequest{Mode: agentworkspace.ModeRW})
	for o := range looseObjects(t, objects) {
		if !before[o] {
			t.Errorf("Make wrote the loose object %s into the person's object store", o)
		}
	}

	p.commitAgentWork()
	ret, err := p.m.Return(p.ctx, p.id)
	if err != nil {
		t.Fatalf("return: %v; repos %+v; notes %q", err, ret.Repos, ret.Notes)
	}
	expectLanded(t, ret)
	if got := gitRun(t, p.g, p.repo, "rev-list", "--count", start+"..main"); got != "1" {
		t.Errorf("commits of main past its start = %s, want the agent's commit; log:\n%s", got,
			gitRun(t, p.g, p.repo, "log", "--format=%h %s", "--name-status", start+"..main"))
	}
	if got := gitRun(t, p.g, p.repo, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Errorf("the person's HEAD names %q, want main", got)
	}
	if refs := gitRun(t, p.g, p.repo, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/"+p.id+"/"); refs != "" {
		t.Errorf("the return left workspace branches %q; the fast-forward should remove them", refs)
	}
	if got := gitRun(t, p.g, p.repo, "show", "main:agent.txt"); got != "agent" {
		t.Errorf("agent.txt on main = %q, want agent", got)
	}
	if got, want := gitRun(t, p.g, p.repo, "show", "main:README"), gitRun(t, p.g, p.repo, "show", start+":README"); got != want {
		t.Errorf("README on main = %q, want the start's %q: the person's modification was committed", got, want)
	}
	if got, err := os.ReadFile(filepath.Join(p.repo, "README")); err != nil || string(got) != "changed by the person\n" {
		t.Errorf("the person's uncommitted README = %q, %v; want the modification still in the tree", got, err)
	}
	if left := p.containersLeft(); left != "" {
		t.Errorf("docker ps left %q behind", left)
	}
}

// TestDockerRWHuskyIsReadOnly makes an rw place over a repository with husky 9's
// layout: core.hooksPath is .husky/_, whose hook files run those in .husky. In
// the place no hook can be written, made, removed or moved aside, in .husky or
// in .husky/_, the tree beside them is writable, and HUSKY is 0. The return
// leaves the person's hook files as they were.
func TestDockerRWHuskyIsReadOnly(t *testing.T) {
	p := newRealPlace(t, nil)
	husky9(t, p.g, p.repo, ".husky")
	p.make(agentworkspace.MakeRequest{Mode: agentworkspace.ModeRW})

	for _, write := range []string{
		"echo agent > .husky/pre-commit",
		"echo agent > .husky/pre-push",
		"echo agent > .husky/_/h",
		"echo agent > .husky/_/pre-commit",
		"rm -f .husky/pre-commit",
		"mv .husky husky-aside",
	} {
		p.run("sh", "-c", fmt.Sprintf("cd %s && if %s; then exit 1; fi", p.evalRepo, write))
	}
	p.run("sh", "-c", fmt.Sprintf(`test "$HUSKY" = 0 && echo agent > %s/beside.txt`, p.evalRepo))

	ret, err := p.m.Return(p.ctx, p.id)
	if err != nil {
		t.Fatalf("return: %v; repos %+v; notes %q", err, ret.Repos, ret.Notes)
	}
	expectLanded(t, ret)
	if got, err := os.ReadFile(filepath.Join(p.repo, ".husky", "pre-commit")); err != nil || string(got) != "exit 0\n" {
		t.Errorf("the person's .husky/pre-commit = %q, %v; want it as it was", got, err)
	}
	if _, err := os.Stat(filepath.Join(p.repo, ".husky", "pre-push")); !os.IsNotExist(err) {
		t.Errorf("the place made a hook in the person's .husky: %v", err)
	}
	if left := p.containersLeft(); left != "" {
		t.Errorf("docker ps left %q behind", left)
	}
}

// TestDockerRWHoldsAShallowSubmodule makes an rw place over a repository that
// ignores a clone with a shallow submodule, which rw does not clone. In the
// place the submodule cannot be written, its .git file is the generated one, a
// file mounted over a file in a read-only mount, and git works in the clone that
// holds it. The return leaves no pin in the submodule.
func TestDockerRWHoldsAShallowSubmodule(t *testing.T) {
	p := newRealPlace(t, nil)
	commit(t, p.g, p.repo, ".gitignore", "third/\n")
	sub := shallowSubmodule(t, p.g, filepath.Join(p.repo, "third", "lib"))
	p.make(agentworkspace.MakeRequest{Mode: agentworkspace.ModeRW})

	lib := filepath.Join(p.evalRepo, "third", "lib")
	p.run("sh", "-c", fmt.Sprintf("cd %s && if echo agent > sub/agent.txt; then exit 1; fi", lib))
	p.run("sh", "-c", fmt.Sprintf(`cd %s && out=$(git status --porcelain) && test -z "$out" && git add -A`, lib))

	ret, err := p.m.Return(p.ctx, p.id)
	if err != nil {
		t.Fatalf("return: %v; repos %+v; notes %q", err, ret.Repos, ret.Notes)
	}
	expectLanded(t, ret)
	if pins := gitRun(t, p.g, sub, "for-each-ref", "refs/workspace-pin/"); pins != "" {
		t.Errorf("pins left in the submodule: %s", pins)
	}
	if left := p.containersLeft(); left != "" {
		t.Errorf("docker ps left %q behind", left)
	}
}

// TestDockerRWDisablesANewRepo makes an rw place, then inside it creates a
// repository in a new folder and a bare-looking folder, which the session made.
// The return renames each one's HEAD out of the way and names the rename that
// restores it; the nested repository's object store is not moved.
func TestDockerRWDisablesANewRepo(t *testing.T) {
	p := newRealPlace(t, nil)
	p.make(agentworkspace.MakeRequest{Mode: agentworkspace.ModeRW})
	nested := filepath.Join(p.evalRepo, "newrepo")
	bare := filepath.Join(p.evalRepo, "x")
	p.run("git", "init", "-q", nested)
	p.run("sh", "-c", fmt.Sprintf("mkdir -p %[1]s/objects %[1]s/refs && echo 'ref: refs/heads/main' > %[1]s/HEAD", bare))

	ret, err := p.m.Return(p.ctx, p.id)
	if err != nil {
		t.Fatalf("return: %v; repos %+v; notes %q", err, ret.Repos, ret.Notes)
	}
	expectLanded(t, ret)
	tag := rwDisabledTag + p.id
	notes := strings.Join(ret.Notes, "\n")
	for _, c := range []struct{ from, to string }{
		{filepath.Join(p.repo, "newrepo", ".git", "HEAD"), filepath.Join(p.repo, "newrepo", ".git", "HEAD"+tag)},
		{filepath.Join(p.repo, "x", "HEAD"), filepath.Join(p.repo, "x", "HEAD"+tag)},
	} {
		if _, err := os.Stat(c.from); !os.IsNotExist(err) {
			t.Errorf("%s is not disabled: stat %v", c.from, err)
		}
		if _, err := os.Stat(c.to); err != nil {
			t.Errorf("%s is not where the disable renamed it: %v", c.to, err)
		}
		if want := "mv " + shellQuote(c.to) + " " + shellQuote(c.from); !strings.Contains(notes, want) {
			t.Errorf("the notes do not give the restoring rename %q:\n%s", want, notes)
		}
	}
	if _, err := os.Stat(filepath.Join(p.repo, "newrepo", ".git", "objects")); err != nil {
		t.Errorf("the nested repository was moved whole: %v", err)
	}
	if left := p.containersLeft(); left != "" {
		t.Errorf("docker ps left %q behind", left)
	}
}

// TestDockerRWStashIsLanded makes an rw place over a repository with an
// uncommitted change. Inside the place the agent stashes it; the return lands the
// stash as workspace/<id>/stash/0, and applying that stash restores the change.
func TestDockerRWStashIsLanded(t *testing.T) {
	p := newRealPlace(t, nil)
	const change = "changed by the person\n"
	writeFile(t, filepath.Join(p.repo, "README"), change)
	p.make(agentworkspace.MakeRequest{Mode: agentworkspace.ModeRW})
	p.run("sh", "-c", fmt.Sprintf("git -C %s -c user.name=agent -c user.email=agent@example.test -c commit.gpgsign=false stash push -q", p.evalRepo))

	ret, err := p.m.Return(p.ctx, p.id)
	if err != nil {
		t.Fatalf("return: %v; repos %+v; notes %q", err, ret.Repos, ret.Notes)
	}
	expectLanded(t, ret)
	ref := "workspace/" + p.id + "/stash/0"
	if got := gitRun(t, p.g, p.repo, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/"+p.id+"/stash/"); got != "refs/heads/"+ref {
		t.Errorf("the stash refs of the person's repository = %q, want %s", got, ref)
	}
	if notes := strings.Join(ret.Notes, "\n"); !strings.Contains(notes, "stash apply "+ref) {
		t.Errorf("the notes do not say how to apply the stash:\n%s", notes)
	}
	gitRun(t, p.g, p.repo, "stash", "apply", "-q", ref)
	if got, err := os.ReadFile(filepath.Join(p.repo, "README")); err != nil || string(got) != change {
		t.Errorf("after applying %s, README = %q, %v; want the person's change", ref, got, err)
	}
	if left := p.containersLeft(); left != "" {
		t.Errorf("docker ps left %q behind", left)
	}
}

// TestDockerRWLinkedWorktreeMovesOnlyItsHEAD makes an rw place over a repository
// with a linked worktree on branch feat, both under the location. The agent
// commits only in the worktree. The return fast-forwards feat to it and the
// worktree's HEAD stays on feat; the main checkout's HEAD and main do not move.
func TestDockerRWLinkedWorktreeMovesOnlyItsHEAD(t *testing.T) {
	p := newRealPlace(t, nil)
	wt := filepath.Join(p.repo, "wt")
	gitRun(t, p.g, p.repo, "worktree", "add", "-q", "-b", "feat", wt)
	mainStart := gitRun(t, p.g, p.repo, "rev-parse", "HEAD")
	featStart := gitRun(t, p.g, wt, "rev-parse", "HEAD")

	gitFileBefore, err := os.ReadFile(filepath.Join(wt, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if p.runtime == agentworkspace.RuntimeKata {
		// On kata the generated .git file would empty the person's wt/.git, so
		// Make is refused before anything is made, and the file is as it was.
		_, merr := p.m.Make(p.ctx, agentworkspace.MakeRequest{Location: p.repo, Image: p.image, Runtime: p.runtime, Mode: agentworkspace.ModeRW})
		if want := fmt.Sprintf("rw mode on kata would empty %q", filepath.Join(p.evalRepo, "wt", ".git")); merr == nil || !strings.Contains(merr.Error(), want) {
			t.Fatalf("Make on kata = %v, want the refusal %q", merr, want)
		}
		if got, err := os.ReadFile(filepath.Join(wt, ".git")); err != nil || string(got) != string(gitFileBefore) {
			t.Errorf("the person's wt/.git after the refused Make = %q, %v; want its content before, %q", got, err, gitFileBefore)
		}
		if left := p.containersLeft(); left != "" {
			t.Errorf("docker ps left %q behind", left)
		}
		return
	}
	p.make(agentworkspace.MakeRequest{Mode: agentworkspace.ModeRW})
	// Make only mounts a generated .git file over the person's; the person's own
	// file is not written, so it reads the same after Make as before.
	if got, err := os.ReadFile(filepath.Join(wt, ".git")); err != nil || string(got) != string(gitFileBefore) {
		t.Errorf("the person's wt/.git after Make = %q, %v; want its content before Make, %q", got, err, gitFileBefore)
	}
	p.commitIn(filepath.Join(p.evalRepo, "wt"), "agent.txt")

	ret, err := p.m.Return(p.ctx, p.id)
	if err != nil {
		t.Fatalf("return: %v; repos %+v; notes %q", err, ret.Repos, ret.Notes)
	}
	expectLanded(t, ret)
	if got := gitRun(t, p.g, p.repo, "rev-parse", "HEAD"); got != mainStart {
		t.Errorf("the main checkout's HEAD moved from %s to %s", mainStart, got)
	}
	if got := gitRun(t, p.g, p.repo, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Errorf("the main checkout's HEAD names %q, want main", got)
	}
	if refs := gitRun(t, p.g, p.repo, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/"+p.id+"/main"); refs != "" {
		t.Errorf("the main checkout's branch landed %q; only the worktree committed", refs)
	}
	if got := gitRun(t, p.g, p.repo, "rev-list", "--count", featStart+"..feat"); got != "1" {
		t.Errorf("commits of feat past its start = %s, want the agent's commit", got)
	}
	if got := gitRun(t, p.g, wt, "symbolic-ref", "HEAD"); got != "refs/heads/feat" {
		t.Errorf("the worktree's HEAD names %q, want feat", got)
	}
	if refs := gitRun(t, p.g, p.repo, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/"+p.id+"/feat"); refs != "" {
		t.Errorf("the worktree's fast-forward left the workspace branch %q", refs)
	}
	if left := p.containersLeft(); left != "" {
		t.Errorf("docker ps left %q behind", left)
	}
}

// TestDockerRWWorktreeOutsideTheLocationIsCommitted makes an rw place over a
// repository, then inside it adds a worktree at /tmp/side, outside the location,
// on a new branch side, and writes a file there without committing it. That
// worktree goes with the place, so the return commits it as clone mode does and
// lands it as workspace/<id>/side; no "left" note names it, since the person's
// tree does not hold it.
func TestDockerRWWorktreeOutsideTheLocationIsCommitted(t *testing.T) {
	p := newRealPlace(t, nil)
	p.make(agentworkspace.MakeRequest{Mode: agentworkspace.ModeRW})
	p.run("sh", "-c", fmt.Sprintf("git -C %s worktree add -q /tmp/side -b side && echo agent > /tmp/side/side.txt", p.evalRepo))

	ret, err := p.m.Return(p.ctx, p.id)
	if err != nil {
		t.Fatalf("return: %v; repos %+v; notes %q", err, ret.Repos, ret.Notes)
	}
	expectLanded(t, ret)
	if got := gitRun(t, p.g, p.repo, "show", "workspace/"+p.id+"/side:side.txt"); got != "agent" {
		t.Errorf("side.txt on workspace/%s/side = %q, want the agent's file committed", p.id, got)
	}
	if notes := strings.Join(ret.Notes, "\n"); strings.Contains(notes, "uncommitted changes are left") {
		t.Errorf("a note says changes were left, but the worktree outside the location was committed:\n%s", notes)
	}
	if left := p.containersLeft(); left != "" {
		t.Errorf("docker ps left %q behind", left)
	}
}

// TestDockerRWAbandonLandsNothing makes an rw place, commits inside it, and
// abandons it. Nothing lands and HEAD does not move. The work is kept in a
// bundle, the pins stay, the container is gone and the place is marked abandoned
// and ended.
func TestDockerRWAbandonLandsNothing(t *testing.T) {
	p := newRealPlace(t, nil)
	p.make(agentworkspace.MakeRequest{Mode: agentworkspace.ModeRW})
	head := gitRun(t, p.g, p.repo, "rev-parse", "HEAD")
	p.commitAgentWork()

	ret, err := p.m.Abandon(p.ctx, p.id)
	if err != nil {
		t.Fatalf("abandon: %v; repos %+v; notes %q", err, ret.Repos, ret.Notes)
	}
	if len(ret.Repos) != 1 || ret.Repos[0].Err != "abandoned" || ret.Repos[0].Bundle == "" {
		t.Fatalf("abandon repos = %+v, want the one repository abandoned with a kept bundle", ret.Repos)
	}
	if fi, err := os.Stat(ret.Repos[0].Bundle); err != nil || fi.Size() == 0 {
		t.Errorf("the kept bundle %s: %v, %v; want a bundle", ret.Repos[0].Bundle, fi, err)
	}
	if refs := gitRun(t, p.g, p.repo, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/"+p.id+"/"); refs != "" {
		t.Errorf("an abandon landed %q", refs)
	}
	if got := gitRun(t, p.g, p.repo, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD moved from %s to %s", head, got)
	}
	if got := gitRun(t, p.g, p.repo, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Errorf("HEAD names %q, want main", got)
	}
	if pins := gitRun(t, p.g, p.repo, "for-each-ref", "--format=%(refname)", "refs/workspace-pin/"+p.id+"/"); pins == "" {
		t.Error("the abandon removed the place's pins; the kept bundle needs them")
	}
	if left := p.containersLeft(); left != "" {
		t.Errorf("docker ps left %q behind", left)
	}
	mf, err := ReadManifest(filepath.Join(p.state, p.id))
	if err != nil {
		t.Fatalf("the kept state directory: %v", err)
	}
	if !mf.Abandoned || !mf.Ended {
		t.Errorf("manifest abandoned %v, ended %v; want both", mf.Abandoned, mf.Ended)
	}
}

// TestDockerRWSweepReturnsARunningPlace makes an rw place, commits inside it, and
// drops its maker without a return, as a crash would. A new maker's sweep finds
// the container running and returns the place: the commit lands, main
// fast-forwards to it, and HEAD stays on main.
func TestDockerRWSweepReturnsARunningPlace(t *testing.T) {
	p := newRealPlace(t, nil)
	start := gitRun(t, p.g, p.repo, "rev-parse", "main")
	p.make(agentworkspace.MakeRequest{Mode: agentworkspace.ModeRW})
	p.commitAgentWork()
	p.crash()

	swept, err := p.reopen().Sweep(p.ctx)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if s := sweptPlace(t, swept, p.id); s.Action != "returned" || s.Err != "" {
		t.Errorf("the sweep of the running rw place = %+v, want returned with no error", s)
	}
	if got := gitRun(t, p.g, p.repo, "rev-list", "--count", start+"..main"); got != "1" {
		t.Errorf("commits of main past its start = %s, want the agent's commit", got)
	}
	if got := gitRun(t, p.g, p.repo, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Errorf("the person's HEAD names %q, want main", got)
	}
	if left := p.containersLeft(); left != "" {
		t.Errorf("docker ps left %q behind", left)
	}
	if _, err := os.Stat(filepath.Join(p.state, p.id)); !os.IsNotExist(err) {
		t.Errorf("the place's state directory is kept: %v", err)
	}
}

// TestDockerRWSweepOfAGoneUnpackedPlaceFails makes an rw place, commits inside it
// without a return, and removes its container behind the maker's back before the
// maker crashes. Nothing packed the commit, and there is no container to stop or
// pack, so the sweep fails the place with the not-recovered error. It keeps the
// state directory and the pins.
func TestDockerRWSweepOfAGoneUnpackedPlaceFails(t *testing.T) {
	p := newRealPlace(t, nil)
	p.make(agentworkspace.MakeRequest{Mode: agentworkspace.ModeRW})
	p.commitAgentWork()
	p.crash()
	if out, err := exec.CommandContext(p.ctx, "docker", "rm", "-f", p.name).CombinedOutput(); err != nil {
		t.Fatalf("docker rm -f %s: %v: %s", p.name, err, out)
	}

	swept, _ := p.reopen().Sweep(p.ctx)
	s := sweptPlace(t, swept, p.id)
	if s.Action != "failed" || !strings.Contains(s.Err, "not recovered") {
		t.Errorf("the sweep of the gone, unpacked rw place = %+v, want failed with the not-recovered error", s)
	}
	if _, err := os.Stat(filepath.Join(p.state, p.id)); err != nil {
		t.Errorf("the place's state directory is gone: %v", err)
	}
	if pins := gitRun(t, p.g, p.repo, "for-each-ref", "--format=%(refname)", "refs/workspace-pin/"+p.id+"/"); pins == "" {
		t.Error("the place's pins are gone")
	}
	if refs := gitRun(t, p.g, p.repo, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/"+p.id+"/"); refs != "" {
		t.Errorf("a failed sweep landed %q", refs)
	}
}
