package checkout

// Derive makes a second place from a snapshot of a running place, and the cap
// on the places a maker holds. The design is docs/derive.md.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// quarantineDir is the directory under a derived place's state directory that
// holds its kept quarantines: one bare repository for each clone, which holds
// the snapshot's objects as the host checked them.
const quarantineDir = "quarantine"

// checkCap refuses a new place when the state directory already holds as many
// as the cap allows. The count is read from the manifests, and takes no lock on
// another place's directory: a place counts when it is not ended and records a
// container (so a persistent place whose process has exited counts, and so does a
// Make or a Derive still making one, or one that crashed early, since the name is
// recorded before the container exists), and so does each run directory, whichever
// process made it. A crashed place or run therefore holds its slot until a Sweep
// removes it. A returned derived place that holds work has no container and does
// not count. The caller holds the state directory's lock, so two calls cannot both pass
// at the last slot.
func (m *DockerMaker) checkCap(stateDir string) error {
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		return fmt.Errorf("checkout: count the places: %w", err)
	}
	n := 0
	for _, e := range entries {
		id := e.Name()
		if !e.IsDir() || !placeIDPattern.MatchString(id) {
			continue
		}
		mf, err := ReadManifest(filepath.Join(stateDir, id))
		if err != nil {
			continue // no manifest: a directory a crash left, which Sweep removes
		}
		switch {
		case mf.Run:
			n++
		case mf.Ended || mf.Abandoned:
			// Over: a returned derived place that holds work has no container.
		case mf.ContainerName != "":
			n++
		}
	}
	if n >= m.o.MaxPlaces {
		return fmt.Errorf("%w: the maker holds %d places and its cap is %d; a place or a run that a crash left holds its slot until a Sweep removes it", agentworkspace.ErrTooManyPlaces, n, m.o.MaxPlaces)
	}
	return nil
}

// notDerivable is ErrNotDerivable with the reason.
func notDerivable(format string, args ...any) error {
	return fmt.Errorf("%w: %s", agentworkspace.ErrNotDerivable, fmt.Sprintf(format, args...))
}

// widerThan is ErrWider with what was wider.
func widerThan(format string, args ...any) error {
	return fmt.Errorf("%w: %s", agentworkspace.ErrWider, fmt.Sprintf(format, args...))
}

// derivePlan is what a derive request narrowed the source to.
type derivePlan struct {
	limits  agentworkspace.MakeLimits
	netReq  *agentworkspace.PlaceNetwork
	netw    container.Network
	workdir string
}

// narrow is what the request asks of a place, set against the source's: each
// limit the request names must not pass the source's, and a network must be none
// or hosts the source's allow network reaches. It returns ErrWider otherwise.
func (m *DockerMaker) narrow(src Manifest, req agentworkspace.DeriveRequest) (derivePlan, error) {
	p := derivePlan{limits: src.Limits, workdir: src.Workdir}
	if req.Workdir != "" {
		p.workdir = req.Workdir
	}
	if l := req.Limits; l.CPUs != 0 {
		if src.Limits.CPUs != 0 && l.CPUs > src.Limits.CPUs {
			return p, widerThan("limit cpus %v is over the source's %v", l.CPUs, src.Limits.CPUs)
		}
		p.limits.CPUs = l.CPUs
	}
	if l := req.Limits; l.MemoryBytes != 0 {
		if src.Limits.MemoryBytes != 0 && l.MemoryBytes > src.Limits.MemoryBytes {
			return p, widerThan("limit memory_bytes %d is over the source's %d", l.MemoryBytes, src.Limits.MemoryBytes)
		}
		p.limits.MemoryBytes = l.MemoryBytes
	}
	if l := req.Limits; l.PIDs != 0 {
		if src.Limits.PIDs != 0 && l.PIDs > src.Limits.PIDs {
			return p, widerThan("limit pids %d is over the source's %d", l.PIDs, src.Limits.PIDs)
		}
		p.limits.PIDs = l.PIDs
	}
	if over := overCeiling(p.limits, m.o.MaxLimits); over != "" {
		return p, fmt.Errorf("checkout: the request is refused: %s", over)
	}
	p.netReq = req.Network
	if p.netReq == nil {
		p.netReq = src.Network
	}
	if p.netReq == nil {
		p.netReq = &agentworkspace.PlaceNetwork{Mode: string(container.NetworkNone)}
	}
	if p.netReq.Mode == string(container.NetworkAllow) {
		if src.Network == nil || src.Network.Mode != string(container.NetworkAllow) {
			return p, widerThan("network allow, and the source's network is none")
		}
		for _, h := range p.netReq.Hosts {
			if !slices.Contains(src.Network.Hosts, h) {
				return p, widerThan("host %q is not one the source's network reaches", h)
			}
		}
	}
	netw, err := m.placeNetwork(p.netReq)
	if err != nil {
		return p, err
	}
	p.netw = netw
	return p, nil
}

