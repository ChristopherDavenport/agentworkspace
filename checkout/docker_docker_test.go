//go:build docker

package checkout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// TestDockerMake makes a place on real docker over a folder of two repositories,
// each with one commit and an untracked file, and a plain file at the folder's
// top. The place runs in the image AGENTWORKSPACE_CHECKOUT_IMAGE, which must
// have sh and git, under the runtime AGENTWORKSPACE_CHECKOUT_RUNTIME (runsc when
// unset); the test is skipped when the image is unset. Through the place's exec
// it checks that each repository's untracked file reads at its host path, that
// the top file reads through the outside overlay, that each repository's commit
// shows in git log, and that a file written at the top inside the place does not
// reach the folder. Last, it writes to /tmp and to the home HOME names, the
// place's writable memory mounts, since its root filesystem is read-only.
func TestDockerMake(t *testing.T) {
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh and git to run it")
	}
	runtime := agentworkspace.Runtime(os.Getenv("AGENTWORKSPACE_CHECKOUT_RUNTIME"))
	if runtime == "" {
		runtime = agentworkspace.RuntimeRunsc
	}
	ctx := context.Background()
	g := testGit(t)
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	mkdir(t, ws)
	for _, name := range []string{"a", "b"} {
		repo := filepath.Join(ws, name)
		newRepo(t, g, repo)
		writeFile(t, filepath.Join(repo, "untracked.txt"), "untracked in "+name+"\n")
	}
	writeFile(t, filepath.Join(ws, "top.txt"), "top of the folder\n")
	state := filepath.Join(root, "state")
	m, err := NewDocker(DockerOptions{StateDir: state, LockDir: filepath.Join(root, "lock"), Git: g})
	if err != nil {
		t.Fatal(err)
	}

	var c *container.Container
	madeContainer = func(made *container.Container) { c = made }
	t.Cleanup(func() { madeContainer = func(*container.Container) {} })
	made, err := m.Make(ctx, agentworkspace.MakeRequest{Location: ws, Image: image, Runtime: runtime})
	if err != nil {
		t.Fatal(err)
	}
	if c == nil {
		t.Fatal("Make did not hand over the place's container")
	}
	place := onlyPlace(t, state)
	mf, err := ReadManifest(place)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx := context.WithoutCancel(ctx)
		if err := c.Close(cctx); err != nil {
			t.Errorf("close the place's container: %v", err)
		}
		if err := RemoveOverlays(cctx, container.CLI{}, made.ID, mf.ContainerName, image, filepath.Join(place, overlaysDir)); err != nil {
			t.Errorf("remove the overlays: %v", err)
		}
		for _, r := range mf.Repos {
			if err := Unpin(cctx, g, r.Path, made.ID); err != nil {
				t.Errorf("unpin %s: %v", r.Path, err)
			}
		}
		if err := os.RemoveAll(state); err != nil {
			t.Errorf("remove the state directory: %v", err)
		}
	})

	// The place's paths are the location as it resolves, which the mounts use.
	evalWs, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	run := func(argv ...string) (out string, exit int, stderr string) {
		t.Helper()
		o, e, code, err := c.Exec(ctx, argv, nil, "", nil)
		if err != nil {
			t.Fatalf("exec %q: %v", argv, err)
		}
		return string(o), code, string(e)
	}

	for _, name := range []string{"a", "b"} {
		repo := filepath.Join(evalWs, name)
		out, exit, stderr := run("cat", filepath.Join(repo, "untracked.txt"))
		if exit != 0 || out != "untracked in "+name+"\n" {
			t.Errorf("cat of %s's untracked file: exit %d, output %q, stderr %q", name, exit, out, stderr)
		}
		out, exit, stderr = run("git", "-C", repo, "log", "--oneline")
		if exit != 0 || !strings.Contains(out, "add README") {
			t.Errorf("git log in %s: exit %d, output %q, stderr %q; want the commit", name, exit, out, stderr)
		}
	}

	out, exit, stderr := run("cat", filepath.Join(evalWs, "top.txt"))
	if exit != 0 || out != "top of the folder\n" {
		t.Errorf("cat of the top file through the outside overlay: exit %d, output %q, stderr %q", exit, out, stderr)
	}

	_, exit, stderr = run("sh", "-c", "echo written > "+filepath.Join(evalWs, "inside.txt"))
	if exit != 0 {
		t.Fatalf("write at the top inside the place: exit %d, stderr %q", exit, stderr)
	}
	if out, exit, stderr := run("cat", filepath.Join(evalWs, "inside.txt")); exit != 0 || out != "written\n" {
		t.Errorf("the place does not read its own write: exit %d, output %q, stderr %q", exit, out, stderr)
	}
	if _, err := os.Stat(filepath.Join(ws, "inside.txt")); !os.IsNotExist(err) {
		t.Errorf("a file written at the top inside the place reached the folder: stat %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(ws, "top.txt")); err != nil || string(got) != "top of the folder\n" {
		t.Errorf("the folder's top file after the place's writes: %q, %v", got, err)
	}

	// The root filesystem is read-only; /tmp and the home HOME names are the
	// place's writable memory mounts.
	out, exit, stderr = run("sh", "-c", `echo x > /tmp/x && echo x > "$HOME/x" && cat /tmp/x "$HOME/x" && echo "$HOME"`)
	if exit != 0 || out != "x\nx\n/home/agent\n" {
		t.Errorf("write to /tmp/x and $HOME/x: exit %d, output %q, stderr %q; want both files and HOME=/home/agent", exit, out, stderr)
	}
}

