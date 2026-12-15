package checkout

// The host side of a fetch's staged caches: planIngest walks each cache the fetch
// staged and the place mounts writable, and says what is brought in;
// writeIngestCacheTar carries one planned cache as a tar stream for the in-place
// step, IngestScript (ingest_place.go), which applies it inside the place's
// container. Nothing here runs in a place. The staged files are the fetch's,
// written by a command that may be hostile, so a walk never follows a link, never
// blocks on a FIFO or a device, and never reads a file it did not first check to
// be regular.

import (
	"archive/tar"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// defaultIngestMaxBytes and defaultIngestMaxEntries bound a plan when its
	// bounds are zero. They are counted over every cache of the plan together.
	defaultIngestMaxBytes   = 8 << 30
	defaultIngestMaxEntries = 500000
	// ingestStaging is the path the fetch's container sees its staging directory
	// at (container's fetchStaging). A link into it is rewritten to the cache's
	// place.
	ingestStaging = "/fetch/staging/"
	// maxIngestNotes is how many notes a cache keeps; the rest are counted.
	maxIngestNotes = 50
)

// ingestCache is one cache a fetch staged, as the plan needs it. Writable is
// whether the place mounts it writable: an overlay or a per-place cache. A cache
// that is read-only (a Fallback), or that is Skipped, is set Writable false and
// left out of the plan.
type ingestCache struct {
	// Name is the cache's name in its ecosystem, for the errors and notes.
	Name string
	// StagingName is the cache's subdirectory of the fetch's staging directory.
	StagingName string
	// PlacePath is the absolute, clean path the place sees the cache at.
	PlacePath string
	// Replace are the slash patterns (see replaceMatch) whose paths the ingest
	// overwrites rather than keeps.
	Replace  []string
	Writable bool
}

// ingestBounds bound a plan, counted over all its caches together. A zero field
// takes its default.
type ingestBounds struct {
	// MaxBytes is the total of the file sizes brought.
	MaxBytes int64
	// MaxEntries is the number of entries brought: files, directories and links.
	MaxEntries int
}

// ingestKind is what an entry is.
type ingestKind int

const (
	ingestDir ingestKind = iota + 1
	ingestFile
	ingestLink
)

// ingestEntry is one path a cache brings. Rel is slash-separated, relative to the
// cache's root (the cache's place itself is not an entry).
type ingestEntry struct {
	Rel  string
	Kind ingestKind
	// Mode is the mode the entry is brought with: 0755 for a directory, 0644 or
	// 0755 for a file (0755 when any execute bit was set), 0777 for a link.
	Mode fs.FileMode
	// Size is a file's size, the size the tar writer checks it still has.
	Size int64
	// Target is a link's target after the rewrite (see rewriteLink).
	Target string
	// Replace is whether a Replace pattern names Rel; otherwise the entry is kept.
	Replace bool
}

// ingestPlanCache is what one cache brings. Entries are in walk order, parents
// first, and the entries under each first path component are contiguous, so each
// one is a subtree the in-place step can rename whole when its destination is
// absent.
type ingestPlanCache struct {
	Name      string
	PlacePath string
	// Root is the host directory the entries are read from: the staging
	// directory's subdirectory of the cache's StagingName.
	Root    string
	Entries []ingestEntry
	// Files and Bytes count the files brought and their sizes.
	Files int
	Bytes int64
	// Incomplete is whether something the fetch staged was left out: a name
	// with a control character or invalid UTF-8, a FIFO, a socket, a device, a
	// link the walk could not read, or a cache that is not a directory.
	Incomplete bool
	// Notes say what was left out, and why, in walk order.
	Notes     []string
	notesMore int
}

// ingestPlan is what the ingest brings, one entry per cache, in the order the
// caches were given (those not Writable are left out).
type ingestPlan struct {
	Caches []ingestPlanCache
}

// ingestTally counts a plan's entries and bytes across its caches.
type ingestTally struct {
	bounds  ingestBounds
	entries int
	bytes   int64
}

