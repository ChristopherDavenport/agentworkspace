//go:build unix

package fetch

import (
	"io/fs"
	"syscall"
)

// openFlags makes an open of a FIFO or a device return at once, so that nothing
// blocks on it, and refuses a final link, so that a file swapped for one after
// the check is not followed. The file is then checked to be the regular file
// that was checked.
const openFlags = syscall.O_NONBLOCK | syscall.O_NOFOLLOW

// deviceOf returns the device fi lies on, when the platform reports it.
func deviceOf(fi fs.FileInfo) (uint64, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true
}
