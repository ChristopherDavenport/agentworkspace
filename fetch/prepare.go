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
	"slices"
	"strings"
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
}

const (
	defaultMaxFile    = 64 << 20
	defaultMaxFiles   = 1000
	defaultMaxEntries = 200000
	defaultMaxDepth   = 6
)

// withDefaults fills the zero fields.
func (o Options) withDefaults() Options {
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

	opt Options
}

// Diff is one copied file's difference from its content at HEAD.
type Diff struct {
	// Path is the file's path, relative to the project's root.
	Path string
	// Changed is how many lines the difference removes or adds.
	Changed int
	// Text is the difference, one line per changed line: "-" for a line HEAD has
	// and the copy does not, "+" for the reverse, with control bytes shown as
	// escapes. Empty when the file is unchanged.
	Text string
}

// Prepare copies the start files of req out of fsys into work, a directory that
// exists and is empty, and returns the prepared fetch. The walk never follows a
// link or opens a file that is not regular. A start file that is a link, a
// file over MaxFile, more than MaxFiles files, a host the Options do not allow,
// and a refusal of the request all fail the preparation. Each copy is diffed
// against its content at head. On an error the work directory is left as it
// is; the caller removes it.
func Prepare(fsys fs.FS, req Request, head Head, work string, opt Options) (*Prepared, error) {
	if err := req.Check(); err != nil {
		return nil, err
	}
	opt = opt.withDefaults()
	if opt.Hosts != nil {
		for _, h := range req.Hosts {
			if !slices.Contains(opt.Hosts, h) {
				return nil, fmt.Errorf("host %q is not allowed; the allowed hosts are %s", h, strings.Join(opt.Hosts, ", "))
			}
		}
	}
	entries, err := os.ReadDir(work)
	if err != nil {
		return nil, fmt.Errorf("the work directory: %w", err)
	}
	if len(entries) > 0 {
		return nil, fmt.Errorf("the work directory %s is not empty", work)
	}
	p := &Prepared{
		Request: req,
		Input:   filepath.Join(work, "input"),
		Staging: filepath.Join(work, "staging"),
		Files:   map[string]string{},
		opt:     opt,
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
	root, err := os.OpenRoot(p.Input)
	if err != nil {
		return nil, fmt.Errorf("the fetch's input: %w", err)
	}
	defer root.Close()
	s := &scan{fsys: fsys, root: root, p: p}
	if err := s.walk(".", 1); err != nil {
		return nil, err
	}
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
	fsys    fs.FS
	root    *os.Root
	p       *Prepared
	visited int
	seen    []string // the path of every regular file the walk met, copied or not
}

// walk visits the directory dir, slash-separated and relative to the project's
// root, whose entries are at depth. A link is never followed: one that a start
// or stub pattern names is refused, the rest are skipped.
func (s *scan) walk(dir string, depth int) error {
	ents, err := fs.ReadDir(s.fsys, dir)
	if err != nil {
		return fmt.Errorf("the project's %s: %w", dir, err)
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
		switch t := e.Type(); {
		case t&fs.ModeSymlink != 0:
			if s.starts(rel) || s.stubs(rel) {
				return fmt.Errorf("%s is a link: a fetch copies no link", rel)
			}
		case e.IsDir():
			if depth < s.p.opt.MaxDepth {
				if err := s.walk(rel, depth+1); err != nil {
					return err
				}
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
		}
		// Any other entry, such as a FIFO or a device, is skipped unopened.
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
// its sha256.
func (s *scan) copyStart(rel string) error {
	if len(s.p.Files) >= s.p.opt.MaxFiles {
		return fmt.Errorf("more than %d files match the fetch's start; a fetch copies no more than that", s.p.opt.MaxFiles)
	}
	f, err := s.fsys.Open(rel)
	if err != nil {
		return fmt.Errorf("%s: %w", rel, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("%s: %w", rel, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s: want a regular file, not a link, a FIFO or a device", rel)
	}
	if fi.Size() > s.p.opt.MaxFile {
		return fmt.Errorf("%s is larger than %d bytes", rel, s.p.opt.MaxFile)
	}
	b, err := io.ReadAll(io.LimitReader(f, s.p.opt.MaxFile+1))
	if err != nil {
		return fmt.Errorf("%s: %w", rel, err)
	}
	if int64(len(b)) > s.p.opt.MaxFile {
		return fmt.Errorf("%s is larger than %d bytes", rel, s.p.opt.MaxFile)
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
		if err := s.root.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("the fetch's copy of %s: %w", rel, err)
		}
	}
	f, err := s.root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("the fetch's copy of %s: %w", rel, err)
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("the fetch's copy of %s: %w", rel, err)
	}
	return nil
}

// refuse checks the request's refusals: a file whose presence refuses, and a
// copied file whose content holds a refusing string.
func (s *scan) refuse() error {
	r := s.p.Request.Refuse
	for _, p := range r.Exists {
		for _, rel := range s.seen {
			if matchPath(p, rel) {
				return fmt.Errorf("%s is present, which this fetch refuses", rel)
			}
		}
	}
	for _, p := range sortedKeys(r.Contains) {
		for _, rel := range sortedKeys(s.p.Files) {
			if !matchPath(p, rel) {
				continue
			}
			b, err := readRegular(s.root, rel, s.p.opt.MaxFile)
			if err != nil {
				return err
			}
			for _, str := range r.Contains[p] {
				if bytes.Contains(b, []byte(str)) {
					return fmt.Errorf("%s contains %q, which this fetch refuses", rel, str)
				}
			}
		}
	}
	return nil
}

// diffs diffs each copied file against its content at head, in path order.
func (s *scan) diffs(head Head) error {
	for _, rel := range sortedKeys(s.p.Files) {
		cur, err := readRegular(s.root, rel, s.p.opt.MaxFile)
		if err != nil {
			return err
		}
		var old []byte
		if head != nil {
			b, ok, err := head(rel)
			if err != nil {
				return fmt.Errorf("the content of %s at HEAD: %w", rel, err)
			}
			if ok {
				old = b
			}
		}
		d := Diff{Path: rel}
		if !bytes.Equal(old, cur) {
			d.Changed, d.Text = lineDiff(old, cur)
		}
		s.p.Diffs = append(s.p.Diffs, d)
	}
	return nil
}

// readRegular returns the content of rel in root. The file must be the regular
// file lstat sees, not a link or a FIFO, and no larger than limit.
func readRegular(root *os.Root, rel string, limit int64) ([]byte, error) {
	before, err := lstatIn(root, rel)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", rel, err)
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: want a regular file, not a link, a FIFO or a device", rel)
	}
	if before.Size() > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", rel, limit)
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|openNonblock, 0)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", rel, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", rel, err)
	}
	if !fi.Mode().IsRegular() || !os.SameFile(fi, before) {
		return nil, fmt.Errorf("%s: want the regular file that was checked, not a link, a FIFO or a file that changed", rel)
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", rel, err)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", rel, limit)
	}
	return b, nil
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
			return nil, fmt.Errorf("%s: want a directory, not a link or a file, on the way to %s", p, rel)
		}
	}
	return nil, errors.New("no path")
}
