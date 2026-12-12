package agentworkspace

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// ReadRooted is a Workspace that offers read roots: directories outside
// its root that a caller may read, never write, such as a module cache
// the workspace's processes read from. The roots are the workspace's
// own, spelled as its processes see them: a container's or a remote
// machine's module cache is its own, not this machine's, so a caller
// follows what the workspace offers rather than naming dirs of its own.
// It is optional: a workspace that offers none need not implement it.
// Whether a model may read one is the product's policy to decide; the
// workspace only says which roots it can serve and keeps a read inside
// the root it names.
type ReadRooted interface {
	Workspace
	// ReadRoots is the roots it offers, absolute and cleaned, a copy;
	// nil when there are none.
	ReadRoots() []string
	// ReadRootFS reads the files under dir, one of ReadRoots, with the
	// workspace's FS rules: names are fs.ValidPath names relative to
	// dir, opening never blocks, and a name that leaves dir (absolute,
	// "..", or a link out, into the workspace or another root as much
	// as anywhere else) is an error that errors.Is ErrOutside. A dir
	// that is not one of ReadRoots is ErrOutside too. What it returns
	// writes nothing: it is an fs.FS, never a Workspace, and the
	// workspace's own methods do not reach a read root at all.
	ReadRootFS(dir string) (fs.FS, error)
}

// ReadRootsOf is the read roots ws offers when it is ReadRooted, and
// nil otherwise.
func ReadRootsOf(ws Workspace) []string {
	if r, ok := ws.(ReadRooted); ok {
		return r.ReadRoots()
	}
	return nil
}

// WithReadRoots names directories outside the workspace that Local
// offers as read roots (ReadRooted): read through an os.Root opened on
// each at NewLocal, never written. Each dir must be absolute and an
// existing directory, or NewLocal fails: a root that cannot be served
// is refused at once, not skipped, so a misspelled dir is noticed;
// a product that lists dirs which may not exist (a module cache not
// made yet) checks before it passes them. NewLocal cleans each dir,
// resolves its links, drops a second spelling of the same directory,
// and refuses, by its given and its resolved path alike, a dir that is
// "/", the user's home ($HOME) or a directory above it; the workspace's
// root, a directory above it or one inside it; a WithFollowLinks dir,
// one above it or one inside it (those are written through); and a
// path with a ".ssh", ".aws" or ".gnupg" element.
//
// A read root is not part of the workspace: FS, WriteFile, Remove and a
// command's Dir treat a name that reaches one, through a link or
// otherwise, as they treat any other way out, ErrOutside. Only
// ReadRootFS reads it.
func WithReadRoots(dirs ...string) LocalOption {
	return func(c *localConfig) { c.read = append(c.read, dirs...) }
}

// secretDirs are path elements a read root may not hold: where a
// user's keys and cloud credentials live.
var secretDirs = []string{".ssh", ".aws", ".gnupg"}

// openReadRoots opens each dir WithReadRoots named, refusing the ones
// WithReadRoots says, against ws (the workspace's space) and follow
// (WithFollowLinks's).
func openReadRoots(dirs []string, ws space, follow []space) ([]space, error) {
	var out []space
	fail := func(err error) ([]space, error) {
		closeSpaces(out)
		return nil, err
	}
	var homes []string
	if h, err := os.UserHomeDir(); err == nil && filepath.IsAbs(h) {
		h = filepath.Clean(h)
		homes = append(homes, h)
		if r, err := filepath.EvalSymlinks(h); err == nil {
			homes = append(homes, r)
		}
	}
	for _, d := range dirs {
		if !filepath.IsAbs(d) {
			return fail(fmt.Errorf("agentworkspace: WithReadRoots needs an absolute directory, not %q", d))
		}
		d = filepath.Clean(d)
		real, err := filepath.EvalSymlinks(d)
		if err != nil {
			return fail(fmt.Errorf("agentworkspace: WithReadRoots: %w", err))
		}
		fi, err := os.Stat(real)
		if err != nil {
			return fail(fmt.Errorf("agentworkspace: WithReadRoots: %w", err))
		}
		if !fi.IsDir() {
			return fail(fmt.Errorf("agentworkspace: WithReadRoots: %s is not a directory", d))
		}
		if why := refusedRoot([]string{d, real}, homes, ws, follow); why != "" {
			return fail(fmt.Errorf("agentworkspace: WithReadRoots: %s %s", d, why))
		}
		if slices.ContainsFunc(out, func(s space) bool { return s.real == real }) {
			continue
		}
		root, err := os.OpenRoot(real)
		if err != nil {
			return fail(fmt.Errorf("agentworkspace: WithReadRoots: %w", err))
		}
		out = append(out, space{root: root, dir: d, real: real})
	}
	return out, nil
}

