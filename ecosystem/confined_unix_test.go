//go:build unix

package ecosystem_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// goPin is the Go toolchain pin, read from go.mod.
var goPin = ecosystem.Pin{File: "go.mod", Match: `(?m)^toolchain\s+go(\S+)`}

// within runs f and fails the test if it has not returned in a few seconds: a
// read that waits on a FIFO is a hang, not an error.
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not return: it waited on a FIFO", what)
	}
}

// TestAFIFOInTheProjectNeverBlocks holds the project reads to the rule that
// nothing blocks on a FIFO: a go.mod that is a FIFO is refused by Lstat and never
// opened, so Pin.Want and Detect answer at once.
func TestAFIFOInTheProjectNeverBlocks(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "go.mod"), 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })

	var wantErr error
	within(t, "Pin.Want", func() {
		_, _, wantErr = goPin.Want(root)
	})
	if wantErr == nil {
		t.Error("Pin.Want read a FIFO; want an error")
	}

	var detected []string
	within(t, "Detect", func() {
		for _, e := range ecosystem.Detect(root) {
			detected = append(detected, e.Name())
		}
	})
	if len(detected) != 0 {
		t.Errorf("Detect counted a FIFO as the project's language: %v", detected)
	}
}

// TestAProjectFileOutsideTheRootIsRefused holds the project reads to the root: a
// go.mod that links out of the project, and a file reached through a directory
// that links out, are refused, and do not count as the project's language.
func TestAProjectFileOutsideTheRootIsRefused(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "go.mod"), []byte("toolchain go1.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(outside, "go.mod"), filepath.Join(dir, "go.mod")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })

	if _, _, err := goPin.Want(root); err == nil {
		t.Error("Pin.Want followed a link out of the project")
	}
	if _, _, err := (ecosystem.Pin{File: "linked/go.mod", Match: `(?m)^toolchain\s+go(\S+)`}).Want(root); err == nil {
		t.Error("Pin.Want followed a directory link out of the project")
	}
	if got := ecosystem.Detect(root); len(got) != 0 {
		t.Errorf("Detect counted a link as the project's language: %v", got)
	}
}
