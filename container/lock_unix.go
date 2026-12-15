//go:build unix

package container

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// lockPath is the lock file of the container named name in dir.
func lockPath(dir, name string) string {
	return filepath.Join(dir, name+".lock")
}

// tryLock takes an exclusive lock on the file at path without waiting. With
// create, the file is made when it is not there; without it, a missing file
// is no lock and no error (a nil file). A lock another open file holds, in
// this process or another, is ErrLocked.
func tryLock(path string, create bool) (*os.File, error) {
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		if !create && errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return f, nil
}

// unlock releases a lock tryLock took and closes its file.
func unlock(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
