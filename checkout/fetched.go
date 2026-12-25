package checkout

// What a place's fetches brought is kept on the host too, where no place can
// write it, so that the place's plan runs and the places derived from it can
// resolve it: their shared overlay caches lie over it and the host's directory,
// never over the place's own writes. It goes with the place's state directory.
// The design is docs/checkout.md, Fetch.

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	// fetchedDir holds what a place's fetches add to, one directory for each
	// cache, <ecosystem>-<name>. A plan run and a derived place take a copy.
	fetchedDir = "fetched"
	// fetchedMountedDir is a derived place's copy that its own container mounts,
	// which nothing changes, as overlay requires of a lower layer.
	fetchedMountedDir = "fetched-mounted"
)

// keepTmp is where keepFetched writes before it renames into place: beside the
// caches' directories, so that no staged entry has its path. linkTree leaves one
// that a crash left.
const keepTmp = ".keep"

// keepFetched puts into dir, a cache's directory under fetched/, what the cache
// pc brought into the place, by IngestScript's rule: a file or link is written
// where dir has none, or a Replace pattern names it. One that host, the cache's
// host directory or "", is seen to hold is left out too unless replaced.
func keepFetched(dir, host string, pc ingestPlanCache) error {
	if len(pc.Entries) == 0 {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	out, err := os.OpenRoot(filepath.Dir(dir))
	if err != nil {
		return err
	}
	defer out.Close()
	staged, err := os.OpenRoot(pc.Root)
	if err != nil {
		return err
	}
	defer staged.Close()
	// A lookup in the host's cache that fails counts as not held: the layer lies
	// on top of it anyway.
	var lower *os.Root
	if host != "" {
		if r, err := os.OpenRoot(host); err == nil {
			defer r.Close()
			lower = r
		}
	}
	stem := filepath.Base(dir)
	skip := "" // a directory that is something else where it would go
	for _, e := range pc.Entries {
		if skip != "" && strings.HasPrefix(e.Rel, skip+"/") {
			continue
		}
		at := path.Join(stem, e.Rel)
		have, err := out.Lstat(at)
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		if err != nil {
			return err
		}
		held := hostHolds(lower, e.Rel)
		switch {
		case e.Kind == ingestDir:
			if have != nil && !have.IsDir() || held != nil && !held.IsDir() {
				skip = e.Rel
			} else if have == nil && held == nil {
				err = out.MkdirAll(at, 0o755)
			}
		case have != nil && (have.IsDir() || !e.Replace), held != nil && (held.IsDir() || !e.Replace):
		default:
			err = keepEntry(out, staged, at, e)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// hostHolds is what the host's cache has at rel, or nil: when it has nothing, the
// lookup fails, or it is a link that leads to nothing inside the cache.
func hostHolds(host *os.Root, rel string) fs.FileInfo {
	if host == nil {
		return nil
	}
	fi, err := host.Lstat(rel)
	if err != nil {
		return nil
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		if _, err := host.Stat(rel); err != nil {
			return nil
		}
	}
	return fi
}

// keepEntry writes the file or link e at out's path at, by way of keepTmp and a
// rename, so that a file which a run's or a derived place's layer links is never
// changed.
func keepEntry(out, staged *os.Root, at string, e ingestEntry) error {
	if err := out.MkdirAll(path.Dir(at), 0o755); err != nil {
		return err
	}
	if err := out.RemoveAll(keepTmp); err != nil {
		return err
	}
	if e.Kind == ingestLink {
		if err := out.Symlink(e.Target, keepTmp); err != nil {
			return err
		}
		return out.Rename(keepTmp, at)
	}
	in, err := staged.OpenFile(e.Rel, os.O_RDONLY|placeOpenFlags, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	if fi, err := in.Stat(); err != nil || !fi.Mode().IsRegular() || fi.Size() != e.Size {
		return errors.New(strconv.Quote(e.Rel) + " changed after it was planned")
	}
	f, err := out.OpenFile(keepTmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, e.Mode)
	if err != nil {
		return err
	}
	_, werr := io.CopyN(f, in, e.Size) // a shorter copy is an error
	if err := errors.Join(werr, f.Chmod(e.Mode), f.Close()); err != nil {
		return err
	}
	return out.Rename(keepTmp, at)
}

// hardLink is os.Link; a test sets it to fail as across file systems.
var hardLink = os.Link

// linkTree makes to a copy of the kept layers at from: directories made, files
// hard linked, or copied where a link cannot be made (another file system, too
// many links), and symbolic links made again. A from that is not there is
// nothing to copy.
func linkTree(from, to string) error {
	if _, err := os.Lstat(from); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, p)
		if err != nil {
			return err
		}
		dst := filepath.Join(to, rel)
		switch {
		case rel == keepTmp:
			return nil
		case d.IsDir():
			return os.MkdirAll(dst, 0o755)
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(target, dst)
		case hardLink(p, dst) == nil:
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		return copyFile(p, dst, fi.Mode().Perm())
	})
}

// moveLayers renames the kept layers at from to to, when there are any.
func moveLayers(from, to string) error {
	if err := os.Rename(from, to); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// hostFault is what a host error says, with no path of the host's in it.
func hostFault(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno.Error()
	}
	return "the host could not write it"
}