// count adds one entry of cache with size bytes, and reports the bound it passes.
func (t *ingestTally) count(cache string, bytes int64) error {
	t.entries++
	t.bytes += bytes
	if t.entries > t.bounds.MaxEntries {
		return fmt.Errorf("checkout: ingest of cache %s: more than %d entries, the bound (ingestBounds.MaxEntries); nothing is brought", cache, t.bounds.MaxEntries)
	}
	if t.bytes > t.bounds.MaxBytes {
		return fmt.Errorf("checkout: ingest of cache %s: more than %d bytes of files, the bound (ingestBounds.MaxBytes); nothing is brought", cache, t.bounds.MaxBytes)
	}
	return nil
}

// planIngest plans what the caches a fetch staged in staging bring into the place.
// Only the caches Writable is set on are planned. Each is walked under
// staging/<StagingName> alone, through an os.Root, and the staging directory
// itself is never walked. The bounds are checked as the walk counts, so an
// error is returned before anything is planned past them; nothing is written.
// An error is a bound exceeded, or a cache whose name or place is not usable; a
// staged cache that is missing, or holds a name, file or link that cannot be
// brought, is planned as Incomplete with a note.
func planIngest(staging string, caches []ingestCache, bounds ingestBounds) (ingestPlan, error) {
	if bounds.MaxBytes == 0 {
		bounds.MaxBytes = defaultIngestMaxBytes
	}
	if bounds.MaxEntries == 0 {
		bounds.MaxEntries = defaultIngestMaxEntries
	}
	tally := &ingestTally{bounds: bounds}
	var plan ingestPlan
	for _, c := range caches {
		if !c.Writable {
			continue
		}
		if !oneName(c.StagingName) {
			return ingestPlan{}, fmt.Errorf("checkout: ingest of cache %s: the staging name %s is not one name", c.Name, strconv.Quote(c.StagingName))
		}
		if err := checkPlacePath(c.PlacePath); err != nil {
			return ingestPlan{}, fmt.Errorf("checkout: ingest of cache %s: %w", c.Name, err)
		}
		pc := ingestPlanCache{Name: c.Name, PlacePath: c.PlacePath, Root: filepath.Join(staging, c.StagingName)}
		if err := walkIngest(&pc, c, tally); err != nil {
			return ingestPlan{}, err
		}
		if pc.notesMore > 0 {
			pc.Notes = append(pc.Notes, fmt.Sprintf("[%d more notes not shown]", pc.notesMore))
		}
		plan.Caches = append(plan.Caches, pc)
	}
	return plan, nil
}

// walkIngest fills pc with the entries of the staged cache c. The cache's staged
// directory is checked with Lstat first: a link there, or anything that is not a
// directory, is Incomplete, so a session cannot send the walk out of the staging.
func walkIngest(pc *ingestPlanCache, c ingestCache, tally *ingestTally) error {
	fi, err := os.Lstat(pc.Root)
	switch {
	case err != nil:
		pc.incomplete("the staged cache is not there: " + err.Error())
		return nil
	case !fi.IsDir():
		pc.incomplete("the staged cache is not a directory (a link or other file): nothing of it is brought")
		return nil
	}
	root, err := os.OpenRoot(pc.Root)
	if err != nil {
		return fmt.Errorf("checkout: ingest of cache %s: %w", c.Name, err)
	}
	defer root.Close()
	w := &ingestWalk{pc: pc, c: c, root: root, tally: tally}
	return w.dir("")
}

// ingestWalk is the walk of one staged cache.
type ingestWalk struct {
	pc    *ingestPlanCache
	c     ingestCache
	root  *os.Root
	tally *ingestTally
}

