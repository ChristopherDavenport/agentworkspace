package checkout

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// huskyRepo makes a repository at dir with a committed .husky/pre-commit.
func huskyRepo(t *testing.T, g *Git, dir string) {
	t.Helper()
	newRepo(t, g, dir)
	commitHusky(t, g, dir)
}

// commitHusky adds a committed .husky/pre-commit to the repository at dir.
func commitHusky(t *testing.T, g *Git, dir string) {
	t.Helper()
	commit(t, g, dir, ".husky/pre-commit", "#!/bin/sh\n")
}

// husky9 adds husky 9's layout to the repository at dir, under husky, a
// directory of it: husky/_/h, one file a hook in husky/_, and core.hooksPath
// naming husky/_.
func husky9(t *testing.T, g *Git, dir, husky string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, husky, "_", "h"), "#!/bin/sh\n")
	writeFile(t, filepath.Join(dir, husky, "_", "pre-commit"), "#!/bin/sh\n")
	writeFile(t, filepath.Join(dir, husky, "pre-commit"), "exit 0\n")
	gitRun(t, g, dir, "config", "core.hooksPath", husky+"/_")
}

func addSubmodule(t *testing.T, g *Git, dir, at string) {
	t.Helper()
	sub := upstream(t, g)
	gitRun(t, g, dir, append(slices.Clone(allowFile), "submodule", "add", "--quiet", sub, at)...)
}

// shallowSubmodule makes dir a repository with a shallow submodule at dir/sub,
// committed, and returns the submodule's path. rw clones the one and not the
// other where a repository above ignores dir.
func shallowSubmodule(t *testing.T, g *Git, dir string) string {
	t.Helper()
	newRepo(t, g, dir)
	gitRun(t, g, dir, append(slices.Clone(allowFile), "submodule", "add", "--quiet", "--depth", "1", "file://"+upstream(t, g), "sub")...)
	gitRun(t, g, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false",
		"commit", "-q", "-m", "add the submodule")
	sub := filepath.Join(dir, "sub")
	if got := gitRun(t, g, sub, "rev-parse", "--is-shallow-repository"); got != "true" {
		t.Fatalf("the submodule is shallow = %q, want true", got)
	}
	return sub
}

