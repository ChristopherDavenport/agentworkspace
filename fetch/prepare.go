package fetch

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Options bound a preparation. A zero value takes the defaults.
type Options struct {
	// Hosts, when not nil, are the only hosts a request may name. A request
	// naming another is refused.
	Hosts []string
	// MaxFile is the largest file a preparation copies, and the largest a
	// bring-back reads. The default is 64 MiB.
	MaxFile int64
	// MaxFiles is how many files a preparation copies. The default is 1000.
	MaxFiles int
	// MaxEntries is how many directory entries the walk visits. The default
	// is 200000.
	MaxEntries int
	// MaxDepth is how many directories deep the walk goes. The default is 6.
	MaxDepth int
	// Never are the directory names the walk never enters, at any depth,
	// whatever HEAD tracks under them: those package managers fill with other
	// projects' files. The name .git is never entered in any case, and with none
	// named here it is the only one. Which names a language fills is the
	// caller's to say (ecosystem.Dirs).
	Never []string
	// OnlyTracked are the directory names the walk enters only when Tracked
	// reports that HEAD tracks a file under them: those package managers and
	// builds put other projects' files in, but a project may keep its own under.
	// None is named by default.
	OnlyTracked []string
	// Tracked reports whether HEAD tracks a file under dir, a slash-separated
	// directory relative to the project's root. nil reports none. The walk
	// asks only about a directory OnlyTracked names, and an error fails the
	// preparation.
	Tracked func(dir string) (bool, error)
	// Skip are slash-separated paths relative to the project's root that the
	// walk leaves out, a directory with everything under it. Each is named in
	// Prepared.Skipped with the reason "skipped by option". Each must be a clean
	// relative path with no .. element.
	Skip []string
	// Mark are file names, such as go.mod or package.json. A skipped directory
	// lists in its Skip.Holds each one it holds as a regular file, directly or
	// one level down in a subdirectory, so that a caller can say what was left
	// out. A directory named in Never lists only the names it holds directly.
	Mark []string
	// MaxDiffTotal bounds the sum of the lengths of every Diff's Text. Once a
	// difference would pass it, its Text is empty and it is Truncated; its Full
	// is still written. The default is 256 KiB.
	MaxDiffTotal int
	// MaxSkipped is how many Skipped entries are kept; the rest are counted in
	// Prepared.SkippedMore. Entries whose Holds name a Mark file are kept before
	// the rest. The default is 200.
	MaxSkipped int
}

const (
	defaultMaxFile      = 64 << 20
	defaultMaxFiles     = 1000
	defaultMaxEntries   = 200000
	defaultMaxDepth     = 6
	defaultMaxDiffTotal = 256 << 10
	defaultMaxSkipped   = 200
)

// maxHoldEntries bounds how many entries of a skipped directory are read to see
// which Mark files its subdirectories hold.
const maxHoldEntries = 1000

// skippedByOption is the reason the walk gives for a path Options.Skip names.
const skippedByOption = "skipped by option"

// check reports whether the options that name paths or names are well formed.
func (o Options) check() error {
	for _, s := range o.Skip {
		if s == "" || s == "." || path.IsAbs(s) || path.Clean(s) != s || slices.Contains(strings.Split(s, "/"), "..") {
			return fmt.Errorf("skip %q: want a clean slash path relative to the project's root, with no .. element", s)
		}
	}
	for _, m := range o.Mark {
		if m == "" || m == "." || m == ".." || strings.Contains(m, "/") {
			return fmt.Errorf("mark %q: want a file name, not a path", m)
		}
	}
	return nil
}

// withDefaults fills the zero fields.
func (o Options) withDefaults() Options {
	if o.MaxDiffTotal == 0 {
		o.MaxDiffTotal = defaultMaxDiffTotal
	}
	if o.MaxSkipped == 0 {
		o.MaxSkipped = defaultMaxSkipped
	}
	if o.MaxFile == 0 {
		o.MaxFile = defaultMaxFile
	}
	if o.MaxFiles == 0 {
		o.MaxFiles = defaultMaxFiles
	}
	if o.MaxEntries == 0 {
		o.MaxEntries = defaultMaxEntries
	}
	if o.MaxDepth == 0 {
		o.MaxDepth = defaultMaxDepth
	}
	return o
}

