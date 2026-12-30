package checkout

// Run: a plan run over a snapshot of a running place, in one-shot containers, and
// the host layout that comes first. The design is docs/derive.md, "Running a
// plan".

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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

	"github.com/ChristopherDavenport/agentworkspace"
)

// runsDir is the directory under a place's state directory that keeps the output
// of its runs, one directory for each, numbered by the manifest's Runs.
const runsDir = "runs"

// planPatterns are a plan's restore and remove patterns, parsed.
type planPatterns struct {
	restore, remove []agentworkspace.RestorePattern
}

// validatePlan checks a plan against what this maker allows and against the
// repositories it will run over, before anything is made: the bounds, the
// placeholder only in commands and environment, and each restore and remove
// pattern naming paths inside a repository of the place. The error names the field.
func (m *DockerMaker) validatePlan(plan agentworkspace.Plan, src Manifest) (planPatterns, error) {
	var pp planPatterns
	if plan.MaxOutputBytes > m.o.MaxPlanOutput {
		return pp, fmt.Errorf("checkout: plan max_output_bytes %d is over the maker's %d", plan.MaxOutputBytes, m.o.MaxPlanOutput)
	}
	if d := time.Duration(plan.TimeoutSeconds) * time.Second; d > m.o.PlanTimeout {
		return pp, fmt.Errorf("checkout: plan timeout_seconds %d is over the maker's %v", plan.TimeoutSeconds, m.o.PlanTimeout)
	}
	for _, step := range []struct {
		name string
		cmds []agentworkspace.PlanCommand
	}{{"build", plan.Build}, {"run", plan.Run}} {
		for i, c := range step.cmds {
			if strings.Contains(c.Dir, agentworkspace.PlanOut) {
				return pp, fmt.Errorf("checkout: plan %s command %d dir %q: %s is for commands and environment only", step.name, i, c.Dir, agentworkspace.PlanOut)
			}
			for name := range c.Env {
				if strings.Contains(name, agentworkspace.PlanOut) {
					return pp, fmt.Errorf("checkout: plan %s command %d environment name %q: %s is for values only", step.name, i, name, agentworkspace.PlanOut)
				}
			}
		}
	}
	for _, f := range []struct {
		field string
		in    []string
		out   *[]agentworkspace.RestorePattern
	}{{"restore", plan.Restore, &pp.restore}, {"remove", plan.Remove, &pp.remove}} {
		for _, p := range f.in {
			rp, err := agentworkspace.ParseRestore(p)
			if err != nil {
				return pp, fmt.Errorf("checkout: plan %s pattern: %w", f.field, err)
			}
			if anchor, ok := rp.Anchor(); ok && !insideARepo(anchor, src) {
				return pp, fmt.Errorf("checkout: plan %s pattern %q names no path inside a repository of the place", f.field, p)
			}
			*f.out = append(*f.out, rp)
		}
	}
	return pp, nil
}

// insideARepo reports whether the location-relative path p lies inside one of the
// place's repositories.
func insideARepo(p string, src Manifest) bool {
	for _, r := range src.Repos {
		rel := relTo(src.Location, r.Path)
		if rel == "." || p == rel || strings.HasPrefix(p, rel+"/") {
			return true
		}
	}
	return false
}

// matchAny reports whether any of the patterns names the location-relative path p.
func matchAny(ps []agentworkspace.RestorePattern, p string) bool {
	for _, q := range ps {
		if q.Matches(p) {
			return true
		}
	}
	return false
}

// treePath is a path inside a repository, relative to it, and what the tree holds
// there: its git mode and object.
type treeEntry struct {
	path, mode, oid string
}

// listTree is every entry of the tree-ish in the host-only repository repo, with
// its path relative to the repository. A path with a .git element, one that is not
// local and clean, or one with a control character is left out: the repository was
// written by an agent or by the person, and what names a path is never trusted.
func listTree(ctx context.Context, g *Git, repo, treeish string) ([]treeEntry, error) {
	out, err := g.Run(ctx, repo, "ls-tree", "-r", "-z", "--full-tree", treeish)
	if err != nil {
		return nil, err
	}
	var entries []treeEntry
	for _, rec := range strings.Split(string(out), "\x00") {
		meta, p, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 {
			continue
		}
		if !filepath.IsLocal(p) || path.Clean(p) != p || strings.IndexFunc(p, func(r rune) bool { return r < ' ' || r == 0x7f }) >= 0 ||
			slices.Contains(strings.Split(p, "/"), ".git") {
			continue
		}
		entries = append(entries, treeEntry{path: p, mode: f[0], oid: f[2]})
	}
	return entries, nil
}

