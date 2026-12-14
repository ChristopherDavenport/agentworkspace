package checkout

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// agentWork has the agent commit in a's clone, and returns the commit and the
// answers of the pack that carries it back to the person's repository.
func agentWork(t *testing.T, f *dockerFixture, a, b ManifestRepo) (string, func(string, io.Reader) (int, string, bool)) {
	t.Helper()
	hostAlternates(t, a)
	gitRun(t, f.g, a.Clone, "config", "commit.gpgsign", "false")
	commit(t, f.g, a.Clone, "agent.txt", "the agent's work\n")
	newA := gitRun(t, f.g, a.Clone, "rev-parse", "HEAD")
	bundle, err := os.ReadFile(bundleOf(t, f.g, a, "refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	return newA, packAnswers(a, b, newA, string(bundle))
}

// withoutKill answers a kill with answers' exit status, so the kill of a place
// ends as status says, and every other call as answers does.
func withoutKill(answers func(string, io.Reader) (int, string, bool), status int) func(string, io.Reader) (int, string, bool) {
	return func(joined string, stdin io.Reader) (int, string, bool) {
		if isKill(joined) {
			return status, "", true
		}
		return answers(joined, stdin)
	}
}

// oneShotRuns is the one-shot runs the fake saw, in order: each docker run that
// is not a place's own container (run --rm), checked to run with no network, on
// the place's image, and to mount the repository a.
func oneShotRuns(t *testing.T, f *dockerFixture, image, repo string) []string {
	t.Helper()
	runs := f.docker.find("run --rm")
	if len(runs) == 0 {
		t.Fatal("the fake saw no one-shot run")
	}
	for _, r := range runs {
		if !strings.Contains(r, "--network none") {
			t.Errorf("a one-shot run is not network none: %s", r)
		}
		if !strings.Contains(r, image) {
			t.Errorf("a one-shot run does not run the recorded image %s: %s", image, r)
		}
	}
	if !slices.Contains(mountTargets(runs[0]), repo) {
		t.Errorf("the first one-shot run mounts %v, want the repository %s", mountTargets(runs[0]), repo)
	}
	return runs
}

// TestSweepReRunsAPlaceWhoseContainerIsGone makes a place with agent work, then
// has its container gone, or stopped (removed first). The sweep reruns the pack in
// one-shot containers over the place's image and mounts, lands the work, and
// removes the place.
func TestSweepReRunsAPlaceWhoseContainerIsGone(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		name := "gone"
		if stopped {
			name = "stopped"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f, pd, sd := newSweepFixture(t)
			id, dir := madePlace(t, f)
			mf := mustManifest(t, dir)
			a, b := mf.Repos[0], mf.Repos[1]
			newA, answers := agentWork(t, f, a, b)
			crashed(t, f, id)
			if stopped {
				sd.setRunning(placePrefix+id, false)
			} else {
				sd.drop(placePrefix + id)
			}
			pd.answer = answers

			out, err := f.m.Sweep(ctx)
			if err != nil {
				t.Fatalf("Sweep: %v", err)
			}
			if len(out) != 1 || out[0].ID != id || out[0].Action != sweepReturned {
				t.Fatalf("Sweep = %+v, want the place returned", out)
			}
			if stopped {
				requireCalls(t, f.docker, "rm -f -v "+mf.ContainerID, true)
			}
			oneShotRuns(t, f, mf.ImageID, a.Path)
			if head := gitRun(t, f.g, a.Path, "rev-parse", "--verify", "workspace/"+id+"/main"); head != newA {
				t.Errorf("workspace/%s/main = %s, want the agent's commit %s", id, head, newA)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Errorf("the rerun place's directory is kept: %v", err)
			}
			if f.m.holds(id) {
				t.Error("the rerun place is held by the maker")
			}
		})
	}
}

// returnWithAFailedKill makes a place over the fixture's folder with agent work,
// and a worktree of a's clone under /tmp, which a fresh container does not have.
// The kill of the place's processes fails as kill does: its status, or a call that
// cannot start when startErr is set. It returns the place's id, its manifest and
// the fixture, ready for a Return.
func returnWithAFailedKill(t *testing.T, status int, startErr bool) (string, Manifest, *dockerFixture, string) {
	t.Helper()
	f, pd, dir, _, mf := packFixture(t)
	id := filepath.Base(dir)
	a, b := mf.Repos[0], mf.Repos[1]
	newA, answers := agentWork(t, f, a, b)
	if startErr {
		f.docker.rules = append([]fakeRule{{has: "spare=$1", err: errors.New("docker cannot start the kill")}}, f.docker.rules...)
		pd.answer = func(joined string, stdin io.Reader) (int, string, bool) {
			if isKill(joined) {
				return 0, "", false
			}
			return answers(joined, stdin)
		}
	} else {
		pd.answer = withoutKill(answers, status)
	}
	// The worktree of a's clone that the agent made under /tmp.
	wt := "/tmp/wt"
	gitdir := filepath.Join(a.Clone, ".git", "worktrees", "wt", "gitdir")
	if err := os.MkdirAll(filepath.Dir(gitdir), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, gitdir, wt+"/.git\n")
	return id, mf, f, newA
}