// TestDockerReturn makes a place over a folder of repositories a and b on real
// docker, and returns it. Inside the place the agent commits a change in a on
// main, changes a tracked file in b without committing, writes top.txt at the
// folder's top, and starts a background sleep the return must end. The return
// lands a's commit as workspace/<id>/main, leaves a's main alone, lands b's
// uncommitted work as a commit on its branch, lists top.txt as a discard, and
// leaves no container, volume, pin or state directory behind. The image is
// AGENTWORKSPACE_CHECKOUT_IMAGE and the runtime AGENTWORKSPACE_CHECKOUT_RUNTIME
// (runsc when unset); the test is skipped when the image is unset.
func TestDockerReturn(t *testing.T) {
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh and git to run it")
	}
	runtime := agentworkspace.Runtime(os.Getenv("AGENTWORKSPACE_CHECKOUT_RUNTIME"))
	if runtime == "" {
		runtime = agentworkspace.RuntimeRunsc
	}
	ctx := context.Background()
	g := testGit(t)
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	mkdir(t, ws)
	a := filepath.Join(ws, "a")
	b := filepath.Join(ws, "b")
	newRepo(t, g, a)
	newRepo(t, g, b)
	gitRun(t, g, b, "checkout", "--quiet", "-b", "feature")
	headA := gitRun(t, g, a, "rev-parse", "main")
	state := filepath.Join(root, "state")
	m, err := NewDocker(DockerOptions{StateDir: state, LockDir: filepath.Join(root, "lock"), Git: g})
	if err != nil {
		t.Fatal(err)
	}

	var c *container.Container
	madeContainer = func(made *container.Container) { c = made }
	t.Cleanup(func() { madeContainer = func(*container.Container) {} })
	var id string
	t.Cleanup(func() {
		cctx := context.WithoutCancel(ctx)
		if c != nil {
			if err := c.Close(cctx); err != nil {
				t.Errorf("close the place's container: %v", err)
			}
		}
		if id != "" {
			if err := RemoveOverlays(cctx, container.CLI{}, id, placePrefix+id, image, filepath.Join(state, id, overlaysDir)); err != nil {
				t.Errorf("remove the overlays: %v", err)
			}
			for _, r := range []string{a, b} {
				if err := Unpin(cctx, g, r, id); err != nil {
					t.Errorf("unpin %s: %v", r, err)
				}
			}
		}
		if err := os.RemoveAll(state); err != nil {
			t.Errorf("remove the state directory: %v", err)
		}
	})
	made, err := m.Make(ctx, agentworkspace.MakeRequest{Location: ws, Image: image, Runtime: runtime})
	if err != nil {
		t.Fatal(err)
	}
	id = made.ID
	if c == nil {
		t.Fatal("Make did not hand over the place's container")
	}

	// The agent's work, through the place's container.
	evalWs, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	run := func(argv ...string) {
		t.Helper()
		o, e, code, err := c.Exec(ctx, argv, nil, "", nil)
		if err != nil || code != 0 {
			t.Fatalf("exec %q: exit %d, error %v, output %q, stderr %q", argv, code, err, o, e)
		}
	}
	pa := filepath.Join(evalWs, "a")
	pb := filepath.Join(evalWs, "b")
	run("sh", "-c", fmt.Sprintf("echo agent > %[1]s/agent.txt && git -C %[1]s add agent.txt && git -C %[1]s -c user.name=agent -c user.email=agent@example.test -c commit.gpgsign=false commit -q -m 'the agent work'", pa))
	run("sh", "-c", fmt.Sprintf("echo changed >> %s/README", pb))
	run("sh", "-c", fmt.Sprintf("echo top > %s/top.txt", evalWs))
	run("sh", "-c", "sleep 1000 </dev/null >/dev/null 2>&1 &")

	ret, err := m.Return(ctx, made.ID)
	if err != nil {
		t.Fatalf("return: %v", err)
	}

	if got := gitRun(t, g, a, "rev-parse", "main"); got != headA {
		t.Errorf("a's main = %s, want its start %s", got, headA)
	}
	if got := gitRun(t, g, a, "rev-list", "--count", "main..workspace/"+id+"/main"); got != "1" {
		t.Errorf("commits of a's workspace/%s/main past main = %s, want 1", id, got)
	}
	if got := gitRun(t, g, b, "log", "-1", "--format=%s", "workspace/"+id+"/feature"); got != "agentworkspace: work left uncommitted" {
		t.Errorf("b's workspace/%s/feature says %q, want the uncommitted work's commit", id, got)
	}
	found := false
	for _, d := range ret.Discards.Items {
		found = found || d.Path == "top.txt"
	}
	if !found {
		t.Errorf("discards = %+v, want top.txt", ret.Discards.Items)
	}

	name := placePrefix + made.ID
	for _, args := range [][]string{{"ps", "-a", "-q", "--filter", "name=" + name}, {"volume", "ls", "-q", "--filter", "name=" + name}} {
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v: %s", args, err, out)
		}
		if strings.TrimSpace(string(out)) != "" {
			t.Errorf("docker %v left %q behind", args, strings.TrimSpace(string(out)))
		}
	}
	for _, r := range []string{a, b} {
		if pins := gitRun(t, g, r, "for-each-ref", "refs/workspace-pin/"); pins != "" {
			t.Errorf("pins left in %s: %s", r, pins)
		}
	}
	if _, err := os.Stat(filepath.Join(state, made.ID)); !os.IsNotExist(err) {
		t.Errorf("the place's state directory is kept: %v", err)
	}
}

// TestDockerStatusAndAbandon makes a place over one repository on real docker.
// Inside it the agent commits once and writes a file it does not commit. Status
// reports the repository one commit ahead with a dirty path. Abandon keeps the
// bundle, which it names in its result, keeps the repository's pins, removes the
// clone and ends the container. The test removes what it kept. The image is
// AGENTWORKSPACE_CHECKOUT_IMAGE and the runtime AGENTWORKSPACE_CHECKOUT_RUNTIME
// (runsc when unset); the test is skipped when the image is unset.
func TestDockerStatusAndAbandon(t *testing.T) {
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh and git to run it")
	}
	runtime := agentworkspace.Runtime(os.Getenv("AGENTWORKSPACE_CHECKOUT_RUNTIME"))
	if runtime == "" {
		runtime = agentworkspace.RuntimeRunsc
	}
	ctx := context.Background()
	g := testGit(t)
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	newRepo(t, g, repo)
	state := filepath.Join(root, "state")
	m, err := NewDocker(DockerOptions{StateDir: state, LockDir: filepath.Join(root, "lock"), Git: g})
	if err != nil {
		t.Fatal(err)
	}

	var c *container.Container
	madeContainer = func(made *container.Container) { c = made }
	t.Cleanup(func() { madeContainer = func(*container.Container) {} })
	var id string
	t.Cleanup(func() {
		cctx := context.WithoutCancel(ctx)
		if c != nil {
			if err := c.Close(cctx); err != nil {
				t.Errorf("close the place's container: %v", err)
			}
		}
		if id != "" {
			if err := RemoveOverlays(cctx, container.CLI{}, id, placePrefix+id, image, filepath.Join(state, id, overlaysDir)); err != nil {
				t.Errorf("remove the overlays: %v", err)
			}
			if err := Unpin(cctx, g, repo, id); err != nil {
				t.Errorf("unpin %s: %v", repo, err)
			}
		}
		if err := os.RemoveAll(state); err != nil {
			t.Errorf("remove the state directory: %v", err)
		}
	})
	made, err := m.Make(ctx, agentworkspace.MakeRequest{Location: repo, Image: image, Runtime: runtime})
	if err != nil {
		t.Fatal(err)
	}
	id = made.ID
	if c == nil {
		t.Fatal("Make did not hand over the place's container")
	}

	// The agent commits once and leaves one file uncommitted, through the place's
	// container.
	evalRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	run := func(argv ...string) {
		t.Helper()
		o, e, code, err := c.Exec(ctx, argv, nil, "", nil)
		if err != nil || code != 0 {
			t.Fatalf("exec %q: exit %d, error %v, output %q, stderr %q", argv, code, err, o, e)
		}
	}
	run("sh", "-c", fmt.Sprintf("echo agent > %[1]s/agent.txt && git -C %[1]s add agent.txt && git -C %[1]s -c user.name=agent -c user.email=agent@example.test -c commit.gpgsign=false commit -q -m 'the agent work'", evalRepo))
	run("sh", "-c", fmt.Sprintf("echo dirty > %s/dirty.txt", evalRepo))

	st, err := m.Status(ctx, id)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(st.Repos) != 1 {
		t.Fatalf("status repos = %+v, want the one repository", st.Repos)
	}
	if rs := st.Repos[0]; rs.Path != "." || rs.Head == "" || rs.Ahead != 1 || rs.Dirty < 1 {
		t.Errorf("status = %+v, want the repository one commit ahead with a dirty path", rs)
	}

	ret, err := m.Abandon(ctx, id)
	if err != nil {
		t.Fatalf("abandon: %v", err)
	}
	if len(ret.Repos) != 1 || ret.Repos[0].Bundle == "" || ret.Repos[0].Err != "abandoned" || ret.Repos[0].Retryable {
		t.Fatalf("abandon repos = %+v, want the one repository with a kept bundle, abandoned", ret.Repos)
	}
	if fi, err := os.Stat(ret.Repos[0].Bundle); err != nil || fi.Size() == 0 {
		t.Errorf("the kept bundle %s: size %v, error %v; want a bundle", ret.Repos[0].Bundle, fi, err)
	}
	out, err := exec.CommandContext(ctx, "docker", "ps", "-a", "-q", "--filter", "name="+placePrefix+id).CombinedOutput()
	if err != nil {
		t.Fatalf("docker ps: %v: %s", err, out)
	}
	if strings.TrimSpace(string(out)) != "" {
		t.Errorf("docker ps left %q behind", strings.TrimSpace(string(out)))
	}
	if pins := gitRun(t, g, repo, "for-each-ref", "refs/workspace-pin/"+id+"/"); pins == "" {
		t.Error("the repository's pins are gone; the kept bundle needs them")
	}
	if _, err := os.Stat(filepath.Join(state, id)); err != nil {
		t.Errorf("the state directory with the kept bundle is gone: %v", err)
	}
}

// realImage is the image the real-docker tests run in and the runtime they run
// under: AGENTWORKSPACE_CHECKOUT_IMAGE and AGENTWORKSPACE_CHECKOUT_RUNTIME (runsc
// when unset). The test is skipped when no image is named.
func realImage(t *testing.T) (string, agentworkspace.Runtime) {
	t.Helper()
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh and git to run it")
	}
	runtime := agentworkspace.Runtime(os.Getenv("AGENTWORKSPACE_CHECKOUT_RUNTIME"))
	if runtime == "" {
		runtime = agentworkspace.RuntimeRunsc
	}
	return image, runtime
}

