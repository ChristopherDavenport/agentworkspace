//go:build unix

package ecosystem_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// TestResolveCacheDirTimeoutKillsTheProcessGroup holds a command that left a
// background child running to the rule: at the timeout the whole process group is
// killed, so the child is gone once the resolver returns.
func TestResolveCacheDirTimeoutKillsTheProcessGroup(t *testing.T) {
	skipWithoutShell(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	body := "sleep 30 &\necho $! > '" + pidFile + "'\nsleep 30"
	prog := script(t, filepath.Join(dir, "bin"), "slow", body)

	_, err := ecosystem.ResolveCacheDir(context.Background(), cacheWith(ecosystem.CacheDir{Command: []string{prog}}), ecosystem.ResolveOptions{Path: "/usr/bin:/bin", Timeout: 2 * time.Second})
	if !errors.Is(err, ecosystem.ErrCacheCommand) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want ErrCacheCommand and the deadline", err)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("the script wrote no pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("pid file %q: %v", b, err)
	}
	// The child is reparented and reaped by init once killed, which may take a
	// moment after the resolver returns, so the check waits a bounded time.
	deadline := time.Now().Add(3 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("background child %d of the timed-out command is still running", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