func TestPlanRWHoldsHusky(t *testing.T) {
	for _, tc := range []struct {
		planCase
		husky []string
	}{
		{planCase: planCase{
			name:     "husky 9: core.hooksPath is .husky/_, and all of .husky is one read-only path",
			build:    func(t *testing.T, g *Git, root string) { newRepo(t, g, root); husky9(t, g, root, ".husky") },
			cloned:   []string{"."},
			covered:  []string{".git"},
			readOnly: []string{".husky"},
		}, husky: []string{".husky"}},
		{planCase: planCase{
			name: "husky before 9: core.hooksPath is .husky",
			build: func(t *testing.T, g *Git, root string) {
				huskyRepo(t, g, root)
				gitRun(t, g, root, "config", "core.hooksPath", ".husky")
			},
			cloned:   []string{"."},
			covered:  []string{".git"},
			readOnly: []string{".husky"},
		}, husky: []string{".husky"}},
		{planCase: planCase{
			name:     "a .husky that core.hooksPath does not name",
			build:    func(t *testing.T, g *Git, root string) { huskyRepo(t, g, root) },
			cloned:   []string{"."},
			covered:  []string{".git"},
			readOnly: []string{".husky"},
		}, husky: []string{".husky"}},
		{planCase: planCase{
			name:    "no .husky: nothing is held",
			build:   func(t *testing.T, g *Git, root string) { newRepo(t, g, root) },
			cloned:  []string{"."},
			covered: []string{".git"},
		}},
		{planCase: planCase{
			name: "a .husky that is a regular file",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				writeFile(t, filepath.Join(root, ".husky"), "x\n")
			},
			cloned:   []string{"."},
			covered:  []string{".git"},
			readOnly: []string{".husky"},
		}, husky: []string{".husky"}},
		{planCase: planCase{
			name: "a .husky that is a link to a folder is refused",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				mkdir(t, filepath.Join(root, "real"))
				symlink(t, "real", filepath.Join(root, ".husky"))
			},
			cloned:  []string{"."},
			covered: []string{".git"},
			refuse:  "the husky directory .husky: .husky crosses a symbolic link",
		}},
		{planCase: planCase{
			name: "a .husky that is a dangling link is refused",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				symlink(t, "nowhere", filepath.Join(root, ".husky"))
			},
			cloned:  []string{"."},
			covered: []string{".git"},
			refuse:  "crosses a symbolic link",
		}},
		{planCase: planCase{
			name:     "husky in another directory: the one above _ is held",
			build:    func(t *testing.T, g *Git, root string) { newRepo(t, g, root); husky9(t, g, root, ".config/husky") },
			cloned:   []string{"."},
			covered:  []string{".git"},
			readOnly: []string{".config/husky"},
			mounts:   []string{".config"},
		}, husky: []string{".config/husky"}},
		{planCase: planCase{
			name: "a hooks directory _ at the top is refused: what it runs is at the top",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				mkdir(t, filepath.Join(root, "_"))
				gitRun(t, g, root, "config", "core.hooksPath", "_")
			},
			cloned:   []string{"."},
			covered:  []string{".git"},
			readOnly: []string{"_"},
			refuse:   "husky's hooks are at the top of the location",
		}},
		{planCase: planCase{
			name: "a nested clone with core.hooksPath ./_ is refused",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				app := filepath.Join(root, "app")
				newRepo(t, g, app)
				mkdir(t, filepath.Join(app, "_"))
				gitRun(t, g, app, "config", "core.hooksPath", "./_")
			},
			cloned:   []string{".", "app"},
			covered:  []string{".git", "app/.git"},
			readOnly: []string{"app/_"},
			mounts:   []string{"app"},
			refuse:   "husky's hooks are at the top of app",
		}},
		{planCase: planCase{
			name: "a clone whose hooks directory _ lies in the location itself is refused",
			build: func(t *testing.T, g *Git, root string) {
				app := filepath.Join(root, "app")
				newRepo(t, g, app)
				mkdir(t, filepath.Join(root, "_"))
				gitRun(t, g, app, "config", "core.hooksPath", "../_")
			},
			cloned:   []string{"app"},
			covered:  []string{"app/.git"},
			readOnly: []string{"_"},
			mounts:   []string{"app"},
			refuse:   "husky's hooks are at the top of the location",
		}},
		{planCase: planCase{
			name: "husky beside a clone: the directory above _ is held",
			build: func(t *testing.T, g *Git, root string) {
				app := filepath.Join(root, "app")
				newRepo(t, g, app)
				husky9(t, g, app, "../hooks")
			},
			cloned:   []string{"app"},
			covered:  []string{"app/.git"},
			readOnly: []string{"hooks"},
			mounts:   []string{"app"},
		}, husky: []string{"hooks"}},
		{planCase: planCase{
			name: "an include file in a hooks directory is held by it",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				writeFile(t, filepath.Join(root, "tools", "hooks", "extra.cfg"), "[core]\n\tfoo = bar\n")
				gitRun(t, g, root, "config", "core.hooksPath", "tools/hooks")
				gitRun(t, g, root, "config", "include.path", "../tools/hooks/extra.cfg")
			},
			cloned:   []string{"."},
			covered:  []string{".git"},
			readOnly: []string{"tools/hooks"},
			mounts:   []string{"tools"},
		}},
		{planCase: planCase{
			name: "a name that only begins like .husky is not held by it",
			build: func(t *testing.T, g *Git, root string) {
				huskyRepo(t, g, root)
				writeFile(t, filepath.Join(root, ".husky-extra.cfg"), "[core]\n\tfoo = bar\n")
				gitRun(t, g, root, "config", "include.path", "../.husky-extra.cfg")
			},
			cloned:   []string{"."},
			covered:  []string{".git"},
			readOnly: []string{".husky", ".husky-extra.cfg"},
		}, husky: []string{".husky"}},
		{planCase: planCase{
			name: "a repository no clone holds, inside .husky, is held by it: nothing in .husky is a writable mount",
			build: func(t *testing.T, g *Git, root string) {
				huskyRepo(t, g, root)
				newRepo(t, g, filepath.Join(root, ".husky", "a", "dep"))
			},
			cloned:   []string{"."},
			covered:  []string{".git"},
			readOnly: []string{".husky"},
		}, husky: []string{".husky"}},
		{planCase: planCase{
			name: "a clone inside .husky keeps its covered .git, and a path in that .git its own mount",
			build: func(t *testing.T, g *Git, root string) {
				huskyRepo(t, g, root)
				dep := filepath.Join(root, ".husky", "a", "dep")
				newRepo(t, g, dep)
				gitRun(t, g, dep, "config", "core.hooksPath", ".git/hooks")
			},
			cloned:   []string{".", ".husky/a/dep"},
			covered:  []string{".git", ".husky/a/dep/.git"},
			readOnly: []string{".husky", ".husky/a/dep/.git/hooks"},
		}, husky: []string{".husky"}},
		{planCase: planCase{
			name: "a linked worktree has a .husky of its own",
			build: func(t *testing.T, g *Git, root string) {
				huskyRepo(t, g, root)
				gitRun(t, g, root, "worktree", "add", "--quiet", "-b", "wt", filepath.Join(root, "wt"))
			},
			cloned:   []string{".", "wt"},
			covered:  []string{".git"},
			gitFiles: []string{"wt/.git"},
			readOnly: []string{".husky", "wt/.husky"},
			mounts:   []string{"wt"},
		}, husky: []string{".husky", "wt/.husky"}},
		{planCase: planCase{
			name: ".husky as a submodule that core.hooksPath .husky/_ names",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				addSubmodule(t, g, root, ".husky")
				mkdir(t, filepath.Join(root, ".husky", "_"))
				gitRun(t, g, root, "config", "core.hooksPath", ".husky/_")
			},
			cloned:   []string{".", ".husky"},
			covered:  []string{".git"},
			gitFiles: []string{".husky/.git"},
			readOnly: []string{".husky"},
		}, husky: []string{".husky"}},
		{planCase: planCase{
			name: "a submodule with no folder is refused, and the refusal names the command",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				addSubmodule(t, g, root, "libs/gone")
				if err := os.RemoveAll(filepath.Join(root, "libs")); err != nil {
					t.Fatal(err)
				}
			},
			cloned:  []string{"."},
			covered: []string{".git"},
			refuse:  "the submodule libs/gone does not exist: run git submodule update --init",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := rwGit(t)
			root := resolvedTemp(t)
			tc.build(t, g, root)
			plan, err := PlanRW(context.Background(), g, root, tc.cloned, tc.unclonable)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range []struct {
				name      string
				got, want []string
			}{
				{"Covered", plan.Covered, tc.covered},
				{"GitFiles", gitFilePaths(plan.GitFiles), tc.gitFiles},
				{"ReadOnly", plan.ReadOnly, tc.readOnly},
				{"MountPoints", plan.MountPoints, tc.mounts},
				{"Husky", plan.Husky, tc.husky},
			} {
				if !slices.Equal(c.got, c.want) {
					t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
				}
			}
			switch {
			case tc.refuse == "" && len(plan.Refuse) > 0:
				t.Errorf("Refuse = %q, want none", plan.Refuse)
			case tc.refuse != "" && !slices.ContainsFunc(plan.Refuse, func(r string) bool { return strings.Contains(r, tc.refuse) }):
				t.Errorf("Refuse = %q, want a reason containing %q", plan.Refuse, tc.refuse)
			}
			if _, err := os.Lstat(filepath.Join(root, ".husky")); err == nil && len(tc.husky) == 0 && tc.refuse == "" {
				t.Error("the plan made a .husky")
			}
		})
	}
}