// removePaths removes each path through root, which opens the run's clone: a link
// in the way cannot lead out of it.
func removePaths(root *os.Root, paths []string) error {
	for _, p := range paths {
		if err := root.RemoveAll(p); err != nil {
			return fmt.Errorf("checkout: remove %s: %w", p, err)
		}
	}
	return nil
}

// restoreFile writes the file the pin holds at p over the tree through root. A
// parent of p that is a link or a file is replaced by a real directory first, and
// whatever is at p goes. The file is created exclusively and without blocking.
func restoreFile(root *os.Root, p, mode string, content []byte) error {
	parts := strings.Split(p, "/")
	for i := 1; i < len(parts); i++ {
		dir := strings.Join(parts[:i], "/")
		fi, err := root.Lstat(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return err
		case fi.IsDir():
			continue
		default:
			if err := root.RemoveAll(dir); err != nil {
				return err
			}
		}
		if err := root.Mkdir(dir, 0o755); err != nil {
			return err
		}
	}
	if err := root.RemoveAll(p); err != nil {
		return err
	}
	if mode == modeSymlink {
		return root.Symlink(string(content), p)
	}
	perm := fs.FileMode(0o644)
	if mode == "100755" {
		perm = 0o755
	}
	f, err := root.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NONBLOCK, perm)
	if err != nil {
		return err
	}
	_, werr := f.Write(content)
	return errors.Join(werr, f.Close())
}

// runPlace is what a run holds while it lasts: its own state directory, locked for
// the run's life and counted against the cap, with the derived clones the plan runs
// over, and the directory that keeps its output.
type runPlace struct {
	id, dir string
	lock    *Lock
	srcID   string
	src     Manifest
	srcDir  string
	n       int    // the run's number
	keep    string // StateDir/<from>/runs/<n>
	repos   []ManifestRepo
	plan    derivePlan
	res     agentworkspace.RunResult
	// baselineDir is the baseline the per-place caches of the build lie over, or "".
	baselineDir, baselineKey string
	baselineRes              baselineResult
	// pats is the plan's patterns, and pins, by clone, the entries of the pin that
	// Restore names: what the tree is held to, before the build step and after it.
	pats planPatterns
	pins map[string][]treeEntry
	// svc is the services of the run, reserved against MaxHeld by prepareRun and given back
	// by discard; its network and containers are the execute's, ended when it returns.
	svc *servicePlan
	// serial is the run-serialising turn of the source, given back by discard.
	serial func()
}