// refusedRoot says why a read root spelled as each of ps may not be
// one, or "" when it may.
func refusedRoot(ps, homes []string, ws space, follow []space) string {
	for _, p := range ps {
		if p == "/" {
			return "is the file system's root"
		}
		for _, c := range strings.Split(p, "/") {
			if slices.Contains(secretDirs, c) {
				return "holds " + c + ", which a read root may not"
			}
		}
		for _, h := range homes {
			if _, ok := under(p, h); ok {
				return "is the home directory or above it"
			}
		}
		if overlaps(p, ws) {
			return "is the workspace, above it or inside it"
		}
		for _, f := range follow {
			if overlaps(p, f) {
				return "is a WithFollowLinks dir, above one or inside one"
			}
		}
	}
	return ""
}

// overlaps reports whether p is s's dir (as given or resolved), above
// it or inside it.
func overlaps(p string, s space) bool {
	for _, b := range []string{s.dir, s.real} {
		if _, ok := under(p, b); ok {
			return true
		}
		if _, ok := under(b, p); ok {
			return true
		}
	}
	return false
}

var _ ReadRooted = (*Local)(nil)

// ReadRoots is the directories WithReadRoots named, absolute and
// cleaned, as given, in order, a copy; nil when there are none.
func (l *Local) ReadRoots() []string {
	var out []string
	for _, s := range l.read {
		out = append(out, s.dir)
	}
	return out
}

// ReadRootFS reads under dir, one of ReadRoots, spelled as given or by
// its resolved path, through the os.Root NewLocal opened on it. See
// ReadRooted.ReadRootFS.
func (l *Local) ReadRootFS(dir string) (fs.FS, error) {
	if filepath.IsAbs(dir) {
		dir = filepath.Clean(dir)
		for _, s := range l.read {
			if s.dir == dir || s.real == dir {
				return readRootFS{s.root}, nil
			}
		}
	}
	return nil, fmt.Errorf("%w: %s is not a read root", ErrOutside, dir)
}

// readRootFS is a read root's files, opened without blocking, through
// its root alone: a link out of it is ErrOutside, wherever it leads.
type readRootFS struct{ r *os.Root }

var (
	_ fs.StatFS     = readRootFS{}
	_ fs.ReadDirFS  = readRootFS{}
	_ fs.ReadLinkFS = readRootFS{}
)

func (f readRootFS) Open(name string) (fs.File, error) {
	if err := valid("open", name); err != nil {
		return nil, err
	}
	file, err := f.r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, outside(name, err)
	}
	return file, nil
}

func (f readRootFS) Stat(name string) (fs.FileInfo, error) {
	if err := valid("stat", name); err != nil {
		return nil, err
	}
	fi, err := f.r.Stat(name)
	return fi, outside(name, err)
}

func (f readRootFS) Lstat(name string) (fs.FileInfo, error) {
	if err := valid("lstat", name); err != nil {
		return nil, err
	}
	fi, err := f.r.Lstat(name)
	return fi, outside(name, err)
}

func (f readRootFS) ReadLink(name string) (string, error) {
	if err := valid("readlink", name); err != nil {
		return "", err
	}
	s, err := f.r.Readlink(name)
	return s, outside(name, err)
}

// ReadDir lists a directory, opened as one and without blocking.
func (f readRootFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if err := valid("readdir", name); err != nil {
		return nil, err
	}
	file, err := f.r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, outside(name, err)
	}
	defer file.Close()
	return file.ReadDir(-1)
}
