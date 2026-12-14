package checkout

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// rwFixtureRepo makes, under root, the repository app the rw tests place: a
// hooks directory .husky, committed, that core.hooksPath names; a linked
// worktree wt, which shares that setting and so has its own .husky; a submodule
// libs/sub; and a repository eight folders deep under node_modules, past the
// walk's depth, which only the plan finds. It returns app and that deep
// repository.
func rwFixtureRepo(t *testing.T, g *Git, root string) (app, deep string) {
	t.Helper()
	app = filepath.Join(root, "app")
	newRepo(t, g, app)
	commit(t, g, app, ".gitignore", "node_modules/\n")
	commit(t, g, app, ".husky/pre-commit", "#!/bin/sh\n")
	gitRun(t, g, app, "config", "core.hooksPath", ".husky")
	gitRun(t, g, app, "worktree", "add", "-q", "-b", "feature", filepath.Join(app, "wt"))
	lib := filepath.Join(root, "lib")
	newRepo(t, g, lib)
	gitRun(t, g, app, "-c", "protocol.file.allow=always", "submodule", "add", "-q", lib, "libs/sub")
	gitRun(t, g, app, "commit", "-q", "-m", "add the submodule")
	deep = filepath.Join(app, "node_modules")
	for i := 1; i <= 8; i++ {
		deep = filepath.Join(deep, fmt.Sprintf("d%d", i))
	}
	deep = filepath.Join(deep, "dep")
	newRepo(t, g, deep)
	return app, deep
}

// rwMount is one --mount of a docker run line: its source, its target and
// whether it is read-only.
type rwMount struct {
	src, dst string
	ro       bool
}

// rwMounts reads each --mount of the docker command line call, in order.
func rwMounts(call string) []rwMount {
	var out []rwMount
	fields := strings.Fields(call)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] != "--mount" {
			continue
		}
		var m rwMount
		for _, kv := range strings.Split(fields[i+1], ",") {
			switch {
			case strings.HasPrefix(kv, "src="):
				m.src = strings.TrimPrefix(kv, "src=")
			case strings.HasPrefix(kv, "dst="):
				m.dst = strings.TrimPrefix(kv, "dst=")
			case kv == "readonly":
				m.ro = true
			}
		}
		out = append(out, m)
	}
	return out
}

// rwSrcOf is the source of the mount whose target is dst, or "" when none is.
func rwSrcOf(mounts []rwMount, dst string) string {
	for _, m := range mounts {
		if m.dst == dst {
			return m.src
		}
	}
	return ""
}

// rwRequireParentFirst fails the test when a mount is made after one that lies
// under it: each target must come before whatever lies inside it.
func rwRequireParentFirst(t *testing.T, mounts []rwMount) {
	t.Helper()
	for i := range mounts {
		for j := i + 1; j < len(mounts); j++ {
			if strings.HasPrefix(mounts[i].dst, mounts[j].dst+"/") {
				t.Errorf("mount %s is made before %s, which lies above it", mounts[j].dst, mounts[i].dst)
			}
		}
	}
}