// Head returns a project file's content at the last commit (HEAD), and whether
// HEAD holds it. A file HEAD does not hold is compared with an empty file.
// Only the caller knows where the commits are, so the caller passes it.
type Head func(rel string) (content []byte, ok bool, err error)

// Prepared is a fetch that is ready to run: its input and staging directories
// hold the start files and the empty caches, and the request has been checked
// against them.
type Prepared struct {
	// Request is the request Prepare checked.
	Request Request
	// Input is the host directory of the start files, the copy the commands
	// run in.
	Input string
	// Staging is the host directory with one subdirectory per cache.
	Staging string
	// Files maps each copied file's path, slash-separated and relative to the
	// project's root, to the sha256 hex of its content as copied.
	Files map[string]string
	// Stubs are the stub paths made, sorted.
	Stubs []string
	// Diffs are each copied file's difference from HEAD, sorted by path, for
	// the person to read before the fetch runs.
	Diffs []Diff
	// Skipped names what the walk left out, in walk order: the directories it
	// did not enter and the entries it did not open, each with its reason. At
	// most Options.MaxSkipped are kept, those with Holds first.
	Skipped []Skip
	// SkippedMore counts the entries the walk left out that Skipped does not keep.
	SkippedMore int

	opt     Options
	diffDir string // the work directory's diffs, where a whole difference is written
}

// Skip is a directory or entry the walk left out of the project.
type Skip struct {
	Path string // slash-separated, relative to the project's root
	Why  string
	// Holds, for a skipped directory, are the Options.Mark names it holds as
	// regular files: those it holds directly, then those a subdirectory holds
	// one level down, written "subdirectory/name" with the subdirectories in name
	// order. Each group is in the order Mark gives. The subdirectories are read
	// to at most 1000 entries, and a directory that cannot be listed holds only
	// the names it holds directly.
	Holds []string
}

// options returns the options a preparation or a bring-back uses. A Prepared
// decoded from JSON has none of its own, so its zero limits take the defaults.
func (p *Prepared) options() Options {
	return p.opt.withDefaults()
}

// Prepare copies the start files of req out of the project at root into work,
// a directory that exists and is empty, and returns the prepared fetch. The
// walk never follows a link, and a copy is opened only after it is checked to be
// the regular file the walk saw, so a file swapped for a link or a FIFO after
// the walk is refused. The walk does not enter the directories Options.Never
// names, the OnlyTracked ones HEAD tracks nothing under, nested repositories,
// mount points of another device, or directories past MaxDepth; each one it
// leaves out is named in Prepared.Skipped. The request's Dir must be a real
// directory of the project the walk would enter; the input gets it whether or
// not a start file lies under it. A start file that is a link, a file over
// MaxFile, more than MaxFiles files, a host the Options do not allow, and a
// refusal of the request all fail the preparation. Each copy is diffed against
// its content at head; a long difference is written whole to work/diffs. On an
// error the work directory is left as it is; the caller removes it.
func Prepare(root *os.Root, req Request, head Head, work string, opt Options) (*Prepared, error) {
	if root == nil {
		return nil, errors.New("the project: want an *os.Root")
	}
	if err := req.Check(); err != nil {
		return nil, err
	}
	opt = opt.withDefaults()
	if err := opt.check(); err != nil {
		return nil, err
	}
	if opt.Hosts != nil {
		for _, h := range req.Hosts {
			if !slices.Contains(opt.Hosts, h) {
				return nil, fmt.Errorf("host %q is not allowed; the allowed hosts are %s", h, strings.Join(opt.Hosts, ", "))
			}
		}
	}
	wr, err := os.OpenRoot(work)
	if err != nil {
		return nil, fmt.Errorf("the work directory: %w", err)
	}
	entries, err := readDirIn(wr, ".")
	wr.Close()
	if err != nil {
		return nil, fmt.Errorf("the work directory: %w", err)
	}
	if len(entries) > 0 {
		return nil, fmt.Errorf("the work directory %s is not empty", ShowWord(work))
	}
	p := &Prepared{
		Request: req,
		Input:   filepath.Join(work, "input"),
		Staging: filepath.Join(work, "staging"),
		Files:   map[string]string{},
		opt:     opt,
		diffDir: filepath.Join(work, "diffs"),
	}
	if err := os.Mkdir(p.Input, 0o700); err != nil {
		return nil, fmt.Errorf("the fetch's input: %w", err)
	}
	if err := os.Mkdir(p.Staging, 0o700); err != nil {
		return nil, fmt.Errorf("the fetch's staging: %w", err)
	}
	for _, c := range req.Caches {
		if err := os.Mkdir(filepath.Join(p.Staging, c), 0o700); err != nil {
			return nil, fmt.Errorf("cache %s: %w", c, err)
		}
	}
	if err := os.Mkdir(p.diffDir, 0o700); err != nil {
		return nil, fmt.Errorf("the differences' directory: %w", err)
	}
	in, err := os.OpenRoot(p.Input)
	if err != nil {
		return nil, fmt.Errorf("the fetch's input: %w", err)
	}
	defer in.Close()
	s := &scan{project: root, in: in, p: p}
	if err := s.setRootDevice(); err != nil {
		return nil, err
	}
	if err := s.checkDir(req.Dir); err != nil {
		return nil, err
	}
	if err := s.walk(".", 1); err != nil {
		return nil, err
	}
	s.keepSkipped()
	if err := s.refuse(); err != nil {
		return nil, err
	}
	slices.Sort(p.Stubs)
	if err := s.diffs(head); err != nil {
		return nil, err
	}
	return p, nil
}

