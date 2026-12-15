//go:build !unix

package fetch

import (
	"fmt"
	"io/fs"
	"os"
)

// openFlags is zero off Unix, where the open has no such flags. The file is
// still checked to be the regular file that was checked before it is read.
const openFlags = 0

// deviceOf reports no device off Unix, so the walk tells no mount point.
func deviceOf(fs.FileInfo) (uint64, bool) {
	return 0, false
}

// openDir opens the directory rel under root. Off Unix there is no non-blocking
// open to use, so the entry is checked to be a directory once it is open.
func openDir(root *os.Root, rel string) (*os.File, error) {
	f, err := root.Open(rel)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ShowWord(rel), err)
	}
	fi, err := f.Stat()
	if err != nil || !fi.IsDir() {
		f.Close()
		return nil, fmt.Errorf("%s: want a directory, not a link or a file", ShowWord(rel))
	}
	return f, nil
}
