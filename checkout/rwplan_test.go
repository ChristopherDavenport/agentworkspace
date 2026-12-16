package checkout

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// rwGit is the host's git runner with the person's configuration kept out:
// HOME and XDG_CONFIG_HOME are empty directories, no system configuration is
// read, and the global configuration is HOME/.gitconfig, which a test writes
// when it needs one.
func rwGit(t *testing.T) *Git {
	t.Helper()
	g := isolatedGit(t)
	g.Env = setEnv(g.Env, "GIT_CONFIG_NOSYSTEM=1")
	g.Env = setEnv(g.Env, "GIT_CONFIG_GLOBAL="+filepath.Join(os.Getenv("HOME"), ".gitconfig"))
	return g
}

// appendFile appends text to path, which must exist.
func appendFile(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

// gitListing is the entries as "path kind" lines, the form the tests compare.
func gitListing(es []GitEntry) []string {
	var out []string
	for _, e := range es {
		out = append(out, e.Path+" "+string(e.Kind))
	}
	return out
}

// chainRel is c1/.../cn, the directory a repository n components below the
// root lies in, slash-separated.
func chainRel(n int) string {
	var parts []string
	for i := 1; i <= n; i++ {
		parts = append(parts, fmt.Sprintf("c%d", i))
	}
	return strings.Join(parts, "/")
}

func TestFindGitDirs(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, g *Git, root string)
		want  []string // "path kind", sorted by path
	}{
		{
			name:  "a repository at the top",
			build: func(t *testing.T, g *Git, root string) { newRepo(t, g, root) },
			want:  []string{".git dotgit-dir"},
		},
		{
			name: "a repository deep in an ignored folder, and one twelve folders down: no depth limit",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				commit(t, g, root, ".gitignore", "node_modules/\n")
				newRepo(t, g, filepath.Join(root, "node_modules", "pkg", "dep"))
				newRepo(t, g, filepath.Join(root, filepath.FromSlash(chainRel(12))))
			},
			want: []string{
				".git dotgit-dir",
				chainRel(12) + "/.git dotgit-dir",
				"node_modules/pkg/dep/.git dotgit-dir",
			},
		},
		{
			name: "a linked worktree is a .git file",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				gitRun(t, g, root, "worktree", "add", "--quiet", "-b", "wt", filepath.Join(root, "wt"))
			},
			want: []string{".git dotgit-dir", "wt/.git dotgit-file"},
		},
		{
			name: "a checked-out submodule is a .git file",
			build: func(t *testing.T, g *Git, root string) {
				sub := upstream(t, g)
				newRepo(t, g, root)
				gitRun(t, g, root, "-c", "protocol.file.allow=always", "submodule", "add", "--quiet", sub, "sub")
			},
			want: []string{".git dotgit-dir", "sub/.git dotgit-file"},
		},
		{
			name: "a .git symlink is listed as one",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				other := filepath.Join(t.TempDir(), "other")
				newRepo(t, g, other)
				mkdir(t, filepath.Join(root, "linked"))
				symlink(t, filepath.Join(other, ".git"), filepath.Join(root, "linked", ".git"))
			},
			want: []string{".git dotgit-dir", "linked/.git dotgit-symlink"},
		},
		{
			name: "a symlinked folder holding a repository is not entered",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				outside := filepath.Join(t.TempDir(), "outside")
				newRepo(t, g, outside)
				symlink(t, outside, filepath.Join(root, "link"))
			},
			want: []string{".git dotgit-dir"},
		},
		{
			name: "bare directories by git's rule, a plain folder with HEAD alone is not one",
			build: func(t *testing.T, g *Git, root string) {
				mkdir(t, filepath.Join(root, "tools"))
				gitRun(t, g, root, "init", "--quiet", "--bare", "tools/bare.git")
				writeFile(t, filepath.Join(root, "x", "HEAD"), "ref: refs/heads/main\n")
				writeFile(t, filepath.Join(root, "x", "commondir"), "../..\n")
				writeFile(t, filepath.Join(root, "y", "HEAD"), "ref: refs/heads/main\n")
				mkdir(t, filepath.Join(root, "y", "objects"))
				mkdir(t, filepath.Join(root, "y", "refs"))
				writeFile(t, filepath.Join(root, "z", "HEAD"), "ref: refs/heads/main\n")
			},
			want: []string{"tools/bare.git bare-dir", "x bare-dir", "y bare-dir"},
		},
		{
			name: "a .git of another type is listed, and nothing opens it",
			build: func(t *testing.T, g *Git, root string) {
				mkdir(t, filepath.Join(root, "pipe"))
				if err := syscall.Mkfifo(filepath.Join(root, "pipe", ".git"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"pipe/.git dotgit-other"},
		},
		{
			name:  "a folder with no git entry",
			build: func(t *testing.T, g *Git, root string) { writeFile(t, filepath.Join(root, "a", "b.txt"), "x") },
			want:  nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := rwGit(t)
			root := resolvedTemp(t)
			tc.build(t, g, root)
			got, err := FindGitDirs(root)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(gitListing(got), tc.want) {
				t.Errorf("FindGitDirs = %q, want %q", gitListing(got), tc.want)
			}
		})
	}
}

