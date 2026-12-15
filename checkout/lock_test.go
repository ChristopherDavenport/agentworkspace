//go:build unix

package checkout

import (
	"errors"
	"testing"
)

func TestLockDirIsExclusiveUntilUnlocked(t *testing.T) {
	dir := t.TempDir()
	first, err := LockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LockDir(dir); !errors.Is(err, ErrLocked) {
		t.Fatalf("a second LockDir = %v, want ErrLocked", err)
	}
	if err := first.Unlock(); err != nil {
		t.Fatal(err)
	}
	second, err := LockDir(dir)
	if err != nil {
		t.Fatalf("LockDir after Unlock = %v, want the lock", err)
	}
	if err := second.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := second.Unlock(); err != nil {
		t.Errorf("a second Unlock = %v, want nil", err)
	}
}
