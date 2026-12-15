package checkout

import (
	"context"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
)

// unpackedNoteOf is the note an abandon of an unpacked rw place gives: nothing
// was recovered, and the notes say where the state is kept.
const unpackedNoteOf = "nothing was recovered"

// requireKept checks what an unpacked abandon keeps: the place's pins, its git
// directory, and no repository's work is landed or removed.
func requireKept(t *testing.T, p *rwPlaced) {
	t.Helper()
	if pinsOf(t, p.g, p.app, p.id) == "" {
		t.Error("the abandon removed the place's pins")
	}
	if _, err := os.Stat(filepath.Join(p.dir, rwGitDirsDir, "0")); err != nil {
		t.Errorf("the abandon removed the place's git directory: %v", err)
	}
}

// requireDisabled checks that the nested repository at head (its .git/HEAD) was
// disabled by the place's id, and no longer reads as a repository.
func requireDisabled(t *testing.T, p *rwPlaced, head string) {
	t.Helper()
	if _, err := os.Stat(head + rwDisabledTag + p.id); err != nil {
		t.Errorf("the session's git entry was not disabled: %v", err)
	}
	if _, err := os.Stat(head); !os.IsNotExist(err) {
		t.Errorf("the nested repository's HEAD still reads as a repository: %v", err)
	}
}

// requireUnpackedEnded checks that an abandon of an unpacked place ended it, and
// that its notes say nothing was recovered and where the state is kept.
func requireUnpackedEnded(t *testing.T, p *rwPlaced, notes []string) {
	t.Helper()
	mf := mustManifest(t, p.dir)
	if !mf.Ended || !mf.Abandoned {
		t.Errorf("the abandon did not end the place: ended %t, abandoned %t", mf.Ended, mf.Abandoned)
	}
	all := strings.Join(notes, "\n")
	if !strings.Contains(all, unpackedNoteOf) {
		t.Errorf("the notes do not say %q:\n%s", unpackedNoteOf, all)
	}
	if want := shellQuote(filepath.Join(p.dir, rwGitDirsDir)); !strings.Contains(all, want) {
		t.Errorf("the notes do not name where the git directories are kept (%s):\n%s", want, all)
	}
	if _, ok := p.m.live[p.id]; ok {
		t.Error("the place is still held by the maker")
	}
}

// TestRWAbandonOfAStoppedUnpackedPlaceEndsIt: a stopped container whose pack is
// not done is ended by Abandon: the endpoint is checked, then the container is
// removed; the place's pins and git directory stay; a repository created in the
// person's tree is disabled; and the notes say nothing was recovered.
func TestRWAbandonOfAStoppedUnpackedPlaceEndsIt(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	nested := filepath.Join(p.app, "newrepo")
	newRepo(t, p.g, nested)
	head := filepath.Join(nested, ".git", "HEAD")
	p.stop(t)
	p.release(t)

	out, err := p.m.Abandon(ctx, p.id)
	if err != nil {
		t.Fatalf("Abandon = %v, want the place ended", err)
	}
	calls := fakeCalls(p.sd.packDocker.fakeDocker)
	check := callAt(calls, 0, isEndpointCheck)
	remove := callAt(calls, 0, isRemove)
	if check < 0 || remove < 0 || check > remove {
		t.Fatalf("the endpoint check (%d) does not come before the container's removal (%d); calls:\n%s", check, remove, strings.Join(calls, "\n"))
	}
	requireKept(t, p)
	requireDisabled(t, p, head)
	requireUnpackedEnded(t, p, out.Notes)
}

// TestRWAbandonWhosePackErrorsRemovesTheContainer: a commit that fails in the
// pack leaves the place unpacked. Abandon removes the running container by force,
// keeps the state, disables the new repository, ends the place and says nothing
// was recovered.
func TestRWAbandonWhosePackErrorsRemovesTheContainer(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	nested := filepath.Join(p.app, "newrepo")
	newRepo(t, p.g, nested)
	head := filepath.Join(nested, ".git", "HEAD")
	p.sd.packDocker.answer = func(joined string, _ io.Reader) (int, string, bool) {
		if isKill(joined) {
			return 0, "", true
		}
		if isCommit(joined) {
			return 2, "", true
		}
		return 0, "", false
	}
	p.release(t)

	out, err := p.m.Abandon(ctx, p.id)
	if err != nil {
		t.Fatalf("Abandon = %v, want the place ended", err)
	}
	requireCalls(t, p.sd.packDocker.fakeDocker, "rm -f -v", true)
	requireKept(t, p)
	requireDisabled(t, p, head)
	requireUnpackedEnded(t, p, out.Notes)
}

// TestRWAbandonWithAFailedKillIsTheUnpackedPath: a kill that fails gives the same
// outcome as an unpacked place: the container is removed without a pack, the
// place's state is kept, the new repository is disabled, the place is ended, and
// the notes say nothing was recovered and why.
func TestRWAbandonWithAFailedKillIsTheUnpackedPath(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	nested := filepath.Join(p.app, "newrepo")
	newRepo(t, p.g, nested)
	head := filepath.Join(nested, ".git", "HEAD")
	p.sd.packDocker.answer = failedKill
	p.release(t)

	out, err := p.m.Abandon(ctx, p.id)
	if err != nil {
		t.Fatalf("Abandon = %v, want the place ended", err)
	}
	requireCalls(t, p.sd.packDocker.fakeDocker, "rm -f -v", true)
	requireKept(t, p)
	requireDisabled(t, p, head)
	requireUnpackedEnded(t, p, out.Notes)
	if notes := strings.Join(out.Notes, "\n"); !strings.Contains(notes, "could not be stopped") {
		t.Errorf("the notes do not say the kill failed:\n%s", notes)
	}
}