func TestFindGitDirsStopsAtTheBound(t *testing.T) {
	root := resolvedTemp(t)
	for i := 0; i < 10; i++ {
		writeFile(t, filepath.Join(root, fmt.Sprintf("f%d", i)), "x")
	}
	if _, err := findGitDirs(root, 10); err != nil {
		t.Fatalf("10 entries under a bound of 10: %v", err)
	}
	_, err := findGitDirs(root, 9)
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("10 entries under a bound of 9: error %v, want one saying the tree is too large", err)
	}
}

func TestEffectiveConfigPaths(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, g *Git, root string)
		want  []string // relative to the repository, sorted
	}{
		{
			name:  "no configuration names a path",
			build: func(t *testing.T, g *Git, root string) { newRepo(t, g, root) },
		},
		{
			name: "a local core.hooksPath",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				gitRun(t, g, root, "config", "core.hooksPath", ".husky")
			},
			want: []string{".husky"},
		},
		{
			name: "a global relative core.hooksPath resolves from the top of each repository",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				writeFile(t, filepath.Join(os.Getenv("HOME"), ".gitconfig"), "[core]\n\thooksPath = .githooks\n")
			},
			want: []string{".githooks"},
		},
		{
			name: "an include.path resolves from the file that names it",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				gitRun(t, g, root, "config", "include.path", "../extra.cfg")
				writeFile(t, filepath.Join(root, "extra.cfg"), "[core]\n\tfoo = bar\n")
			},
			want: []string{"extra.cfg"},
		},
		{
			name: "an includeIf whose condition holds here",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				appendFile(t, filepath.Join(root, ".git", "config"),
					"[includeIf \"gitdir:"+root+"/.git\"]\n\tpath = ../cond.cfg\n")
				writeFile(t, filepath.Join(root, "cond.cfg"), "[core]\n\tpager = cat\n")
			},
			want: []string{"cond.cfg"},
		},
		{
			name: "a default hook that is a symbolic link into the tree",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				writeFile(t, filepath.Join(root, "scripts", "check.sh"), "#!/bin/sh\n")
				symlink(t, "../../scripts/check.sh", filepath.Join(root, ".git", "hooks", "pre-commit"))
			},
			want: []string{"scripts/check.sh"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := rwGit(t)
			root := resolvedTemp(t)
			tc.build(t, g, root)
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

// planCase is one PlanRW case: the tree it builds, the clones and the
// repositories not cloned it is given, and what the plan must hold. refuse is "" when the plan must refuse nothing;
// otherwise one reason must contain it.
type planCase struct {
	name       string
	build      func(t *testing.T, g *Git, root string)
	cloned     []string
	unclonable []string
	covered    []string
	gitFiles   []string
	readOnly   []string
	mounts     []string
	refuse     string
}

// allowFile is the -c option that lets a submodule be added from a local path.
var allowFile = []string{"-c", "protocol.file.allow=always"}

func TestPlanRW(t *testing.T) {
	for _, tc := range []planCase{
		{
			name: "a dependency repository deep in node_modules is read-only, and its folders are mount points",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				commit(t, g, root, ".gitignore", "node_modules/\n")
				newRepo(t, g, filepath.Join(root, "node_modules", "a", "b", "dep"))
			},
			cloned:   []string{"."},
			covered:  []string{".git"},
			readOnly: []string{"node_modules/a/b/dep/.git"},
			mounts:   []string{"node_modules", "node_modules/a", "node_modules/a/b", "node_modules/a/b/dep"},
		},
		{
			name: "a bare repository in a subfolder is read-only",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				mkdir(t, filepath.Join(root, "tools"))
				gitRun(t, g, root, "init", "--quiet", "--bare", "tools/bare.git")
			},
			cloned:   []string{"."},
			covered:  []string{".git"},
			readOnly: []string{"tools/bare.git"},
			mounts:   []string{"tools"},
		},
		{
			name: "a linked worktree's .git file is a generated file's place, inside the clone",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				gitRun(t, g, root, "worktree", "add", "--quiet", "-b", "wt", filepath.Join(root, "wt"))
			},
			cloned:   []string{"."},
			covered:  []string{".git"},
			gitFiles: []string{"wt/.git"},
			mounts:   []string{"wt"},
		},
		{
			name: "a checked-out submodule is a .git file; one not checked out is an empty folder, read-only",
			build: func(t *testing.T, g *Git, root string) {
				sub := upstream(t, g)
				gone := upstream(t, g)
				newRepo(t, g, root)
				gitRun(t, g, root, append(allowFile, "submodule", "add", "--quiet", sub, "sub")...)
				gitRun(t, g, root, append(allowFile, "submodule", "add", "--quiet", gone, "gone")...)
				if err := os.RemoveAll(filepath.Join(root, "gone")); err != nil {
					t.Fatal(err)
				}
				mkdir(t, filepath.Join(root, "gone"))
			},
			cloned:   []string{".", "sub"},
			covered:  []string{".git"},
			gitFiles: []string{"sub/.git"},
			readOnly: []string{"gone"},
			mounts:   []string{"sub"},
		},
		{
			name: "a symbolic link named .git is refused",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				other := filepath.Join(t.TempDir(), "other")
				newRepo(t, g, other)
				mkdir(t, filepath.Join(root, "linked"))
				symlink(t, filepath.Join(other, ".git"), filepath.Join(root, "linked", ".git"))
			},
			cloned:  []string{"."},
			covered: []string{".git"},
			refuse:  "symbolic link",
		},
		{
			name: "a core.hooksPath naming an existing folder is read-only",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				gitRun(t, g, root, "config", "core.hooksPath", ".husky")
				writeFile(t, filepath.Join(root, ".husky", "pre-commit"), "exit 0\n")
			},
			cloned:   []string{"."},
			covered:  []string{".git"},
			readOnly: []string{".husky"},
			mounts:   nil,
		},
		{
			name: "a core.hooksPath naming a missing folder is refused",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				gitRun(t, g, root, "config", "core.hooksPath", ".husky")
			},
			cloned:  []string{"."},
			covered: []string{".git"},
			refuse:  "does not exist yet",
		},
		{
			name: "a core.hooksPath naming a symbolic link is refused",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				mkdir(t, filepath.Join(root, "real"))
				symlink(t, "real", filepath.Join(root, ".husky"))
				gitRun(t, g, root, "config", "core.hooksPath", ".husky")
			},
			cloned:  []string{"."},
			covered: []string{".git"},
			refuse:  "crosses a symbolic link",
		},
		{
			name: "an include.path into the tree is read-only",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				gitRun(t, g, root, "config", "include.path", "../extra.cfg")
				writeFile(t, filepath.Join(root, "extra.cfg"), "[core]\n\tfoo = bar\n")
			},
			cloned:   []string{"."},
			covered:  []string{".git"},
			readOnly: []string{"extra.cfg"},
		},
		{
			name: "a hooksPath outside the root is ignored",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				outside := filepath.Join(t.TempDir(), "hooks")
				mkdir(t, outside)
				gitRun(t, g, root, "config", "core.hooksPath", outside)
			},
			cloned:  []string{"."},
			covered: []string{".git"},
		},
		{
			name: "a .git file over 4 KiB is refused",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				writeFile(t, filepath.Join(root, "sub", ".git"), strings.Repeat("x", 5000))
			},
			cloned:  []string{"."},
			covered: []string{".git"},
			refuse:  "over 4096",
		},
		{
			name: "a cloned repository with no .git entry is refused",
			build: func(t *testing.T, g *Git, root string) {
				writeFile(t, filepath.Join(root, "x.txt"), "x")
			},
			cloned: []string{"."},
			refuse: "has no .git entry",
		},
		{
			name: "a git directory the configuration names inside a covered one is read-only as well",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				gitRun(t, g, root, "config", "core.hooksPath", ".git/hooks")
			},
			cloned:   []string{"."},
			covered:  []string{".git"},
			readOnly: []string{".git/hooks"},
			// .git is covered, a mount already: a second one at it is refused
			// by the container.
			mounts: nil,
		},
		{
			name: "an unborn repository, which rw does not clone, is held whole, with no mount point in it",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				commit(t, g, root, ".gitignore", "vendor/\n")
				dep := filepath.Join(root, "vendor", "x")
				newUnborn(t, g, dep)
				writeFile(t, filepath.Join(dep, ".husky", "pre-commit"), "exit 0\n")
			},
			cloned:     []string{"."},
			unclonable: []string{"vendor/x"},
			covered:    []string{".git"},
			readOnly:   []string{"vendor/x"},
			mounts:     []string{"vendor"},
		},
		{
			name: "a submodule rw does not clone is held whole, with a generated .git file over its own",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				addSubmodule(t, g, root, "sub")
			},
			cloned:     []string{"."},
			unclonable: []string{"sub"},
			covered:    []string{".git"},
			gitFiles:   []string{"sub/.git"},
			readOnly:   []string{"sub"},
		},
		{
			name: "a linked worktree rw does not clone is held whole, with no generated file",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				gitRun(t, g, root, "worktree", "add", "--quiet", "-b", "wt", filepath.Join(root, "wt"))
			},
			cloned:     []string{"."},
			unclonable: []string{"wt"},
			covered:    []string{".git"},
			readOnly:   []string{"wt"},
		},
		{
			name: "a cloned repository inside one rw does not clone is refused",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				dep := filepath.Join(root, "vendor", "x")
				newRepo(t, g, dep)
				newRepo(t, g, filepath.Join(dep, "inner"))
			},
			cloned:     []string{".", "vendor/x/inner"},
			unclonable: []string{"vendor/x"},
			covered:    []string{".git", "vendor/x/inner/.git"},
			readOnly:   []string{"vendor/x"},
			mounts:     []string{"vendor"},
			refuse:     "the repository vendor/x/inner lies in vendor/x",
		},
		{
			name:       "the location's own repository not cloned is refused",
			build:      func(t *testing.T, g *Git, root string) { newRepo(t, g, root) },
			unclonable: []string{"."},
			readOnly:   []string{".git"},
			refuse:     "the repository at the location",
		},
		{
			name: "a default hook that links into the tree is read-only",
			build: func(t *testing.T, g *Git, root string) {
				newRepo(t, g, root)
				writeFile(t, filepath.Join(root, "scripts", "check.sh"), "#!/bin/sh\n")
				symlink(t, "../../scripts/check.sh", filepath.Join(root, ".git", "hooks", "pre-commit"))
			},
			cloned:   []string{"."},
			covered:  []string{".git"},
			readOnly: []string{"scripts/check.sh"},
			mounts:   []string{"scripts"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := rwGit(t)
			root := resolvedTemp(t)
			tc.build(t, g, root)
			plan, err := PlanRW(context.Background(), g, root, tc.cloned, tc.unclonable)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(plan.Covered, tc.covered) {
				t.Errorf("Covered = %q, want %q", plan.Covered, tc.covered)
			}
			if got := gitFilePaths(plan.GitFiles); !slices.Equal(got, tc.gitFiles) {
				t.Errorf("GitFiles = %q, want %q", got, tc.gitFiles)
			}
			if !slices.Equal(plan.ReadOnly, tc.readOnly) {
				t.Errorf("ReadOnly = %q, want %q", plan.ReadOnly, tc.readOnly)
			}
			if !slices.Equal(plan.MountPoints, tc.mounts) {
				t.Errorf("MountPoints = %q, want %q", plan.MountPoints, tc.mounts)
			}
			switch {
			case tc.refuse == "" && len(plan.Refuse) > 0:
				t.Errorf("Refuse = %q, want none", plan.Refuse)
			case tc.refuse != "" && !slices.ContainsFunc(plan.Refuse, func(r string) bool { return strings.Contains(r, tc.refuse) }):
				t.Errorf("Refuse = %q, want a reason containing %q", plan.Refuse, tc.refuse)
			}
		})
	}
}

