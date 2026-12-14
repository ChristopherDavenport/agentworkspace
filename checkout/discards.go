package checkout

// This file lists what a place's overlay wrote outside its repositories. Those
// writes sit in the overlay's upper directory, and a return drops them, so the
// caller can say what was lost. It is a port of dax's internal/box discarded.go.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"syscall"

	"github.com/ChristopherDavenport/agentworkspace"
)

// discardsHook runs in Discards after a directory of the upper tree is listed
// and before each of its entries is looked at; rel is the entry, relative to
// the upper directory. It does nothing outside the tests, which set it to
// remove or swap an entry in that window.
var discardsHook = func(rel string) {}

// Discards lists what the overlay with upper directory upper, over the directory
// lower, would discard: each entry of upper that lower does not have as it is.
// Entries are reported in lexical order, relative to upper, with the kind of
// each. A directory that lower has as a directory too is walked into, and any
// other directory is reported once, as "dir", with the bytes of all the files
// in it. A whiteout, the overlay's mark for a file it deletes, is "deleted". A
// file is "file", and a symbolic link is "link" and never followed. An entry
// that cannot be read, such as a directory without read permission, is
// "unreadable", and the walk goes on past it; an entry that vanishes while the
// walk runs is skipped. At most max items are listed; Total counts every entry
// and Bytes the size of all the files together. A missing upper has nothing to
// discard. Both trees are opened as os.Root, so no name is followed out of its
// tree, even one swapped for a link during the walk. A directory is opened
// without blocking and only as a directory, so a name swapped for a FIFO is
// refused, not waited on. ctx is checked at each directory: when it ends, the
// walk stops and Discards returns ctx's error with the list so far.
func Discards(ctx context.Context, upper, lower string, max int) (agentworkspace.DiscardList, error) {
	var list agentworkspace.DiscardList
	fi, err := os.Lstat(upper)
	if errors.Is(err, fs.ErrNotExist) {
		return list, nil
	}
	if err != nil {
		return list, fmt.Errorf("checkout: discards %s: %w", upper, err)
	}
	if !fi.IsDir() {
		return list, fmt.Errorf("checkout: discards: %s is not a directory", upper)
	}
	up, err := os.OpenRoot(upper)
	if err != nil {
		return list, fmt.Errorf("checkout: discards %s: %w", upper, err)
	}
	defer up.Close()
	d := &discarder{ctx: ctx, up: up, max: max, list: &list}
	lo, err := os.OpenRoot(lower)
	switch {
	case err == nil:
		defer lo.Close()
		d.lo = lo
	case !errors.Is(err, fs.ErrNotExist):
		return list, fmt.Errorf("checkout: discards %s: %w", lower, err)
	}
	if err := d.dir("."); err != nil {
		return list, fmt.Errorf("checkout: discards %s: %w", upper, err)
	}
	return list, nil
}

// discarder is one listing of an upper directory against a lower one. ctx ends
// the listing. up is the upper tree and lo the lower, nil when the lower
// directory is missing.
type discarder struct {
	ctx    context.Context
	up, lo *os.Root
	max    int
	list   *agentworkspace.DiscardList
}

// report counts d, and lists it while the cap has room.
func (d *discarder) report(item agentworkspace.Discard) {
	d.list.Total++
	d.list.Bytes += item.Size
	if len(d.list.Items) < d.max {
		d.list.Items = append(d.list.Items, item)
	}
}

// dir reports each entry of the upper directory rel, "." for the top, in
// lexical order. It returns an error when rel itself cannot be listed, and the
// context's error when the context has ended; the entries are the caller's to
// report.
func (d *discarder) dir(rel string) error {
	if err := d.ctx.Err(); err != nil {
		return err
	}
	names, err := readNames(d.up, rel)
	if err != nil {
		return err
	}
	for _, name := range names {
		child := filepath.Join(rel, name)
		discardsHook(child)
		if err := d.entry(child); err != nil {
			return err
		}
	}
	return nil
}