// derivable refuses a source place that cannot be derived from, with
// ErrNotDerivable and the reason.
func derivable(lp *livePlace, mf Manifest) error {
	switch {
	case !mf.Made:
		return notDerivable("the place's Make did not finish")
	case mf.Mode == rwModeName:
		return notDerivable("the place is in rw mode")
	case mf.DerivedFrom != "":
		return notDerivable("the place is itself derived")
	case mf.Returning || mf.Rerun || mf.Abandoning || mf.Abandoned || mf.Ended:
		return notDerivable("the place is being returned or has ended")
	case lp.c == nil || lp.ended:
		return notDerivable("the place is not running")
	}
	for _, r := range mf.Repos {
		if r.Clone == "" || !r.Pin {
			return notDerivable("the place was made before pins were kept")
		}
		if len(r.Gitlinks) > 0 {
			return notDerivable("nested repositories are not derived yet")
		}
		for _, o := range mf.Repos {
			if o.Path != r.Path && contains(r.Path, o.Path) {
				return notDerivable("nested repositories are not derived yet")
			}
		}
	}
	return nil
}

// deriveCleanupHook is called when a failed Derive starts to clean up, after the
// state lock is given back. A test sets it to check that the lock is free.
var deriveCleanupHook = func() {}

// afterPlaceLock is called by Derive once its new place's directory is made and
// locked, before its manifest is written. A test sets it to make the write fail.
var afterPlaceLock = func(dir string) {}

// deriveTmpPrefix starts the name of the temporary directory a Derive keeps its
// snapshot bundles in, under the state directory, until the place is made.
const deriveTmpPrefix = "derive-tmp-"

// deriveTmp is that directory with the lock it is held under for its life, so a
// Sweep can tell one a dead process left from one a Derive is using.
type deriveTmp struct {
	dir  string
	lock *Lock
}

// makeDeriveTmp makes a locked temporary directory under stateDir.
func makeDeriveTmp(stateDir string) (*deriveTmp, error) {
	dir, err := os.MkdirTemp(stateDir, deriveTmpPrefix)
	if err != nil {
		return nil, err
	}
	lock, err := LockDir(dir)
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return &deriveTmp{dir: dir, lock: lock}, nil
}

// remove releases the lock and removes the directory.
func (t *deriveTmp) remove() error {
	if t == nil {
		return nil
	}
	return errors.Join(t.lock.Unlock(), os.RemoveAll(t.dir))
}

// sweepDeriveTmp removes each temporary Derive directory in stateDir that no
// process holds.
func sweepDeriveTmp(stateDir string) error {
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), deriveTmpPrefix) {
			continue
		}
		dir := filepath.Join(stateDir, e.Name())
		lock, err := LockDir(dir)
		if errors.Is(err, ErrLocked) || errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, lock.Unlock(), os.RemoveAll(dir))
	}
	return errors.Join(errs...)
}

// snapped is one repository's snapshot, with the manifest record it came from.
type snapped struct {
	rc   ManifestRepo
	snap snapshot
}

