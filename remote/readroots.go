package remote

// The client's read roots: the served workspace's, read over the wire.

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"

	"github.com/ChristopherDavenport/agentworkspace"
)

// Every client Dial returns is an agentworkspace.ReadRooted, whatever
// the server offers, as Dial picks its types by what the principal may
// start alone: ReadRoots, and so agentworkspace.ReadRootsOf, tells
// whether there are roots, and is nil when the server offers none,
// predates them or the principal lacks read.
var _ agentworkspace.ReadRooted = (*Client)(nil)

// ReadRoots is the read roots the server said at Dial the served
// workspace offers, spelled as it spells them, a copy; nil when there
// are none, which is what a principal without read, or a server that
// predates read roots, is told.
func (c *Client) ReadRoots() []string {
	var out []string
	for _, r := range c.info.ReadRoots {
		out = append(out, r.Dir)
	}
	return out
}

// ReadRootFS reads under dir, one of ReadRoots as it spells it, over
// the read roots' routes, which the served workspace's ReadRootFS
// answers, so a name is kept inside dir on the serving side. It
// implements fs.StatFS and fs.ReadDirFS, and fs.ReadLinkFS when the
// served root's FS does, and reads as FS does. A dir that is not one
// of ReadRoots is agentworkspace.ErrOutside, asking nothing.
func (c *Client) ReadRootFS(dir string) (fs.FS, error) {
	for _, r := range c.info.ReadRoots {
		if r.Dir != "" && r.Dir == dir {
			f := clientFS{c: c, root: r.Dir}
			if r.Links {
				return linkFS{f}, nil
			}
			return f, nil
		}
	}
	return nil, fmt.Errorf("%w: %s is not a read root", agentworkspace.ErrOutside, filepath.Clean(dir))
}

// soundRoots is the roots a server named that are absolute and clean,
// each once, as ReadRooted's are: one that is not is dropped, never
// asked for.
func soundRoots(roots []readRoot) []readRoot {
	var out []readRoot
	for _, r := range roots {
		if !filepath.IsAbs(r.Dir) || filepath.Clean(r.Dir) != r.Dir || slices.ContainsFunc(out, func(o readRoot) bool { return o.Dir == r.Dir }) {
			continue
		}
		out = append(out, r)
	}
	return out
}
