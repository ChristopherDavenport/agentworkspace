package checkout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
)

// buildRuns runs plan with a build step that does edit to the repository a, and
// calls run with that tree as the first run command starts.
func (f *planFixture) buildRuns(t *testing.T, plan agentworkspace.Plan, edit, run func(a string)) (agentworkspace.RunResult, error) {
	t.Helper()
	repo := f.repo(t, "a").Path
	var a string
	f.ld.step = func(_ context.Context, args []string, mounts map[string]buildMount, cmd []string) (int, string, error) {
		if args[0] == "exec" {
			a = mounts[repo].src
			edit(a)
		} else if run != nil {
			run(a)
		}
		return 0, "", nil
	}
	return f.m.Run(context.Background(), f.srcID, plan)
}

func remove(t *testing.T, p string) {
	t.Helper()
	if err := os.RemoveAll(p); err != nil {
		t.Fatal(err)
	}
}

func TestTheRunStepSeesThePersonsFilesAfterABuild(t *testing.T) {
	f := newPlanFixture(t)
	// The agent's tree holds an install and a leftover, which the plan removes.
	mine := f.repo(t, "a").Clone
	writeFile(t, filepath.Join(mine, "node_modules", "dep", "index.js"), "the agent's\n")
	writeFile(t, filepath.Join(mine, "old.tmp"), "the agent's\n")
	symlink(t, "shared", filepath.Join(mine, "settings"))
	writeFile(t, filepath.Join(mine, "shared", "keep"), "x\n")
	plan := splitPlan
	plan.Restore = []string{"a/x_test.go", "a/pkg/z_test.go", "a/go.mod"}
	plan.Remove = []string{"a/runner.sh", "a/conftest.py", "a/node_modules", "a/node_modules/**",
		"a/web/node_modules", "a/web/node_modules/**", "a/settings/local.json", "**/*.tmp"}
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	ran := false
	res, err := f.buildRuns(t, plan, func(a string) {
		writeFile(t, filepath.Join(a, "x_test.go"), "forged\n")
		// The same content through a link is not the person's file.
		if err := os.Rename(filepath.Join(a, "pkg"), filepath.Join(a, "copy")); err != nil {
			t.Fatal(err)
		}
		symlink(t, "copy", filepath.Join(a, "pkg"))
		if err := os.Chtimes(filepath.Join(a, "go.mod"), old, old); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(a, "runner.sh"), "back\n")
		symlink(t, "x_test.go", filepath.Join(a, "conftest.py"))
		// Through the agent's link, settings/local.json.
		writeFile(t, filepath.Join(a, "shared", "local.json"), "built\n")
		// The install writes a removed path again, under a directory pattern.
		writeFile(t, filepath.Join(a, "node_modules", "dep", "index.js"), "installed\n")
		writeFile(t, filepath.Join(a, "old.tmp"), "built\n")
		if err := os.MkdirAll(filepath.Join(a, "web"), 0o755); err != nil {
			t.Fatal(err)
		}
		symlink(t, "../copy", filepath.Join(a, "web", "node_modules"))
	}, func(a string) {
		if ran {
			return
		}
		ran = true
		for name, want := range map[string]string{"x_test.go": "pinned test\n", "pkg/z_test.go": "pinned z\n", "node_modules/dep/index.js": "installed\n", "old.tmp": "built\n"} {
			if got, err := os.ReadFile(filepath.Join(a, name)); string(got) != want {
				t.Errorf("%s = %q, %v; want %q", name, got, err, want)
			}
		}
		for _, name := range []string{"runner.sh", "conftest.py", "settings/local.json", "web/node_modules"} {
			if _, err := os.Lstat(filepath.Join(a, name)); !os.IsNotExist(err) {
				t.Errorf("%s is there: %v", name, err)
			}
		}
		if fi, err := os.Lstat(filepath.Join(a, "pkg")); err != nil || !fi.IsDir() {
			t.Errorf("pkg is %v, %v; want a real directory", fi, err)
		}
		if fi, err := os.Stat(filepath.Join(a, "go.mod")); err != nil || !fi.ModTime().Equal(old) {
			t.Errorf("the untouched go.mod was written again: %v", err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Fatal("no run command ran")
	}
	// Six, the first five named.
	want := "6 put back or removed again before the run step: a/conftest.py, a/pkg/z_test.go, a/runner.sh, a/settings/local.json, a/web/node_modules"
	if notes := strings.Join(res.Notes, "\n"); !strings.HasSuffix(notes, want) {
		t.Errorf("notes = %q, want %q", res.Notes, want)
	}
	removed := []string{"a/node_modules/dep/index.js", "a/old.tmp", "a/runner.sh"}
	if !slices.Equal(res.Restored, []string{"a/go.mod", "a/pkg/z_test.go", "a/x_test.go"}) || !slices.Equal(res.Removed, removed) {
		t.Errorf("Restored %v and Removed %v are not as the first layout left them", res.Restored, res.Removed)
	}
}

// The object ids are git's own: git hash-object of "pinned\n", in a repository of
// each object format.
func TestAFileThatDiffersFromThePinIsToldApart(t *testing.T) {
	g := testGit(t)
	oid := func(format string) string {
		dir := t.TempDir()
		gitRun(t, g, dir, "init", "-q", "--object-format="+format)
		writeFile(t, filepath.Join(dir, "f"), "pinned\n")
		return gitRun(t, g, dir, "hash-object", "f")
	}
	link := func(target string) func(p string) {
		return func(p string) { remove(t, p); symlink(t, target, p) }
	}
	sha1ID, sha256ID := oid("sha1"), oid("sha256")
	for _, c := range []struct {
		name, mode, oid string
		edit            func(p string)
		same            bool
	}{
		{"the same", "100644", sha1ID, func(string) {}, true},
		{"the same, sha256", "100644", sha256ID, func(string) {}, true},
		{"the same, executable", "100755", sha1ID, func(p string) { os.Chmod(p, 0o755) }, true},
		{"the same link", modeSymlink, sha1ID, link("pinned\n"), true},
		{"other content", "100644", sha1ID, func(p string) { writeFile(t, p, "Pinned\n") }, false},
		{"other content, sha256", "100644", sha256ID, func(p string) { writeFile(t, p, "Pinned\n") }, false},
		{"made executable", "100644", sha1ID, func(p string) { os.Chmod(p, 0o755) }, false},
		{"no longer executable", "100755", sha1ID, func(string) {}, false},
		{"another link", modeSymlink, sha1ID, link("other"), false},
		{"a file for a link", modeSymlink, sha1ID, func(string) {}, false},
		{"unreadable", "100644", sha1ID, func(p string) { os.Chmod(p, 0) }, false},
		{"gone", "100644", sha1ID, func(p string) { remove(t, p) }, false},
		{"a directory", "100644", sha1ID, func(p string) { remove(t, p); os.Mkdir(p, 0o755) }, false},
		{"a FIFO", "100644", sha1ID, func(p string) { remove(t, p); syscall.Mkfifo(p, 0o644) }, false},
		{"a link to the content", "100644", sha1ID, func(p string) { os.Rename(p, p+".real"); symlink(t, "f.real", p) }, false},
		{"a file for a directory", "100644", sha1ID, func(p string) { remove(t, filepath.Dir(p)); writeFile(t, filepath.Dir(p), "x") }, false},
		{"a link for a directory", "100644", sha1ID, func(p string) {
			os.Rename(filepath.Dir(p), filepath.Dir(p)+".real")
			symlink(t, "d.real", filepath.Dir(p))
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.name == "unreadable" && os.Getuid() == 0 {
				t.Skip("root reads it")
			}
			dir := t.TempDir()
			p := filepath.Join(dir, "d", "f")
			writeFile(t, p, "pinned\n")
			c.edit(p)
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			if same, err := asPinned(context.Background(), root, treeEntry{path: "d/f", mode: c.mode, oid: c.oid}); err != nil || same != c.same {
				t.Errorf("as pinned = %v, %v; want %v", same, err, c.same)
			}
		})
	}
}

// A literal path of Remove that leads out of the repository cannot be looked at,
// so the run ends.
func TestARemovedPathThatLeadsOutEndsTheRun(t *testing.T) {
	f := newPlanFixture(t)
	plan := splitPlan
	plan.Remove = []string{"a/settings/local.json"}
	_, err := f.buildRuns(t, plan, func(a string) { symlink(t, "/etc", filepath.Join(a, "settings")) },
		func(string) { t.Error("a run command ran") })
	if err == nil || !strings.Contains(err.Error(), "after the build step") || !strings.Contains(err.Error(), "a/settings/local.json") {
		t.Errorf("err = %v, want one naming the path", err)
	}
}

func TestAFileThatCannotBePutBackEndsTheRun(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	f := newPlanFixture(t)
	plan := splitPlan
	plan.Restore = []string{"a/pkg/z_test.go"}
	ran := false
	_, err := f.buildRuns(t, plan, func(a string) {
		writeFile(t, filepath.Join(a, "pkg", "z_test.go"), "forged\n")
		if err := os.Chmod(filepath.Join(a, "pkg"), 0o500); err != nil {
			t.Fatal(err)
		}
	}, func(string) { ran = true })
	if err == nil || !strings.Contains(err.Error(), "checkout: after the build step: restore a/pkg/z_test.go") {
		t.Errorf("err = %v, want one naming the file", err)
	}
	if ran {
		t.Error("a run command ran over the build's file")
	}
}

// A build cannot keep its files by failing: the run step runs then too.
func TestAFailedBuildIsLaidOutAgain(t *testing.T) {
	f := newPlanFixture(t)
	repo := f.repo(t, "a").Path
	ran, mine := false, ""
	f.ld.step = func(_ context.Context, args []string, mounts map[string]buildMount, _ []string) (int, string, error) {
		if args[0] == "exec" {
			mine = filepath.Join(mounts[repo].src, "x_test.go")
			writeFile(t, mine, "forged\n")
			return 1, "", nil
		}
		ran = true
		if got, err := os.ReadFile(mine); string(got) != "pinned test\n" {
			t.Errorf("x_test.go = %q, %v", got, err)
		}
		return 0, "", nil
	}
	plan := splitPlan
	plan.Restore = []string{"a/x_test.go"}
	res, err := f.m.Run(context.Background(), f.srcID, plan)
	if err != nil {
		t.Fatal(err)
	}
	if !ran || res.Build.Commands[0].Exit != 1 {
		t.Errorf("ran = %v, build = %+v", ran, res.Build)
	}
}

func TestAFileOfAnySizeIsReadWithinTheContext(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "f"), "")
	if err := os.Truncate(filepath.Join(dir, "f"), 1<<42); err != nil {
		t.Skip("no sparse file of this size:", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	// No id is needed: the deadline comes first.
	if _, err := asPinned(ctx, root, treeEntry{path: "f", mode: "100644"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the deadline's", err)
	}
}

func TestAPlanWithNoBuildStepIsNotLaidOutAgain(t *testing.T) {
	f := newPlanFixture(t)
	plan := runPlan
	plan.Restore = []string{"a/x_test.go"}
	rp := f.prepare(t, plan)
	mine := filepath.Join(f.clone(rp, "a"), "x_test.go")
	writeFile(t, mine, "after the layout\n")
	res := rp.res
	if err := rp.execute(context.Background(), f.m, plan, &res); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(mine); string(got) != "after the layout\n" || strings.Contains(strings.Join(res.Notes, "\n"), "put back") {
		t.Errorf("x_test.go = %q with notes %q", got, res.Notes)
	}
}
