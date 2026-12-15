package checkout

// The host's reads of files the session wrote in a place's git directories, or
// in the person's tree. The session is hostile, so a read never follows a link,
// never blocks on a FIFO or a device, and never takes more than a bound: the
// file is checked with Lstat through an os.Root, opened with placeOpenFlags, and
// checked again as an open file before it is read.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// maxPlaceFile is the size a file read from a place may have: a HEAD, a ref, a
// reflog. Each is far smaller.
const maxPlaceFile = 1 << 20

// maxPackedRefs is the size packed-refs may have. A repository with many refs
// has a large one, so it has its own bound.
const maxPackedRefs = 16 << 20

// readPlaceFile reads the regular file rel under dir, as data. rel is a slash
// path below dir. A link at any element that leaves dir is refused by the root;
// a link at the last element, a FIFO, a device, a directory, or a file larger
// than max bytes is an error. Nothing is written.
func readPlaceFile(dir, rel string, max int64) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	name := filepath.FromSlash(rel)
	fi, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	if fi.Size() > max {
		return nil, fmt.Errorf("%s is larger than %d bytes", name, max)
	}
	f, err := root.OpenFile(name, os.O_RDONLY|placeOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// The file that was opened is checked again: the name may have changed
	// between the two calls.
	fi, err = f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%s is larger than %d bytes", name, max)
	}
	return data, nil
}

// isAbsent is whether err says a read found nothing there: a missing file, or a
// missing directory above it.
func isAbsent(err error) bool {
	return errors.Is(err, os.ErrNotExist)
}