// snapshotSource takes the turn of the place from, checks it can be derived
// from and that the request narrows it, and snapshots each repository through
// its container, with the bundles in a temporary directory under the state
// directory that the caller removes. The turn is given back before it returns.
func (m *DockerMaker) snapshotSource(ctx context.Context, from, stateDir string, req agentworkspace.DeriveRequest) (src Manifest, plan derivePlan, snaps []snapped, tmp *deriveTmp, err error) {
	release, err := m.takeTurn(ctx, from)
	if err != nil {
		return
	}
	defer release()
	lp, src, err := m.place(ctx, from)
	if err != nil {
		return
	}
	if err = derivable(lp, src); err != nil {
		return
	}
	if plan, err = m.narrow(src, req); err != nil {
		return
	}
	if req.Baseline != nil {
		for _, rc := range src.Repos {
			if rc.PinFrom {
				err = fmt.Errorf("%w: %s was resumed from a branch an agent wrote, so no baseline is built over it", agentworkspace.ErrNoPin, rc.Path)
				return
			}
		}
	}
	if plan.workdir != "" {
		if fi, serr := os.Stat(filepath.Join(src.Location, plan.workdir)); serr != nil || !fi.IsDir() {
			err = fmt.Errorf("checkout: workdir %q is not a directory of the location %s", plan.workdir, src.Location)
			return
		}
	}
	if tmp, err = makeDeriveTmp(stateDir); err != nil {
		return
	}
	for i, rc := range src.Repos {
		var s snapshot
		s, err = m.snapshotRepo(ctx, lp, rc, filepath.Join(tmp.dir, strconv.Itoa(i)+".bundle"))
		if err != nil {
			return
		}
		snaps = append(snaps, snapped{rc: rc, snap: s})
	}
	return
}