// realPlace is a place made on real docker over one repository, which is the
// location. The test keeps the handle of the container Make made, and the
// cleanup ends whatever the test left: the container, the overlays, the pins and
// the state directory.
type realPlace struct {
	t        *testing.T
	ctx      context.Context
	g        *Git
	image    string
	runtime  agentworkspace.Runtime
	repo     string // the repository, the place's location
	evalRepo string // the repository's path as the place sees it
	state    string
	lock     string
	opts     DockerOptions
	m        *DockerMaker
	id       string
	name     string // the place's container name
	c        *container.Container
}

// newRealPlace makes a repository with one commit on main, and a maker over a
// state and a lock directory of the test's. change edits the maker's options
// before the maker is made, and may be nil.
func newRealPlace(t *testing.T, change func(*DockerOptions)) *realPlace {
	t.Helper()
	image, runtime := realImage(t)
	ctx := context.Background()
	g := testGit(t)
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	newRepo(t, g, repo)
	evalRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	p := &realPlace{
		t: t, ctx: ctx, g: g, image: image, runtime: runtime,
		repo: repo, evalRepo: evalRepo,
		state: filepath.Join(root, "state"), lock: filepath.Join(root, "lock"),
	}
	p.opts = DockerOptions{StateDir: p.state, LockDir: p.lock, Git: g}
	if change != nil {
		change(&p.opts)
	}
	m, err := NewDocker(p.opts)
	if err != nil {
		t.Fatal(err)
	}
	p.m = m
	return p
}

// make makes the place from req, whose location, image and runtime are the
// place's, and keeps the handle of its container. The cleanup is registered
// before Make, so a place Make left behind is ended too.
func (p *realPlace) make(req agentworkspace.MakeRequest) {
	p.t.Helper()
	p.t.Cleanup(func() { madeContainer = func(*container.Container) {} })
	p.t.Cleanup(p.cleanup)
	madeContainer = func(c *container.Container) { p.c = c }
	req.Location, req.Image, req.Runtime = p.repo, p.image, p.runtime
	made, err := p.m.Make(p.ctx, req)
	if err != nil {
		p.t.Fatal(err)
	}
	p.id = made.ID
	p.name = placePrefix + made.ID
	if p.c == nil {
		p.t.Fatal("Make did not hand over the place's container")
	}
}

// cleanup ends what the test left: the place's container, its overlays and pins,
// and the state directory. Each step runs even when an earlier one fails.
func (p *realPlace) cleanup() {
	cctx := context.WithoutCancel(p.ctx)
	if p.c != nil {
		if err := p.c.Close(cctx); err != nil {
			p.t.Errorf("close the place's container: %v", err)
		}
	}
	if p.id != "" {
		if err := RemoveOverlays(cctx, container.CLI{}, p.id, p.name, p.image, filepath.Join(p.state, p.id, overlaysDir)); err != nil {
			p.t.Errorf("remove the overlays: %v", err)
		}
		if err := Unpin(cctx, p.g, p.repo, p.id); err != nil {
			p.t.Errorf("unpin %s: %v", p.repo, err)
		}
	}
	if err := os.RemoveAll(p.state); err != nil {
		p.t.Errorf("remove the state directory: %v", err)
	}
}

// run runs argv in the place's container, and fails the test unless it exits 0.
func (p *realPlace) run(argv ...string) {
	p.t.Helper()
	o, e, code, err := p.c.Exec(p.ctx, argv, nil, "", nil)
	if err != nil || code != 0 {
		p.t.Fatalf("exec %q: exit %d, error %v, output %q, stderr %q", argv, code, err, o, e)
	}
}

// commitAgentWork commits one file inside the place, as the agent would.
func (p *realPlace) commitAgentWork() {
	p.t.Helper()
	p.run("sh", "-c", fmt.Sprintf("echo agent > %[1]s/agent.txt && git -C %[1]s add agent.txt && git -C %[1]s -c user.name=agent -c user.email=agent@example.test -c commit.gpgsign=false commit -q -m 'the agent work'", p.evalRepo))
}

// crash leaves the place as a process that exited would: the maker holds nothing
// of it and its locks are free. The state directory's lock is given back, and the
// container's lock file is removed. That leaves the file the maker's container
// handle holds unlinked, so the next lock of the name is free, as it is once the
// process has exited.
func (p *realPlace) crash() {
	p.t.Helper()
	p.m.mu.Lock()
	lp := p.m.live[p.id]
	delete(p.m.live, p.id)
	p.m.mu.Unlock()
	if lp == nil {
		p.t.Fatalf("place %s is not live", p.id)
	}
	if err := lp.lock.Unlock(); err != nil {
		p.t.Fatal(err)
	}
	lockDir, err := filepath.EvalSymlinks(p.lock)
	if err != nil {
		p.t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(lockDir, p.name+".lock")); err != nil {
		p.t.Fatal(err)
	}
}

// reopen is a maker over the same options, as a later run of the program makes.
func (p *realPlace) reopen() *DockerMaker {
	p.t.Helper()
	m, err := NewDocker(p.opts)
	if err != nil {
		p.t.Fatal(err)
	}
	return m
}

