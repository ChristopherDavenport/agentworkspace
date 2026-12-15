//go:build !unix

package container

import (
	"errors"
	"os"
)

// lockPath is the lock file of the container named name in dir.
func lockPath(dir, name string) string {
	return dir + string(os.PathSeparator) + name + ".lock"
}

// tryLock refuses: the container lifecycle locks with flock, which only
// Unix has. The package builds everywhere; its lifecycle needs Unix.
func tryLock(string, bool) (*os.File, error) {
	return nil, errors.ErrUnsupported
}

// unlock has nothing to release: tryLock never took a lock.
func unlock(*os.File) error { return nil }