// Derive makes a place from a snapshot of the running place from, as the request
// narrows it. The source keeps running; its turn is held for the snapshot alone.
// The derived place is clone mode and is never persistent. It keeps the source's
// image, runtime, user and ecosystems, and has the source's limits and network or
// narrower ones (ErrWider otherwise). Each repository's snapshot is checked as it
// crosses to the host into a kept quarantine, and the derived clone is made from
// that, with none of the person's git configuration over its tree. The place's
// per-place caches start empty: a request with a Baseline is refused for now.
// Ignored files and files outside the repositories are not carried. A source with
// nested repositories is refused.
func (m *DockerMaker) Derive(ctx context.Context, from string, req agentworkspace.DeriveRequest) (made agentworkspace.Made, err error) {
	if cerr := req.Check(); cerr != nil {
		return agentworkspace.Made{}, fmt.Errorf("checkout: the request is refused: %w", cerr)
	}
	if !placeIDPattern.MatchString(from) {
		return agentworkspace.Made{}, fmt.Errorf("checkout: place id %q is not twelve lowercase hex digits", from)
	}
	stateDir, err := resolvedDir(m.o.StateDir)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	src, plan, snaps, tmp, err := m.snapshotSource(ctx, from, stateDir, req)
	defer func() { err = errors.Join(err, tmp.remove()) }()
	if err != nil {
		return agentworkspace.Made{}, err
	}
	srcDir, err := m.placeDir(from)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	if err := container.CheckLocalEndpoint(ctx, m.o.Docker); err != nil {
		return agentworkspace.Made{}, fmt.Errorf("checkout: %w", err)
	}
	if err := CheckOverlayHost(ctx, m.o.Docker); err != nil {
		return agentworkspace.Made{}, err
	}
	// The baseline is built after the source's turn is given back and before the
	// state lock is taken: a build is long, and holds neither.
	var blKey, blDir string
	var blRes baselineResult
	if req.Baseline != nil {
		blKey, blDir, blRes, err = m.baselineFor(ctx, src, srcDir, stateDir, lockDir, req.Baseline)
		if err != nil {
			return agentworkspace.Made{}, err
		}
	}

	// The new place: its id and directory under the state lock, with the cap
	// checked, and its manifest written before anything else is made.
	stateLock, err := lockStateWait(ctx, stateDir)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	defer func() { err = errors.Join(err, stateLock.Unlock()) }()
	if err := m.checkCap(stateDir); err != nil {
		return agentworkspace.Made{}, err
	}
	id, err := newPlaceID()
	if err != nil {
		return agentworkspace.Made{}, err
	}
	dir := filepath.Join(stateDir, id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return agentworkspace.Made{}, fmt.Errorf("checkout: place directory: %w", err)
	}
	lock, err := LockDir(dir)
	if err != nil {
		os.Remove(dir)
		return agentworkspace.Made{}, err
	}
	afterPlaceLock(dir)
	name := placePrefix + id
	st := &makeState{id: id, name: name, image: src.ImageID, dir: dir, overlays: filepath.Join(dir, overlaysDir)}
	kept := false
	defer func() {
		if err != nil {
			made = agentworkspace.Made{}
			// The state lock goes first: unlistDerived takes the source's turn, and
			// the lock order is the turn before the state lock (runTurnKey).
			err = errors.Join(err, stateLock.Unlock())
			deriveCleanupHook()
			err = errors.Join(err, m.unmake(context.WithoutCancel(ctx), st))
			m.unlistDerived(context.WithoutCancel(ctx), from, id)
		}
		if !kept {
			err = errors.Join(err, lock.Unlock())
		}
	}()
	tmpfs := placeTmpfs()
	if err = WriteManifest(dir, Manifest{
		ID:            id,
		Location:      src.Location,
		ContainerName: name,
		ImageID:       src.ImageID,
		ImagePath:     src.ImagePath,
		Runtime:       src.Runtime,
		User:          src.User,
		Limits:        plan.limits,
		Tmpfs:         tmpfs,
		Ecosystems:    slices.Clone(src.Ecosystems),
		FetchHosts:    src.FetchHosts,
		Network:       placeNetworkRecord(plan.netw),
		DerivedFrom:   from,
		BaselineKey:   blKey,
		Unclonable:    slices.Clone(src.Unclonable),
	}); err != nil {
		return agentworkspace.Made{}, err
	}
	if err = stateLock.Unlock(); err != nil {
		return agentworkspace.Made{}, err
	}

	// Each repository: the pin from the source's, the snapshot taken into a
	// kept quarantine, and the clone made from that.
	var forbidden []string
	for _, s := range snaps {
		forbidden = append(forbidden, s.rc.Clone, filepath.Join(dir, clonesDir, filepath.Base(s.rc.Clone)))
	}
	slots := &ObjectSlots{}
	rcs := make([]ManifestRepo, len(snaps))
	for i, s := range snaps {
		cloneDir := filepath.Join(dir, clonesDir, filepath.Base(s.rc.Clone))
		if err = UpdateManifest(dir, func(mf *Manifest) {
			mf.Repos = append(mf.Repos, ManifestRepo{Path: s.rc.Path, Clone: cloneDir})
		}); err != nil {
			return agentworkspace.Made{}, err
		}
		if rcs[i], err = m.deriveRepo(ctx, id, dir, srcDir, cloneDir, s, forbidden, slots); err != nil {
			return agentworkspace.Made{}, err
		}
		if err = UpdateManifest(dir, func(mf *Manifest) {
			for j := range mf.Repos {
				if mf.Repos[j].Clone == cloneDir {
					mf.Repos[j] = rcs[i]
				}
			}
		}); err != nil {
			return agentworkspace.Made{}, err
		}
	}

	// The mounts: the outside overlay, each clone at its repository's path, the
	// repositories bound read-only as the source binds them, and each object
	// directory read-only.
	var first, binds []container.Mount
	var recs []Mount
	overlayNo := 0
	if src.OutsideUpper != "" {
		o, oerr := MakeOverlay(ctx, m.o.Docker, lockDir, id, name, src.Location, st.overlays, overlayNo)
		if oerr != nil {
			return agentworkspace.Made{}, oerr
		}
		overlayNo++
		first = []container.Mount{{Source: o.Volume, Target: src.Location, Volume: true}}
		if err = recordVolume(dir, o.Volume, src.Location); err != nil {
			return agentworkspace.Made{}, err
		}
		if err = UpdateManifest(dir, func(mf *Manifest) { mf.OutsideUpper = o.Upper }); err != nil {
			return agentworkspace.Made{}, err
		}
	}
	for _, rc := range rcs {
		binds = append(binds, container.Mount{Source: rc.Clone, Target: rc.Path})
		recs = append(recs, Mount{Source: rc.Clone, Target: rc.Path, Kind: "bind"})
	}
	for _, mt := range src.Mounts {
		if mt.Kind == "bind" && mt.ReadOnly {
			binds = append(binds, container.Mount{Source: mt.Source, Target: mt.Target, ReadOnly: true})
			recs = append(recs, Mount{Source: mt.Source, Target: mt.Target, ReadOnly: true, Kind: "bind"})
		}
	}
	slices.SortStableFunc(binds, mountsByDepth)
	mounts := append(first, binds...)
	for i, d := range slots.Dirs() {
		target := ObjectsMount + "/" + strconv.Itoa(i)
		mounts = append(mounts, container.Mount{Source: d, Target: target, ReadOnly: true})
		recs = append(recs, Mount{Source: d, Target: target, ReadOnly: true, Kind: "objects"})
	}
	caches, err := m.placeCaches(ctx, src.Ecosystems, cachePlan{location: src.Location, stateDir: stateDir, lockDir: lockDir, mounts: mounts})
	if err != nil {
		return agentworkspace.Made{}, err
	}
	st.caches = caches
	cm, err := m.makeCaches(ctx, cacheSetup{docker: m.o.Docker, lockDir: lockDir, id: id, name: name, dir: dir, overlays: st.overlays, next: &overlayNo, mounts: mounts, baseline: blDir}, caches)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	mounts = append(mounts, cm.mounts...)
	cacheVars, err := m.cacheEnv(src.Ecosystems, caches, m.o.Env)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	if err = UpdateManifest(dir, func(mf *Manifest) {
		mf.Mounts = append(mf.Mounts, recs...)
		mf.Caches = caches
	}); err != nil {
		return agentworkspace.Made{}, err
	}

	c, desc, err := m.startPlace(ctx, st, startSpec{
		image: src.ImageID, imageID: src.ImageID, runtime: src.Runtime, limits: plan.limits, labels: req.Labels,
		location: src.Location, workdir: plan.workdir, env: slices.Concat(m.o.Env, cacheVars),
		mounts: mounts, tmpfs: append(containerTmpfs(tmpfs), cm.tmpfs...), netw: plan.netw,
	})
	if err != nil {
		return agentworkspace.Made{}, err
	}

	// What Derive returns is recorded with the place, as Make's is.
	var repos []agentworkspace.Repo
	if src.Recorded != nil {
		repos = slices.Clone(src.Recorded.Repos)
	}
	for i := range repos {
		for _, rc := range rcs {
			if relTo(src.Location, rc.Path) == repos[i].Path {
				repos[i].Head = rc.Snapshot
				repos[i].Branch = "derived/" + id
			}
		}
	}
	var nameNotes []string
	for _, rc := range rcs {
		if rc.Excludes == nil {
			nameNotes = append(nameNotes, noNameNote(relTo(src.Location, rc.Path)))
		}
	}
	statement := agentworkspace.Made{
		ID:         id,
		Workdir:    plan.workdir,
		Descriptor: desc,
		Place:      placeFiles(c.Config().Place(), mounts),
		Repos:      repos,
		FetchHosts: src.FetchHosts,
		Notes:      append(append([]string{fmt.Sprintf("derived from place %s", from)}, cm.notes...), nameNotes...),
	}
	if note := baselineNote(blRes); note != "" {
		statement.Notes = append(statement.Notes, note)
	}
	if err = UpdateManifest(dir, func(mf *Manifest) { mf.Made, mf.Recorded = true, &statement }); err != nil {
		return agentworkspace.Made{}, err
	}

	// The source lists the new place, under its turn, unless it has ended since.
	if err = m.listDerived(ctx, from, srcDir, id); err != nil {
		return agentworkspace.Made{}, err
	}
	m.keep(id, &livePlace{c: c, lock: lock})
	kept = true
	return statement, nil
}