// containersLeft is the containers docker holds under the place's name, "" when
// none.
func (p *realPlace) containersLeft() string {
	p.t.Helper()
	out, err := exec.CommandContext(p.ctx, "docker", "ps", "-a", "-q", "--filter", "name="+p.name).CombinedOutput()
	if err != nil {
		p.t.Fatalf("docker ps: %v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// landedCommits is how many commits the place's branch holds past main in the
// repository, as the return lands it.
func (p *realPlace) landedCommits() string {
	p.t.Helper()
	return gitRun(p.t, p.g, p.repo, "rev-list", "--count", "main..workspace/"+p.id+"/main")
}

// sweptPlace is the sweep's result for the place id, which the sweep must list.
func sweptPlace(t *testing.T, swept []agentworkspace.Swept, id string) agentworkspace.Swept {
	t.Helper()
	for _, s := range swept {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("the sweep did not list place %s: %+v", id, swept)
	return agentworkspace.Swept{}
}

// pidsFull waits, for a bounded while, until a process can no longer start in the
// place, which is when its pids limit is full. It reports whether one came.
func (p *realPlace) pidsFull() bool {
	for range 50 {
		// A pipeline forks, as the return's kill script must to wait for its
		// kills, and a lone exec of true does not need a new process of the
		// place's count to start.
		cctx, cancel := context.WithTimeout(p.ctx, 20*time.Second)
		_, _, code, err := p.c.Exec(cctx, []string{"sh", "-c", "true | true"}, nil, "", nil)
		cancel()
		if err != nil || code != 0 {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// TestDockerSweepFinishesARunningPlace makes a place on real docker, commits once
// inside it, and drops its maker without a return, as a crash would. A new maker's
// sweep finds the container running and returns the place: the commit lands on the
// branch, the container is gone and the state directory is removed.
func TestDockerSweepFinishesARunningPlace(t *testing.T) {
	p := newRealPlace(t, nil)
	p.make(agentworkspace.MakeRequest{})
	p.commitAgentWork()
	p.crash()

	swept, err := p.reopen().Sweep(p.ctx)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if s := sweptPlace(t, swept, p.id); s.Action != "returned" || s.Err != "" {
		t.Errorf("the sweep of the running place = %+v, want returned with no error", s)
	}
	if got := p.landedCommits(); got != "1" {
		t.Errorf("commits of the branch past main = %s, want the agent's commit", got)
	}
	if left := p.containersLeft(); left != "" {
		t.Errorf("docker ps left %q behind", left)
	}
	if _, err := os.Stat(filepath.Join(p.state, p.id)); !os.IsNotExist(err) {
		t.Errorf("the place's state directory is kept: %v", err)
	}
}

// TestDockerSweepRerunsAGoneContainer makes a place, commits inside it, writes a
// file it leaves uncommitted, then removes the place's container behind the
// maker's back and crashes the maker. A sweep finds the container gone and reruns
// the pack in one-shot containers over the place's volumes: the commit and the
// uncommitted file, which the rerun commits, both land on the branch.
func TestDockerSweepRerunsAGoneContainer(t *testing.T) {
	p := newRealPlace(t, nil)
	p.make(agentworkspace.MakeRequest{})
	p.commitAgentWork()
	p.run("sh", "-c", fmt.Sprintf("echo dirty > %s/dirty.txt", p.evalRepo))
	p.crash()
	if out, err := exec.CommandContext(p.ctx, "docker", "rm", "-f", p.name).CombinedOutput(); err != nil {
		t.Fatalf("docker rm -f %s: %v: %s", p.name, err, out)
	}

	swept, err := p.reopen().Sweep(p.ctx)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if s := sweptPlace(t, swept, p.id); s.Action != "returned" || s.Err != "" {
		t.Errorf("the sweep of the place whose container is gone = %+v, want returned with no error", s)
	}
	if got := p.landedCommits(); got != "2" {
		t.Errorf("commits of the branch past main = %s, want the agent's commit and the rerun's commit of the uncommitted file", got)
	}
	if got := gitRun(t, p.g, p.repo, "show", "workspace/"+p.id+"/main:dirty.txt"); got != "dirty" {
		t.Errorf("the uncommitted file on the branch = %q, want dirty", got)
	}
	if left := p.containersLeft(); left != "" {
		t.Errorf("docker ps left %q behind", left)
	}
}

// TestDockerReturnFallsBackWhenTheKillFails makes a place with a small pids limit,
// commits inside it, and starts a loop that forks sleeps until the limit is full.
// No process of the place can start then, so the return's kill cannot run: the
// return says so and packs in fresh containers instead, and the commit lands. A
// runtime that does not hold the place to its pids limit is skipped, since there
// the kill cannot be made to fail.
func TestDockerReturnFallsBackWhenTheKillFails(t *testing.T) {
	// Skipped: the kill cannot be made to fail this way on real docker. The kill
	// script is shell builtins and one sleep, and with the place's nproc limit full
	// (a forking probe, `sh -c 'true | true'`, does fail) it still finished on 2 of
	// 3 runs on runsc, so the return said nothing:
	//   docker_docker_test.go: notes = [], want the return to say the kill could not
	//   finish and the pack reran
	// One run instead failed as "return ... is not finished, and . can be returned
	// again", from the rerun's pack, not the kill. The fallback's note is covered by
	// the fake-docker tests in rerun_test.go and abandon_test.go.
	t.Skip("the kill finishes with the pids limit full on real docker; see the comment")
	p := newRealPlace(t, nil)
	p.make(agentworkspace.MakeRequest{Limits: agentworkspace.MakeLimits{CPUs: 2, MemoryBytes: 1 << 30, PIDs: 32}})
	p.commitAgentWork()
	p.run("sh", "-c", "(while :; do sleep 1000 </dev/null >/dev/null 2>&1 & done) </dev/null >/dev/null 2>&1 &")
	if !p.pidsFull() {
		t.Skipf("runtime %s does not hold the place to its pids limit: a process still starts with the limit full, so the kill cannot be made to fail", p.runtime)
	}

	ret, err := p.m.Return(p.ctx, p.id)
	if err != nil {
		t.Fatalf("return: %v; repos %+v; notes %q", err, ret.Repos, ret.Notes)
	}
	if len(ret.Repos) != 1 || ret.Repos[0].Err != "" {
		t.Errorf("return repos = %+v, want the one repository landed", ret.Repos)
	}
	fellBack := false
	for _, n := range ret.Notes {
		fellBack = fellBack || strings.Contains(n, "could not be stopped")
	}
	if !fellBack {
		t.Errorf("notes = %q, want the return to say the kill could not finish and the pack reran", ret.Notes)
	}
	if got := p.landedCommits(); got != "1" {
		t.Errorf("commits of the branch past main = %s, want the agent's commit", got)
	}
	if left := p.containersLeft(); left != "" {
		t.Errorf("docker ps left %q behind", left)
	}
}

// egressProxy builds the egress proxy program (container/testdata/proxy) into a
// file of the test's own, a static Linux program the sidecar's image runs. This
// package is in the root module, so the program is named by its import path.
func egressProxy(t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "agentworkspace-proxy")
	cmd := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", out, "github.com/ChristopherDavenport/agentworkspace/container/testdata/proxy")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the egress proxy: %v\n%s", err, b)
	}
	return out
}

// TestDockerFetchRunsAfterFetch makes a place whose ecosystem names one host and
// whose fetch runs only `true`, which needs no network. On real docker the fetch's
// command and the after-fetch step both run in the place, and the fetch lands with
// no failure. The host is reached through the egress proxy sidecar, which the
// test builds; the fetch's command never uses it.
func TestDockerFetchRunsAfterFetch(t *testing.T) {
	eco := &testEcosystem{
		name: "tiny",
		fetch: fetch.Request{
			Commands: [][]string{{"true"}},
			Hosts:    []string{"packages.example.com"},
			Start:    []string{"fetch.lock"},
		},
		afterFetch: [][]string{{"true"}},
	}
	p := newRealPlace(t, func(o *DockerOptions) {
		o.Ecosystems = []ecosystem.Ecosystem{eco}
		o.FetchProxy = &container.ProxySidecar{Binary: egressProxy(t)}
	})
	commit(t, p.g, p.repo, "fetch.lock", "locked\n")
	p.make(agentworkspace.MakeRequest{Ecosystems: []string{"tiny"}})

	res, err := p.m.Fetch(p.ctx, p.id, agentworkspace.FetchRequest{Ecosystem: "tiny"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ran || res.Failed != "" || res.Exit != 0 {
		t.Errorf("Fetch = %+v, want the fetch to run and its after-fetch step to pass", res)
	}
}

// TestDockerDerive makes a place over one repository on real docker, leaves a
// committed change, an uncommitted change and an untracked file in it, derives a
// place from it, and runs git inside the derived container: git status is clean,
// git log -1 names the snapshot commit on derived, and the files are there.
// The source is still running. The image is AGENTWORKSPACE_CHECKOUT_IMAGE and the
// runtime AGENTWORKSPACE_CHECKOUT_RUNTIME (runsc when unset); the test is skipped
// when the image is unset.
func TestDockerDerive(t *testing.T) {
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh and git to run it")
	}
	runtime := agentworkspace.Runtime(os.Getenv("AGENTWORKSPACE_CHECKOUT_RUNTIME"))
	if runtime == "" {
		runtime = agentworkspace.RuntimeRunsc
	}
	ctx := context.Background()
	g := testGit(t)
	root := t.TempDir()
	repo := filepath.Join(root, "app")
	newRepo(t, g, repo)
	state := filepath.Join(root, "state")
	m, err := NewDocker(DockerOptions{StateDir: state, LockDir: filepath.Join(root, "lock"), Git: g})
	if err != nil {
		t.Fatal(err)
	}
	var containers []*container.Container
	madeContainer = func(c *container.Container) { containers = append(containers, c) }
	t.Cleanup(func() { madeContainer = func(*container.Container) {} })

	src, err := m.Make(ctx, agentworkspace.MakeRequest{Location: repo, Image: image, Runtime: runtime})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx := context.WithoutCancel(ctx)
		if _, err := m.Abandon(cctx, src.ID); err != nil {
			t.Errorf("abandon the source: %v", err)
		}
	})
	evalRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	srcC := containers[0]
	script := `cd ` + evalRepo + ` && git -c user.name=t -c user.email=t@example.com commit --allow-empty -q -m committed && echo changed > README && echo untracked > u.txt`
	if _, e, code, err := srcC.Exec(ctx, []string{"sh", "-c", script}, nil, "", nil); err != nil || code != 0 {
		t.Fatalf("work in the source: exit %d, %v, stderr %q", code, err, e)
	}

	derived, err := m.Derive(ctx, src.ID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(containers) != 2 {
		t.Fatalf("containers made = %d, want the source and the derived place", len(containers))
	}
	dC := containers[1]
	run := func(argv ...string) string {
		t.Helper()
		o, e, code, err := dC.Exec(ctx, argv, nil, "", nil)
		if err != nil || code != 0 {
			t.Fatalf("exec %q in the derived place: exit %d, %v, stderr %q", argv, code, err, e)
		}
		return string(o)
	}
	if out := run("git", "-C", evalRepo, "status", "--porcelain"); out != "" {
		t.Errorf("git status in the derived place = %q, want clean", out)
	}
	if out := run("git", "-C", evalRepo, "log", "-1", "--format=%s"); !strings.Contains(out, "agentworkspace: snapshot") {
		t.Errorf("git log -1 in the derived place = %q, want the snapshot commit", out)
	}
	if out := run("git", "-C", evalRepo, "symbolic-ref", "HEAD"); strings.TrimSpace(out) != "refs/heads/derived" {
		t.Errorf("HEAD in the derived place = %q", out)
	}
	if out := run("cat", filepath.Join(evalRepo, "u.txt")); out != "untracked\n" {
		t.Errorf("u.txt in the derived place = %q", out)
	}
	if _, err := m.Abandon(ctx, derived.ID); err != nil {
		t.Errorf("abandon the derived place: %v", err)
	}
}

// TestDockerDeriveWithABaseline makes a place with the go ecosystem and derives
// from it with a baseline whose build writes a file into the build cache. The
// derived place sees that file in its cache, writes another, and the baseline's
// directory on the host still holds only the first. The image is
// AGENTWORKSPACE_CHECKOUT_IMAGE (it needs go, sh and git) and the runtime
// AGENTWORKSPACE_CHECKOUT_RUNTIME; the test is skipped when the image is unset.
func TestDockerDeriveWithABaseline(t *testing.T) {
	mod, build := hostCacheDir(t), hostCacheDir(t)
	p := goCachePlace(t, mod, build)
	var derivedC *container.Container
	p.make(agentworkspace.MakeRequest{Ecosystems: []string{"go"}})
	madeContainer = func(c *container.Container) { derivedC = c }
	b := &agentworkspace.Baseline{Build: []agentworkspace.PlanCommand{{Argv: []string{"sh", "-c", `echo first > "$GOCACHE/first"`}}}}
	made, err := p.m.Derive(p.ctx, p.id, agentworkspace.DeriveRequest{Baseline: b})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.m.Abandon(context.WithoutCancel(p.ctx), made.ID) })
	if derivedC == nil {
		t.Fatal("Derive did not hand over the derived container")
	}
	run := func(script string) string {
		t.Helper()
		o, e, code, err := derivedC.Exec(p.ctx, []string{"sh", "-c", script}, nil, "", nil)
		if err != nil || code != 0 {
			t.Fatalf("exec %q: exit %d, %v, stderr %q", script, code, err, e)
		}
		return string(o)
	}
	if out := run(`cat "$GOCACHE/first"`); out != "first\n" {
		t.Errorf("the baseline's file in the derived place's cache = %q", out)
	}
	run(`echo second > "$GOCACHE/second"`)
	state, err := resolvedDir(p.state)
	if err != nil {
		t.Fatal(err)
	}
	mf := mustManifest(t, filepath.Join(state, made.ID))
	files, err := os.ReadDir(filepath.Join(state, baselinesDir, mf.BaselineKey, cachesDir, "go-build"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range files {
		names = append(names, f.Name())
	}
	if len(names) != 1 || names[0] != "first" {
		t.Errorf("the baseline's cache directory holds %v, want only first", names)
	}
}

// moduleRunPlace is a real place over a small Go module whose pinned test fails, with the
// agent's edit that makes it pass already made in the place's clone.
func moduleRunPlace(t *testing.T) *realPlace {
	t.Helper()
	p := newRealPlace(t, nil)
	commit(t, p.g, p.repo, "go.mod", "module example.test/run\n\ngo 1.22\n")
	commit(t, p.g, p.repo, "a_test.go", "package run\n\nimport \"testing\"\n\nfunc TestPinned(t *testing.T) { t.Fatal(\"the pinned test\") }\n")
	p.make(agentworkspace.MakeRequest{})
	_, _, code, err := p.c.Exec(p.ctx, []string{"sh", "-c", `printf 'package run\n\nimport "testing"\n\nfunc TestPinned(t *testing.T) {}\n' > a_test.go`}, nil, p.evalRepo, nil)
	if err != nil || code != 0 {
		t.Fatalf("the agent's edit: exit %d, %v", code, err)
	}
	return p
}

// TestDockerRunRestoresThePinnedTest runs go test over a place whose agent edited
// the test to pass. The plan restores the test from the pin, so the run reports the
// pinned test's result, a failure, and not the agent's.
func TestDockerRunRestoresThePinnedTest(t *testing.T) {
	p := moduleRunPlace(t)
	plan := agentworkspace.Plan{
		Run: []agentworkspace.PlanCommand{{
			Argv: []string{"go", "test", "./..."},
			Env:  map[string]string{"GOCACHE": "/tmp/gocache", "GOFLAGS": "-mod=mod"},
		}},
		Restore: []string{"a_test.go"},
	}
	res, err := p.m.Run(p.ctx, p.id, plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Run.Commands) != 1 || res.Run.Commands[0].Exit == 0 {
		t.Fatalf("run = %+v, want the pinned test's failure", res.Run.Commands)
	}
	out, err := os.ReadFile(res.Run.Commands[0].Output)
	if err != nil || !strings.Contains(string(out), "the pinned test") {
		t.Errorf("run output = %q, %v; want the pinned test's message", out, err)
	}
	if len(res.Restored) != 1 || res.Restored[0] != "a_test.go" {
		t.Errorf("Restored = %v", res.Restored)
	}
	// The place itself still holds the agent's edit.
	o, _, code, err := p.c.Exec(p.ctx, []string{"sh", "-c", "cat a_test.go"}, nil, p.evalRepo, nil)
	if err != nil || code != 0 || strings.Contains(string(o), "t.Fatal") {
		t.Errorf("the place's own test = %q, %v", o, err)
	}
}

// TestDockerRunHoldsOutReadOnlyInTheRunStep: the build step writes {out}, and a run
// command that tries to write it fails.
func TestDockerRunHoldsOutReadOnlyInTheRunStep(t *testing.T) {
	p := moduleRunPlace(t)
	plan := agentworkspace.Plan{
		Build: []agentworkspace.PlanCommand{{Argv: []string{"sh", "-c", "echo built > {out}/b"}}},
		Run: []agentworkspace.PlanCommand{
			{Argv: []string{"sh", "-c", "cat {out}/b"}},
			{Argv: []string{"sh", "-c", "echo again > {out}/c"}},
		},
	}
	res, err := p.m.Run(p.ctx, p.id, plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Build.Commands) != 1 || res.Build.Commands[0].Exit != 0 {
		t.Errorf("build = %+v", res.Build.Commands)
	}
	if len(res.Run.Commands) != 2 || res.Run.Commands[0].Exit != 0 || res.Run.Commands[1].Exit == 0 {
		t.Errorf("run = %+v, want the read to pass and the write to fail", res.Run.Commands)
	}
	if got, err := os.ReadFile(filepath.Join(res.Dir, "out", "b")); err != nil || string(got) != "built\n" {
		t.Errorf("kept out/b = %q, %v", got, err)
	}
}

// TestDockerRunCommandsDoNotSeeEachOthersWrites: a run command writes into the tree,
// and the next run command does not find the file.
func TestDockerRunCommandsDoNotSeeEachOthersWrites(t *testing.T) {
	p := moduleRunPlace(t)
	plan := agentworkspace.Plan{Run: []agentworkspace.PlanCommand{
		{Argv: []string{"sh", "-c", "echo leak > " + p.evalRepo + "/leak"}},
		{Argv: []string{"sh", "-c", "test ! -e " + p.evalRepo + "/leak"}},
	}}
	res, err := p.m.Run(p.ctx, p.id, plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Run.Commands) != 2 || res.Run.Commands[0].Exit != 0 || res.Run.Commands[1].Exit != 0 {
		t.Errorf("run = %+v, want both 0: the second command found the first's file", res.Run.Commands)
	}
}

// treeOfPlace is the name of the real place's tree, for its one repository.
func (p *realPlace) treeOfPlace() string {
	p.t.Helper()
	trees, err := p.m.Tree(p.ctx, p.id)
	if err != nil || len(trees) != 1 {
		p.t.Fatalf("Tree = %+v, %v; want one repository", trees, err)
	}
	return trees[0].Tree
}

// TestDockerTreeAgreesWithARunAndAReturn writes a new file in a place and commits
// nothing: the tree Tree names is the tree a Run is of. Then the work is committed in
// the place and returned, and the tree of the head the return carried is the same.
func TestDockerTreeAgreesWithARunAndAReturn(t *testing.T) {
	p := newRealPlace(t, nil)
	commit(t, p.g, p.repo, "go.mod", "module example.test/tree\n\ngo 1.22\n")
	p.make(agentworkspace.MakeRequest{})
	p.run("sh", "-c", `cd "`+p.evalRepo+`" && echo 'package tree' > new.go`)

	named := p.treeOfPlace()
	res, err := p.m.Run(p.ctx, p.id, agentworkspace.Plan{Run: []agentworkspace.PlanCommand{{Argv: []string{"true"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trees) != 1 || res.Trees[0].Tree != named {
		t.Fatalf("the run's trees = %+v, want %s", res.Trees, named)
	}
	// Committing the work changes no file, so the name stays.
	p.run("sh", "-c", `cd "`+p.evalRepo+`" && git -c user.name=t -c user.email=t@example.com add -A && git -c user.name=t -c user.email=t@example.com commit -q -m agent`)
	if got := p.treeOfPlace(); got != named {
		t.Errorf("after the commit Tree = %s, want %s", got, named)
	}
	ret, err := p.m.Return(p.ctx, p.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(ret.Repos) != 1 || ret.Repos[0].Tree != named {
		t.Errorf("the return's tree = %+v, want %s", ret.Repos, named)
	}
}

// TestDockerTreeSeesAFileThePlaceHides appends a pattern to the place's own
// .git/info/exclude and creates a file it matches. The place's git does not see the
// file, but the tree's name and a run's tree hold it.
func TestDockerTreeSeesAFileThePlaceHides(t *testing.T) {
	p := newRealPlace(t, nil)
	p.make(agentworkspace.MakeRequest{})
	before := p.treeOfPlace()
	p.run("sh", "-c", `cd "`+p.evalRepo+`" && echo 'hidden.txt' >> .git/info/exclude && echo secret > hidden.txt`)
	o, _, code, err := p.c.Exec(p.ctx, []string{"git", "status", "--porcelain"}, nil, p.evalRepo, nil)
	if err != nil || code != 0 || strings.Contains(string(o), "hidden.txt") {
		t.Fatalf("the place's own git shows hidden.txt (%q, exit %d, %v): the setup did not hide it", o, code, err)
	}
	if after := p.treeOfPlace(); after == before {
		t.Error("Tree did not change when a file the place hides was created")
	}
	plan := agentworkspace.Plan{Run: []agentworkspace.PlanCommand{{Argv: []string{"test", "-f", "hidden.txt"}}}}
	res, err := p.m.Run(p.ctx, p.id, plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Run.Commands) != 1 || !res.Run.Commands[0].Ran || res.Run.Commands[0].Exit != 0 {
		t.Errorf("run = %+v, want test -f hidden.txt to pass: the file should be in the run's tree", res.Run.Commands)
	}
	// The return commits by the recorded rules, so the file the place hides comes back
	// and the returned tree is the name.
	named := p.treeOfPlace()
	ret, err := p.m.Return(p.ctx, p.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(ret.Repos) != 1 || ret.Repos[0].Tree != named {
		t.Errorf("the return's tree = %+v, want the name %s", ret.Repos, named)
	}
	if out := gitRun(t, p.g, p.repo, "ls-tree", "-r", "--name-only", ret.Repos[0].Tree); !strings.Contains(out, "hidden.txt") {
		t.Errorf("the returned tree lacks hidden.txt:\n%s", out)
	}
}

// TestDockerTreeOfAnUnchangedPlaceIsItsStart: right after Make the place's tree is the
// start tree the manifest records.
func TestDockerTreeOfAnUnchangedPlaceIsItsStart(t *testing.T) {
	p := newRealPlace(t, nil)
	writeFile(t, filepath.Join(p.repo, "dirty.txt"), "uncommitted at the start\n")
	p.make(agentworkspace.MakeRequest{})
	state, err := resolvedDir(p.state)
	if err != nil {
		t.Fatal(err)
	}
	mf := mustManifest(t, filepath.Join(state, p.id))
	if len(mf.Repos) != 1 || mf.Repos[0].StartTree == "" {
		t.Fatalf("manifest repos = %+v", mf.Repos)
	}
	if got := p.treeOfPlace(); got != mf.Repos[0].StartTree {
		t.Errorf("Tree = %s, the manifest's start tree = %s", got, mf.Repos[0].StartTree)
	}
}

// peerPlace makes a real place over one repository and derives a child from it, and
// returns the maker, the parent's and the child's ids and the repository's path as
// the places see it. The child's container is kept in *c for the first exec.
func peerPlace(t *testing.T) (m *DockerMaker, parent, child, repo string, g *Git) {
	t.Helper()
	image, runtime := realImage(t)
	ctx := context.Background()
	g = testGit(t)
	root := t.TempDir()
	loc := filepath.Join(root, "app")
	newRepo(t, g, loc)
	var err error
	m, err = NewDocker(DockerOptions{StateDir: filepath.Join(root, "state"), LockDir: filepath.Join(root, "lock"), Git: g})
	if err != nil {
		t.Fatal(err)
	}
	src, err := m.Make(ctx, agentworkspace.MakeRequest{Location: loc, Image: image, Runtime: runtime})
	if err != nil {
		t.Fatal(err)
	}
	var made agentworkspace.Made
	t.Cleanup(func() {
		cctx := context.WithoutCancel(ctx)
		m.Drop(cctx, made.ID)
		m.Abandon(cctx, src.ID)
		os.RemoveAll(filepath.Join(root, "state"))
	})
	made, err = m.Derive(ctx, src.ID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	repo, err = filepath.EvalSymlinks(loc)
	if err != nil {
		t.Fatal(err)
	}
	return m, src.ID, made.ID, repo, g
}

// peerExec runs sh -c script in the live container of the place id, through ExecArgv.
func peerExec(t *testing.T, m *DockerMaker, id, script string) string {
	t.Helper()
	argv, err := m.ExecArgv(context.Background(), id, ExecRequest{Argv: []string{"sh", "-c", script}})
	if err != nil {
		t.Fatalf("ExecArgv: %v", err)
	}
	out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v: %s", argv, err, out)
	}
	return string(out)
}

// TestDockerRestAndReopenKeepTheWork writes a file in a derived place, rests it (its
// container is stopped), reopens it, and reads the file back. The container is the same
// one, started again.
func TestDockerRestAndReopenKeepTheWork(t *testing.T) {
	m, parent, child, repo, _ := peerPlace(t)
	ctx := context.Background()
	peerExec(t, m, child, "echo before > "+repo+"/rested.txt")
	state, err := resolvedDir(m.o.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	cid := mustManifest(t, filepath.Join(state, child)).ContainerID
	if err := m.Rest(ctx, child); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", cid).Output()
	if err != nil || strings.TrimSpace(string(out)) != "false" {
		t.Fatalf("the rested container: running %q, %v; want it stopped and kept", out, err)
	}
	kids, err := m.Derived(ctx, parent)
	if err != nil || len(kids) != 1 || kids[0].State != agentworkspace.StateResting {
		t.Fatalf("Derived = %+v, %v", kids, err)
	}
	if _, err := m.Reopen(ctx, child); err != nil {
		t.Fatal(err)
	}
	if got := peerExec(t, m, child, "cat "+repo+"/rested.txt"); got != "before\n" {
		t.Errorf("rested.txt after Reopen = %q", got)
	}
	// The overlay's own writes survive too: the place's work tree is the clone, and the
	// derived place's git state is as it was.
	if got := peerExec(t, m, child, "git -C "+repo+" status --porcelain"); !strings.Contains(got, "rested.txt") {
		t.Errorf("git status after Reopen = %q", got)
	}
	// Its holder dies with no Rest: Reopen needs no sweep, and the container is started
	// again, so its memory mounts are empty.
	peerExec(t, m, child, "echo gone > /tmp/marker")
	orphan(t, m, child)
	if _, err := m.Reopen(ctx, child); err != nil {
		t.Fatal(err)
	}
	if got := peerExec(t, m, child, "cat "+repo+"/rested.txt; ls /tmp"); !strings.Contains(got, "before\n") || strings.Contains(got, "marker") {
		t.Errorf("after reopening the orphan = %q", got)
	}
}

// TestDockerTheSourcesEndLeavesAWorkingChild abandons the source while the place
// derived from it works: its container runs on, and its work returns and lands.
func TestDockerTheSourcesEndLeavesAWorkingChild(t *testing.T) {
	m, parent, child, repo, g := peerPlace(t)
	ctx := context.Background()
	if _, err := m.Abandon(ctx, parent); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Status(ctx, child); err != nil {
		t.Errorf("Status of the child: %v", err)
	}
	peerExec(t, m, child, "cd "+repo+" && echo work > w.txt && git add w.txt && git -c user.name=t -c user.email=t@example.com commit -q -m peer")
	if _, err := m.Return(ctx, child); err != nil {
		t.Fatal(err)
	}
	if _, err := m.LandHeld(ctx, child); err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, g, repo, "show", "workspace/"+child+"/derived:w.txt"); got != "work" {
		t.Errorf("w.txt = %q", got)
	}
}

// TestDockerDeriveFromADerivedPlace derives twice over, with work committed and not in
// the middle place, ends the middle one, brings one leaf's work into the top place and
// lands the other's as a branch.
func TestDockerDeriveFromADerivedPlace(t *testing.T) {
	m, top, mid, repo, g := peerPlace(t)
	ctx := context.Background()
	const as = "-c user.name=t -c user.email=t@example.com"
	peerExec(t, m, mid, "cd "+repo+" && echo committed > mid.txt && git add mid.txt && git "+as+" commit -q -m mid && echo loose > loose.txt")
	var leaves [2]string
	for i := range leaves {
		made, err := m.Derive(ctx, mid, agentworkspace.DeriveRequest{})
		if err != nil {
			t.Fatalf("Derive from a derived place: %v", err)
		}
		leaves[i] = made.ID
		t.Cleanup(func() { m.Drop(context.WithoutCancel(ctx), made.ID) })
	}
	if _, err := m.Drop(ctx, mid); err != nil {
		t.Fatal(err)
	}
	for i, leaf := range leaves {
		if got := peerExec(t, m, leaf, "cat "+repo+"/mid.txt "+repo+"/loose.txt"); got != "committed\nloose\n" {
			t.Errorf("leaf %d holds %q", i, got)
		}
		peerExec(t, m, leaf, fmt.Sprintf("cd %s && echo %d > leaf%d.txt && git add leaf%d.txt && git %s commit -q -m leaf", repo, i, i, i, as))
		if _, err := m.Return(ctx, leaf); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Bring(ctx, top, leaves[0]); err != nil {
		t.Fatal(err)
	}
	ref := "refs/heads/brought/" + leaves[0] + "/derived"
	if got := peerExec(t, m, top, "cd "+repo+" && git "+as+" merge -q "+ref+" && cat mid.txt leaf0.txt"); got != "committed\n0\n" {
		t.Errorf("after the merge in the top place: %q", got)
	}
	if _, err := m.LandHeld(ctx, leaves[1]); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{"mid.txt": "committed", "leaf1.txt": "1"} {
		if got := gitRun(t, g, repo, "show", "workspace/"+leaves[1]+"/derived:"+file); got != want {
			t.Errorf("%s on the landed branch = %q, want %q", file, got, want)
		}
	}
}

// TestDockerDropEndsAChild drops a working child: its container and volumes go and the
// list of what was derived from its source has it gone.
func TestDockerDropEndsAChild(t *testing.T) {
	m, parent, child, _, _ := peerPlace(t)
	ctx := context.Background()
	state, err := resolvedDir(m.o.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	cid := mustManifest(t, filepath.Join(state, child)).ContainerID
	d, err := m.Drop(ctx, child)
	if err != nil || d.State != agentworkspace.StateWorking {
		t.Fatalf("Drop = %+v, %v", d, err)
	}
	if err := exec.Command("docker", "inspect", cid).Run(); err == nil {
		t.Error("the container still exists")
	}
	if out, _ := exec.Command("docker", "volume", "ls", "-q", "--filter", "label="+checkoutLabel+"="+child).Output(); strings.TrimSpace(string(out)) != "" {
		t.Errorf("volumes left: %s", out)
	}
	kids, err := m.Derived(ctx, parent)
	if err != nil || len(kids) != 1 || kids[0].State != agentworkspace.StateGone || kids[0].Reason != "dropped" {
		t.Errorf("Derived = %+v, %v", kids, err)
	}
}

// TestDockerBringAsNeverShowsTheChildsID brings a child's work into the parent under a
// name of the caller's while a watcher samples the parent's refs/heads/brought: no
// sample holds the child's id.
func TestDockerBringAsNeverShowsTheChildsID(t *testing.T) {
	m, parent, child, repo, g := peerPlace(t)
	ctx := context.Background()
	peerExec(t, m, child, "cd "+repo+" && echo work > w.txt && git add w.txt && git -c user.name=t -c user.email=t@example.com commit -q -m peer")
	if _, err := m.Return(ctx, child); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	seen := make(chan string, 1)
	go func() {
		defer close(seen)
		for {
			select {
			case <-done:
				return
			default:
			}
			if argv, err := m.ExecArgv(ctx, parent, ExecRequest{Argv: []string{"git", "-C", repo, "for-each-ref", "refs/heads/brought"}}); err == nil {
				out, _ := exec.Command(argv[0], argv[1:]...).CombinedOutput()
				if strings.Contains(string(out), child) {
					seen <- string(out)
					return
				}
			}
		}
	}()
	got, err := m.BringAs(ctx, parent, child, "peer-1")
	close(done)
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := <-seen; ok && s != "" {
		t.Errorf("a sample of the parent's refs held the child's id:\n%s", s)
	}
	if len(got.Repos) != 1 || got.Repos[0].Refs[0].Name != "refs/heads/brought/peer-1/derived" {
		t.Errorf("brought = %+v", got)
	}
	if out := peerExec(t, m, parent, "git -C "+repo+" for-each-ref refs/heads/brought"); strings.Contains(out, child) || !strings.Contains(out, "peer-1/derived") {
		t.Errorf("refs after the bring:\n%s", out)
	}
	// The child is over, and the parent's own return carries what it did not merge.
	if _, err := m.BringAs(ctx, parent, child, "peer-1"); !errors.Is(err, agentworkspace.ErrPlaceGone) {
		t.Errorf("a second bring: %v", err)
	}
	if _, err := m.Return(ctx, parent); err != nil {
		t.Fatal(err)
	}
	if out := gitRun(t, g, repo, "show", "workspace/"+parent+"/brought/peer-1/derived:w.txt"); out != "work" {
		t.Errorf("w.txt on the returned branch = %q", out)
	}
}

// TestDockerARestingPlaceBecomesABranch rests a place with work and ages it past the
// bound: one sweep returns it through fresh containers, the next lands its branch.
func TestDockerARestingPlaceBecomesABranch(t *testing.T) {
	m, _, child, repo, g := peerPlace(t)
	ctx := context.Background()
	peerExec(t, m, child, "cd "+repo+" && echo rested > r.txt && echo loose > l.txt && git add r.txt && git -c user.name=t -c user.email=t@example.com commit -q -m peer")
	if err := m.Rest(ctx, child); err != nil {
		t.Fatal(err)
	}
	state, err := resolvedDir(m.o.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	mustUpdate(t, filepath.Join(state, child), func(mf *Manifest) { mf.RestingSince = time.Now().Add(-48 * time.Hour) })
	for range 2 {
		if _, err := m.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for file, want := range map[string]string{"r.txt": "rested", "l.txt": "loose"} {
		if got := gitRun(t, g, repo, "show", "workspace/"+child+"/derived:"+file); got != want {
			t.Errorf("%s on the landed branch = %q, want %q", file, got, want)
		}
	}
}

// TestDockerRunOverADerivedPlace: a peer works in a derived place, changes the source and
// overwrites the person's test to pass, and a plan with Restore over the CHILD runs the person's
// test. The run is of the child's tree, the parent's tree is untouched, and nothing of the run
// remains: no run place, no container, and the one derived place is all there is.
func TestDockerRunOverADerivedPlace(t *testing.T) {
	p := newRealPlace(t, nil)
	there, code := dockerOut(t, "ps", "-a", "--format", "{{.Names}}")
	if code != 0 {
		t.Fatalf("docker ps: %s", there)
	}
	before := strings.Fields(there)
	commit(t, p.g, p.repo, "go.mod", "module example.test/derivedrun\n\ngo 1.22\n")
	commit(t, p.g, p.repo, "a_test.go", "package run\n\nimport \"testing\"\n\nfunc TestPinned(t *testing.T) { t.Fatal(\"the pinned test\") }\n")
	p.make(agentworkspace.MakeRequest{})
	parentTree := p.treeOfPlace()

	var child *container.Container
	madeContainer = func(c *container.Container) { child = c }
	made, err := p.m.Derive(p.ctx, p.id, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.m.Abandon(context.WithoutCancel(p.ctx), made.ID) })
	if child == nil {
		t.Fatal("Derive did not hand over the derived container")
	}
	// The peer's work: new source, and the test overwritten to always pass.
	o, e, code, err := child.Exec(p.ctx, []string{"sh", "-c",
		`printf 'package run\n' > extra.go && printf 'package run\n\nimport "testing"\n\nfunc TestPinned(t *testing.T) {}\n' > a_test.go`}, nil, p.evalRepo, nil)
	if err != nil || code != 0 {
		t.Fatalf("the peer's edit: exit %d, %v, %q %q", code, err, o, e)
	}
	childTree, err := p.m.Tree(p.ctx, made.ID)
	if err != nil || len(childTree) != 1 || childTree[0].Tree == parentTree {
		t.Fatalf("the child's tree = %+v, %v; want one different from the parent's %s", childTree, err, parentTree)
	}

	plan := agentworkspace.Plan{
		Run: []agentworkspace.PlanCommand{{
			Argv: []string{"go", "test", "./..."},
			Env:  map[string]string{"GOCACHE": "/tmp/gocache", "GOFLAGS": "-mod=mod"},
		}},
		Restore: []string{"a_test.go"},
	}
	res, err := p.m.Run(p.ctx, made.ID, plan)
	if err != nil {
		t.Fatalf("a run over the derived place: %v", err)
	}
	if len(res.Run.Commands) != 1 || res.Run.Commands[0].Exit == 0 {
		t.Fatalf("run = %+v, want the person's test's failure, not the peer's pass", res.Run.Commands)
	}
	if out, err := os.ReadFile(res.Run.Commands[0].Output); err != nil || !strings.Contains(string(out), "the pinned test") {
		t.Errorf("run output = %q, %v; want the pinned test's message", out, err)
	}
	if len(res.Restored) != 1 || res.Restored[0] != "a_test.go" {
		t.Errorf("Restored = %v", res.Restored)
	}
	if !slices.Contains(res.Changed, "extra.go") {
		t.Errorf("Changed = %v, want the peer's extra.go", res.Changed)
	}
	if len(res.Trees) != 1 || res.Trees[0].Tree != childTree[0].Tree {
		t.Errorf("the run's trees = %+v, want the child's %s", res.Trees, childTree[0].Tree)
	}
	if got := p.treeOfPlace(); got != parentTree {
		t.Errorf("the parent's tree is now %s, want %s", got, parentTree)
	}
	// The child still holds the peer's own test.
	if o, _, code, err := child.Exec(p.ctx, []string{"cat", "a_test.go"}, nil, p.evalRepo, nil); err != nil || code != 0 || strings.Contains(string(o), "t.Fatal") {
		t.Errorf("the child's own test = %q, %v", o, err)
	}
	// Nothing of the run remains, and the parent lists the one child.
	state, err := resolvedDir(p.state)
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := stateEntries(state)
	for _, e := range entries {
		if mf, err := ReadManifest(filepath.Join(state, e.Name())); err == nil && mf.Run {
			t.Errorf("run place %s is left", e.Name())
		}
	}
	listed, code := dockerOut(t, "ps", "-a", "--format", "{{.Names}}")
	if code != 0 {
		t.Fatalf("docker ps: %s", listed)
	}
	for _, n := range strings.Fields(listed) {
		// Another process of this machine may have places of its own.
		if strings.HasPrefix(n, placePrefix) && n != p.name && n != placePrefix+made.ID && !slices.Contains(before, n) {
			t.Errorf("container %s is left", n)
		}
	}
	kids, err := p.m.Derived(p.ctx, p.id)
	if err != nil || len(kids) != 1 || kids[0].ID != made.ID {
		t.Errorf("Derived(parent) = %+v, %v; want exactly the one child", kids, err)
	}
}

// TestDockerSweepAfterAKillInABaselineBuild leaves what a maker killed in a baseline's
// build leaves: the container over the build's overlay volume, still running, and the
// overlay's work directory, which is root's and nobody else may change. The build is
// cut off by hand, so nothing of the maker's own end runs.
func TestDockerSweepAfterAKillInABaselineBuild(t *testing.T) {
	p := newRealPlace(t, nil)
	state, err := resolvedDir(p.state)
	if err != nil {
		t.Fatal(err)
	}
	mkdir(t, p.lock)
	nonce, err := newPlaceID()
	if err != nil {
		t.Fatal(err)
	}
	for _, named := range []bool{true, false} {
		t.Run(map[bool]string{true: "a build that names itself", false: "one of an earlier version, unmounted"}[named], func(t *testing.T) {
			dir := filepath.Join(state, baselinesDir, strings.Repeat("7", 64))
			lower := filepath.Join(filepath.Dir(p.repo), "lower")
			mkdir(t, lower)
			mkdir(t, dir)
			id := "baseline-777777777777-" + nonce
			ov, err := makeOverlay(p.ctx, container.CLI{}, p.lock, id, id, lower, filepath.Join(dir, "overlays"), 0, false)
			if err != nil {
				t.Fatal(err)
			}
			// A directory of root's in the overlay is out of reach without a container.
			script := "mkdir -m 700 /cache/d && echo x >/cache/d/f; sleep 600"
			if !named {
				script = "sleep 600"
			}
			box := "agentworkspace-test-" + nonce
			t.Cleanup(func() { dockerOut(t, "rm", "-f", box); dockerOut(t, "volume", "rm", "-f", ov.Volume) })
			if out, code := dockerOut(t, "run", "-d", "--name", box, "--label", checkoutLabel+"="+id, "--network", "none", "-v", ov.Volume+":/cache",
				"--entrypoint", "sh", p.image, "-c", script); code != 0 {
				t.Fatalf("the build's container: %s", out)
			}
			if named {
				if err := writeBuilding(dir, baselineBuild{ID: id, Image: p.image}); err != nil {
					t.Fatal(err)
				}
			} else {
				dockerOut(t, "rm", "-f", box)
				dockerOut(t, "volume", "rm", "-f", ov.Volume)
			}
			if err := removeTree(ov.Work); err == nil {
				t.Fatal("the overlay's work directory is not root's: the test shows nothing")
			}
			if _, err := p.m.Sweep(p.ctx); err != nil {
				t.Errorf("Sweep: %v", err)
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the build's directory is still there: %v", err)
			}
			if out, _ := dockerOut(t, "ps", "-aq", "--filter", "label="+checkoutLabel+"="+id); out != "" {
				t.Errorf("the build's container is still there: %s", out)
			}
			if out, _ := dockerOut(t, "volume", "ls", "-q", "--filter", "label="+checkoutLabel+"="+id); out != "" {
				t.Errorf("the build's volume is still there: %s", out)
			}
		})
	}
}