// prepareRun does what a run does before any container: it checks the plan,
// snapshots the place from, builds the baseline the plan names, makes the run's
// directory with a derived clone of each repository, and lays each clone out:
// the paths the plan removes, then the paths it restores from the pin. It returns
// the run with its result's Restored, Removed, Changed, NoPin and Notes set. On
// error nothing is left. The caller ends the run with discard.
func (m *DockerMaker) prepareRun(ctx context.Context, from string, plan agentworkspace.Plan) (_ *runPlace, err error) {
	if cerr := plan.Check(); cerr != nil {
		return nil, fmt.Errorf("checkout: the plan is refused: %w", cerr)
	}
	if !placeIDPattern.MatchString(from) {
		return nil, fmt.Errorf("checkout: place id %q is not twelve lowercase hex digits", from)
	}
	stateDir, err := resolvedDir(m.o.StateDir)
	if err != nil {
		return nil, err
	}
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return nil, err
	}
	// Runs on one place go one at a time. This is not the place's own turn, which
	// the snapshot takes for itself: a run holds that no longer than the snapshot.
	serial, err := m.takeTurn(ctx, "run:"+from)
	if err != nil {
		return nil, err
	}
	rp := &runPlace{srcID: from, serial: serial}
	defer func() {
		if err != nil {
			err = errors.Join(err, rp.discard(context.WithoutCancel(ctx), m))
		}
	}()

	src, dplan, snaps, tmp, err := m.snapshotSource(ctx, from, "", stateDir, agentworkspace.DeriveRequest{Baseline: plan.Baseline})
	defer func() { err = errors.Join(err, tmp.remove()) }()
	if err != nil {
		return nil, err
	}
	pats, err := m.validatePlan(plan, src)
	if err != nil {
		return nil, err
	}
	rp.src, rp.plan = src, dplan
	if rp.svc, err = m.runServices(src, plan.Services); err != nil {
		return nil, err
	}
	// The tree the run is of: the snapshots' own, when every one was named by the
	// recorded rules, else none.
	named := len(snaps) > 0
	for _, sn := range snaps {
		named = named && sn.snap.Named
	}
	if named {
		for _, sn := range snaps {
			rp.res.Trees = append(rp.res.Trees, agentworkspace.RepoTree{Path: relTo(src.Location, sn.rc.Path), Tree: sn.snap.Tree})
		}
	} else {
		rp.res.Notes = append(rp.res.Notes, "the place was made before trees had names, so the run has no tree name")
	}
	rp.srcDir, err = m.placeDir(from)
	if err != nil {
		return nil, err
	}
	for _, rc := range src.Repos {
		if rc.PinFrom {
			rp.res.NoPin = true
			if len(plan.Restore) > 0 {
				return nil, fmt.Errorf("%w: %s was resumed from a branch an agent wrote, so nothing is restored from it", agentworkspace.ErrNoPin, rc.Path)
			}
		}
	}
	if plan.Baseline != nil {
		rp.baselineKey, rp.baselineDir, rp.baselineRes, err = m.baselineFor(ctx, src, tmp.dir, stateDir, lockDir, plan.Baseline)
		if err != nil {
			return nil, err
		}
		if note := baselineNote(rp.baselineRes); note != "" {
			rp.res.Notes = append(rp.res.Notes, note)
		}
	}
	if rp.n, err = m.nextRun(ctx, from, rp.srcDir); err != nil {
		return nil, err
	}
	rp.keep = filepath.Join(rp.srcDir, runsDir, strconv.Itoa(rp.n))
	// The place's directory is opened, not made: a place that has ended has none,
	// and a run never makes it again.
	srcRoot, err := os.OpenRoot(rp.srcDir)
	if err != nil {
		return nil, fmt.Errorf("checkout: place %s has ended: %w", from, err)
	}
	err = srcRoot.MkdirAll(runsDir+"/"+strconv.Itoa(rp.n), 0o700)
	srcRoot.Close()
	if err != nil {
		return nil, err
	}

	// The run's own directory, under the state lock with the cap checked.
	stateLock, err := lockStateWait(ctx, stateDir)
	if err != nil {
		return nil, err
	}
	if err = m.checkCap(stateDir); err != nil {
		return nil, errors.Join(err, stateLock.Unlock())
	}
	if rp.id, err = newPlaceID(); err != nil {
		return nil, errors.Join(err, stateLock.Unlock())
	}
	rp.dir = filepath.Join(stateDir, rp.id)
	if err = os.Mkdir(rp.dir, 0o700); err != nil {
		return nil, errors.Join(err, stateLock.Unlock())
	}
	if rp.lock, err = LockDir(rp.dir); err != nil {
		os.Remove(rp.dir)
		return nil, errors.Join(err, stateLock.Unlock())
	}
	if err = WriteManifest(rp.dir, Manifest{
		ID: rp.id, Location: src.Location, DerivedFrom: from, Run: true,
		ImageID: src.ImageID, Runtime: src.Runtime, User: src.User, Limits: dplan.limits,
		BaselineKey: rp.baselineKey,
	}); err != nil {
		return nil, errors.Join(err, stateLock.Unlock())
	}
	if err = stateLock.Unlock(); err != nil {
		return nil, err
	}
	if err = moveLayers(filepath.Join(tmp.dir, fetchedDir), filepath.Join(rp.dir, fetchedDir)); err != nil {
		return nil, err
	}

	var forbidden []string
	for _, s := range snaps {
		forbidden = append(forbidden, s.rc.Clone, filepath.Join(rp.dir, clonesDir, filepath.Base(s.rc.Clone)))
	}
	for _, s := range snaps {
		cloneDir := filepath.Join(rp.dir, clonesDir, filepath.Base(s.rc.Clone))
		rc, derr := m.deriveRepo(ctx, rp.id, rp.dir, tmp.dir, cloneDir, s, forbidden)
		if derr != nil {
			return nil, derr
		}
		rp.repos = append(rp.repos, rc)
	}
	rp.pats, rp.pins = pats, map[string][]treeEntry{}
	if err = rp.layOut(ctx, m); err != nil {
		return nil, err
	}
	return rp, nil
}