// listDerived adds id to the source place from's Derived, under the source's turn.
// A source that is being returned or has ended since the snapshot is an error:
// the derived place would outlive what it was made from.
func (m *DockerMaker) listDerived(ctx context.Context, from, srcDir, id string) error {
	release, err := m.takeTurn(ctx, from)
	if err != nil {
		return err
	}
	defer release()
	lp, mf, err := m.place(ctx, from)
	if err != nil {
		return err
	}
	if err := derivable(lp, mf); err != nil {
		return err
	}
	return UpdateManifest(srcDir, func(mf *Manifest) { mf.Derived = append(mf.Derived, id) })
}

// deriveRepo makes one repository of the derived place dir, from the snapshot s
// of the source's repository: the pin fetched from the source's, the quarantine
// that holds the snapshot, and the clone. It returns the clone's manifest record.
func (m *DockerMaker) deriveRepo(ctx context.Context, id, dir, srcDir, cloneDir string, s snapped, forbidden []string, slots *ObjectSlots) (ManifestRepo, error) {
	rc := s.rc
	g := m.o.Git
	pin := pinPathOf(dir, cloneDir)
	if err := fetchPin(ctx, g, pinPathOf(srcDir, rc.Clone), pin, rc.Objects); err != nil {
		return ManifestRepo{}, err
	}
	quar := filepath.Join(dir, quarantineDir, filepath.Base(rc.Clone)+".git")
	ref := ""
	for _, a := range rc.Objects {
		if err := hostOnly(a, forbidden); err != nil {
			return ManifestRepo{}, err
		}
	}
	if s.snap.Clean {
		// Nothing to carry: the quarantine holds a commit of the start tree on the
		// start head, made on the host from the pin, which is the snapshot.
		if err := makeKept(ctx, g, intake{Dest: quar, DestAlternates: rc.Objects}); err != nil {
			return ManifestRepo{}, err
		}
		commit, err := startCommit(ctx, g, quar, pin, rc)
		if err != nil {
			return ManifestRepo{}, fmt.Errorf("checkout: start of %s: %w", rc.Path, err)
		}
		s.snap.Commit, ref = commit, "refs/derive/snapshot"
	} else {
		scratch := filepath.Join(dir, scratchDir)
		if err := os.MkdirAll(scratch, 0o700); err != nil {
			return ManifestRepo{}, err
		}
		heads, err := takeBundle(ctx, g, intake{
			Bundle: s.snap.Bundle, Scratch: scratch, Dest: quar,
			DestAlternates: rc.Objects, ScratchAlternates: rc.Objects,
			RefPrefix: "refs/derive/", Starts: startOIDs(rc.StartRefs, rc.StartHead),
		}, forbidden)
		if err != nil {
			return ManifestRepo{}, fmt.Errorf("checkout: snapshot of %s: %w", rc.Path, err)
		}
		if len(heads) != 1 || heads[0].OID != s.snap.Commit {
			return ManifestRepo{}, fmt.Errorf("checkout: snapshot of %s: the bundle holds %d heads, not the one snapshot commit", rc.Path, len(heads))
		}
		ref = heads[0].Ref
		if err := os.RemoveAll(scratch); err != nil {
			return ManifestRepo{}, err
		}
	}
	commit, err := deriveClone(ctx, g, id, cloneDir, quar, ref, rc, s.snap, slots)
	if err != nil {
		return ManifestRepo{}, fmt.Errorf("checkout: derive the clone of %s: %w", rc.Path, err)
	}
	// The ignore rules the derived clone has now, recorded for its tree's name.
	data, rerr := os.ReadFile(filepath.Join(cloneDir, ".git", "info", "exclude"))
	if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return ManifestRepo{}, rerr
	}
	excludes := excludesRecord(data)
	return ManifestRepo{
		Excludes: excludes,
		Path:     rc.Path, Clone: cloneDir, Objects: rc.Objects,
		StartBranch: rc.StartBranch, StartHead: rc.StartHead, StartRefs: rc.StartRefs, StartTree: rc.StartTree,
		Pin: true, PinFrom: rc.PinFrom, Snapshot: commit,
	}, nil
}

