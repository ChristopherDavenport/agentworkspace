//go:build unix

package fetch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// openFlags makes an open of a FIFO or a device return at once, so that nothing
// blocks on it, and refuses a final link, so that a file swapped for one after
// the check is not followed. The file is then checked to be the regular file
// that was checked.
const openFlags = syscall.O_NONBLOCK | syscall.O_NOFOLLOW

// dirFlags opens a directory for reading its entries. O_DIRECTORY makes an open
// of a FIFO fail with ENOTDIR at once, instead of blocking until a writer comes;
// O_NONBLOCK covers a device; O_NOFOLLOW refuses a final link.
const dirFlags = os.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NONBLOCK | syscall.O_NOFOLLOW

// openDir opens the directory rel under root without blocking on what is at rel.
// A name that is not a directory, a FIFO included, or is a link is refused with
// its path named.
func openDir(root *os.Root, rel string) (*os.File, error) {
	f, err := root.OpenFile(rel, dirFlags, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%s: want a directory, not a link or a file", ShowWord(rel))
		}
		return nil, fmt.Errorf("%s: %w", ShowWord(rel), err)
	}
	return f, nil
}

// deviceOf returns the device fi lies on, when the platform reports it.
func deviceOf(fi fs.FileInfo) (uint64, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true
}
