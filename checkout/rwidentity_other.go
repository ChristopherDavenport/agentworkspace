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