// nextRun counts a run on the place from, in its manifest, under its turn, and
// returns the run's number.
func (m *DockerMaker) nextRun(ctx context.Context, from, srcDir string) (int, error) {
	release, err := m.takeTurn(ctx, from)
	if err != nil {
		return 0, err
	}
	defer release()
	n := 0
	if err := UpdateManifest(srcDir, func(mf *Manifest) { mf.Runs++; n = mf.Runs }); err != nil {
		return 0, err
	}
	return n, nil
}

// layOut lays each of the run's clones out: removes the paths the plan removes, then
// restores the paths it restores from the pin, and records what differs from the
// pin. All writes go through an os.Root on the clone. The patterns are relative to
// the location.
func (rp *runPlace) layOut(ctx context.Context, m *DockerMaker) error {
	pats := rp.pats
	for _, rc := range rp.repos {
		rel := relTo(rp.src.Location, rc.Path)
		at := func(p string) string { // a path of the repository, relative to the location
			if rel == "." {
				return p
			}
			return path.Join(filepath.ToSlash(rel), p)
		}
		quar := filepath.Join(rp.dir, quarantineDir, filepath.Base(rc.Clone)+".git")
		pin := pinPathOf(rp.dir, rc.Clone)
		current, err := listTree(ctx, m.o.Git, quar, rc.Snapshot)
		if err != nil {
			return fmt.Errorf("checkout: list the tree of %s: %w", rc.Path, err)
		}
		root, err := os.OpenRoot(rc.Clone)
		if err != nil {
			return err
		}
		var removed []string
		for _, e := range current {
			if matchAny(pats.remove, at(e.path)) {
				removed = append(removed, e.path)
			}
		}
		if len(pats.restore) > 0 {
			var pinned []treeEntry
			pinned, err = listTree(ctx, m.o.Git, pin, pinRef)
			rp.pins[rc.Clone] = slices.DeleteFunc(pinned, func(e treeEntry) bool {
				return !matchAny(pats.restore, at(e.path)) || (e.mode != "100644" && e.mode != "100755" && e.mode != modeSymlink)
			})
		}
		if err == nil {
			err = removePaths(root, removed)
		}
		for _, p := range removed {
			rp.res.Removed = append(rp.res.Removed, at(p))
		}
		var gone, written []string
		if err == nil {
			if gone, written, err = rp.hold(ctx, m, rc, root, false); err != nil {
				err = fmt.Errorf("checkout: %w", err)
			}
		}
		rp.res.Removed, rp.res.Restored = append(rp.res.Removed, gone...), append(rp.res.Restored, written...)
		root.Close()
		if err != nil {
			return err
		}
		// A path that matches a restore pattern but that the pin does not hold (a new
		// test file) is kept as the agent left it, so it is a change, not a restoration.
		restored := map[string]bool{}
		for _, r := range rp.res.Restored {
			restored[r] = true
		}
		// What differs from the pin outside what was restored, by git on the host,
		// from the trees the snapshot and the pin hold.
		if _, err := m.o.Git.Run(ctx, quar, fsckFetch("+"+pinRef+":refs/derive/pin", pin)...); err != nil {
			return fmt.Errorf("checkout: compare %s with the pin: %w", rc.Path, err)
		}
		out, err := m.o.Git.Run(ctx, quar, "diff-tree", "-r", "--no-renames", "--name-only", "-z", "refs/derive/pin^{tree}", rc.Snapshot+"^{tree}")
		if err != nil {
			return fmt.Errorf("checkout: compare %s with the pin: %w", rc.Path, err)
		}
		for _, p := range strings.Split(string(out), "\x00") {
			if p == "" || !filepath.IsLocal(p) || slices.Contains(strings.Split(p, "/"), ".git") || restored[at(p)] {
				continue
			}
			rp.res.Changed = append(rp.res.Changed, at(p))
		}
	}
	slices.Sort(rp.res.Changed)
	slices.Sort(rp.res.Restored)
	slices.Sort(rp.res.Removed)
	return nil
}

