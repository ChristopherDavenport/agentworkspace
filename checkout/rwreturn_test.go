package checkout

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// rwPlaced is an rw place made over the fixture app (rwFixtureRepo) on a docker
// whose containers run as sweepDocker keeps them, with the maker that made it.
// The maker holds the place until release, as a process that exited would not.
type rwPlaced struct {
	g    *Git
	m    *DockerMaker
	sd   *sweepDocker
	root string
	app  string
	dir  string
	id   string
}

// newRWPlaced makes the rw place over the fixture after prep, if given, has
// changed the person's repositories.
func newRWPlaced(t *testing.T, prep func(app string)) *rwPlaced {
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
	m.o.Docker = sd
	req := makeRequest(app)
	req.Mode = agentworkspace.ModeRW
	made, err := m.Make(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	dir := onlyPlace(t, filepath.Join(root, "state"))
	return &rwPlaced{g: g, m: m, sd: sd, root: root, app: app, dir: dir, id: made.ID}
}

// release takes the place out of the maker and frees its locks, as a process
// that exited would leave it, so the next call attaches the container again.
func (p *rwPlaced) release(t *testing.T) {
	t.Helper()
	p.m.mu.Lock()
	lp := p.m.live[p.id]
	delete(p.m.live, p.id)
	p.m.mu.Unlock()
	if lp == nil {
		t.Fatalf("place %s is not live", p.id)
	}
	if err := lp.lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	lockDir, err := filepath.EvalSymlinks(p.m.o.LockDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(lockDir, placePrefix+p.id+".lock")); err != nil {
		t.Fatal(err)
	}
}

// stop makes the place's container stopped, as docker leaves a container whose
// processes ended.
func (p *rwPlaced) stop(t *testing.T) {
	t.Helper()
	p.sd.setRunning(mustManifest(t, p.dir).ContainerName, false)
}

// setPacked makes every repository of the place packed: each is read-only, or
// has its commit and a saved bundle, which a return finds without a pack. Its
// bundle is a file that is never landed.
func (p *rwPlaced) setPacked(t *testing.T, readOnly bool) {
	t.Helper()
	mf := mustManifest(t, p.dir)
	for i, mr := range mf.Repos {
		if readOnly {
			mf.Repos[i].ReadOnly = true
			continue
		}
		b := filepath.Join(p.dir, bundlesDir, repoName(mr, i)+".bundle")
		writeFile(t, b, "bundle\n")
		mf.Repos[i].Committed = "committed"
		mf.Repos[i].Bundle = b
	}
	if err := WriteManifest(p.dir, mf); err != nil {
		t.Fatal(err)
	}
}

// looseObjects is the loose objects under objects, as "xx/yyyy...".
func looseObjects(t *testing.T, objects string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	ents, err := os.ReadDir(objects)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range ents {
		if !d.IsDir() || len(d.Name()) != 2 {
			continue
		}
		files, err := os.ReadDir(filepath.Join(objects, d.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			out[d.Name()+"/"+f.Name()] = true
		}
	}
	return out
}

// headOf is the commit HEAD names in repo.
func testHeadOf(t *testing.T, g *Git, repo string) string {
	t.Helper()
	return gitRun(t, g, repo, "rev-parse", "HEAD")
}

// pinsOf is the workspace pins of the place id in repo, as refs.
func pinsOf(t *testing.T, g *Git, repo, id string) string {
	t.Helper()
	return gitRun(t, g, repo, "for-each-ref", "--format=%(refname)", "refs/workspace-pin/"+id+"/")
}

// TestRWMakeWritesNoObjectIntoThePersonsStore makes a change the person has not
// committed. The start tree is taken into the place's git directory: the
// person's object directory gains no loose object, and the change's blob is in
// the place's.
func TestRWMakeWritesNoObjectIntoThePersonsStore(t *testing.T) {
	g := testGit(t)
	root := t.TempDir()
	app, _ := rwFixtureRepo(t, g, root)
	writeFile(t, filepath.Join(app, "draft.txt"), "a change nobody committed\n")
	objects := filepath.Join(app, ".git", "objects")
	before := looseObjects(t, objects)
	m := makerIn(t, g, root, newFakeDocker())
	req := makeRequest(app)
	req.Mode = agentworkspace.ModeRW
	if _, err := m.Make(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	for o := range looseObjects(t, objects) {
		if !before[o] {
			t.Errorf("Make wrote the loose object %s into the person's object store", o)
		}
	}
	gitdir := filepath.Join(onlyPlace(t, filepath.Join(root, "state")), rwGitDirsDir, "0")
	blob := gitRun(t, g, app, "hash-object", "draft.txt")
	if _, err := os.Stat(filepath.Join(gitdir, "objects", blob[:2], blob[2:])); err != nil {
		t.Errorf("the change's blob %s is not in the place's git directory: %v", blob, err)
	}
}

// TestRWReturnRefusesARepositoryThatChangedSincePlaced replaces the submodule
// after Make. Every repository is refused, nothing lands, HEAD is untouched, and
// the bundles, the git directories and the pins are kept.
func TestRWReturnRefusesARepositoryThatChangedSincePlaced(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	p.setPacked(t, false)
	head := testHeadOf(t, p.g, p.app)
	sub := filepath.Join(p.app, "libs", "sub")
	if err := os.Rename(sub, sub+"2"); err != nil {
		t.Fatal(err)
	}
	mkdir(t, sub)
	gitRun(t, p.g, sub, "init", "--quiet")
	p.stop(t)
	p.release(t)

	out, err := p.m.Return(ctx, p.id)
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("Return = %v, want the identity refusal", err)
	}
	if len(out.Repos) != 3 {
		t.Fatalf("%d repositories reported, want 3", len(out.Repos))
	}
	for _, r := range out.Repos {
		if r.Err == "" || r.Bundle == "" {
			t.Errorf("repository %s: err %q, bundle %q: want a refusal with its bundle", r.Path, r.Err, r.Bundle)
		}
	}
	if got := testHeadOf(t, p.g, p.app); got != head {
		t.Errorf("HEAD moved from %s to %s", head, got)
	}
	if refs := gitRun(t, p.g, p.app, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/"); refs != "" {
		t.Errorf("a refused return landed %q", refs)
	}
	if pinsOf(t, p.g, p.app, p.id) == "" {
		t.Error("the refused return removed the place's pins")
	}
	if _, err := os.Stat(filepath.Join(p.dir, bundlesDir)); err != nil {
		t.Errorf("the refused return removed its bundles: %v", err)
	}
	if _, err := os.Stat(filepath.Join(p.dir, rwGitDirsDir, "0")); err != nil {
		t.Errorf("the refused return removed the place's git directory: %v", err)
	}
	if mustManifest(t, p.dir).Ended {
		t.Error("the refused return ended the place")
	}
}

// TestRWReturnDisablesWhatTheSessionMadeByOneRenameEach makes, after Make, a
// nested repository, a bare repository, a .git file and a .git directory with no
// HEAD. Each repository is disabled by one rename, named in the notes with the
// rename that restores it, and nothing is moved whole. The directory with no HEAD
// is named as not disabled.
func TestRWReturnDisablesWhatTheSessionMadeByOneRenameEach(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	p.setPacked(t, true)
	nested := filepath.Join(p.app, "newrepo")
	newRepo(t, p.g, nested)
	bare := filepath.Join(p.app, "bare")
	gitRun(t, p.g, p.app, "init", "--quiet", "--bare", bare)
	writeFile(t, filepath.Join(p.app, "gitfile", ".git"), "gitdir: /nowhere\n")
	mkdir(t, filepath.Join(p.app, "nohead", ".git"))
	p.stop(t)
	p.release(t)

	out, err := p.m.Return(ctx, p.id)
	if err != nil {
		t.Fatal(err)
	}
	tag := rwDisabledTag + p.id
	for _, c := range []struct{ from, to string }{
		{filepath.Join(nested, ".git", "HEAD"), filepath.Join(nested, ".git", "HEAD"+tag)},
		{filepath.Join(bare, "HEAD"), filepath.Join(bare, "HEAD"+tag)},
		{filepath.Join(p.app, "gitfile", ".git"), filepath.Join(p.app, "gitfile", ".git"+tag)},
	} {
		if _, err := os.Stat(c.from); !os.IsNotExist(err) {
			t.Errorf("%s is not disabled: %v", c.from, err)
		}
		if _, err := os.Stat(c.to); err != nil {
			t.Errorf("%s is not where the disable renamed it: %v", c.to, err)
		}
		notes := strings.Join(out.Notes, "\n")
		if !strings.Contains(notes, "mv "+c.to+" "+c.from) {
			t.Errorf("the notes do not give the restoring rename of %s:\n%s", c.from, notes)
		}
	}
	if _, err := os.Stat(filepath.Join(nested, ".git", "objects")); err != nil {
		t.Errorf("the nested repository was moved whole: %v", err)
	}
	if notes := strings.Join(out.Notes, "\n"); !strings.Contains(notes, "nohead/.git is a git directory with no HEAD") || !strings.Contains(notes, "not disabled: no HEAD") {
		t.Errorf("the notes do not name the directory with no HEAD:\n%s", notes)
	}
	if _, err := os.Stat(filepath.Join(p.app, "nohead", ".git")); err != nil {
		t.Errorf("the directory with no HEAD was touched: %v", err)
	}
}

// TestRWAbandonKeepsBundlesAndPinsAndLandsNothing abandons a place whose work is
// in saved bundles. Nothing lands, HEAD is untouched, and the bundles and pins are
// kept.
func TestRWAbandonKeepsBundlesAndPinsAndLandsNothing(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	p.setPacked(t, false)
	head := testHeadOf(t, p.g, p.app)
	p.stop(t)
	p.release(t)

	out, err := p.m.Abandon(ctx, p.id)
	if err != nil {
		t.Fatal(err)
	}
	if got := testHeadOf(t, p.g, p.app); got != head {
		t.Errorf("HEAD moved from %s to %s", head, got)
	}
	if refs := gitRun(t, p.g, p.app, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/"); refs != "" {
		t.Errorf("an abandon landed %q", refs)
	}
	if pinsOf(t, p.g, p.app, p.id) == "" {
		t.Error("the abandon removed the place's pins")
	}
	for i, mr := range mustManifest(t, p.dir).Repos {
		if _, err := os.Stat(mr.Bundle); err != nil {
			t.Errorf("repository %d lost its bundle: %v", i, err)
		}
	}
	if len(out.Repos) != 3 {
		t.Errorf("%d repositories reported, want 3", len(out.Repos))
	}
}

// sweepOf is the outcome Sweep gives the place id, or nil when it gives none.
func sweepOf(t *testing.T, p *rwPlaced) *agentworkspace.Swept {
	t.Helper()
	// A failed place is reported in its entry, and Sweep's error joins those
	// failures, so the entries are read even when it is set.
	swept, err := p.m.Sweep(context.Background())
	if err != nil && len(swept) == 0 {
		t.Fatal(err)
	}
	for i := range swept {
		if swept[i].ID == p.id {
			return &swept[i]
		}
	}
	return nil
}

// TestRWSweepOfAGoneContainerFailsWithItsWorkUnbundled: a container that is gone,
// with a repository whose work is in no bundle, is not recovered. Sweep fails the
// place with the not-recovered error, and keeps everything.
func TestRWSweepOfAGoneContainerFailsWithItsWorkUnbundled(t *testing.T) {
	p := newRWPlaced(t, nil)
	p.sd.drop(mustManifest(t, p.dir).ContainerName)
	p.release(t)

	s := sweepOf(t, p)
	if s == nil || s.Action != "failed" || !strings.Contains(s.Err, "not recovered") {
		t.Fatalf("Sweep = %+v, want a failure that says the place is not recovered", s)
	}
	if _, err := os.Stat(filepath.Join(p.dir, rwGitDirsDir, "0")); err != nil {
		t.Errorf("the place's git directory is gone: %v", err)
	}
	if pinsOf(t, p.g, p.app, p.id) == "" {
		t.Error("the place's pins are gone")
	}
}

// TestRWSweepOfAGoneContainerFinishesWhenItsWorkIsBundled: a container that is
// gone, with every repository packed, has nothing left to stop or pack, so Sweep
// finishes the place.
func TestRWSweepOfAGoneContainerFinishesWhenItsWorkIsBundled(t *testing.T) {
	p := newRWPlaced(t, nil)
	p.setPacked(t, true)
	p.sd.drop(mustManifest(t, p.dir).ContainerName)
	p.release(t)

	s := sweepOf(t, p)
	if s == nil || s.Action != "returned" || s.Err != "" {
		t.Fatalf("Sweep = %+v, want the place returned", s)
	}
	if !mustManifest(t, p.dir).Ended {
		t.Error("the finished return did not end the place")
	}
}

// TestRWSweepOfARunningPlaceReturnsIt: a place whose container runs is returned.
func TestRWSweepOfARunningPlaceReturnsIt(t *testing.T) {
	p := newRWPlaced(t, nil)
	p.setPacked(t, true)
	p.sd.packDocker.answer = func(joined string, _ io.Reader) (int, string, bool) {
		if isKill(joined) {
			return 0, "", true
		}
		return 0, "", false
	}
	p.release(t)

	s := sweepOf(t, p)
	if s == nil || s.Action != "returned" || s.Err != "" {
		t.Fatalf("Sweep = %+v, want the running place returned", s)
	}
	requireCalls(t, p.sd.packDocker.fakeDocker, "run -d --init", true)
	if len(p.sd.packDocker.fakeDocker.find("exec -i ")) == 0 {
		t.Error("the running place was not stopped in its container")
	}
}

// TestRWStatusPassesThePersonsPaths: Status runs its script in the place at the
// person's paths, which is how an rw place's repositories are named.
func TestRWStatusPassesThePersonsPaths(t *testing.T) {
	p := newRWPlaced(t, nil)
	p.release(t)
	m := p.m
	if _, err := m.Status(context.Background(), p.id); err != nil {
		t.Fatalf("Status: %v", err)
	}
	var found bool
	for _, c := range p.sd.packDocker.fakeDocker.find("exec -i ") {
		if strings.Contains(c, p.app) {
			found = true
		}
	}
	if !found {
		t.Errorf("no exec in the place names the person's path %s", p.app)
	}
}

// TestRWRefreshMovesHEADOnlyWhenSafe: after a clean landing, HEAD moves to the
// branch the return landed, and the index matches it. A staged change, a HEAD that
// moved, a merge in progress and a detached start each leave HEAD as it is, or move
// a detached HEAD, with a note that says which.
func TestRWRefreshMovesHEADOnlyWhenSafe(t *testing.T) {
	const id = "0123456789ab"
	ctx := context.Background()
	// setup makes app on main at start, with the agent's commit landed as
	// workspace/<id>/main, and the place's HEAD (gitdirs/0/HEAD) on main.
	setup := func(t *testing.T) (*Git, string, string, string, string) {
		g := testGit(t)
		app := filepath.Join(t.TempDir(), "app")
		newRepo(t, g, app)
		start := gitRun(t, g, app, "rev-parse", "HEAD")
		gitRun(t, g, app, "branch", "workspace/"+id+"/main", start)
		gitRun(t, g, app, "checkout", "-q", "workspace/"+id+"/main")
		commit(t, g, app, "agent.txt", "agent work\n")
		landed := gitRun(t, g, app, "rev-parse", "HEAD")
		gitRun(t, g, app, "checkout", "-q", "main")
		writeFile(t, filepath.Join(app, "agent.txt"), "agent work\n")
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "gitdirs", "0", "HEAD"), "ref: refs/heads/main\n")
		return g, app, dir, start, landed
	}
	mr := func(app, start, landed string) ManifestRepo {
		return ManifestRepo{Path: app, StartHead: start, StartBranch: "refs/heads/main", GitDir: "gitdirs/0", GitHead: "gitdirs/0/HEAD", Landed: true,
			LandedRefs: []LandedRef{{Name: "refs/heads/main", Branch: "workspace/" + id + "/main", New: landed}}}
	}

	t.Run("clean: main fast-forwards to the landed work, HEAD stays on it, and the status is empty", func(t *testing.T) {
		g, app, dir, start, landed := setup(t)
		notes := rwRefresh(ctx, g, dir, mr(app, start, landed))
		if len(notes) != 1 || !strings.Contains(notes[0], "main moved to "+shortOID(landed)) || !strings.Contains(notes[0], "a fast-forward") {
			t.Fatalf("notes = %q", notes)
		}
		if got := gitRun(t, g, app, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
			t.Errorf("HEAD = %s, want main", got)
		}
		if got := gitRun(t, g, app, "rev-parse", "main"); got != landed {
			t.Errorf("main = %s, want the landed %s", got, landed)
		}
		if refs := gitRun(t, g, app, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/"+id+"/main"); refs != "" {
			t.Errorf("the workspace branch remains: %q", refs)
		}
		if st := gitRun(t, g, app, "status", "--porcelain"); st != "" {
			t.Errorf("status = %q, want empty", st)
		}
	})
	t.Run("a staged change leaves HEAD", func(t *testing.T) {
		g, app, dir, start, landed := setup(t)
		writeFile(t, filepath.Join(app, "staged.txt"), "x\n")
		gitRun(t, g, app, "add", "staged.txt")
		notes := rwRefresh(ctx, g, dir, mr(app, start, landed))
		if len(notes) != 1 || !strings.Contains(notes[0], "the index has staged changes") || !strings.Contains(notes[0], "left as it is") {
			t.Fatalf("notes = %q", notes)
		}
		if got := gitRun(t, g, app, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
			t.Errorf("HEAD = %s, want main", got)
		}
	})
	t.Run("a HEAD that moved since Make leaves HEAD", func(t *testing.T) {
		g, app, dir, start, landed := setup(t)
		gitRun(t, g, app, "checkout", "-q", "-b", "other")
		notes := rwRefresh(ctx, g, dir, mr(app, start, landed))
		if len(notes) != 1 || !strings.Contains(notes[0], "HEAD moved since the place was made") {
			t.Fatalf("notes = %q", notes)
		}
		if got := gitRun(t, g, app, "symbolic-ref", "HEAD"); got != "refs/heads/other" {
			t.Errorf("HEAD = %s, want other", got)
		}
	})
	t.Run("a merge in progress leaves HEAD", func(t *testing.T) {
		g, app, dir, start, landed := setup(t)
		writeFile(t, filepath.Join(app, ".git", "MERGE_HEAD"), start+"\n")
		notes := rwRefresh(ctx, g, dir, mr(app, start, landed))
		if len(notes) != 1 || !strings.Contains(notes[0], "(MERGE_HEAD)") {
			t.Fatalf("notes = %q", notes)
		}
		if got := gitRun(t, g, app, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
			t.Errorf("HEAD = %s, want main", got)
		}
	})
	t.Run("a detached start moves the detached HEAD", func(t *testing.T) {
		g, app, dir, start, landed := setup(t)
		gitRun(t, g, app, "checkout", "-q", "--detach", start)
		writeFile(t, filepath.Join(dir, "gitdirs", "0", "HEAD"), landed+"\n")
		m := ManifestRepo{Path: app, StartHead: start, GitDir: "gitdirs/0", GitHead: "gitdirs/0/HEAD", Landed: true,
			LandedRefs: []LandedRef{{Name: "HEAD", Branch: "workspace/" + id + "/HEAD-" + landed[:7], New: landed}}}
		notes := rwRefresh(ctx, g, dir, m)
		if len(notes) != 1 || !strings.Contains(notes[0], "HEAD now names commit "+landed) {
			t.Fatalf("notes = %q", notes)
		}
		if got := testHeadOf(t, g, app); got != landed {
			t.Errorf("HEAD = %s, want %s", got, landed)
		}
		if st := gitRun(t, g, app, "status", "--porcelain"); st != "" {
			t.Errorf("status = %q, want empty", st)
		}
	})
}

