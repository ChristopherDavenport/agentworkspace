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
