//go:build docker

package checkout

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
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