// fetchPin makes the pin repository dest of a derived clone by fetching
// refs/pin/start from the source's pin repository src, host-only to host-only,
// with the objects checked. Its alternates are the person's object directories.
func fetchPin(ctx context.Context, g *Git, src, dest string, objects []string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	if _, err := g.Run(ctx, filepath.Dir(dest), "init", "--bare", "--quiet", "--template=", dest); err != nil {
		return err
	}
	if err := writeAltFile(filepath.Join(dest, "objects", "info", "alternates"), objects); err != nil {
		return err
	}
	if _, err := g.Run(ctx, dest, fsckFetch("+"+pinRef+":"+pinRef, src)...); err != nil {
		return fmt.Errorf("checkout: pin from the source's: %w", err)
	}
	return nil
}

// startCommit makes, in the kept quarantine quar, a commit of the repository's
// start tree on its start head, from the pin repository, and holds it as
// refs/derive/snapshot. It is the snapshot of a place with nothing to carry.
func startCommit(ctx context.Context, g *Git, quar, pin string, rc ManifestRepo) (string, error) {
	if _, err := g.Run(ctx, quar, fsckFetch("+"+pinRef+":refs/derive/pin", pin)...); err != nil {
		return "", err
	}
	out, err := g.RunWith(ctx, quar, pinIdentity, "-c", "commit.gpgsign=false", "commit-tree", rc.StartTree, "-p", rc.StartHead, "-m", "start")
	if err != nil {
		return "", err
	}
	commit := strings.TrimSpace(string(out))
	if !validOID(commit, rc.StartHead) {
		return "", fmt.Errorf("commit-tree gave %q, not an oid", commit)
	}
	if _, err := g.Run(ctx, quar, "update-ref", "refs/derive/snapshot", commit); err != nil {
		return "", err
	}
	if _, err := g.Run(ctx, quar, "update-ref", "-d", "refs/derive/pin"); err != nil {
		return "", err
	}
	return commit, nil
}

