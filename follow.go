package agentworkspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// WithFollowLinks names directories outside the workspace that a
// symbolic link inside it may lead into and be followed, as though
// what it leads to were in the workspace: reads, listings, stats,
// writes (and the directories above them), removes and a command's
// Dir act through it. Each dir must be absolute and an existing
// directory; NewLocal cleans it, resolves its links and opens it as a
// root of its own, and refuses a dir that is relative, missing or not
// a directory. A link anywhere else out stays ErrOutside, as without
// the option. See Local for the rules a followed link keeps.
func WithFollowLinks(dirs ...string) LocalOption {
	return func(c *localConfig) { c.follow = append(c.follow, dirs...) }
}

// space is a directory Local acts in through a root of its own: the
// workspace's, at index 0, then each WithFollowLinks dir.
type space struct {
	root *os.Root
	dir  string // as given, absolute and cleaned
	real string // dir with its links resolved
}

// openSpaces opens each dir WithFollowLinks named as a space.
func openSpaces(dirs []string) ([]space, error) {
	var out []space
	fail := func(err error) ([]space, error) {
		for _, s := range out {
			s.root.Close()
		}
		return nil, err
	}
	for _, d := range dirs {
		if !filepath.IsAbs(d) {
			return fail(fmt.Errorf("agentworkspace: WithFollowLinks needs an absolute directory, not %q", d))
		}
		d = filepath.Clean(d)
		real, err := filepath.EvalSymlinks(d)
		if err != nil {
			return fail(fmt.Errorf("agentworkspace: WithFollowLinks: %w", err))
		}
		fi, err := os.Stat(real)
		if err != nil {
			return fail(fmt.Errorf("agentworkspace: WithFollowLinks: %w", err))
		}
		if !fi.IsDir() {
			return fail(fmt.Errorf("agentworkspace: WithFollowLinks: %s is not a directory", d))
		}
		root, err := os.OpenRoot(real)
		if err != nil {
			return fail(fmt.Errorf("agentworkspace: WithFollowLinks: %w", err))
		}
		out = append(out, space{root: root, dir: d, real: real})
	}
	return out, nil
}

// FollowLinks is the directories WithFollowLinks named, absolute and
// cleaned, in the order given, a copy; nil when there are none. A link
// inside the workspace that leads into one of them, spelled as given
// or by its resolved path, is followed; see Local.
func (l *Local) FollowLinks() []string {
	var out []string
	for _, s := range l.spaces[1:] {
		out = append(out, s.dir)
	}
	return out
}

// DirFollower is an FS that follows some symbolic links to directories
// outside its root, and says which of them a walk of it may enter.
// Local's FS is one.
type DirFollower interface {
	fs.FS
	// FollowsDir reports whether name is a symbolic link that a walk from
	// the root enters as the directory it leads to: one that leads to a
	// directory the FS follows links into, met with no link above it on
	// name's path. A link to a directory of the FS's own is not one, since
	// a walk meets that directory by its own name, and nor is one that
	// leads to the root or above it. As a link inside a directory entered
	// this way is not one either, a walk that enters only these ends.
	FollowsDir(name string) bool
}

// FollowsDir is fsys's FollowsDir when it is a DirFollower, and false
// otherwise, so a walk that asks it follows no link of any other FS.
func FollowsDir(fsys fs.FS, name string) bool {
	f, ok := fsys.(DirFollower)
	return ok && f.FollowsDir(name)
}

var _ DirFollower = localFS{}

// FollowsDir reports whether name is a link, with none above it, into a
// WithFollowLinks dir, and what it leads to is a directory apart from the
// workspace: not its root, above it or inside it.
func (f localFS) FollowsDir(name string) bool {
	l := f.l
	if len(l.spaces) == 1 || !fs.ValidPath(name) || name == "." {
		return false
	}
	for i := range name {
		if name[i] == '/' {
			if fi, err := l.root.Lstat(name[:i]); err != nil || !fi.IsDir() {
				return false
			}
		}
	}
	if fi, err := l.root.Lstat(name); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		return false
	}
	sp, rel, err := l.resolve(name, true)
	if err != nil || sp == &l.spaces[0] || overlaps(filepath.Join(sp.real, rel), l.spaces[0]) {
		return false
	}
	fi, err := sp.root.Stat(rel)
	return err == nil && fi.IsDir()
}

// maxHops is how many links one name may go through, as Linux's
// MAXSYMLINKS.
const maxHops = 40

