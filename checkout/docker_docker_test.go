//go:build docker

package checkout

import (
	"context"
	"os"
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
