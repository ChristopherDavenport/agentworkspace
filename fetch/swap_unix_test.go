//go:build unix

package fetch

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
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

// TestPrepareRefusesADirectorySwappedForAFIFOWithoutBlocking tests that a
// directory the walk entered, swapped for a FIFO between the walk's steps, is
// refused by name, and that the walk does not block on the FIFO.
func TestPrepareRefusesADirectorySwappedForAFIFOWithoutBlocking(t *testing.T) {
	dir, root := swapProject(t)
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	copyHook = func(rel string) {
		if rel == "sub" {
			if err := os.Remove(filepath.Join(dir, rel)); err != nil {
				t.Error(err)
			}
			if err := syscall.Mkfifo(filepath.Join(dir, rel), 0o600); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { copyHook = nil })
	_, err := prepareWithin(t, root, swapRequest(), Options{}, mkWorkDir(t))
	if err == nil {
		t.Fatal("Prepare walked into a FIFO that replaced a directory")
	}
	if !strings.Contains(err.Error(), "sub") {
		t.Errorf("error %q does not name sub", err)
	}
}

// TestBringBackRefusesAFIFOInTheInputWithoutBlocking tests that a FIFO left in
// the input where the fetch made a directory is an error of the bring-back, and
// that the bring-back does not block on it and writes nothing to the project.
func TestBringBackRefusesAFIFOInTheInputWithoutBlocking(t *testing.T) {
	dir, root := swapProject(t)
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "data.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	req := swapRequest()
	req.Start = append(req.Start, "sub/data.txt")
	p, err := prepareWithin(t, root, req, Options{}, mkWorkDir(t))
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(p.Input, "sub")
	if err := os.RemoveAll(sub); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(sub, 0o600); err != nil {
		t.Fatal(err)
	}
	err = bringBackWithin(t, p, dir)
	if err == nil {
		t.Fatal("BringBack accepted a FIFO in the input where a directory was")
	}
	if !strings.Contains(err.Error(), "sub") {
		t.Errorf("error %q does not name sub", err)
	}
	if b, rerr := os.ReadFile(filepath.Join(dir, "go.sum")); rerr != nil || string(b) != "old\n" {
		t.Errorf("the project's go.sum = %q, %v; want it unchanged", b, rerr)
	}
}

// bringBackWithin runs BringBack, and fails the test rather than hang when it
// does not return in time: a read of a FIFO blocks.
func bringBackWithin(t *testing.T, p *Prepared, dst string) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := BringBack(p, dst)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("BringBack did not return: it blocked on a FIFO in the input")
	}
	return nil
}