// TestAReturnWhoseKillFailsReRunsItsPack has the kill of a live place exit 3, or
// fail to start. The return removes the place's container and packs again in fresh
// containers over the same volumes, lands the work, and reports the /tmp worktree
// it lost.
func TestAReturnWhoseKillFailsReRunsItsPack(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		startErr bool
	}{
		{name: "the kill exits 3", status: killIncomplete},
		{name: "the kill cannot start", startErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			id, mf, f, newA := returnWithAFailedKill(t, tc.status, tc.startErr)
			out, err := f.m.Return(ctx, id)
			if err != nil {
				t.Fatalf("Return: %v", err)
			}
			requireCalls(t, f.docker, "rm -f -v "+fakeContainerID, true)
			oneShotRuns(t, f, mf.ImageID, mf.Repos[0].Path)
			if !slices.Equal(out.LostWorktrees, []string{"/tmp/wt"}) {
				t.Errorf("LostWorktrees = %v, want the /tmp worktree", out.LostWorktrees)
			}
			if len(out.Notes) == 0 || !strings.Contains(out.Notes[0], "could not be stopped") {
				t.Errorf("Notes = %q, want the rerun said", out.Notes)
			}
			if head := gitRun(t, f.g, mf.Repos[0].Path, "rev-parse", "--verify", "workspace/"+id+"/main"); head != newA {
				t.Errorf("workspace/%s/main = %s, want the agent's commit %s", id, head, newA)
			}
			if f.m.holds(id) {
				t.Error("the returned place is still held")
			}
		})
	}
}