// entry reports the upper entry rel, or walks into it when lower has it as a
// directory too. An entry that is gone is skipped, and one that cannot be read
// is reported as unreadable; neither stops the walk. It returns the context's
// error when the context has ended, which stops the walk.
func (d *discarder) entry(rel string) error {
	fi, err := d.up.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		d.unreadable(rel)
		return nil
	}
	path := filepath.ToSlash(rel)
	switch {
	case isWhiteout(fi):
		d.report(agentworkspace.Discard{Path: path, Kind: "deleted"})
	case fi.IsDir() && d.lowerDir(rel):
		// The directory is walked into. A listing that fails is the entry's
		// and is reported; one that vanished is skipped.
		err := d.dir(rel)
		if cerr := d.ctx.Err(); cerr != nil {
			return cerr
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			d.unreadable(rel)
		}
	case fi.IsDir():
		size, err := treeSize(d.ctx, d.up, rel)
		if cerr := d.ctx.Err(); cerr != nil {
			return cerr
		}
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			d.unreadable(rel)
		default:
			d.report(agentworkspace.Discard{Path: path, Size: size, Kind: "dir"})
		}
	case fi.Mode()&fs.ModeSymlink != 0:
		d.report(agentworkspace.Discard{Path: path, Kind: "link"})
	case fi.Mode().IsRegular():
		d.report(agentworkspace.Discard{Path: path, Size: fi.Size(), Kind: "file"})
	default:
		d.report(agentworkspace.Discard{Path: path, Kind: "file"})
	}
	return nil
}

// unreadable reports the upper entry rel as one that cannot be read.
func (d *discarder) unreadable(rel string) {
	d.report(agentworkspace.Discard{Path: filepath.ToSlash(rel), Kind: "unreadable"})
}

// lowerDir reports whether lower has rel as a directory. A link in lower is not
// a directory, and a missing lower tree has none.
func (d *discarder) lowerDir(rel string) bool {
	if d.lo == nil {
		return false
	}
	fi, err := d.lo.Lstat(rel)
	return err == nil && fi.IsDir()
}

// readNames is the names in the directory rel of root, in lexical order. Only
// the directory is opened, through the root, so a name is never followed out
// of the tree. The open is O_NONBLOCK and O_DIRECTORY: a name swapped for a
// FIFO or a device fails to open, rather than blocking the listing.
func readNames(root *os.Root, rel string) ([]string, error) {
	f, err := root.OpenFile(rel, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	return names, nil
}

// treeSize is the number of bytes in the regular files under rel in root, which
// may be a file or a directory. Links are not followed, and a link or device
// holds no bytes counted here. An error from a directory that cannot be listed,
// or from an entry that cannot be read, is returned; a missing entry is
// fs.ErrNotExist. The walk checks ctx at each directory it lists and returns
// ctx's error when it has ended.
func treeSize(ctx context.Context, root *os.Root, rel string) (int64, error) {
	fi, err := root.Lstat(rel)
	if err != nil {
		return 0, err
	}
	if fi.Mode().IsRegular() {
		return fi.Size(), nil
	}
	if !fi.IsDir() {
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	names, err := readNames(root, rel)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, name := range names {
		n, err := treeSize(ctx, root, filepath.Join(rel, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// isWhiteout reports whether info is overlay's whiteout: a character device whose
// device number is 0, which overlay leaves in an upper directory for a file it
// deletes from the lower one. The device number is read from the system's stat
// structure by its name, so this file needs no build tag.
func isWhiteout(info fs.FileInfo) bool {
	if info.Mode()&fs.ModeCharDevice == 0 {
		return false
	}
	st := reflect.ValueOf(info.Sys())
	if st.Kind() == reflect.Pointer {
		st = st.Elem()
	}
	if st.Kind() != reflect.Struct {
		return false
	}
	rdev := st.FieldByName("Rdev")
	switch rdev.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rdev.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return rdev.Uint() == 0
	}
	return false
}