// scan is one preparation's walk of the project.
type scan struct {
	project   *os.Root // the project, read only
	in        *os.Root // the fetch's input, which the copies are written into
	p         *Prepared
	visited   int
	seen      []string // the path of every regular file the walk met, copied or not
	skips     []Skip   // every entry the walk left out, for keepSkipped to choose from
	rootDev   uint64   // the project's device, when the platform reports one
	rootDevOK bool
	diffText  int // the bytes of Text the diffs made so far
}

// copyHook, when a test sets it, is called for each entry the walk reads, just
// before the walk acts on it: a test swaps the entry in that gap to see that the
// copy refuses it.
var copyHook func(rel string)

// deviceHook, when a test sets it, replaces the device of a directory: rel is
// slash-separated and relative to the project's root, "." the root.
var deviceHook func(rel string, fi fs.FileInfo) (uint64, bool)

// device returns the device rel lies on, when the platform reports one.
func (s *scan) device(rel string, fi fs.FileInfo) (uint64, bool) {
	if deviceHook != nil {
		return deviceHook(rel, fi)
	}
	return deviceOf(fi)
}

// setRootDevice records the project's device, against which mount points are
// told.
func (s *scan) setRootDevice() error {
	fi, err := s.project.Lstat(".")
	if err != nil {
		return fmt.Errorf("the project: %w", err)
	}
	s.rootDev, s.rootDevOK = s.device(".", fi)
	return nil
}

// checkDir checks the request's Dir: a real directory of the project that the
// walk would enter. Its path in the input is made, whether or not a start file
// lies under it, so the commands find their directory.
func (s *scan) checkDir(dir string) error {
	if dir == "" || dir == "." {
		return nil
	}
	fi, err := lstatIn(s.project, dir)
	if err != nil {
		return fmt.Errorf("dir %q: %w", dir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("dir %q: want a directory in the project, not a link or a file", dir)
	}
	parts := strings.Split(dir, "/")
	for i, name := range parts {
		rel := strings.Join(parts[:i+1], "/")
		// The walk enters a directory at depth i+1 only while i+1 is below MaxDepth.
		if i+1 >= s.p.opt.MaxDepth {
			return fmt.Errorf("dir %q is deeper than %d directories, which a fetch does not enter", dir, s.p.opt.MaxDepth)
		}
		why, err := s.enterWhy(rel, name)
		if err != nil {
			return err
		}
		if why != "" {
			return fmt.Errorf("dir %q is under %s, which a fetch does not enter (%s)", dir, ShowWord(rel), why)
		}
	}
	if err := s.in.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("dir %q in the fetch's input: %w", dir, err)
	}
	return nil
}