// dir adds the entries under rel, a slash directory below the cache's root, "" for
// the root itself. Names are sorted, so the walk is the same each time.
func (w *ingestWalk) dir(rel string) error {
	names, err := w.names(rel)
	if err != nil {
		w.incomplete(rel + ": the directory cannot be read: " + err.Error())
		return nil
	}
	slices.Sort(names)
	for _, name := range names {
		child := name
		if rel != "" {
			child = rel + "/" + name
		}
		if why := badText(name); why != "" {
			w.incomplete(child + ": the name " + why + ": skipped")
			continue
		}
		fi, err := w.root.Lstat(child)
		if err != nil {
			w.incomplete(child + ": " + err.Error())
			continue
		}
		m := fi.Mode()
		switch {
		case m.IsDir():
			if err := w.add(ingestEntry{Rel: child, Kind: ingestDir, Mode: 0o755}, 0); err != nil {
				return err
			}
			if err := w.dir(child); err != nil {
				return err
			}
		case m.IsRegular():
			mode, size, why := w.openFile(child, fi)
			if why != "" {
				w.incomplete(child + ": " + why + ": skipped")
				continue
			}
			if err := w.add(ingestEntry{Rel: child, Kind: ingestFile, Mode: mode, Size: size}, size); err != nil {
				return err
			}
		case m&fs.ModeSymlink != 0:
			target, err := w.root.Readlink(child)
			if err != nil {
				w.incomplete(child + ": the link cannot be read: " + err.Error())
				continue
			}
			if why := badText(target); why != "" {
				w.incomplete(child + ": the link's target " + why + ": skipped")
				continue
			}
			if err := w.add(ingestEntry{Rel: child, Kind: ingestLink, Mode: 0o777, Target: rewriteLink(target, w.c.StagingName, w.c.PlacePath)}, 0); err != nil {
				return err
			}
		default:
			w.incomplete(child + ": not a regular file, a directory or a link (" + kindName(m) + "): skipped")
		}
	}
	return nil
}

// add appends e to the cache's entries, counting it against the bounds first.
func (w *ingestWalk) add(e ingestEntry, size int64) error {
	if err := w.tally.count(w.c.Name, size); err != nil {
		return err
	}
	e.Replace = matchAnyIngest(w.c.Replace, e.Rel)
	w.pc.Entries = append(w.pc.Entries, e)
	if e.Kind == ingestFile {
		w.pc.Files++
		w.pc.Bytes += size
	}
	return nil
}

