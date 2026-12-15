package checkout

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace/container"
)

// fakeCalls is the docker commands the fake was given, in order.
func fakeCalls(f *fakeDocker) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// isRemove is whether a docker command removes a container by id, as container.Close does.
func isRemove(c string) bool { return strings.Contains(c, "rm -f -v ") }

// isEndpointCheck is whether a docker command reads the endpoint, as CheckLocalEndpoint does.
func isEndpointCheck(c string) bool { return strings.Contains(c, "context inspect") }

// withEndpoint makes the fake docker report endpoint for every later endpoint read.
func withEndpoint(f *fakeDocker, endpoint string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules = append([]fakeRule{{has: "context inspect", out: endpoint + "\n"}}, f.rules...)
}

// orderDocker records, before each container removal, whether the session's git
// HEAD named by head is still in place, so a test can see whether the disable scan
// ran before the container ended.
type orderDocker struct {
	container.Docker
	head string
	seen []bool
}

// Run records the check at each removal and gives every command to the docker it wraps.
func (o *orderDocker) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if len(args) > 3 && args[0] == "rm" && args[1] == "-f" && args[2] == "-v" {
		_, err := os.Stat(o.head)
		o.seen = append(o.seen, err == nil)
	}
	return o.Docker.Run(ctx, args, stdin, stdout, stderr)
}

// breakIdentity renames the person's submodule and puts a new repository in its
// place, so the place's recorded identity no longer matches.
func breakIdentity(t *testing.T, p *rwPlaced) {
	t.Helper()
	sub := filepath.Join(p.app, "libs", "sub")
	if err := os.Rename(sub, sub+"2"); err != nil {
		t.Fatal(err)
	}
	mkdir(t, sub)
	gitRun(t, p.g, sub, "init", "--quiet")
}

// TestRWAbandonOfAChangedIdentityEndsThePlace: a repository changed since the place
// was made refuses the abandon's landing and unpinning, but the abandon finishes:
// the place ends, its pins, bundles and git directories stay, and the notes say
// why and where each is kept.
func TestRWAbandonOfAChangedIdentityEndsThePlace(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	p.setPacked(t, false)
	breakIdentity(t, p)
	p.stop(t)
	p.release(t)

	out, err := p.m.Abandon(ctx, p.id)
	if err != nil {
		t.Fatalf("Abandon = %v, want the place finished", err)
	}
	mf := mustManifest(t, p.dir)
	if !mf.Ended || !mf.Abandoned {
		t.Errorf("the abandon did not end the place: ended %t, abandoned %t", mf.Ended, mf.Abandoned)
	}
	if pinsOf(t, p.g, p.app, p.id) == "" {
		t.Error("the abandon removed the place's pins")
	}
	for i, mr := range mf.Repos {
		if _, err := os.Stat(mr.Bundle); err != nil {
			t.Errorf("repository %d lost its bundle: %v", i, err)
		}
	}
	if _, err := os.Stat(filepath.Join(p.dir, rwGitDirsDir, "0")); err != nil {
		t.Errorf("the abandon removed the place's git directory: %v", err)
	}
	notes := strings.Join(out.Notes, "\n")
	if !strings.Contains(notes, "identity changed") || !strings.Contains(notes, filepath.Join(p.dir, rwGitDirsDir)) {
		t.Errorf("the notes do not say the identity changed and where things are kept:\n%s", notes)
	}
	if len(out.Repos) != 3 {
		t.Errorf("%d repositories reported, want 3", len(out.Repos))
	}
	if _, ok := p.m.live[p.id]; ok {
		t.Error("the place is still held by the maker")
	}
}

// TestRWSweepOfAStoppedContainerEndpointThenRemove: a packed rw place whose
// container is stopped is finished by Sweep. The endpoint is checked before the
// container is removed, and the removal comes after the check.
func TestRWSweepOfAStoppedContainerEndpointThenRemove(t *testing.T) {
	p := newRWPlaced(t, nil)
	p.setPacked(t, true)
	p.stop(t)
	p.release(t)

	s := sweepOf(t, p)
	if s == nil || s.Action != "returned" || s.Err != "" {
		t.Fatalf("Sweep = %+v, want the place returned", s)
	}
	calls := fakeCalls(p.sd.packDocker.fakeDocker)
	check := callAt(calls, 0, isEndpointCheck)
	remove := callAt(calls, 0, isRemove)
	if check < 0 || remove < 0 || check > remove {
		t.Fatalf("the endpoint check (%d) does not come before the container's removal (%d); calls:\n%s", check, remove, strings.Join(calls, "\n"))
	}
	if !mustManifest(t, p.dir).Ended {
		t.Error("the finished return did not end the place")
	}
}