// TestRWSweepOfAStoppedUnpackedPlaceFailsAndNamesAbandon: Sweep does not finish a
// stopped place whose pack is not done. It fails the place with the not-recovered
// error, which names Abandon, and keeps everything.
func TestRWSweepOfAStoppedUnpackedPlaceFailsAndNamesAbandon(t *testing.T) {
	p := newRWPlaced(t, nil)
	p.stop(t)
	p.release(t)

	s := sweepOf(t, p)
	if s == nil || s.Action != "failed" || !strings.Contains(s.Err, "not recovered") || !strings.Contains(s.Err, "Abandon") {
		t.Fatalf("Sweep = %+v, want a failure that says the place is not recovered and names Abandon", s)
	}
	if mustManifest(t, p.dir).Ended {
		t.Error("the failed sweep ended the place")
	}
	requireKept(t, p)
}

// submoduleAtBase is the fixture's prep that commits tracked.txt in the submodule
// libs/sub and records the submodule at that commit in the superproject, so the
// stashes made later are past the place's start.
func submoduleAtBase(t *testing.T, g *Git) func(app string) {
	return func(app string) {
		sub := filepath.Join(app, "libs", "sub")
		commit(t, g, sub, "tracked.txt", "one\n")
		gitRun(t, g, app, "add", "libs/sub")
		gitRun(t, g, app, "commit", "-q", "-m", "submodule at its stash base")
	}
}

// TestRWReturnLandsASubmoduleStashInTheSubmodule: a submodule's stashes are packed
// from its own place git directory, which is under the superproject's modules/,
// and land in the submodule's repository on return. The superproject gets no stash
// refs, and the note applies them in the submodule.
func TestRWReturnLandsASubmoduleStashInTheSubmodule(t *testing.T) {
	ctx := context.Background()
	g := testGit(t)
	p := newRWPlacedScripts(t, submoduleAtBase(t, g))
	sub := filepath.Join(p.app, "libs", "sub")
	stashChanges(t, g, sub) // while the place runs: these are not the person's at start
	p.release(t)

	out, err := p.m.Return(ctx, p.id)
	if err != nil {
		t.Fatalf("Return: %v", err)
	}
	gitRun(t, p.g, sub, "rev-parse", "--verify", "refs/heads/workspace/"+p.id+"/stash/0")
	gitRun(t, p.g, sub, "rev-parse", "--verify", "refs/heads/workspace/"+p.id+"/stash/1")
	if refs := gitRun(t, p.g, p.app, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/", "refs/stash"); refs != "" {
		t.Errorf("the superproject got stash refs: %q", refs)
	}
	if list := gitRun(t, p.g, p.app, "stash", "list"); list != "" {
		t.Errorf("the superproject has stashes: %q", list)
	}
	want := "git -C " + shellQuote(sub) + " stash apply workspace/" + p.id + "/stash/0"
	if notes := strings.Join(out.Notes, "\n"); !strings.Contains(notes, want) {
		t.Errorf("the notes do not give %q:\n%s", want, notes)
	}
}

// TestRWAbandonNamesASubmodulesOwnStashDirectory: an abandon of a place whose
// submodule was packed with a stash keeps the submodule's own place git directory,
// under the superproject's modules/, and its note names that directory and gives
// the fetch command with fsckObjects.
func TestRWAbandonNamesASubmodulesOwnStashDirectory(t *testing.T) {
	ctx := context.Background()
	g := testGit(t)
	p := newRWPlacedScripts(t, submoduleAtBase(t, g))
	sub := filepath.Join(p.app, "libs", "sub")
	stashChanges(t, g, sub) // while the place runs: these are not the person's at start
	p.release(t)

	out, err := p.m.Abandon(ctx, p.id)
	if err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	mf := mustManifest(t, p.dir)
	i := repoIndex(t, mf, sub)
	if mf.Repos[i].GitDir != "" {
		t.Fatalf("the submodule has a git directory of its own (%s); the test wants it under modules/", mf.Repos[i].GitDir)
	}
	modules := filepath.Join(p.dir, filepath.FromSlash(path.Dir(mf.Repos[i].GitHead)))
	if !strings.Contains(modules, "/modules/") {
		t.Fatalf("the submodule's git directory %s is not under modules/", modules)
	}
	if _, err := os.Stat(modules); err != nil {
		t.Errorf("the submodule's git directory was removed: %v", err)
	}
	notes := strings.Join(out.Notes, "\n")
	for _, want := range []string{shellQuote(sub), shellQuote(modules), "fetch.fsckObjects=true"} {
		if !strings.Contains(notes, want) {
			t.Errorf("the notes do not contain %q:\n%s", want, notes)
		}
	}
	// The superproject is clean, so it is unpinned; the stashed submodule keeps its pins.
	if pinsOf(t, p.g, sub, p.id) == "" {
		t.Error("the abandon removed the stashed submodule's pins")
	}
}