// enterWhy returns why the walk does not enter the directory rel, whose name is
// name, or "" when it enters it: a name Never or .git names, an OnlyTracked name
// HEAD tracks nothing under, a nested repository, or a mount point of another
// device. An error is a failure to ask, not a reason.
func (s *scan) enterWhy(rel, name string) (string, error) {
	if name == ".git" || slices.Contains(s.p.opt.Never, name) {
		return name + " is never entered", nil
	}
	if slices.Contains(s.p.opt.Skip, rel) {
		return skippedByOption, nil
	}
	if slices.Contains(s.p.opt.OnlyTracked, name) {
		tracked := false
		if s.p.opt.Tracked != nil {
			var err error
			if tracked, err = s.p.opt.Tracked(rel); err != nil {
				return "", fmt.Errorf("the files HEAD tracks under %s: %w", ShowWord(rel), err)
			}
		}
		if !tracked {
			return "HEAD tracks no file under it", nil
		}
	}
	if _, err := s.project.Lstat(path.Join(rel, ".git")); err == nil {
		return "a nested repository", nil
	}
	fi, err := s.project.Lstat(rel)
	if err != nil {
		return "", fmt.Errorf("%s: %w", ShowWord(rel), err)
	}
	if dev, ok := s.device(rel, fi); ok && s.rootDevOK && dev != s.rootDev {
		return "a mount point of another device", nil
	}
	return "", nil
}

// skip records that the walk left rel out, and why.
func (s *scan) skip(rel, why string) {
	s.add(Skip{Path: rel, Why: why})
}

// skipDir records that the walk left the directory rel out, and why, with the
// Options.Mark names it holds. A directory named in Options.Never is never the
// project's own, and its subdirectories are its packages, so it lists only the
// names it holds directly.
func (s *scan) skipDir(rel, why string) {
	sk := Skip{Path: rel, Why: why}
	for _, m := range s.p.opt.Mark {
		if s.regularAt(path.Join(rel, m)) {
			sk.Holds = append(sk.Holds, m)
		}
	}
	if !slices.Contains(s.p.opt.Never, path.Base(rel)) {
		sk.Holds = append(sk.Holds, s.holdsBelow(rel)...)
	}
	s.add(sk)
}

// holdsBelow lists the Options.Mark names that the subdirectories of rel hold as
// regular files, one level down, as "subdirectory/name". The subdirectories are
// read in name order, from at most maxHoldEntries entries of rel. A rel that
// cannot be listed holds none of them.
func (s *scan) holdsBelow(rel string) []string {
	if len(s.p.opt.Mark) == 0 {
		return nil
	}
	ents, err := readDirUpTo(s.project, rel, maxHoldEntries)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		for _, m := range s.p.opt.Mark {
			if s.regularAt(path.Join(rel, e.Name(), m)) {
				out = append(out, e.Name()+"/"+m)
			}
		}
	}
	return out
}

// regularAt reports whether rel is a regular file under the project. It is an
// Lstat, so a link, a FIFO or a device is not one, and nothing is opened.
func (s *scan) regularAt(rel string) bool {
	fi, err := s.project.Lstat(rel)
	return err == nil && fi.Mode().IsRegular()
}

// add collects sk, a skipped entry, for keepSkipped to choose from.
func (s *scan) add(sk Skip) {
	s.skips = append(s.skips, sk)
}

// keepSkipped sets Prepared.Skipped and SkippedMore from the entries the walk
// left out. At most MaxSkipped are kept: those with Holds first, in walk order,
// then the rest in walk order, so a link or a node_modules entry cannot push one
// out. The kept entries are given in walk order, and the others are counted.
func (s *scan) keepSkipped() {
	keep := make([]bool, len(s.skips))
	n := 0
	for _, withHolds := range []bool{true, false} {
		for i, sk := range s.skips {
			if n < s.p.opt.MaxSkipped && (len(sk.Holds) > 0) == withHolds {
				keep[i] = true
				n++
			}
		}
	}
	for i, sk := range s.skips {
		if keep[i] {
			s.p.Skipped = append(s.p.Skipped, sk)
		}
	}
	s.p.SkippedMore = len(s.skips) - n
}