// TestRWPruneKeepsOnlyKeptRepositoriesGitEntries: of the git directories and
// generated .git files, those a kept repository needs stay, with the owner its
// .git file names; every other repository's entries are removed.
func TestRWPruneKeepsOnlyKeptRepositoriesGitEntries(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"gitdirs/0/HEAD", "gitdirs/1/HEAD", "gitfiles/0", "gitfiles/1"} {
		writeFile(t, filepath.Join(dir, p), "x\n")
	}
	mf := Manifest{Repos: []ManifestRepo{
		{Path: "/p/app", GitDir: "gitdirs/0", Landed: true},                              // clean: its own is kept only as an owner
		{Path: "/p/app/wt", GitFile: "gitfiles/0", GitOwner: "gitdirs/0"},                // kept: its .git file names app's directory
		{Path: "/p/other", GitDir: "gitdirs/1", Landed: true},                            // clean: removed
		{Path: "/p/other/x", GitFile: "gitfiles/1", GitOwner: "gitdirs/1", Landed: true}, // clean: removed
	}}
	if err := rwPruneGitDirs(dir, mf); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"gitdirs/0/HEAD", "gitfiles/0"} {
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
			t.Errorf("%s was removed, but a kept repository needs it: %v", p, err)
		}
	}
	for _, p := range []string{"gitdirs/1", "gitfiles/1"} {
		if _, err := os.Stat(filepath.Join(dir, p)); !os.IsNotExist(err) {
			t.Errorf("%s was kept, though no kept repository needs it: %v", p, err)
		}
	}
}