// names is the names in the directory rel. The open is O_DIRECTORY and
// non-blocking, and refuses a link at its last element, so a name swapped for
// something else after its Lstat is not read.
func (w *ingestWalk) names(rel string) ([]string, error) {
	p := rel
	if p == "" {
		p = "."
	}
	f, err := w.root.OpenFile(p, os.O_RDONLY|syscall.O_DIRECTORY|placeOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdirnames(-1)
}

// openFile checks the file rel, which fi (its Lstat) describes, to be a regular
// file that is the one opened, and returns its forced mode and size. A reason is
// returned instead when it is not.
func (w *ingestWalk) openFile(rel string, fi fs.FileInfo) (fs.FileMode, int64, string) {
	f, err := w.root.OpenFile(rel, os.O_RDONLY|placeOpenFlags, 0)
	if err != nil {
		return 0, 0, err.Error()
	}
	defer f.Close()
	ofi, err := f.Stat()
	if err != nil {
		return 0, 0, err.Error()
	}
	if !ofi.Mode().IsRegular() {
		return 0, 0, "not a regular file"
	}
	if !os.SameFile(fi, ofi) {
		return 0, 0, "changed while it was checked"
	}
	return forcedFileMode(ofi.Mode()), ofi.Size(), ""
}

// incomplete marks the cache incomplete and notes why.
func (w *ingestWalk) incomplete(what string) {
	w.pc.incomplete(what)
}

// incomplete marks the cache incomplete and notes why, the note naming a path
// quoted so that its control characters show.
func (pc *ingestPlanCache) incomplete(note string) {
	pc.Incomplete = true
	if len(pc.Notes) < maxIngestNotes {
		pc.Notes = append(pc.Notes, note)
		return
	}
	pc.notesMore++
}

// forcedFileMode is the mode a file is brought with: 0755 when any execute bit is
// set, else 0644.
func forcedFileMode(m fs.FileMode) fs.FileMode {
	if m.Perm()&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

// kindName names a non-regular, non-directory, non-link file's kind for a note.
func kindName(m fs.FileMode) string {
	switch {
	case m&fs.ModeNamedPipe != 0:
		return "a FIFO"
	case m&fs.ModeSocket != 0:
		return "a socket"
	case m&fs.ModeDevice != 0:
		return "a device"
	case m&fs.ModeCharDevice != 0:
		return "a character device"
	}
	return "an irregular file"
}

// rewriteLink is a link's target as the place brings it. An absolute target inside
// the fetch's staging subdirectory of stagingName (/fetch/staging/<name>, then
// nothing or a / and more) is the same path under placePath. Any other target,
// absolute or relative, is kept as it is.
func rewriteLink(target, stagingName, placePath string) string {
	rest, ok := strings.CutPrefix(target, ingestStaging+stagingName)
	if !ok || (rest != "" && rest[0] != '/') {
		return target
	}
	base := strings.TrimSuffix(placePath, "/")
	if rest == "" {
		if base == "" {
			return "/"
		}
		return base
	}
	return base + rest
}

// badText is why a name or a link target cannot be brought, or "" when it can: it
// holds invalid UTF-8, or a control character (a newline would break the name
// lists the in-place step reads).
func badText(s string) string {
	if !utf8.ValidString(s) {
		return "is not valid UTF-8"
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return "holds a control character"
		}
	}
	return ""
}

// oneName is whether s is a single path element that is not . or .., with no
// separator and no control character.
func oneName(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, `/\`) && badText(s) == ""
}

// checkPlacePath is an error unless p is an absolute, clean path with no control
// character, which the tar's caches file and the in-place step can name.
func checkPlacePath(p string) error {
	if !path.IsAbs(p) || path.Clean(p) != p {
		return fmt.Errorf("the place path %s: want an absolute, clean path", strconv.Quote(p))
	}
	if why := badText(p); why != "" {
		return fmt.Errorf("the place path %s %s", strconv.Quote(p), why)
	}
	return nil
}

// matchAnyIngest is whether one of the patterns names rel.
func matchAnyIngest(patterns []string, rel string) bool {
	for _, p := range patterns {
		if replaceMatch(p, rel) {
			return true
		}
	}
	return false
}

// replaceMatch reports whether the pattern names the slash path rel. The pattern
// and the path are split into elements. ** matches zero or more elements, so
// index/** names index itself and everything under it; any other element matches
// one element by path.Match (so * and ? and [...] work within it).
func replaceMatch(pattern, rel string) bool {
	return segMatch(strings.Split(pattern, "/"), strings.Split(rel, "/"))
}

// segMatch is replaceMatch on the elements.
func segMatch(pat, name []string) bool {
	if len(pat) == 0 {
		return len(name) == 0
	}
	if pat[0] == "**" {
		for i := 0; i <= len(name); i++ {
			if segMatch(pat[1:], name[i:]) {
				return true
			}
		}
		return false
	}
	if len(name) == 0 {
		return false
	}
	ok, err := path.Match(pat[0], name[0])
	return err == nil && ok && segMatch(pat[1:], name[1:])
}

// ingestTarTime is the modification time of every entry the tar carries: the
// epoch, so a plan's stream is the same each time it is written.
var ingestTarTime = time.Unix(0, 0)

// writeIngestCacheTar writes cache i of the plan as one tar stream, in PAX format,
// for IngestScript, which reads it on its standard input. Every entry is owned by
// uid and gid 0 with no user or group name (the script extracts as the place's
// user). Its entries are:
//
//   - entries: one line per entry of the cache, "k <rel>" when the entry is kept
//     (written only where the place has none) or "r <rel>" when it replaces what
//     the place has, in walk order: a parent before what is under it, and each
//     subtree contiguous, so the script can rename a subtree whole;
//   - data/: the directory the entries are under;
//   - data/<rel>: each entry in walk order: a directory with a trailing slash, a
//     file with its forced mode and content, or a link with its target.
//
// The cache's place itself is not an entry. The files are streamed from os.Root
// opens, checked to be regular and to have the size planned, and checked to have
// no more bytes after it. A file that changed since the plan is an error, and the
// stream is then incomplete.
func writeIngestCacheTar(w io.Writer, plan ingestPlan, i int) error {
	if i < 0 || i >= len(plan.Caches) {
		return fmt.Errorf("checkout: ingest: the plan has no cache %d", i)
	}
	c := plan.Caches[i]
	if err := writeCacheTar(w, c); err != nil {
		return fmt.Errorf("checkout: ingest of cache %s: %w", c.Name, err)
	}
	return nil
}

// writeCacheTar writes the tar stream of one planned cache, as writeIngestCacheTar
// describes it.
func writeCacheTar(w io.Writer, c ingestPlanCache) error {
	tw := tar.NewWriter(w)
	var list strings.Builder
	for _, e := range c.Entries {
		kind := "k"
		if e.Replace {
			kind = "r"
		}
		fmt.Fprintf(&list, "%s %s\n", kind, e.Rel)
	}
	if err := writeIngestFile(tw, "entries", []byte(list.String())); err != nil {
		return err
	}
	if err := writeIngestHeader(tw, &tar.Header{Typeflag: tar.TypeDir, Name: "data/", Mode: 0o755}); err != nil {
		return err
	}
	if len(c.Entries) > 0 {
		root, err := os.OpenRoot(c.Root)
		if err != nil {
			return err
		}
		defer root.Close()
		for _, e := range c.Entries {
			name := "data/" + e.Rel
			var err error
			switch e.Kind {
			case ingestDir:
				err = writeIngestHeader(tw, &tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: int64(e.Mode)})
			case ingestLink:
				err = writeIngestHeader(tw, &tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: e.Target, Mode: int64(e.Mode)})
			case ingestFile:
				err = writeIngestEntryFile(tw, root, name, e)
			default:
				err = fmt.Errorf("%s: an unknown kind of entry", strconv.Quote(e.Rel))
			}
			if err != nil {
				return err
			}
		}
	}
	// end is the stream's last entry, after all the data: a stream cut short before
	// it is not a whole cache, and the in-place step installs nothing from it.
	if err := writeIngestFile(tw, "end", nil); err != nil {
		return err
	}
	return tw.Close()
}

// writeIngestEntryFile writes the regular file e, read through root.
func writeIngestEntryFile(tw *tar.Writer, root *os.Root, name string, e ingestEntry) error {
	changed := fmt.Errorf("%s changed after it was planned", strconv.Quote(e.Rel))
	fi, err := root.Lstat(e.Rel)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Size() != e.Size {
		return changed
	}
	f, err := root.OpenFile(e.Rel, os.O_RDONLY|placeOpenFlags, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	ofi, err := f.Stat()
	if err != nil {
		return err
	}
	if !ofi.Mode().IsRegular() || !os.SameFile(fi, ofi) || ofi.Size() != e.Size {
		return changed
	}
	if err := writeIngestHeader(tw, &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: int64(e.Mode), Size: e.Size}); err != nil {
		return err
	}
	if _, err := io.CopyN(tw, f, e.Size); err != nil {
		return fmt.Errorf("%s: %w", strconv.Quote(e.Rel), err)
	}
	var b [1]byte
	n, err := f.Read(b[:])
	if n > 0 {
		return changed
	}
	if err != nil && err != io.EOF {
		return fmt.Errorf("%s: %w", strconv.Quote(e.Rel), err)
	}
	return nil
}

// writeIngestFile writes a regular file of data at name, mode 0644.
func writeIngestFile(tw *tar.Writer, name string, data []byte) error {
	if err := writeIngestHeader(tw, &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(data))}); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

// writeIngestHeader writes h in PAX format, owned by 0 and 0 with no names, at the
// epoch.
func writeIngestHeader(tw *tar.Writer, h *tar.Header) error {
	h.Format = tar.FormatPAX
	h.ModTime = ingestTarTime
	h.Uid, h.Gid = 0, 0
	h.Uname, h.Gname = "", ""
	return tw.WriteHeader(h)
}
