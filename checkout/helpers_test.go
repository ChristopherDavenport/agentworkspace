package checkout

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testGit is the host's git runner, skipping the test when git is not on
// PATH.
func testGit(t *testing.T) *Git {
	t.Helper()
	g, err := NewGit()
	if err != nil {
		t.Skipf("git is not available: %v", err)
	}
	return g
}

// gitRun runs git in dir and fails the test on an error. It returns the
// output, trimmed.
func gitRun(t *testing.T, g *Git, dir string, args ...string) string {
	t.Helper()
	out, err := g.Run(context.Background(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// newRepo makes dir a repository on main with one commit, of README.
func newRepo(t *testing.T, g *Git, dir string) {
	t.Helper()
	mkdir(t, dir)
	gitRun(t, g, dir, "init", "--quiet", "-b", "main")
	gitRun(t, g, dir, "config", "user.name", "Test")
	gitRun(t, g, dir, "config", "user.email", "test@example.com")
	gitRun(t, g, dir, "config", "commit.gpgsign", "false")
	commit(t, g, dir, "README", "x")
}

// newUnborn makes dir a repository with no commit.
func newUnborn(t *testing.T, g *Git, dir string) {
	t.Helper()
	mkdir(t, dir)
	gitRun(t, g, dir, "init", "--quiet", "-b", "main")
	gitRun(t, g, dir, "config", "user.name", "Test")
	gitRun(t, g, dir, "config", "user.email", "test@example.com")
}

// commit writes file under dir with content and commits it alone. It names an
// identity itself, as a submodule's clone has none of its own and a CI runner no
// global one.
func commit(t *testing.T, g *Git, dir, file, content string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, file), content)
	gitRun(t, g, dir, "add", "--", file)
	gitRun(t, g, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false",
		"commit", "--quiet", "-m", "add "+file)
}

// upstream makes a repository under a new temporary directory with two
// commits, and returns its path. A clone of it can be shallow.
func upstream(t *testing.T, g *Git) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "upstream")
	newRepo(t, g, dir)
	commit(t, g, dir, "more", "y")
	return dir
}

// writeFile writes content to path, making its directory first.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	mkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// mkdir makes dir and its parents.
func mkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

// symlink makes link point at target.
func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}
