//go:build unix

package checkout

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// ownedByUs is whether fi's owner is this process's user, so a mode of its own
// may be changed.
func ownedByUs(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

// identityOf is a file's device and inode, from its stat. It is an error when
// the stat holds no device and inode.
func identityOf(fi fs.FileInfo) (dev, ino uint64, err error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, errors.New("the file has no device and inode")
	}
	return uint64(st.Dev), uint64(st.Ino), nil
}