// at acts on name through the workspace's root, and, when the root
// refuses it as a name that leaves and links may be followed, through
// the root of the space name leads to (resolve's). last is whether
// the act follows a link in name's last element.
func (l *Local) at(name string, last bool, do func(r *os.Root, rel string) error) error {
	err := do(l.root, name)
	if len(l.spaces) == 1 || !escapes(err) {
		return outside(name, err)
	}
	sp, rel, err := l.resolve(name, last)
	if err != nil {
		return err
	}
	return outside(name, do(sp.root, rel))
}

// resolve follows name's links, element by element, through the roots
// of the spaces: a link's target is read through the root of the space
// it is in, and one that leads (absolute, or relative climbing out of
// its space) into the workspace or a followed dir goes on in that
// space; one that leads anywhere else is ErrOutside. It returns the
// space name ends in and the name there, every link before the last
// element followed (and that one too when last). A name that does not
// exist past some element is given with the rest as it is, for the
// act to fail or create. Where a link leads is only ever read through
// a root, and what resolve returns is acted on through one, so a link
// changed in between leads the act nowhere but inside some space.
func (l *Local) resolve(name string, last bool) (*space, string, error) {
	sp := &l.spaces[0]
	var done []string // sp's elements walked, none a link
	limbo := ""       // an absolute path in no space, while the walk is there
	todo := strings.Split(name, "/")
	hops := 0
	// enter moves the walk from limbo into the space p is in, if any.
	enter := func(p string) {
		if s, rel, ok := l.spaceOf(p); ok {
			sp, done, limbo = s, split(rel), ""
		} else {
			limbo = p
		}
	}
	for len(todo) > 0 {
		c := todo[0]
		todo = todo[1:]
		switch {
		case c == "" || c == ".":
			continue
		case limbo != "":
			// Above every space, spelled by name alone: what is acted
			// on is still inside the space the walk comes into.
			if c == ".." {
				enter(filepath.Dir(limbo))
			} else {
				enter(filepath.Join(limbo, c))
			}
			continue
		case c == "..":
			if len(done) > 0 {
				done = done[:len(done)-1]
			} else {
				enter(filepath.Dir(sp.real))
			}
			continue
		case len(todo) == 0 && !last:
			done = append(done, c)
			continue
		}
		p := strings.Join(append(slices.Clone(done), c), "/")
		fi, err := sp.root.Lstat(p)
		if err != nil {
			// Missing, or not a directory: the act says which.
			done = append(append(done, c), todo...)
			todo = nil
			continue
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			done = append(done, c)
			continue
		}
		if hops++; hops > maxHops {
			return nil, "", &fs.PathError{Op: "resolve", Path: name, Err: syscall.ELOOP}
		}
		target, err := sp.root.Readlink(p)
		if err != nil {
			return nil, "", outside(name, err)
		}
		todo = append(split(target), todo...)
		if filepath.IsAbs(target) {
			done = nil
			enter("/")
		}
	}
	if limbo != "" {
		return nil, "", fmt.Errorf("%w: %s", ErrOutside, name)
	}
	if len(done) == 0 {
		return sp, ".", nil
	}
	return sp, strings.Join(done, "/"), nil
}

// spaceOf is the space p, an absolute path, is in, spelled by the
// space's dir as given or by its resolved path, and p's name there:
// the longest such dir's, so a followed dir inside the workspace, or
// the workspace inside a followed dir, is its own.
func (l *Local) spaceOf(p string) (*space, string, bool) {
	var best *space
	var rel string
	n := -1
	for i := range l.spaces {
		s := &l.spaces[i]
		for _, base := range []string{s.dir, s.real} {
			if r, ok := under(base, p); ok && len(base) > n {
				best, rel, n = s, r, len(base)
			}
		}
	}
	return best, rel, best != nil
}

// under is p's name under base, both absolute and cleaned, when p is
// base or below it.
func under(base, p string) (string, bool) {
	switch {
	case p == base:
		return ".", true
	case base == "/":
		return p[1:], true
	case strings.HasPrefix(p, base+"/"):
		return p[len(base)+1:], true
	}
	return "", false
}

// split is a slash-separated path's elements, empty and "." ones out.
func split(p string) []string {
	var out []string
	for _, c := range strings.Split(p, "/") {
		if c != "" && c != "." {
			out = append(out, c)
		}
	}
	return out
}

// escapes reports whether err is a root's refusal of a name that
// leaves it.
func escapes(err error) bool {
	return err != nil && strings.Contains(err.Error(), "path escapes from parent")
}

// closeSpaces closes the followed dirs' roots.
func closeSpaces(spaces []space) error {
	var errs []error
	for _, s := range spaces {
		errs = append(errs, s.root.Close())
	}
	return errors.Join(errs...)
}