func TestCheckIdentity(t *testing.T) {
	g := rwGit(t)
	ctx := context.Background()
	root := resolvedTemp(t)
	newRepo(t, g, root)
	newRepo(t, g, filepath.Join(root, "sub"))
	gitRun(t, g, root, "worktree", "add", "--quiet", "-b", "wt", filepath.Join(root, "wt"))
	plan, err := PlanRW(ctx, g, root, []string{".", "sub", "wt"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Refuse) > 0 {
		t.Fatalf("Refuse = %q, want none", plan.Refuse)
	}
	if err := CheckIdentity(root, plan.Identity); err != nil {
		t.Fatalf("CheckIdentity on the tree the plan saw: %v", err)
	}

	// mv sub sub2 && git init sub: the box's rename, which the identity catches.
	if err := os.Rename(filepath.Join(root, "sub"), filepath.Join(root, "sub2")); err != nil {
		t.Fatal(err)
	}
	newRepo(t, g, filepath.Join(root, "sub"))
	err = CheckIdentity(root, plan.Identity)
	if err == nil || !strings.Contains(err.Error(), "sub/.git") {
		t.Fatalf("CheckIdentity after mv sub sub2 && git init sub: %v, want an error naming sub/.git", err)
	}

	// A linked worktree's .git file that now names another directory.
	writeFile(t, filepath.Join(root, "wt", ".git"), "gitdir: /elsewhere\n")
	err = CheckIdentity(root, plan.Identity)
	if err == nil || !strings.Contains(err.Error(), "wt/.git") {
		t.Fatalf("CheckIdentity after wt/.git changed: %v, want an error naming wt/.git", err)
	}
}