// layOutAgain holds the tree to the plan again after the build step, which may
// run project code, and returns the paths it changed, relative to the location.
func (rp *runPlace) layOutAgain(ctx context.Context, m *DockerMaker) ([]string, error) {
	var changed []string
	for _, rc := range rp.repos {
		root, err := os.OpenRoot(rc.Clone)
		if err != nil {
			return nil, err
		}
		gone, written, err := rp.hold(ctx, m, rc, root, true)
		root.Close()
		if err != nil {
			return nil, fmt.Errorf("checkout: after the build step: %w", err)
		}
		changed = append(append(changed, gone...), written...)
	}
	slices.Sort(changed)
	return changed, nil
}

// hold takes out the file or link at each literal path of Remove in rc's clone,
// a directory there staying, and then writes the files Restore names as the pin
// has them. A literal path is looked up as a program would, through the links in
// the tree. A path Restore writes is not taken out. With differing, a file that is
// as the pin has it is not touched, so that a build tool does not take it for a new
// one. It returns the paths taken out and written, relative to the location.
func (rp *runPlace) hold(ctx context.Context, m *DockerMaker, rc ManifestRepo, root *os.Root, differing bool) (gone, written []string, err error) {
	rel, pins := filepath.ToSlash(relTo(rp.src.Location, rc.Path)), rp.pins[rc.Clone]
	for _, r := range rp.pats.remove {
		full := r.String()
		if anchor, ok := r.Anchor(); !ok || anchor != full {
			continue
		}
		p, inside := full, rel == "."
		if !inside {
			p, inside = strings.CutPrefix(full, rel+"/")
		}
		if !inside || slices.ContainsFunc(pins, func(e treeEntry) bool { return e.path == p }) {
			continue
		}
		fi, err := root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || (err == nil && fi.IsDir()) {
			continue
		}
		if err == nil {
			err = root.Remove(p)
		}
		if err != nil {
			return gone, nil, fmt.Errorf("remove %s: %w", full, err)
		}
		gone = append(gone, full)
	}
	for _, e := range pins {
		full := path.Join(rel, e.path)
		if differing {
			same, err := asPinned(ctx, root, e)
			if err != nil {
				return gone, written, fmt.Errorf("restore %s: %w", full, err)
			}
			if same {
				continue
			}
		}
		content, err := m.o.Git.Run(ctx, pinPathOf(rp.dir, rc.Clone), "cat-file", "blob", e.oid)
		if err == nil {
			err = restoreFile(root, e.path, e.mode, content)
		}
		if err != nil {
			return gone, written, fmt.Errorf("restore %s: %w", full, err)
		}
		written = append(written, full)
	}
	return gone, written, nil
}

