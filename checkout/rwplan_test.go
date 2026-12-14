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
