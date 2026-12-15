//go:build unix

package checkout

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// LockDir takes the exclusive lock of the state directory dir: a flock on
// dir/lock, which is not waited for. It returns ErrLocked when another holder
// has the lock. The lock is released by Unlock, or by the process's exit.
func LockDir(dir string) (*Lock, error) {
	file := filepath.Join(dir, lockName)
	f, err := os.OpenFile(file, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("checkout: lock %s: %w", file, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("checkout: lock %s: %w", file, err)
	}
	return &Lock{file: f}, nil
}

// lockState takes the exclusive lock of the state directory dir itself: a flock
// on the directory's own descriptor, so no file is made in it. It is not waited
// for, and returns ErrLocked when another holder has the lock. Unlock releases it.
func lockState(dir string) (*Lock, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("checkout: lock %s: %w", dir, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("checkout: lock %s: %w", dir, err)
	}
	return &Lock{file: f}, nil
}

// Unlock releases the lock and closes its file. A second call does nothing.
func (l *Lock) Unlock() error {
	if l == nil || l.file == nil {
		return nil
	}
	err := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	if cerr := l.file.Close(); err == nil {
		err = cerr
	}
	l.file = nil
	if err != nil {
		return fmt.Errorf("checkout: unlock: %w", err)
	}
	return nil
}