// TestRWReturnOfAStoppedContainerRefusesAWrongEndpoint: the packed place with a
// stopped container is not finished on an endpoint that is not this machine's: the
// return fails, and the container is not removed.
func TestRWReturnOfAStoppedContainerRefusesAWrongEndpoint(t *testing.T) {
	p := newRWPlaced(t, nil)
	p.setPacked(t, false)
	withEndpoint(p.sd.packDocker.fakeDocker, "tcp://10.0.0.5:2376")
	p.stop(t)
	p.release(t)

	if _, err := p.m.Return(context.Background(), p.id); err == nil {
		t.Fatal("Return on a wrong endpoint succeeded")
	}
	requireCalls(t, p.sd.packDocker.fakeDocker, "rm -f -v", false)
	if mustManifest(t, p.dir).Ended {
		t.Error("the refused return ended the place")
	}
}

// failedKill answers the kill script with exit 3, which is a kill that could not
// finish, and gives every other command to the fake.
func failedKill(joined string, _ io.Reader) (int, string, bool) {
	if isKill(joined) {
		return killIncomplete, "", true
	}
	return 0, "", false
}

// TestRWAbandonWithAFailedKillRemovesTheContainer: an abandon whose kill fails
// removes the container, packs nothing, keeps the place's state, ends the place,
// and says in its notes that the kill failed and what is kept.
func TestRWAbandonWithAFailedKillRemovesTheContainer(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	p.sd.packDocker.answer = failedKill
	p.release(t)

	out, err := p.m.Abandon(ctx, p.id)
	if err != nil {
		t.Fatalf("Abandon = %v, want the place ended", err)
	}
	requireCalls(t, p.sd.packDocker.fakeDocker, "rm -f -v", true)
	mf := mustManifest(t, p.dir)
	if !mf.Ended || !mf.Abandoned {
		t.Errorf("the abandon did not end the place: ended %t, abandoned %t", mf.Ended, mf.Abandoned)
	}
	if pinsOf(t, p.g, p.app, p.id) == "" {
		t.Error("the abandon removed the place's pins")
	}
	if _, err := os.Stat(filepath.Join(p.dir, rwGitDirsDir, "0")); err != nil {
		t.Errorf("the abandon removed the place's git directory: %v", err)
	}
	notes := strings.Join(out.Notes, "\n")
	if !strings.Contains(notes, "could not be stopped") || !strings.Contains(notes, unpackedNoteOf) {
		t.Errorf("the notes do not say the kill failed and that nothing was recovered:\n%s", notes)
	}
}

// TestRWReturnWithAFailedKillStillFailsRetryably: a return whose kill fails keeps
// failing, with the container running and the place held, as it did before.
func TestRWReturnWithAFailedKillStillFailsRetryably(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	p.sd.packDocker.answer = failedKill
	p.release(t)

	_, err := p.m.Return(ctx, p.id)
	if err == nil || !strings.Contains(err.Error(), "not recovered") {
		t.Fatalf("Return = %v, want the retryable not-recovered error", err)
	}
	requireCalls(t, p.sd.packDocker.fakeDocker, "rm -f -v", false)
	if mustManifest(t, p.dir).Ended {
		t.Error("the failed return ended the place")
	}
}

// TestRWReturnNamesTheKeptGitDirectories: a return that keeps the place's git
// directories names each one, with the warning that git must not be run in it.
func TestRWReturnNamesTheKeptGitDirectories(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	p.setPacked(t, false)
	breakIdentity(t, p)
	p.stop(t)
	p.release(t)

	out, err := p.m.Return(ctx, p.id)
	if err == nil {
		t.Fatal("Return of a changed identity succeeded")
	}
	notes := strings.Join(out.Notes, "\n")
	dir := filepath.Join(p.dir, rwGitDirsDir, "0")
	if !strings.Contains(notes, dir) || !strings.Contains(notes, "do not run git with this directory: its config and hooks are written by the session") {
		t.Errorf("the notes do not name the kept git directory %s with the warning:\n%s", dir, notes)
	}
}

