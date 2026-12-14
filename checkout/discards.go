package checkout

// This file lists what a place's overlay wrote outside its repositories. Those
// writes sit in the overlay's upper directory, and a return drops them, so the
// caller can say what was lost. It is a port of dax's internal/box discarded.go.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"

	"github.com/ChristopherDavenport/agentworkspace"
)

// Discards lists what the overlay with upper directory upper, over the directory
// lower, would discard: each entry of upper that lower does not have as it is.
// Entries are reported in lexical order, relative to upper, with the kind of
// each. A directory that lower has as a directory too is walked into, and any
// other directory is reported once, as "dir", with the bytes of all the files
// in it. A whiteout, the overlay's mark for a file it deletes, is "deleted". A
// file is "file", and a symbolic link is "link" and never followed. At most max
// items are listed; Total counts every entry and Bytes the size of all the files
// together. A missing upper has nothing to discard.
func Discards(upper, lower string, max int) (agentworkspace.DiscardList, error) {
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
	report := func(d agentworkspace.Discard) {
		list.Total++
		list.Bytes += d.Size
		if len(list.Items) < max {
			list.Items = append(list.Items, d)
		}
	}
	err = filepath.WalkDir(upper, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == upper {
			return nil
		}
		rel, err := filepath.Rel(upper, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case isWhiteout(info):
			report(agentworkspace.Discard{Path: rel, Kind: "deleted"})
		case info.IsDir():
			// Lstat, so a link in lower is not a directory to walk into.
			if lfi, err := os.Lstat(filepath.Join(lower, rel)); err == nil && lfi.IsDir() {
				return nil
			}
			size, err := treeSize(p)
			if err != nil {
				return err
			}
			report(agentworkspace.Discard{Path: rel, Size: size, Kind: "dir"})
			return fs.SkipDir
		case info.Mode()&fs.ModeSymlink != 0:
			report(agentworkspace.Discard{Path: rel, Kind: "link"})
		case info.Mode().IsRegular():
			report(agentworkspace.Discard{Path: rel, Size: info.Size(), Kind: "file"})
		default:
			report(agentworkspace.Discard{Path: rel, Kind: "file"})
		}
		return nil
	})
	return list, err
}

// treeSize is the number of bytes in the regular files under dir. Links are not
// followed, and a link or device holds no bytes counted here.
func treeSize(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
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
