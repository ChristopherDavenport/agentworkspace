//go:build !unix

package fetch

import "io/fs"

// openFlags is zero off Unix, where the open has no such flags. The file is
// still checked to be the regular file that was checked before it is read.
const openFlags = 0

// deviceOf reports no device off Unix, so the walk tells no mount point.
func deviceOf(fs.FileInfo) (uint64, bool) {
	return 0, false
}