// asPinned reports whether the tree holds e as restoreFile writes it, under real
// directories: the same kind, executable bit and content, by its git object id. ctx
// bounds the reading: a build can leave a file of any size.
func asPinned(ctx context.Context, root *os.Root, e treeEntry) (bool, error) {
	var fi fs.FileInfo
	for i, c := range e.path + "/" {
		if c != '/' {
			continue
		}
		var err error
		if fi, err = root.Lstat(e.path[:i]); errors.Is(err, fs.ErrNotExist) {
			return false, nil
		} else if err != nil {
			return false, err
		}
		if i < len(e.path) && !fi.IsDir() {
			return false, nil
		}
	}
	h := sha1.New()
	if len(e.oid) == 2*sha256.Size {
		h = sha256.New()
	}
	switch {
	case e.mode == modeSymlink && fi.Mode()&fs.ModeSymlink != 0:
		target, err := root.Readlink(e.path)
		if err != nil {
			return false, err
		}
		fmt.Fprintf(h, "blob %d\x00%s", len(target), target)
	case e.mode != modeSymlink && fi.Mode().IsRegular() && (fi.Mode()&0o100 != 0) == (e.mode == "100755"):
		f, err := root.OpenFile(e.path, os.O_RDONLY|syscallNonblock, 0)
		if errors.Is(err, fs.ErrPermission) {
			return false, nil // made unreadable: written again
		}
		if err != nil {
			return false, err
		}
		defer f.Close()
		fmt.Fprintf(h, "blob %d\x00", fi.Size())
		for err == nil {
			if err = ctx.Err(); err == nil {
				_, err = io.CopyN(h, f, 1<<24)
			}
		}
		if err != io.EOF {
			return false, err
		}
	default:
		return false, nil
	}
	return hex.EncodeToString(h.Sum(nil)) == e.oid, nil
}

// discard ends the run: its containers and volumes are removed by the run's label,
// each overlay's directory is emptied through a container, the run's directory goes,
// and the lock and the run's turn are given back. It is safe to call twice.
func (rp *runPlace) discard(ctx context.Context, m *DockerMaker) error {
	if rp == nil {
		return nil
	}
	var errs []error
	m.releaseServices(rp.svc)
	rp.svc = nil
	if rp.dir != "" {
		errs = append(errs, m.endRun(ctx, rp.id, rp.dir, rp.src.ImageID))
	}
	if rp.lock != nil && len(errs) > 0 && errs[0] != nil {
		// What could not be removed stays under a lock nobody holds, for Sweep.
		errs = append(errs, rp.lock.Unlock())
	} else if rp.lock != nil {
		errs = append(errs, rp.lock.Unlock())
	}
	rp.lock, rp.dir = nil, ""
	if rp.serial != nil {
		rp.serial()
		rp.serial = nil
	}
	return errors.Join(errs...)
}

// endRun removes what the run id made: its containers and its overlay volumes, by
// the label every one carries, then each overlay's directory through a container,
// then the run's directory.
func (m *DockerMaker) endRun(ctx context.Context, id, dir, image string) error {
	errs := []error{m.endLabelled(ctx, id)}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "step-") {
			errs = append(errs, wipeOverlayDir(ctx, m.o.Docker, image, filepath.Join(dir, e.Name(), overlaysDir)))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return removeTree(dir)
}

// endLabelled removes the containers and then the volumes that carry the label of id,
// a run's or a baseline build's.
func (m *DockerMaker) endLabelled(ctx context.Context, id string) error {
	var errs []error
	if out, err := runDocker(ctx, m.o.Docker, nil, "ps", "-aq", "--no-trunc", "--filter", "label="+checkoutLabel+"="+id); err != nil {
		errs = append(errs, fmt.Errorf("checkout: list the run's containers: %w", err))
	} else if ids := strings.Fields(string(out)); len(ids) > 0 {
		if _, err := runDocker(ctx, m.o.Docker, nil, append([]string{"rm", "-f", "-v"}, ids...)...); err != nil {
			errs = append(errs, fmt.Errorf("checkout: remove the run's containers: %w", err))
		}
	}
	if out, err := runDocker(ctx, m.o.Docker, nil, "volume", "ls", "-q", "--filter", "label="+checkoutLabel+"="+id); err != nil {
		errs = append(errs, fmt.Errorf("checkout: list the run's volumes: %w", err))
	} else {
		for _, v := range strings.Fields(string(out)) {
			if _, err := runDocker(ctx, m.o.Docker, nil, "volume", "rm", "-f", v); err != nil {
				errs = append(errs, fmt.Errorf("checkout: remove the run's volume %s: %w", v, err))
			}
		}
	}
	return errors.Join(errs...)
}

// syscallNonblock is O_NONBLOCK, so opening a file the run's container made never
// waits on a FIFO.
const syscallNonblock = syscall.O_NONBLOCK
