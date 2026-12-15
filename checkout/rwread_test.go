//go:build unix

package checkout

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// boundedRead runs fn and fails the test when it has not returned in two
// seconds: a read that blocks on a FIFO is a failure, not a hang.
func boundedRead(t *testing.T, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("the host read blocked on a FIFO")
		return nil
	}
}

// mkfifo makes a named pipe at name.
func mkfifo(t *testing.T, name string) {
	t.Helper()
	if err := syscall.Mkfifo(name, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestReadPlaceFileReadsARegularFile: the helper reads a plain file, up to the
// bound and no further.
func TestReadPlaceFileReadsARegularFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "HEAD"), "ref: refs/heads/main\n")
	data, err := readPlaceFile(dir, "HEAD", maxPlaceHead)
	if err != nil || string(data) != "ref: refs/heads/main\n" {
		t.Fatalf("readPlaceFile = %q, %v", data, err)
	}
	full := bytes.Repeat([]byte("a"), maxPlaceFile)
	if err := os.WriteFile(filepath.Join(dir, "big"), full, 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := readPlaceFile(dir, "big", maxPlaceFile); err != nil || len(data) != maxPlaceFile {
		t.Fatalf("a file of exactly the bound: %d bytes, %v", len(data), err)
	}
}

// TestReadPlaceFileRefusesAFIFOQuickly: a FIFO where a file is read is an error
// at once, and nothing blocks on it.
func TestReadPlaceFileRefusesAFIFOQuickly(t *testing.T) {
	dir := t.TempDir()
	mkfifo(t, filepath.Join(dir, "HEAD"))
	if err := boundedRead(t, func() error {
		_, err := readPlaceFile(dir, "HEAD", maxPlaceHead)
		return err
	}); err == nil {
		t.Fatal("a FIFO was read as a file")
	}
}

// TestStashesOnDiskRefusesAFIFOAndALinkQuickly: a FIFO at logs/refs/stash or
// packed-refs, and a link at logs/refs/stash to /dev/zero, are errors, and none
// of them hangs or reads the device.
func TestStashesOnDiskRefusesAFIFOAndALinkQuickly(t *testing.T) {
	cases := map[string]func(t *testing.T, gd string){
		"a FIFO at logs/refs/stash": func(t *testing.T, gd string) {
			mkdir(t, filepath.Join(gd, "logs", "refs"))
			mkfifo(t, filepath.Join(gd, "logs", "refs", "stash"))
		},
		"a FIFO at packed-refs": func(t *testing.T, gd string) {
			mkfifo(t, filepath.Join(gd, "packed-refs"))
		},
		"a link at logs/refs/stash to /dev/zero": func(t *testing.T, gd string) {
			mkdir(t, filepath.Join(gd, "logs", "refs"))
			symlinkTo(t, "/dev/zero", filepath.Join(gd, "logs", "refs", "stash"))
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			gd := filepath.Join(dir, rwGitDirsDir, "0")
			mkdir(t, gd)
			build(t, gd)
			if err := boundedRead(t, func() error {
				_, err := stashesOnDisk(dir, "gitdirs/0")
				return err
			}); err == nil {
				t.Fatal("the stash count read it")
			}
		})
	}
}

// TestStashesOnDiskRefusesASubmoduleLinkOutOfItsGitDir: a submodule's stash
// directory, gitdirs/<n>/modules/<name>, is read through a root at gitdirs/<n>, so
// a link the session planted at modules/<name>, to a directory outside, is refused
// and nothing outside is read. A real modules/<name> counts its own stashes.
func TestStashesOnDiskRefusesASubmoduleLinkOutOfItsGitDir(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	mkdir(t, filepath.Join(outside, "logs", "refs"))
	writeFile(t, filepath.Join(outside, "logs", "refs", "stash"), "one\ntwo\n")
	gd := filepath.Join(dir, rwGitDirsDir, "0")
	mkdir(t, filepath.Join(gd, "modules"))
	symlinkTo(t, outside, filepath.Join(gd, "modules", "sub"))
	if err := boundedRead(t, func() error {
		_, err := stashesOnDisk(dir, "gitdirs/0/modules/sub")
		return err
	}); err == nil {
		t.Fatal("a link out of the git directory's modules was followed, and the stashes outside were counted")
	}
	mod := filepath.Join(gd, "modules", "real")
	mkdir(t, filepath.Join(mod, "logs", "refs"))
	writeFile(t, filepath.Join(mod, "logs", "refs", "stash"), "one\ntwo\n")
	if n, err := stashesOnDisk(dir, "gitdirs/0/modules/real"); err != nil || n != 2 {
		t.Errorf("a real submodule's stashes = %d, %v; want 2, nil", n, err)
	}
}

// TestReadPlaceFileRefusesALinkAndAnOversizedFile: a link at the last element is
// refused, not followed, and a file larger than the bound is an error.
func TestReadPlaceFileRefusesALinkAndAnOversizedFile(t *testing.T) {
	dir := t.TempDir()
	symlinkTo(t, "/dev/zero", filepath.Join(dir, "HEAD"))
	if _, err := readPlaceFile(dir, "HEAD", maxPlaceHead); err == nil {
		t.Fatal("a link to /dev/zero was read")
	}
	writeFile(t, filepath.Join(dir, "refs"), string(bytes.Repeat([]byte("a"), maxPlaceFile+1)))
	if _, err := readPlaceFile(dir, "refs", maxPlaceFile); err == nil {
		t.Fatal("a file larger than the bound was read")
	}
}
