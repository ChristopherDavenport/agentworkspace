//go:build !unix

package checkout

import (
	"errors"
	"io/fs"
)

// identityOf refuses on a system without device and inode numbers, so a plan
// is never made without the identity CheckIdentity needs.
func identityOf(fs.FileInfo) (dev, ino uint64, err error) {
	return 0, 0, errors.New("the rw identity needs a Unix system")
}

// ownedByUs is false off Unix: a directory's mode is then never changed, and a
// read or rename that its mode blocks is noted as it is.
func ownedByUs(fs.FileInfo) bool {
	return false
}