// TestLostWorktreesFollowEveryMemoryMount: a worktree under any tmpfs target of the
// place, or under /tmp, is lost, and a relative gitdir resolves lexically against
// the repository's path in the place, so one that climbs out of the repository to
// a mount is lost too, while one inside the repository is not.
func TestLostWorktreesFollowEveryMemoryMount(t *testing.T) {
	const repo = "/ws/repo"
	clone := t.TempDir()
	if err := os.MkdirAll(filepath.Join(clone, ".git", "worktrees"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitdirs := map[string]string{
		"abs":       "/tmp/a/.git\n",
		"home":      "/home/agent/b/.git\n",
		"climbs":    "../../../../../home/agent/w/.git\n",
		"inside":    "../../../wt/.git\n",
		"elsewhere": "/srv/c/.git\n",
		"notgit":    "/home/agent/d\n",
	}
	for name, content := range gitdirs {
		dir := filepath.Join(clone, ".git", "worktrees", name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "gitdir"), content)
	}
	mf := &Manifest{Repos: []ManifestRepo{{Path: repo, Clone: clone}}, Tmpfs: []Tmpfs{{Target: "/home/agent"}}}
	got := lostWorktrees(mf, nil)
	want := []string{"/home/agent/b", "/home/agent/w", "/tmp/a"}
	if !slices.Equal(got, want) {
		t.Fatalf("lostWorktrees = %v, want %v", got, want)
	}
}

// TestRecordLostNamesEachWorktreeOnceAndCleansIt: a path the place wrote keeps no
// control character and is cut to maxLostPath bytes; a repeat is not recorded
// again, in memory or in the manifest.
func TestRecordLostNamesEachWorktreeOnceAndCleansIt(t *testing.T) {
	dir := t.TempDir()
	if err := WriteManifest(dir, Manifest{ID: "x"}); err != nil {
		t.Fatal(err)
	}
	mf, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	long := "/tmp/" + strings.Repeat("b", 5000)
	if err := recordLost(dir, &mf, []string{"/tmp/a", "/tmp/a\x00\x07", long, ""}); err != nil {
		t.Fatal(err)
	}
	if err := recordLost(dir, &mf, []string{"/tmp/a", long[:4096]}); err != nil {
		t.Fatal(err)
	}
	if len(mf.LostWorktrees) != 2 || mf.LostWorktrees[0] != "/tmp/a" || len(mf.LostWorktrees[1]) != maxLostPath {
		t.Fatalf("in memory LostWorktrees = %q", mf.LostWorktrees)
	}
	back, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(back.LostWorktrees, mf.LostWorktrees) {
		t.Fatalf("manifest LostWorktrees = %q, want %q", back.LostWorktrees, mf.LostWorktrees)
	}
}

// TestAReturnReportsTheLostWorktreesItRemembers: the lost worktrees the manifest
// records are reported by every return, so a return tried again still names them.
func TestAReturnReportsTheLostWorktreesItRemembers(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	id := filepath.Base(dir)
	_, answers := agentWork(t, f, mf.Repos[0], mf.Repos[1])
	pd.answer = withoutKill(answers, 0)
	if err := UpdateManifest(dir, func(d *Manifest) { d.LostWorktrees = []string{"/tmp/wt"} }); err != nil {
		t.Fatal(err)
	}
	out, err := f.m.Return(context.Background(), id)
	if err != nil {
		t.Fatalf("Return: %v", err)
	}
	if !slices.Equal(out.LostWorktrees, []string{"/tmp/wt"}) {
		t.Fatalf("LostWorktrees = %v, want the manifest's /tmp/wt", out.LostWorktrees)
	}
}

// TestARerunFirstRemovesAnEarlierOneShot: a one-shot an earlier rerun left running,
// labelled with the place, is removed before the rerun packs, and the place's own
// container is not. The rerun still lands the work.
func TestARerunFirstRemovesAnEarlierOneShot(t *testing.T) {
	const stale = "5ca1e5ca1e5ca1e5ca1e5ca1e5ca1e5ca1e5ca1e5ca1e5ca1e5ca1e5ca1e5ca1e"
	id, mf, f, newA := returnWithAFailedKill(t, killIncomplete, false)
	f.docker.rules = append([]fakeRule{{has: "--no-trunc --filter label=agentworkspace.checkout=" + id, out: fakeContainerID + "\n" + stale + "\n"}}, f.docker.rules...)

	if _, err := f.m.Return(context.Background(), id); err != nil {
		t.Fatalf("Return: %v", err)
	}
	requireCalls(t, f.docker, "rm -f "+stale, true)
	requireCalls(t, f.docker, "rm -f "+fakeContainerID, false)
	runs := oneShotRuns(t, f, mf.ImageID, mf.Repos[0].Path)
	removed := f.docker.find("rm -f " + stale)
	if len(removed) == 0 || !slices.Contains(f.docker.calls, removed[0]) {
		t.Fatalf("the earlier one-shot was not removed")
	}
	at := func(text string) int {
		for i, c := range f.docker.calls {
			if strings.Contains(c, text) {
				return i
			}
		}
		return -1
	}
	if at("rm -f "+stale) > at(runs[0]) {
		t.Errorf("the earlier one-shot was removed after the rerun started: calls\n%s", strings.Join(f.docker.calls, "\n"))
	}
	if head := gitRun(t, f.g, mf.Repos[0].Path, "rev-parse", "--verify", "workspace/"+id+"/main"); head != newA {
		t.Errorf("workspace/%s/main = %s, want the agent's commit %s", id, head, newA)
	}
}

// TestReturnRefusesAPlaceBeingAbandoned: a place whose Abandon began is not
// returned. The refusal names Abandon, and no kill or pack runs for it.
func TestReturnRefusesAPlaceBeingAbandoned(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	id := filepath.Base(dir)
	_, answers := agentWork(t, f, mf.Repos[0], mf.Repos[1])
	stopped := false
	pd.answer = func(joined string, stdin io.Reader) (int, string, bool) {
		if isKill(joined) {
			stopped = true
		}
		return answers(joined, stdin)
	}
	if err := UpdateManifest(dir, func(d *Manifest) { d.Abandoning = true }); err != nil {
		t.Fatal(err)
	}
	_, err := f.m.Return(context.Background(), id)
	if err == nil || !strings.Contains(err.Error(), "is being abandoned; call Abandon again to finish") {
		t.Fatalf("Return = %v, want the place refused as being abandoned", err)
	}
	if stopped {
		t.Error("a Return of an abandoning place stopped it")
	}
}

// TestAReturnRerunLeavesOutAVolumeThatIsGone has the kill exit 3 and the place's
// overlay volumes gone. The rerun mounts no volume (docker would make each one
// empty), and the worktrees under the gone location's mount are reported lost.
func TestAReturnRerunLeavesOutAVolumeThatIsGone(t *testing.T) {
	ctx := context.Background()
	id, mf, f, _ := returnWithAFailedKill(t, killIncomplete, false)
	// docker holds no volume of the place.
	f.docker.rules = append([]fakeRule{{has: "volume ls", out: ""}}, f.docker.rules...)
	// A worktree the agent made under the location's overlay.
	wt := filepath.Join(f.ws, "x")
	gitdir := filepath.Join(mf.Repos[1].Clone, ".git", "worktrees", "x", "gitdir")
	if err := os.MkdirAll(filepath.Dir(gitdir), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, gitdir, wt+"/.git\n")

	out, err := f.m.Return(ctx, id)
	if err != nil {
		t.Fatalf("Return: %v", err)
	}
	for _, r := range oneShotRuns(t, f, mf.ImageID, mf.Repos[0].Path) {
		if slices.Contains(mountTargets(r), f.ws) {
			t.Errorf("a one-shot run mounts the gone volume's target %s: %s", f.ws, r)
		}
	}
	if !slices.Contains(out.LostWorktrees, wt) || !slices.Contains(out.LostWorktrees, "/tmp/wt") {
		t.Errorf("LostWorktrees = %v, want %s and /tmp/wt", out.LostWorktrees, wt)
	}
}
