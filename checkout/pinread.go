package checkout

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace"
)

// The docker maker is a PinReader.
var _ agentworkspace.PinReader = (*DockerMaker)(nil)

// KeptRuns is how many runs' output a place keeps (DockerOptions.MaxKeptRuns with its
// default applied): a server that names the paths of a run's output says how long they
// live by it.
func (m *DockerMaker) KeptRuns() int { return m.o.MaxKeptRuns }

// PinHas reports, for each path, whether the pin of the running place from holds a file
// there. It reads the pin repositories on the host (git cat-file --batch-check, one call
// for each repository), and no container.
func (m *DockerMaker) PinHas(ctx context.Context, from string, paths []string) ([]bool, error) {
	if len(paths) > agentworkspace.MaxPinPaths {
		return nil, fmt.Errorf("checkout: %d paths, at most %d a call", len(paths), agentworkspace.MaxPinPaths)
	}
	for _, p := range paths {
		if p == "" || !filepath.IsLocal(p) || filepath.Clean(p) != p || strings.ContainsAny(p, "\x00\n\\") ||
			strings.HasPrefix(p, "/") {
			return nil, fmt.Errorf("checkout: pin path %q is not a local, clean path", p)
		}
		for _, seg := range strings.Split(p, "/") {
			if seg == ".git" {
				return nil, fmt.Errorf("checkout: pin path %q names a .git element", p)
			}
		}
	}
	if !placeIDPattern.MatchString(from) {
		return nil, fmt.Errorf("checkout: place id %q is not twelve lowercase hex digits", from)
	}
	release, err := m.takeTurn(ctx, from)
	if err != nil {
		return nil, err
	}
	defer release()
	lp, mf, err := m.place(ctx, from)
	if err != nil {
		return nil, err
	}
	switch {
	case !mf.Made:
		return nil, notDerivable("the place's Make did not finish")
	case mf.Mode == rwModeName:
		return nil, notDerivable("the place is in rw mode, which has no pin")
	case mf.Returning || mf.Rerun || mf.Abandoning || mf.Abandoned || mf.Ended || lp.c == nil || lp.ended:
		return nil, notDerivable("the place is not running")
	}
	dir, err := m.placeDir(from)
	if err != nil {
		return nil, err
	}
	// Each path belongs to the repository with the longest path that holds it, so a
	// file of a nested repository is read from that repository's pin.
	type item struct {
		i    int
		rest string
	}
	byRepo := map[int][]item{}
	for i, p := range paths {
		best, bestLen, bestRest := -1, -1, ""
		for k, rc := range mf.Repos {
			rel := filepath.ToSlash(relTo(mf.Location, rc.Path))
			rest := p
			if rel != "." {
				var ok bool
				if rest, ok = strings.CutPrefix(p, rel+"/"); !ok {
					continue
				}
			}
			if len(rel) > bestLen {
				best, bestLen, bestRest = k, len(rel), rest
			}
		}
		if best >= 0 { // a path outside every repository is in no pin
			byRepo[best] = append(byRepo[best], item{i, bestRest})
		}
	}
	out := make([]bool, len(paths))
	for k, items := range byRepo {
		rc := mf.Repos[k]
		if rc.PinFrom || !rc.Pin {
			return nil, fmt.Errorf("%w: %s has no pin of the person's", agentworkspace.ErrNoPin, rc.Path)
		}
		var in bytes.Buffer
		for _, it := range items {
			in.WriteString(pinRef + ":" + it.rest + "\n")
		}
		res, err := m.o.Git.RunInput(ctx, pinPathOf(dir, rc.Clone), &in, "cat-file", "--batch-check=%(objecttype)")
		if err != nil {
			return nil, fmt.Errorf("checkout: read the pin of %s: %w", rc.Path, err)
		}
		lines := strings.Split(strings.TrimSuffix(string(res), "\n"), "\n")
		if len(lines) != len(items) {
			return nil, fmt.Errorf("checkout: read the pin of %s: git answered %d lines for %d paths", rc.Path, len(lines), len(items))
		}
		for n, line := range lines {
			// A file is a blob (a regular file or a link); a tree, a commit (a gitlink)
			// and a missing path are not.
			out[items[n].i] = line == "blob"
		}
	}
	return out, nil
}
