//go:build unix

package checkout

import (
	"errors"
	"io/fs"
	"syscall"
)

// identityOf is a file's device and inode, from its stat. It is an error when
// the stat holds no device and inode.
func identityOf(fi fs.FileInfo) (dev, ino uint64, err error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, errors.New("the file has no device and inode")
	}
	return uint64(st.Dev), uint64(st.Ino), nil
}