// TestRWReturnPackFailureDoesNoHostWork: a pack that fails does nothing on the
// host. The session's git entry is not renamed, HEAD does not move, nothing lands
// and the container is not removed.
func TestRWReturnPackFailureDoesNoHostWork(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	nested := filepath.Join(p.app, "newrepo")
	newRepo(t, p.g, nested)
	head := testHeadOf(t, p.g, p.app)
	p.sd.packDocker.answer = func(joined string, _ io.Reader) (int, string, bool) {
		if isKill(joined) {
			return 0, "", true
		}
		if isCommit(joined) {
			return 1, "", true
		}
		return 0, "", false
	}
	p.release(t)

	if _, err := p.m.Return(ctx, p.id); err == nil {
		t.Fatal("Return with a failing pack succeeded")
	}
	requireCalls(t, p.sd.packDocker.fakeDocker, "rm -f -v", false)
	if _, err := os.Stat(filepath.Join(nested, ".git", "HEAD")); err != nil {
		t.Errorf("the session's git entry was disabled after a failed pack: %v", err)
	}
	if got := testHeadOf(t, p.g, p.app); got != head {
		t.Errorf("HEAD moved from %s to %s", head, got)
	}
	if refs := gitRun(t, p.g, p.app, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/"); refs != "" {
		t.Errorf("a failed pack landed %q", refs)
	}
	if mustManifest(t, p.dir).Ended {
		t.Error("the failed return ended the place")
	}
}

// TestRWReturnEndsTheContainerBeforeTheDisableScan: a return whose pack is done
// closes the container before the disable scan renames anything, so the disabling
// is never done while the container runs.
func TestRWReturnEndsTheContainerBeforeTheDisableScan(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	p.setPacked(t, true)
	nested := filepath.Join(p.app, "newrepo")
	newRepo(t, p.g, nested)
	head := filepath.Join(nested, ".git", "HEAD")
	p.sd.packDocker.answer = func(joined string, _ io.Reader) (int, string, bool) {
		if isKill(joined) {
			return 0, "", true
		}
		return 0, "", false
	}
	p.release(t)
	order := &orderDocker{Docker: p.sd, head: head}
	p.m.o.Docker = order

	if _, err := p.m.Return(ctx, p.id); err != nil {
		t.Fatalf("Return: %v", err)
	}
	if len(order.seen) == 0 {
		t.Fatal("the container was not removed")
	}
	if !order.seen[0] {
		t.Error("the disable scan ran before the container ended")
	}
	if _, err := os.Stat(head + rwDisabledTag + p.id); err != nil {
		t.Errorf("the session's git entry was not disabled: %v", err)
	}
}

// TestRWReturnLandsASharedStashOnce: a linked worktree shares its repository's
// refs/stash. A stash made there lands once, as workspace/<id>/stash/0, and its
// note is given once, naming the main worktree.
func TestRWReturnLandsASharedStashOnce(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, func(app string) {
		commit(t, testGit(t), app, "tracked.txt", "one\n")
	})
	writeFile(t, filepath.Join(p.app, "tracked.txt"), "two\n")
	gitRun(t, p.g, p.app, "stash", "push", "-q", "-m", "two")
	p.release(t)
	p.m.o.Docker = scriptDocker{Docker: p.sd, t: t}

	out, err := p.m.Return(ctx, p.id)
	if err != nil {
		t.Fatalf("Return: %v", err)
	}
	refs := gitRun(t, p.g, p.app, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/"+p.id+"/stash/")
	if want := "refs/heads/workspace/" + p.id + "/stash/0"; refs != want {
		t.Errorf("the stash landed as %q, want exactly %s", refs, want)
	}
	var applies []string
	for _, n := range out.Notes {
		if strings.Contains(n, "stash apply") {
			applies = append(applies, n)
		}
	}
	if len(applies) != 1 {
		t.Fatalf("%d stash notes, want 1:\n%s", len(applies), strings.Join(out.Notes, "\n"))
	}
	if !strings.Contains(applies[0], p.app) {
		t.Errorf("the stash note does not name the main worktree %s: %s", p.app, applies[0])
	}
}