// walk visits the directory dir, slash-separated and relative to the project's
// root, whose entries are at depth. A link is never followed: one that a start
// or stub pattern names is refused, the rest are skipped and named.
func (s *scan) walk(dir string, depth int) error {
	ents, err := readDirIn(s.project, dir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		s.visited++
		if s.visited > s.p.opt.MaxEntries {
			return fmt.Errorf("the project holds more than %d entries, which a fetch will not walk", s.p.opt.MaxEntries)
		}
		if e.Name() == ".git" {
			continue
		}
		rel := path.Join(dir, e.Name())
		if copyHook != nil {
			copyHook(rel)
		}
		if !e.IsDir() && slices.Contains(s.p.opt.Skip, rel) {
			s.skip(rel, skippedByOption)
			continue
		}
		switch t := e.Type(); {
		case t&fs.ModeSymlink != 0:
			if s.starts(rel) || s.stubs(rel) {
				return fmt.Errorf("%s is a link: a fetch copies no link", ShowWord(rel))
			}
			s.skip(rel, "a link, which a fetch does not follow")
		case e.IsDir():
			if depth >= s.p.opt.MaxDepth {
				s.skipDir(rel, fmt.Sprintf("deeper than %d directories", s.p.opt.MaxDepth))
				continue
			}
			why, err := s.enterWhy(rel, e.Name())
			if err != nil {
				return err
			}
			if why != "" {
				s.skipDir(rel, why)
				continue
			}
			if err := s.walk(rel, depth+1); err != nil {
				return err
			}
		case t.IsRegular():
			s.seen = append(s.seen, rel)
			switch {
			case s.starts(rel):
				if err := s.copyStart(rel); err != nil {
					return err
				}
			case s.stubs(rel):
				if err := s.stub(rel); err != nil {
					return err
				}
			}
		default:
			s.skip(rel, "not a regular file or a directory: a FIFO or a device, which a fetch does not open")
		}
	}
	return nil
}

// starts reports whether a start pattern names rel.
func (s *scan) starts(rel string) bool {
	return matchAny(s.p.Request.Start, rel)
}

// stubs reports whether a stub pattern names rel.
func (s *scan) stubs(rel string) bool {
	return slices.ContainsFunc(s.p.Request.Stubs, func(p string) bool { return matchStub(p, rel) })
}

// copyStart copies the project's regular file rel into the input, and records
// its sha256. The file is checked when it is opened, not only at the walk: see
// readRegular.
func (s *scan) copyStart(rel string) error {
	if len(s.p.Files) >= s.p.opt.MaxFiles {
		return fmt.Errorf("more than %d files match the fetch's start; a fetch copies no more than that", s.p.opt.MaxFiles)
	}
	b, err := readRegular(s.project, rel, s.p.opt.MaxFile)
	if err != nil {
		return err
	}
	if err := s.create(rel, b); err != nil {
		return err
	}
	s.p.Files[rel] = contentSum(b)
	return nil
}

// stub makes the empty file rel in the input.
func (s *scan) stub(rel string) error {
	if err := s.create(rel, nil); err != nil {
		return err
	}
	s.p.Stubs = append(s.p.Stubs, rel)
	return nil
}

// create writes a new file rel in the input with content b, making its parent
// directories. The file is new: it is never one that exists.
func (s *scan) create(rel string, b []byte) error {
	if dir := path.Dir(rel); dir != "." {
		if err := s.in.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("the fetch's copy of %s: %w", ShowWord(rel), err)
		}
	}
	f, err := s.in.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("the fetch's copy of %s: %w", ShowWord(rel), err)
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("the fetch's copy of %s: %w", ShowWord(rel), err)
	}
	return nil
}

// escaped are the escapes of a JSON string or a YAML double-quoted scalar that
// can spell a word another way: a character by its number, and in YAML a line
// break that joins what is before it to the next line's text.
var escaped = regexp.MustCompile(`\\(?:x[0-9A-Fa-f]{2}|u[0-9A-Fa-f]{4}|U[0-9A-Fa-f]{8}|[\r\n]\s*)`)

// unescape is b with those escapes read, wherever they stand, so in text where
// a backslash is no escape too: refuse then refuses too much, never too little.
func unescape(b []byte) []byte {
	return escaped.ReplaceAllFunc(b, func(m []byte) []byte {
		n, err := strconv.ParseUint(string(m[2:]), 16, 32)
		if err != nil {
			return nil // a line break
		}
		return utf8.AppendRune(nil, rune(n))
	})
}

// refuse checks the request's refusals: a file whose presence refuses, and a
// copied file whose content holds a refusing string, as it stands or once its
// escapes are read.
func (s *scan) refuse() error {
	r := s.p.Request.Refuse
	for _, p := range r.Exists {
		for _, rel := range s.seen {
			if matchPath(p, rel) {
				return fmt.Errorf("%s is present, which this fetch refuses", ShowWord(rel))
			}
		}
	}
	for _, p := range sortedKeys(r.Contains) {
		for _, rel := range sortedKeys(s.p.Files) {
			if !matchPath(p, rel) {
				continue
			}
			b, err := readRegular(s.in, rel, s.p.options().MaxFile)
			if err != nil {
				return err
			}
			plain := unescape(b)
			for _, str := range r.Contains[p] {
				if bytes.Contains(b, []byte(str)) || bytes.Contains(plain, []byte(str)) {
					return fmt.Errorf("%s contains %q, which this fetch refuses", ShowWord(rel), str)
				}
			}
		}
	}
	return nil
}