// fsckFetch is the arguments of a host-to-host fetch of refspec from repo with
// the fetched objects checked.
func fsckFetch(refspec, repo string) []string {
	return []string{
		"-c", "fetch.fsckObjects=true", "-c", "transfer.fsckObjects=true",
		"-c", "gc.auto=0", "-c", "maintenance.auto=false",
		"fetch", "--quiet", "--no-tags", "--update-head-ok", "--no-write-fetch-head", "--recurse-submodules=no",
		repo, refspec,
	}
}

// deriveClone makes the derived clone in cloneDir and returns the commit it
// starts at, on the branch derived/<id>. The tree is one an agent wrote, so every
// host git call that reads or writes its index or work tree has none of the
// person's configuration (Git.NoPersonConfig). The snapshot's objects are copied
// into the clone from the kept quarantine, so the clone borrows the person's
// objects alone. A snapshot with nothing to carry starts at a commit of the start
// tree, from the pin, on the start head.
func deriveClone(ctx context.Context, g *Git, id, cloneDir, quar, quarRef string, rc ManifestRepo, snap snapshot, slots *ObjectSlots) (commit string, err error) {
	plain := g.NoPersonConfig()
	branch := "refs/heads/derived/" + id
	if err := os.MkdirAll(filepath.Dir(cloneDir), 0o700); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(cloneDir))
		}
	}()
	if _, err := plain.Run(ctx, filepath.Dir(cloneDir), "init", "--quiet", cloneDir); err != nil {
		return "", err
	}
	alt := filepath.Join(cloneDir, ".git", "objects", "info", "alternates")
	if err := writeAltFile(alt, rc.Objects); err != nil {
		return "", err
	}
	if _, err := plain.Run(ctx, cloneDir, fsckFetch("+"+quarRef+":"+branch, quar)...); err != nil {
		return "", err
	}
	commit = snap.Commit
	if got, err := gitText(ctx, plain, cloneDir, "rev-parse", "--verify", branch+"^{commit}"); err != nil || got != commit {
		return "", fmt.Errorf("the clone's %s is %q, not the snapshot %s (%v)", branch, got, commit, err)
	}
	if _, err := gitText(ctx, plain, cloneDir, "symbolic-ref", "HEAD", branch); err != nil {
		return "", err
	}
	if _, err := gitText(ctx, plain, cloneDir, "reset", "-q"); err != nil {
		return "", err
	}
	if _, err := gitText(ctx, plain, cloneDir, "restore", "--source="+commit, "--worktree", "--", ":/"); err != nil {
		return "", err
	}
	for _, kv := range [][2]string{{"core.checkStat", "minimal"}, {"core.trustctime", "false"}} {
		if _, err := gitText(ctx, plain, cloneDir, "config", kv[0], kv[1]); err != nil {
			return "", err
		}
	}
	if _, err := gitText(ctx, plain, cloneDir, "update-index", "--refresh", "-q"); err != nil && !gitMissing(err) {
		return "", err
	}
	common, err := gitText(ctx, g, rc.Path, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	if err := placeSettings(ctx, g, rc.Path, common, cloneDir); err != nil {
		return "", err
	}
	// The alternates at the place's paths. Host git does not run in the clone
	// after this.
	placeDirs := make([]string, len(rc.Objects))
	for i, d := range rc.Objects {
		placeDirs[i] = ObjectsMount + "/" + strconv.Itoa(slots.Slot(d))
	}
	if err := writeAltFile(alt, placeDirs); err != nil {
		return "", err
	}
	return commit, nil
}

