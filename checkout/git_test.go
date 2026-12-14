package checkout

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// envValues are the entries of env named name, without the name.
func envValues(env []string, name string) []string {
	var out []string
	for _, kv := range env {
		if n, v, ok := strings.Cut(kv, "="); ok && n == name {
			out = append(out, v)
		}
	}
	return out
}

func TestNewGitDropsInheritedGitVariables(t *testing.T) {
	testGit(t)
	t.Setenv("GIT_DIR", "/nonexistent")
	t.Setenv("GIT_SSH_COMMAND", "evil")
	g, err := NewGit()
	if err != nil {
		t.Fatal(err)
	}
	if got := envValues(g.Env, "GIT_DIR"); len(got) != 0 {
		t.Errorf("GIT_DIR = %q, want it dropped", got)
	}
	if got := envValues(g.Env, "GIT_SSH_COMMAND"); len(got) != 0 {
		t.Errorf("GIT_SSH_COMMAND = %q, want it dropped", got)
	}
	// Every GIT_ entry left is one NewGit sets itself.
	set := map[string]bool{}
	for _, kv := range hostEnv {
		name, _, _ := strings.Cut(kv, "=")
		set[name] = true
	}
	for _, kv := range g.Env {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "GIT_") && !set[name] {
			t.Errorf("%s is inherited and kept", name)
		}
	}
}

func TestNewGitSetsItsVariablesOnce(t *testing.T) {
	testGit(t)
	t.Setenv("LC_ALL", "en_US.UTF-8")
	t.Setenv("GIT_PAGER", "less")
	g, err := NewGit()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_ASKPASS":         "/bin/false",
		"GIT_PAGER":           "cat",
		"LC_ALL":              "C",
		"GIT_OPTIONAL_LOCKS":  "0",
	}
	for name, value := range want {
		if got := envValues(g.Env, name); len(got) != 1 || got[0] != value {
			t.Errorf("%s = %q, want exactly %q", name, got, value)
		}
	}
}

func TestNewGitKeepsHomeAndXDGConfig(t *testing.T) {
	testGit(t)
	t.Setenv("HOME", "/tmp/checkout-home")
	t.Setenv("XDG_CONFIG_HOME", "/tmp/checkout-xdg")
	g, err := NewGit()
	if err != nil {
		t.Fatal(err)
	}
	if got := envValues(g.Env, "HOME"); len(got) != 1 || got[0] != "/tmp/checkout-home" {
		t.Errorf("HOME = %q, want it kept", got)
	}
	if got := envValues(g.Env, "XDG_CONFIG_HOME"); len(got) != 1 || got[0] != "/tmp/checkout-xdg" {
		t.Errorf("XDG_CONFIG_HOME = %q, want it kept", got)
	}
}

// TestRunDoesNotRunHooks checks the runner's hooks off: a pre-commit hook
// that writes a marker runs under plain git and does not run under Run.
func TestRunDoesNotRunHooks(t *testing.T) {
	g := testGit(t)
	dir := t.TempDir()
	repo := filepath.Join(dir, "r")
	newRepo(t, g, repo)
	marker := filepath.Join(dir, "marker")
	hook := "#!/bin/sh\necho ran > '" + marker + "'\n"
	writeFile(t, filepath.Join(repo, ".git", "hooks", "pre-commit"), hook)
	if err := os.Chmod(filepath.Join(repo, ".git", "hooks", "pre-commit"), 0o755); err != nil {
		t.Fatal(err)
	}

	// The check has teeth: plain git runs the hook.
	plain := exec.Command("git", "-C", repo, "commit", "--quiet", "--allow-empty", "-m", "plain")
	if out, err := plain.CombinedOutput(); err != nil {
		t.Fatalf("plain commit: %v\n%s", err, out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("plain git did not run the hook: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	if _, err := g.Run(context.Background(), repo, "commit", "--allow-empty", "-m", "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the hook ran under Run: %v", err)
	}
}

func TestRunForcesFsmonitorOff(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "r")
	newRepo(t, g, repo)
	if got := gitRun(t, g, repo, "config", "--get", "core.fsmonitor"); got != "false" {
		t.Errorf("core.fsmonitor = %q, want false", got)
	}
}

func TestRunRunsWithStdin(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "r")
	newRepo(t, g, repo)
	out, err := g.RunInput(context.Background(), repo, strings.NewReader("x"), "hash-object", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); len(got) != 40 {
		t.Errorf("hash-object --stdin = %q, want a 40-digit object id", got)
	}
}

// TestRunErrorWrapsTheExitStatus checks that a failing call's error reaches
// its *exec.ExitError, so errors.As gives the exit status: git's answer "no"
// is status 1, and gitMissing reads it that way.
func TestRunErrorWrapsTheExitStatus(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "r")
	newRepo(t, g, repo)
	_, err := g.Run(context.Background(), repo, "rev-parse", "-q", "--verify", "refs/heads/no-such-branch")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("error %v does not wrap an *exec.ExitError with status 1", err)
	}
	if !gitMissing(err) {
		t.Errorf("gitMissing(%v) = false, want true", err)
	}
}

// TestRunBoundsTheWaitForAKilledCommand checks that a command whose child keeps
// its output pipe open cannot hang the call: once the context ends, the call
// returns after waitDelay, not when the child exits (here, after 20 seconds).
func TestRunBoundsTheWaitForAKilledCommand(t *testing.T) {
	g := testGit(t)
	script := filepath.Join(t.TempDir(), "git")
	writeFile(t, script, "#!/bin/sh\nsleep 20 &\nsleep 20\n")
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	stuck := &Git{Path: script, Env: g.Env}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := stuck.Run(ctx, t.TempDir(), "status"); err == nil {
		t.Fatal("a command past its context did not fail")
	}
	if elapsed := time.Since(start); elapsed > 12*time.Second {
		t.Errorf("Run returned after %v; want it bounded by waitDelay, not the child's 20 seconds", elapsed)
	}
}

// TestCleanTextKeepsTabs checks that the cleaned standard error keeps its tabs
// and newlines, and drops other control bytes and terminal escapes.
func TestCleanTextKeepsTabs(t *testing.T) {
	if got, want := cleanText("a\tb\x01c\nd\x1b[31me\x1b[0m\x07f"), "a\tbc\ndef"; got != want {
		t.Errorf("cleanText = %q, want %q", got, want)
	}
}

func TestRunFailureNamesTheSubcommand(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "r")
	newRepo(t, g, repo)
	_, err := g.Run(context.Background(), repo, "-c", "user.name=x", "no-such-subcommand")
	if err == nil {
		t.Fatal("an unknown subcommand did not fail")
	}
	if !strings.HasPrefix(err.Error(), "git no-such-subcommand: ") {
		t.Errorf("error = %q, want it to name the subcommand first", err)
	}
}