// diffs diffs each copied file against its content at head, in path order. A
// difference longer than its inline bounds is written whole to the work
// directory's diffs, and its Diff names the file.
func (s *scan) diffs(head Head) error {
	for _, rel := range sortedKeys(s.p.Files) {
		cur, err := readRegular(s.in, rel, s.p.options().MaxFile)
		if err != nil {
			return err
		}
		var old []byte
		if head != nil {
			b, ok, err := head(rel)
			if err != nil {
				return fmt.Errorf("the content of %s at HEAD: %w", ShowWord(rel), err)
			}
			if ok {
				old = b
			}
		}
		d := Diff{Path: rel}
		if !bytes.Equal(old, cur) {
			changed, all := lineDiff(old, cur)
			d.Changed = changed
			text, cut := clipDiff(all)
			if s.diffText+len(text) > s.p.options().MaxDiffTotal {
				text, cut = "", true
			}
			s.diffText += len(text)
			d.Text = text
			if cut {
				d.Truncated = true
				d.Full = filepath.Join(s.p.diffDir, fmt.Sprintf("%02d-%s.diff", len(s.p.Diffs), diffFileName(rel)))
				if err := writeNewFile(d.Full, []byte(all)); err != nil {
					return fmt.Errorf("the whole difference of %s: %w", ShowWord(rel), err)
				}
			}
		}
		s.p.Diffs = append(s.p.Diffs, d)
	}
	return nil
}

// readRegular returns the content of rel in root. The file must be the regular
// file lstat sees, not a link or a FIFO, and no larger than limit. The open is
// non-blocking and refuses a final link, and the opened file is checked to be
// the one lstat saw, so a file swapped between the two is refused.
func readRegular(root *os.Root, rel string, limit int64) ([]byte, error) {
	before, err := lstatIn(root, rel)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ShowWord(rel), err)
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: want a regular file, not a link, a FIFO or a device", ShowWord(rel))
	}
	if before.Size() > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", ShowWord(rel), limit)
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|openFlags, 0)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ShowWord(rel), err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ShowWord(rel), err)
	}
	if !fi.Mode().IsRegular() || !os.SameFile(fi, before) {
		return nil, fmt.Errorf("%s: want the regular file that was checked, not a link, a FIFO or a file that changed", ShowWord(rel))
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ShowWord(rel), err)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", ShowWord(rel), limit)
	}
	return b, nil
}

// readDirUpTo returns up to n entries of the directory rel under root, sorted by
// name, read as readDirIn reads them: without blocking, and refusing a link or a
// file. The entries past n are not read.
func readDirUpTo(root *os.Root, rel string, n int) ([]fs.DirEntry, error) {
	f, err := openDir(root, rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ents, err := f.ReadDir(n)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", ShowWord(rel), err)
	}
	slices.SortFunc(ents, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return ents, nil
}

// readDirIn returns the entries of the directory rel under root, sorted by name
// as fs.ReadDir sorts them, without blocking on a FIFO or a device in rel's place.
// A rel that is not a directory, or is a link, is an error that names it.
func readDirIn(root *os.Root, rel string) ([]fs.DirEntry, error) {
	f, err := openDir(root, rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ents, err := f.ReadDir(-1)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ShowWord(rel), err)
	}
	slices.SortFunc(ents, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return ents, nil
}

// lstatIn returns the information of rel in root without following a link. Every
// element of rel above the last must be a real directory; the last is returned
// as it is, a link included.
func lstatIn(root *os.Root, rel string) (fs.FileInfo, error) {
	parts := strings.Split(rel, "/")
	for i := range parts {
		p := strings.Join(parts[:i+1], "/")
		fi, err := root.Lstat(p)
		if err != nil {
			return nil, err
		}
		if i == len(parts)-1 {
			return fi, nil
		}
		if !fi.IsDir() {
			return nil, fmt.Errorf("%s: want a directory, not a link or a file, on the way to %s", ShowWord(p), ShowWord(rel))
		}
	}
	return nil, errors.New("no path")
}