// abandonDerived abandons each place in mf.Derived that still exists, before the
// source place ends, and returns a note for each. The caller holds the source's
// turn. A derived place that cannot be abandoned is named in a note and left for
// its own Abandon or a Sweep.
func (m *DockerMaker) abandonDerived(ctx context.Context, mf Manifest) []string {
	var notes []string
	for _, did := range mf.Derived {
		dir, err := m.placeDir(did)
		if err != nil {
			continue
		}
		if _, serr := os.Stat(dir); serr != nil {
			continue
		}
		release, err := m.takeTurn(ctx, did)
		if err != nil {
			notes = append(notes, fmt.Sprintf("checkout: the derived place %s was not abandoned: %v", did, err))
			continue
		}
		if dropped, _, handled, rerr := m.removeReturnedDerived(ctx, did, mf.ID); handled || rerr != nil {
			release()
			notes = append(notes, dropped...)
			if rerr != nil {
				notes = append(notes, fmt.Sprintf("checkout: the returned derived place %s was not removed: %v", did, rerr))
			}
			continue
		}
		lp, dmf, err := m.placeHeld(ctx, did, true)
		if err == nil && dmf.Made {
			_, err = m.abandonPlace(ctx, did, dir, lp, dmf)
		} else if err == nil {
			err = errors.New("its Make did not finish, so Sweep unmakes it")
		}
		release()
		if err != nil {
			notes = append(notes, fmt.Sprintf("checkout: the derived place %s was not abandoned: %v", did, err))
			continue
		}
		notes = append(notes, fmt.Sprintf("checkout: the derived place %s had not been returned, so it was abandoned with its source", did))
	}
	return notes
}

// unlistDerived removes id from the Derived list of the place from, under its
// turn, when that place still exists. A source that cannot be reached leaves a
// stale id, which is skipped wherever the list is read.
func (m *DockerMaker) unlistDerived(ctx context.Context, from, id string) {
	if from == "" || !placeIDPattern.MatchString(from) {
		return
	}
	dir, err := m.placeDir(from)
	if err != nil {
		return
	}
	if _, serr := os.Stat(dir); serr != nil {
		return
	}
	release, err := m.takeTurn(ctx, from)
	if err != nil {
		return
	}
	defer release()
	if _, _, err := m.place(ctx, from); err != nil {
		return
	}
	_ = UpdateManifest(dir, func(mf *Manifest) {
		mf.Derived = slices.DeleteFunc(mf.Derived, func(d string) bool { return d == id })
	})
}