// TestMakeInRWModeMountsThePersonsRepositories places the fixture in rw mode
// and checks what the container is given: every mount in parent-first order
// with the right mode, the git directories and generated files behind them, the
// object slots their alternates name, the manifest and the place statement.
func TestMakeInRWModeMountsThePersonsRepositories(t *testing.T) {
	g := testGit(t)
	ctx := context.Background()
	root := t.TempDir()
	app, deep := rwFixtureRepo(t, g, root)
	d := newFakeDocker()
	m := makerIn(t, g, root, d)
	req := makeRequest(app)
	req.Mode = agentworkspace.ModeRW
	made, err := m.Make(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	dir := onlyPlace(t, filepath.Join(root, "state"))
	id := filepath.Base(dir)
	runs := requireCalls(t, d, "run -d --init", true)
	mounts := rwMounts(runs[0])

	t.Run("the mounts are the plan's, in order and in their modes", func(t *testing.T) {
		if len(mounts) == 0 || mounts[0] != (rwMount{src: app, dst: app}) {
			t.Fatalf("first mount = %+v, want the location read-write at its own path", mounts)
		}
		nm := filepath.Join(app, "node_modules")
		want := map[string]bool{ // each target that is not an object slot, read-only or not
			app:                                       false,
			filepath.Join(app, ".git"):                false,
			filepath.Join(app, ".husky"):              true,
			filepath.Join(app, "wt"):                  false,
			filepath.Join(app, "wt", ".git"):          true,
			filepath.Join(app, "wt", ".husky"):        true,
			filepath.Join(app, "libs"):                false,
			filepath.Join(app, "libs", "sub"):         false,
			filepath.Join(app, "libs", "sub", ".git"): true,
			nm:                          false,
			deep:                        false,
			filepath.Join(deep, ".git"): true,
		}
		for p := filepath.Dir(deep); strings.HasPrefix(p, nm); p = filepath.Dir(p) {
			want[p] = false
		}
		seen := map[string]bool{}
		var objects []rwMount
		for _, mo := range mounts {
			if strings.HasPrefix(mo.dst, ObjectsMount+"/") {
				objects = append(objects, mo)
				continue
			}
			ro, ok := want[mo.dst]
			if !ok {
				t.Errorf("unexpected mount at %s", mo.dst)
				continue
			}
			if mo.ro != ro {
				t.Errorf("mount at %s read-only = %v, want %v", mo.dst, mo.ro, ro)
			}
			seen[mo.dst] = true
		}
		for p := range want {
			if !seen[p] {
				t.Errorf("no mount at %s", p)
			}
		}
		rwRequireParentFirst(t, mounts)

		if got := rwSrcOf(mounts, deep+"/.git"); got != deep+"/.git" {
			t.Errorf("the deep repository's .git is mounted from %s, want its own", got)
		}
		if got := rwSrcOf(mounts, filepath.Join(app, ".git")); !strings.HasSuffix(got, "/"+rwGitDirsDir+"/0") {
			t.Errorf("the covered .git is mounted from %s, want the place's git directory", got)
		}
		for _, gf := range []string{filepath.Join(app, "wt", ".git"), filepath.Join(app, "libs", "sub", ".git")} {
			if got := rwSrcOf(mounts, gf); !strings.Contains(got, "/"+rwGitFilesDir+"/") {
				t.Errorf("%s is mounted from %s, want a generated file", gf, got)
			}
		}
		if len(objects) != 2 {
			t.Errorf("%d object mounts, want the app's objects and the submodule's", len(objects))
		}
		for _, o := range objects {
			if !o.ro {
				t.Errorf("object mount %s is not read-only", o.dst)
			}
		}
	})

	t.Run("the git directories name the object slots", func(t *testing.T) {
		gitdir := filepath.Join(dir, rwGitDirsDir, "0")
		alts, err := readAlternates(gitdir)
		if err != nil {
			t.Fatal(err)
		}
		if len(alts) != 1 || !strings.HasPrefix(alts[0], ObjectsMount+"/") {
			t.Fatalf("alternates = %v, want one object slot", alts)
		}
		if got := rwSrcOf(mounts, alts[0]); realPath(t, got) != realPath(t, filepath.Join(app, ".git", "objects")) {
			t.Errorf("slot %s is mounted from %s, want the app's objects", alts[0], got)
		}
		if strings.Contains(fileText(t, filepath.Join(gitdir, "objects", "info", "alternates")), root) {
			t.Error("the place's alternates still name a host path")
		}
		if got := fileText(t, filepath.Join(gitdir, "HEAD")); got != "ref: refs/heads/main\n" {
			t.Errorf("HEAD = %q", got)
		}
		modAlts, err := readAlternates(filepath.Join(gitdir, "modules", "libs", "sub"))
		if err != nil {
			t.Fatal(err)
		}
		if len(modAlts) != 1 || realPath(t, rwSrcOf(mounts, modAlts[0])) != realPath(t, filepath.Join(app, ".git", "modules", "libs", "sub", "objects")) {
			t.Errorf("the submodule's alternates = %v, want its slot", modAlts)
		}
	})

	t.Run("the generated .git files point into the place", func(t *testing.T) {
		for dst, want := range map[string]string{
			filepath.Join(app, "wt", ".git"):          "gitdir: " + filepath.Join(app, ".git", "worktrees", "wt") + "\n",
			filepath.Join(app, "libs", "sub", ".git"): "gitdir: " + filepath.Join(app, ".git", "modules", "libs", "sub") + "\n",
		} {
			if got := fileText(t, rwSrcOf(mounts, dst)); got != want {
				t.Errorf("the .git file at %s is %q, want %q", dst, got, want)
			}
		}
	})

	t.Run("the manifest records the mode and the plan", func(t *testing.T) {
		mf, err := ReadManifest(dir)
		if err != nil {
			t.Fatal(err)
		}
		if mf.Mode != rwModeName || mf.RW == nil || len(mf.RW.Covered) != 1 || len(mf.RW.Identity) == 0 || !mf.Made {
			t.Errorf("manifest mode %q, rw %+v, made %v: want rw with a plan, made", mf.Mode, mf.RW, mf.Made)
		}
	})

	t.Run("the place says it is not isolated", func(t *testing.T) {
		var texts []string
		for _, n := range made.Place.Notes {
			texts = append(texts, n.Text)
		}
		if !strings.Contains(strings.Join(texts, "\n"), "not isolated") {
			t.Errorf("place notes %q do not say the place is not isolated", texts)
		}
		if len(made.Repos) != 3 {
			t.Errorf("%d repositories made, want app, wt and libs/sub", len(made.Repos))
		}
		for _, r := range made.Repos {
			if r.Head == "" {
				t.Errorf("repository %q has no start head", r.Path)
			}
		}
	})

	t.Run("the start commits are pinned in the person's repositories", func(t *testing.T) {
		if out := gitRun(t, g, app, "for-each-ref", "--format=%(refname)", "refs/workspace-pin/"+id+"/"); !strings.Contains(out, "refs/workspace-pin/"+id+"/0/start") {
			t.Errorf("the app's pins are %q", out)
		}
		if out := gitRun(t, g, filepath.Join(app, "libs", "sub"), "for-each-ref", "--format=%(refname)", "refs/workspace-pin/"+id+"/"); !strings.Contains(out, "refs/workspace-pin/"+id+"/sub/start") {
			t.Errorf("the submodule's pins are %q", out)
		}
	})

	t.Run("returning, abandoning and fetching wait for their build", func(t *testing.T) {
		if _, err := m.Return(ctx, made.ID); err == nil || !strings.Contains(err.Error(), "returning an rw place is not built yet") {
			t.Errorf("Return = %v, want the not-built refusal", err)
		}
		if _, err := m.Abandon(ctx, made.ID); err == nil || !strings.Contains(err.Error(), "returning an rw place is not built yet") {
			t.Errorf("Abandon = %v, want the not-built refusal", err)
		}
		if _, err := m.Fetch(ctx, made.ID, agentworkspace.FetchRequest{Ecosystem: "go"}); err == nil || !strings.Contains(err.Error(), "fetch in rw mode is not built yet") {
			t.Errorf("Fetch = %v, want the not-built refusal", err)
		}
		ds, err := m.Discards(ctx, made.ID)
		if err != nil || ds.Total != 0 || len(ds.Items) != 0 {
			t.Errorf("Discards = %+v, %v: want an empty list", ds, err)
		}
	})
}

// TestMakeInRWModeRefusesWhatItCannotCover: a symbolic link named .git is
// refused with the message, and nothing is made, not even a manifest.
func TestMakeInRWModeRefusesWhatItCannotCover(t *testing.T) {
	g := testGit(t)
	ctx := context.Background()
	root := t.TempDir()
	real := filepath.Join(root, "real")
	newRepo(t, g, real)
	loc := filepath.Join(root, "loc")
	mkdir(t, loc)
	symlink(t, filepath.Join(real, ".git"), filepath.Join(loc, ".git"))
	d := newFakeDocker()
	m := makerIn(t, g, root, d)
	req := makeRequest(loc)
	req.Mode = agentworkspace.ModeRW
	if _, err := m.Make(ctx, req); err == nil || !strings.Contains(err.Error(), "rw mode is refused for "+loc) || !strings.Contains(err.Error(), "clone mode is the way") {
		t.Fatalf("Make = %v, want the rw refusal naming the location", err)
	}
	if entries, err := os.ReadDir(filepath.Join(root, "state")); err != nil || len(entries) != 0 {
		t.Errorf("the state directory holds %v (%v), want nothing", entries, err)
	}
	requireCalls(t, d, "run -d --init", false)
}

// TestMakeInRWModeTakesNoResumeBranch: the person's own checkout is the work,
// so a resume branch is refused before anything is made.
func TestMakeInRWModeTakesNoResumeBranch(t *testing.T) {
	g := testGit(t)
	root := t.TempDir()
	app, _ := rwFixtureRepo(t, g, root)
	m := makerIn(t, g, root, newFakeDocker())
	req := makeRequest(app)
	req.Mode = agentworkspace.ModeRW
	req.From = []agentworkspace.ResumeFrom{{Path: ".", Branch: "main"}}
	if _, err := m.Make(context.Background(), req); err == nil || !strings.Contains(err.Error(), "takes no resume branch") {
		t.Fatalf("Make = %v, want the resume refusal", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(root, "state")); len(entries) != 0 {
		t.Errorf("the state directory holds %d entries, want none", len(entries))
	}
}

// TestMakeInRWModeUnmakesWhatItMadeWhenTheContainerDoesNotStart: when the
// container cannot start, the git directories, the pins and the place's
// directory are all removed, as a failed clone-mode Make removes its own.
func TestMakeInRWModeUnmakesWhatItMadeWhenTheContainerDoesNotStart(t *testing.T) {
	g := testGit(t)
	ctx := context.Background()
	root := t.TempDir()
	app, _ := rwFixtureRepo(t, g, root)
	d := newFakeDocker()
	d.rules = append([]fakeRule{{has: "run -d --init", exit: 1}}, d.rules...)
	m := makerIn(t, g, root, d)
	req := makeRequest(app)
	req.Mode = agentworkspace.ModeRW
	if _, err := m.Make(ctx, req); err == nil {
		t.Fatal("Make with a container that does not start succeeded")
	}
	if entries, _ := os.ReadDir(filepath.Join(root, "state")); len(entries) != 0 {
		t.Errorf("the state directory holds %d entries after the failed Make, want none", len(entries))
	}
	if pins := gitRun(t, g, app, "for-each-ref", "--format=%(refname)", "refs/workspace-pin/"); pins != "" {
		t.Errorf("pins left after the failed Make: %q", pins)
	}
}
