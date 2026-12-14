//go:build unix

package fetch

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestPrepareRefusesAFIFOSwappedInWithoutBlocking tests that a file the walk saw
// as regular, swapped for a FIFO before the copy, is refused, and that the
// preparation does not block on the FIFO (prepareWithin fails the test if it
// does).
func TestPrepareRefusesAFIFOSwappedInWithoutBlocking(t *testing.T) {
	dir, root := swapProject(t)
	copyHook = func(rel string) {
		if rel == "go.sum" {
			if err := os.Remove(filepath.Join(dir, rel)); err != nil {
				t.Error(err)
			}
			if err := syscall.Mkfifo(filepath.Join(dir, rel), 0o600); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { copyHook = nil })
	p, err := prepareWithin(t, root, swapRequest(), Options{}, mkWorkDir(t))
	if err == nil {
		t.Fatalf("Prepare accepted a FIFO swapped in after the walk: %+v", p)
	}
}