func TestEffectiveConfigPathsNamesAboveAHooksDirectoryUnderscore(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hooks string // core.hooksPath; "TOP" is replaced by the repository's top
		want  []string
	}{
		{"husky's layout", ".husky/_", []string{".husky", ".husky/_"}},
		{"an absolute path into the tree", "TOP/.husky/_", []string{".husky", ".husky/_"}},
		{"a trailing slash", ".husky/_/", []string{".husky", ".husky/_"}},
		{"a deeper directory", "a/b/_", []string{"a/b", "a/b/_"}},
		{"_ at the top: its parent is the top", "_", []string{".", "_"}},
		{"_ beside the top: its parent is above it", "../_", []string{"..", "../_"}},
		{"a parent outside the repository", "../other/_", []string{"../other", "../other/_"}},
		{"a name that only ends in _", "tools/a_", []string{"tools/a_"}},
		{"_ above the last element", "a/_/hooks", []string{"a/_/hooks"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := rwGit(t)
			root := resolvedTemp(t)
			newRepo(t, g, root)
			gitRun(t, g, root, "config", "core.hooksPath", strings.Replace(tc.hooks, "TOP", root, 1))
			got, err := EffectiveConfigPaths(context.Background(), g, root)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("EffectiveConfigPaths = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestMakeInRWModeMountsHusky makes a place over each layout and checks the
// mounts under the location, in their order and modes, and whether Made.Notes
// says that husky's hooks still run what the place can write. The container
// refuses two mounts at one target, so a Make that succeeds has none.
func TestMakeInRWModeMountsHusky(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, g *Git, app string)
		want  []string // "path mode", in mount order, the location first as "."
		husky bool     // the place holds husky, and its notes say so
		// unpinned is a repository Make must leave no pin in, "" for none.
		unpinned string
	}{
		{
			name:  "husky 9",
			build: func(t *testing.T, g *Git, app string) { husky9(t, g, app, ".husky") },
			want:  []string{". rw", ".git rw", ".husky ro"},
			husky: true,
		},
		{
			name: "husky before 9",
			build: func(t *testing.T, g *Git, app string) {
				commit(t, g, app, ".husky/pre-commit", "#!/bin/sh\n")
				gitRun(t, g, app, "config", "core.hooksPath", ".husky")
			},
			want:  []string{". rw", ".git rw", ".husky ro"},
			husky: true,
		},
		{
			name: "a .husky file",
			build: func(t *testing.T, g *Git, app string) {
				writeFile(t, filepath.Join(app, ".husky"), "x\n")
			},
			want:  []string{". rw", ".git rw", ".husky ro"},
			husky: true,
		},
		{
			name:  "no husky",
			build: func(t *testing.T, g *Git, app string) {},
			want:  []string{". rw", ".git rw"},
		},
		{
			name: "an include file in a hooks directory",
			build: func(t *testing.T, g *Git, app string) {
				writeFile(t, filepath.Join(app, "hooks", "extra.cfg"), "[core]\n\tfoo = bar\n")
				gitRun(t, g, app, "config", "core.hooksPath", "hooks")
				gitRun(t, g, app, "config", "include.path", "../hooks/extra.cfg")
			},
			want: []string{". rw", ".git rw", "hooks ro"},
		},
		{
			name: "core.hooksPath in the covered .git",
			build: func(t *testing.T, g *Git, app string) {
				gitRun(t, g, app, "config", "core.hooksPath", ".git/hooks")
			},
			want: []string{". rw", ".git rw", ".git/hooks ro"},
		},
		{
			name: "a clone inside .husky",
			build: func(t *testing.T, g *Git, app string) {
				commit(t, g, app, ".husky/pre-commit", "#!/bin/sh\n")
				newRepo(t, g, filepath.Join(app, ".husky", "dep"))
			},
			want:  []string{". rw", ".git rw", ".husky ro", ".husky/dep/.git rw"},
			husky: true,
		},
		{
			name: "a repository rw does not clone is held whole",
			build: func(t *testing.T, g *Git, app string) {
				commit(t, g, app, ".gitignore", "vendor/\n")
				dep := filepath.Join(app, "vendor", "x")
				newUnborn(t, g, dep)
				writeFile(t, filepath.Join(dep, ".husky", "pre-commit"), "exit 0\n")
			},
			want: []string{". rw", ".git rw", "vendor rw", "vendor/x ro"},
		},
		{
			name: "a clone's shallow submodule is held whole, with a generated .git file and no pin",
			build: func(t *testing.T, g *Git, app string) {
				commit(t, g, app, ".gitignore", "third/\n")
				shallowSubmodule(t, g, filepath.Join(app, "third", "lib"))
			},
			want: []string{
				". rw", ".git rw", "third rw", "third/lib rw", "third/lib/.git rw",
				"third/lib/sub ro", "third/lib/sub/.git ro",
			},
			unpinned: "third/lib/sub",
		},
		{
			name: "a submodule inside .husky",
			build: func(t *testing.T, g *Git, app string) {
				commit(t, g, app, ".husky/pre-commit", "#!/bin/sh\n")
				addSubmodule(t, g, app, ".husky/shared")
				gitRun(t, g, app, "commit", "-q", "-m", "add the submodule")
			},
			want:  []string{". rw", ".git rw", ".husky ro", ".husky/shared/.git ro"},
			husky: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := testGit(t)
			root := resolvedTemp(t)
			app := filepath.Join(root, "app")
			newRepo(t, g, app)
			tc.build(t, g, app)
			d := newFakeDocker()
			m := makerIn(t, g, root, d)
			req := makeRequest(app)
			req.Mode = agentworkspace.ModeRW
			made, err := m.Make(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(made.Notes, rwHuskyNote); got != tc.husky {
				t.Errorf("the husky note is said = %v, want %v (notes %q)", got, tc.husky, made.Notes)
			}
			if tc.unpinned != "" {
				if pins := gitRun(t, g, filepath.Join(app, filepath.FromSlash(tc.unpinned)), "for-each-ref", "refs/workspace-pin/"); pins != "" {
					t.Errorf("Make left pins in %s, which no return removes: %s", tc.unpinned, pins)
				}
			}
			run := requireCalls(t, d, "run -d --init", true)[0]
			var got []string
			for _, mo := range rwMounts(run) {
				if strings.HasPrefix(mo.dst, ObjectsMount+"/") {
					continue
				}
				rel, err := filepath.Rel(app, mo.dst)
				if err != nil {
					t.Fatal(err)
				}
				mode := " rw"
				if mo.ro {
					mode = " ro"
				}
				got = append(got, rel+mode)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("mounts = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRWKataCheckWithHusky: a .husky folder is a folder over a folder, which
// kata keeps; a .husky file is a file over a file in a writable directory; an
// include file a hooks directory holds is not mounted, so it is not refused.
func TestRWKataCheckWithHusky(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, g *Git, root string)
		want  string // the path the refusal names, "" when none
	}{
		{name: "husky 9", build: func(t *testing.T, g *Git, root string) { husky9(t, g, root, ".husky") }},
		{
			name:  "a .husky file",
			build: func(t *testing.T, g *Git, root string) { writeFile(t, filepath.Join(root, ".husky"), "x\n") },
			want:  ".husky",
		},
		{
			name: "an include file in a hooks directory",
			build: func(t *testing.T, g *Git, root string) {
				writeFile(t, filepath.Join(root, "hooks", "extra.cfg"), "[core]\n\tfoo = bar\n")
				gitRun(t, g, root, "config", "core.hooksPath", "hooks")
				gitRun(t, g, root, "config", "include.path", "../hooks/extra.cfg")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := rwGit(t)
			root := resolvedTemp(t)
			newRepo(t, g, root)
			tc.build(t, g, root)
			plan, err := PlanRW(context.Background(), g, root, []string{"."}, nil)
			if err != nil {
				t.Fatal(err)
			}
			err = rwKataCheck(root, plan, nil, agentworkspace.RuntimeKata)
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("rwKataCheck = %v, want none", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), filepath.Join(root, tc.want))):
				t.Errorf("rwKataCheck = %v, want the refusal naming %s", err, tc.want)
			}
		})
	}
}
