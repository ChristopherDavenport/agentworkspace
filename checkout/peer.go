package checkout

// A peer's place: a derived place that rests when its session ends, opens again, and
// that a harness lists and drops by the place it was derived from. That place is a
// record of where it came from: how it ends changes nothing here. The design is
// docs/peer-place.md. Everything here is keyed by place id; the secrets and handles of
// a harness are its own.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// The docker maker keeps peers' places.
var (
	_ agentworkspace.PeerPlaces = (*DockerMaker)(nil)
	_ agentworkspace.HeldLander = (*DockerMaker)(nil)
)

const (
	// DefaultRestingMaxAge is how long a resting derived place is kept when
	// DockerOptions.RestingMaxAge is zero.
	DefaultRestingMaxAge = 24 * time.Hour
	// DefaultMaxTombstones is how many tombstones a maker keeps when
	// DockerOptions.MaxTombstones is zero.
	DefaultMaxTombstones = 256
	// DefaultTombstoneMaxAge is how long a tombstone is kept when
	// DockerOptions.TombstoneMaxAge is zero.
	DefaultTombstoneMaxAge = 7 * 24 * time.Hour

	tombstonesDir = "tombstones"
)

// The kinds of a tombstone: how a derived place ended. An earlier version also wrote
// kinds that begin "parent-", each with its reason.
const (
	endAbandoned   = "abandoned"
	endDropped     = "dropped"
	endHeldDropped = "held-dropped"
	endLanded      = "landed"
	endBrought     = "brought"
	endReturned    = "returned"
)

// tombstone records that a derived place is over, for the holder that calls on it
// afterwards and for the list of the place it was derived from (Parent).
type tombstone struct {
	ID     string `json:"id"`
	Parent string `json:"parent"`
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	// Detail says more than the reason to a holder that calls on the place.
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at"`
}

func tombstoneReason(kind string) string {
	if kind == endHeldDropped {
		return "returned work dropped"
	}
	return kind
}

func (m *DockerMaker) tombstonePath(id string) (string, error) {
	stateDir, err := resolvedDir(m.o.StateDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(stateDir, tombstonesDir, id+".json"), nil
}

// writeTombstone records that the derived place t.ID is over, and prunes the old.
func (m *DockerMaker) writeTombstone(t tombstone) {
	t.At = time.Now().UTC()
	if t.Reason == "" {
		t.Reason = tombstoneReason(t.Kind)
	}
	p, err := m.tombstonePath(t.ID)
	if err != nil {
		return
	}
	data, err := json.Marshal(t)
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(p), 0o700) != nil {
		return
	}
	if writeAtomic(filepath.Dir(p), p, data) != nil {
		return
	}
	m.pruneTombstones()
}

// readTombstone is the tombstone of the place id, when there is one.
func (m *DockerMaker) readTombstone(id string) (tombstone, bool) {
	p, err := m.tombstonePath(id)
	if err != nil {
		return tombstone{}, false
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return tombstone{}, false
	}
	var t tombstone
	if json.Unmarshal(data, &t) != nil || t.ID != id {
		return tombstone{}, false
	}
	return t, true
}

// tombstones are all the tombstones, oldest first.
func (m *DockerMaker) tombstones() []tombstone {
	p, err := m.tombstonePath("x")
	if err != nil {
		return nil
	}
	entries, err := os.ReadDir(filepath.Dir(p))
	if err != nil {
		return nil
	}
	var out []tombstone
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !placeIDPattern.MatchString(id) {
			continue
		}
		if t, ok := m.readTombstone(id); ok {
			out = append(out, t)
		}
	}
	slices.SortFunc(out, func(a, b tombstone) int { return a.At.Compare(b.At) })
	return out
}

// pruneTombstones removes the tombstones past their age, and the oldest past the count.
func (m *DockerMaker) pruneTombstones() {
	all := m.tombstones()
	for i, t := range all {
		if time.Since(t.At) > m.o.TombstoneMaxAge || len(all)-i > m.o.MaxTombstones {
			if p, err := m.tombstonePath(t.ID); err == nil {
				os.Remove(p)
			}
		}
	}
}

// goneError is the error a call on the place id returns when its directory is not
// there (cause): ErrPlaceGone with how it ended when the maker remembers, and cause
// otherwise.
func (m *DockerMaker) goneError(id string, cause error) error {
	if !errors.Is(cause, os.ErrNotExist) {
		return cause
	}
	if err := m.tombstoneError(id); err != nil {
		return err
	}
	return cause
}

// tombstoneError is the error for the derived place id that is over, from its
// tombstone, or nil when the maker remembers none.
func (m *DockerMaker) tombstoneError(id string) error {
	t, ok := m.readTombstone(id)
	if !ok {
		return nil
	}
	return fmt.Errorf("%w: %s", agentworkspace.ErrPlaceGone, cmp.Or(t.Detail, t.Reason))
}

// derivedPlace is one place found in the state directory that was derived from
// another: its id, directory and manifest.
type derivedPlace struct {
	id, dir string
	mf      Manifest
}

// derivedFrom is the made places derived from the place parent, in the order of their
// ids, read from the manifests in the state directory, as checkCap reads them. A run's
// directory is not one.
func (m *DockerMaker) derivedFrom(parent string) ([]derivedPlace, error) {
	stateDir, err := resolvedDir(m.o.StateDir)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("checkout: read the state directory: %w", err)
	}
	var out []derivedPlace
	for _, e := range entries {
		id := e.Name()
		if !e.IsDir() || !placeIDPattern.MatchString(id) {
			continue
		}
		dir := filepath.Join(stateDir, id)
		mf, err := ReadManifest(dir)
		if err != nil || mf.DerivedFrom != parent || mf.Run || !mf.Made {
			continue
		}
		out = append(out, derivedPlace{id: id, dir: dir, mf: mf})
	}
	return out, nil
}

// childState is the state of the derived place whose manifest is mf.
func childState(mf Manifest) (agentworkspace.DerivedState, time.Time) {
	switch {
	case mf.Abandoned || mf.Brought:
		return agentworkspace.StateGone, time.Time{}
	case mf.Ended:
		for _, mr := range mf.Repos {
			if len(mr.Returned) > 0 {
				return agentworkspace.StateHeld, time.Time{}
			}
		}
		return agentworkspace.StateGone, time.Time{}
	case !mf.RestingSince.IsZero():
		return agentworkspace.StateResting, mf.RestingSince
	}
	return agentworkspace.StateWorking, time.Time{}
}

// restable is whether mf is of a derived place that a session holds or held, or that
// rests: made, and neither ending nor over.
func restable(mf Manifest) bool {
	return mf.DerivedFrom != "" && mf.Made && !mf.Run && !mf.Returning && !mf.Rerun && !mf.Abandoning && !mf.Abandoned && !mf.Ended
}

// restDerived records that the derived place id, whose container is stopped, rests. Its
// services end with the session: their data does not survive a rest. The network stays,
// which the stopped container still points at.
func (m *DockerMaker) restDerived(ctx context.Context, id, dir string, mf Manifest) error {
	if err := m.restServicesOf(ctx, id, mf); err != nil {
		return fmt.Errorf("checkout: end the services of %s: %w", id, err)
	}
	return UpdateManifest(dir, func(d *Manifest) { d.RestingSince, d.Stopped = time.Now().UTC(), true })
}

// restOrphan rests the derived place id, whose holder is gone with no Rest. The caller
// holds the place's directory lock. A container that is stopped or gone is no error.
func (m *DockerMaker) restOrphan(ctx context.Context, id, dir string, mf Manifest) error {
	if _, err := runDocker(ctx, m.o.Docker, nil, "stop", mf.ContainerID); err != nil && !noSuchContainer(err) {
		return fmt.Errorf("checkout: stop the container of %s: %w", id, err)
	}
	if mf.Group != nil {
		lockDir, err := resolvedDir(m.o.LockDir)
		if err != nil {
			return err
		}
		if err := container.LeaveGroup(ctx, mf.ContainerID, container.WithDocker(m.o.Docker), container.WithLockDir(lockDir)); err != nil {
			return fmt.Errorf("checkout: take %s out of its group: %w", id, err)
		}
	}
	return m.restDerived(ctx, id, dir, mf)
}

// heldOf is the heads a derived place holds, per repository, as the host listed them.
func heldOf(mf Manifest) []agentworkspace.BroughtRepo {
	var out []agentworkspace.BroughtRepo
	for _, mr := range mf.Repos {
		if len(mr.Returned) == 0 {
			continue
		}
		br := agentworkspace.BroughtRepo{Path: relTo(mf.Location, mr.Path)}
		for _, h := range mr.Returned {
			br.Refs = append(br.Refs, agentworkspace.BroughtRef{Name: h.Ref, OID: h.OID})
		}
		out = append(out, br)
	}
	return out
}

// Rest ends the session that holds the derived place id without returning it. See
// PeerPlaces.Rest. The container is stopped, not removed, and the place's directory
// lock is given back, so any process of the maker may Reopen it.
func (m *DockerMaker) Rest(ctx context.Context, id string) error {
	if !placeIDPattern.MatchString(id) {
		return fmt.Errorf("checkout: place id %q is not twelve lowercase hex digits", id)
	}
	dir, err := m.placeDir(id)
	if err != nil {
		return err
	}
	release, err := m.takeTurn(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	if mf, rerr := ReadManifest(dir); rerr != nil {
		return m.goneError(id, rerr)
	} else if mf.DerivedFrom != "" && !mf.RestingSince.IsZero() && !mf.Ended {
		return nil // already resting
	}
	lp, mf, err := m.place(ctx, id)
	if err != nil {
		return err
	}
	switch {
	case mf.DerivedFrom == "":
		return fmt.Errorf("checkout: place %s is not a derived place, and only a derived place rests", id)
	case !restable(mf):
		return fmt.Errorf("checkout: place %s is being returned or has ended, so it does not rest", id)
	}
	if lp.c != nil && !lp.ended {
		if err := lp.c.Stop(ctx); err != nil {
			return fmt.Errorf("checkout: stop the container of %s: %w", id, err)
		}
		lp.ended = true
	}
	if err := m.restDerived(ctx, id, dir, mf); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.live, id)
	m.mu.Unlock()
	return lp.lock.Unlock()
}

// Reopen takes the resting derived place id again, or one its holder left working
// when it died, which it rests first. See PeerPlaces.Reopen. Its
// container is started with the container package's WithStart, in no group, the place's own
// image, mounts, limits and network are those it was made with, and no host git
// runs: its work tree is as the place left it.
func (m *DockerMaker) Reopen(ctx context.Context, id string) (agentworkspace.Made, error) {
	if !placeIDPattern.MatchString(id) {
		return agentworkspace.Made{}, fmt.Errorf("checkout: place id %q is not twelve lowercase hex digits", id)
	}
	dir, err := m.placeDir(id)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	release, err := m.takeTurn(ctx, id)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	defer release()
	if m.holds(id) {
		return agentworkspace.Made{}, fmt.Errorf("%w: it is working here", agentworkspace.ErrNotResting)
	}
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	lock, err := LockDir(dir)
	if errors.Is(err, ErrLocked) {
		return agentworkspace.Made{}, fmt.Errorf("%w: it is working elsewhere", agentworkspace.ErrNotResting)
	}
	if err != nil {
		return agentworkspace.Made{}, m.goneError(id, err)
	}
	fail := func(err error) (agentworkspace.Made, error) {
		return agentworkspace.Made{}, errors.Join(err, lock.Unlock())
	}
	mf, err := ReadManifest(dir)
	if err != nil {
		return fail(m.goneError(id, err))
	}
	if mf.DerivedFrom == "" {
		return fail(fmt.Errorf("%w: place %s is not a derived place", agentworkspace.ErrNotResting, id))
	}
	// The lock is ours, so no process holds it: one still working is an orphan.
	orphan := restable(mf) && mf.RestingSince.IsZero()
	if st, _ := childState(mf); st != agentworkspace.StateResting && !orphan {
		if st == agentworkspace.StateGone {
			if terr := m.tombstoneError(id); terr != nil {
				return fail(terr)
			}
		}
		return fail(fmt.Errorf("%w: it is %s", agentworkspace.ErrNotResting, st))
	}
	if mf.Recorded == nil {
		return fail(fmt.Errorf("checkout: place %s recorded no statement", id))
	}
	if err := container.CheckLocalEndpoint(ctx, m.o.Docker); err != nil {
		return fail(fmt.Errorf("checkout: %w", err))
	}
	if orphan {
		if err := m.restOrphan(ctx, id, dir, mf); err != nil {
			return fail(err)
		}
	}
	// Fresh instances of its services first, on the network it kept: the container joins
	// it as it starts. The starts continue from the count recorded.
	var placeServices []agentworkspace.PlaceService
	var svcPlan *servicePlan
	sst := &makeState{id: id, name: mf.ContainerName, dir: dir}
	if mf.Services != nil {
		rec := *mf.Services
		rec.Starts = maps.Clone(rec.Starts)
		if svcPlan, err = m.reserveServices(rec, "the place"); err != nil {
			return fail(err)
		}
		if placeServices, err = m.startServicesOn(ctx, sst, svcPlan, mf.Runtime, true); err != nil {
			m.releaseServices(svcPlan)
			return fail(err)
		}
		inner := fail
		fail = func(err error) (agentworkspace.Made, error) {
			return inner(errors.Join(err, m.closeServices(context.WithoutCancel(ctx), sst)))
		}
	}
	c, err := container.Attach(ctx, mf.ContainerID, container.WithDocker(m.o.Docker), container.WithLockDir(lockDir), container.WithStart())
	if err != nil {
		return fail(fmt.Errorf("checkout: start the container of %s: %w", id, err))
	}
	if c.Descriptor().Ref != mf.ImageID {
		return fail(errors.Join(fmt.Errorf("checkout: the image of %s changed while it rested", id), c.Stop(ctx)))
	}
	// The keep-alive process is a new one.
	out, _, exit, xerr := c.Exec(ctx, []string{"/bin/sh", "-c", sleepScript}, nil, "", nil)
	pids := strings.Fields(string(out))
	pid := 0
	if xerr == nil && exit == 0 && len(pids) == 1 {
		fmt.Sscanf(pids[0], "%d", &pid)
	}
	if pid == 0 {
		return fail(errors.Join(fmt.Errorf("checkout: find the keep-alive process of %s", id), c.Stop(ctx)))
	}
	statement := *mf.Recorded
	if mf.Group != nil {
		statement.Place = mf.Group.Left(statement.Place)
	}
	if mf.Services != nil {
		statement.Place.Services = placeServices
	}
	if err := UpdateManifest(dir, func(d *Manifest) {
		d.RestingSince, d.Stopped, d.SleepPID = time.Time{}, false, pid
		if d.Recorded != nil && mf.Services != nil {
			d.Recorded.Place.Services = placeServices
		}
		if d.Recorded != nil && d.Group != nil {
			d.Recorded.Place, d.Group = d.Group.Left(d.Recorded.Place), nil
		}
	}); err != nil {
		return fail(errors.Join(err, c.Stop(ctx)))
	}
	m.keep(id, &livePlace{c: c, lock: lock})
	return statement, nil
}

// Drop ends the derived place id in any state but gone. See PeerPlaces.Drop. Its
// errors do not name the id.
func (m *DockerMaker) Drop(ctx context.Context, id string) (agentworkspace.Dropped, error) {
	d, err := m.drop(ctx, id)
	return d, scrubErr(err, id)
}

func (m *DockerMaker) drop(ctx context.Context, id string) (agentworkspace.Dropped, error) {
	if !placeIDPattern.MatchString(id) {
		return agentworkspace.Dropped{}, fmt.Errorf("checkout: place id %q is not twelve lowercase hex digits", id)
	}
	dir, err := m.placeDir(id)
	if err != nil {
		return agentworkspace.Dropped{}, err
	}
	// Refused before anything is touched, its runs included.
	if _, err := m.droppable(id, dir); err != nil {
		return agentworkspace.Dropped{}, err
	}
	// The runs on the place end first, as for Abandon (the lock order is in runTurnKey).
	defer m.markEnding(id)()
	m.cancelRuns(id)
	runTurn, err := m.takeTurn(ctx, runTurnKey(id))
	if err != nil {
		return agentworkspace.Dropped{}, err
	}
	defer runTurn()
	release, err := m.takeTurn(ctx, id)
	if err != nil {
		return agentworkspace.Dropped{}, err
	}
	defer release()
	mf, err := m.droppable(id, dir)
	if err != nil {
		return agentworkspace.Dropped{}, err
	}
	st, _ := childState(mf)
	held := heldOf(mf)

	// Take the place down: the container goes, then what it made, then the directory.
	m.mu.Lock()
	lp := m.live[id]
	delete(m.live, id)
	m.mu.Unlock()
	var lock *Lock
	if lp != nil {
		if lp.c != nil && !lp.ended {
			if err := lp.c.Close(context.WithoutCancel(ctx)); err != nil {
				m.keep(id, lp)
				return agentworkspace.Dropped{}, fmt.Errorf("checkout: end the container of %s: %w", id, err)
			}
			lp.ended = true
		}
		lock = lp.lock
	} else if lock, err = LockDir(dir); err != nil {
		if errors.Is(err, ErrLocked) {
			return agentworkspace.Dropped{}, fmt.Errorf("checkout: place %s is held by another process: %w", id, err)
		}
		return agentworkspace.Dropped{}, err
	}
	cctx := context.WithoutCancel(ctx)
	var notes []string
	if mf.Ended {
		notes, err = m.endDerived(cctx, id, dir, mf, endDropped)
	} else {
		// The tombstone goes first, so another process finds it or the manifest. A
		// drop that fails after this leaves it beside the directory, which is safe:
		// every reader takes the manifest while the directory has one, and Derived
		// lists the place once, by it.
		m.writeTombstone(tombstone{ID: id, Parent: mf.DerivedFrom, Kind: endDropped})
		if mf.Made && mf.ContainerName != "" {
			err = m.unmakeRecorded(cctx, id, dir, mf)
		} else if err = unpinPlace(cctx, m.o.Git, id, mf); err == nil {
			err = removeTree(dir)
		}
	}
	if err = errors.Join(err, lock.Unlock()); err != nil {
		return agentworkspace.Dropped{}, fmt.Errorf("checkout: end the derived place %s: %w", id, err)
	}
	return agentworkspace.Dropped{ID: id, State: st, Held: held, Notes: notes}, nil
}

// droppable is the manifest of the place id when Drop may end it: a derived place
// that is not over. One that is over is ErrPlaceGone, and what it keeps stays.
func (m *DockerMaker) droppable(id, dir string) (Manifest, error) {
	mf, err := ReadManifest(dir)
	if err != nil {
		if e := m.goneError(id, err); !errors.Is(e, err) || e != err {
			return Manifest{}, e
		}
		return Manifest{}, fmt.Errorf("%w: %v", agentworkspace.ErrPlaceGone, err)
	}
	if mf.DerivedFrom == "" {
		return Manifest{}, fmt.Errorf("checkout: place %s is not a derived place", id)
	}
	if st, _ := childState(mf); st == agentworkspace.StateGone {
		if terr := m.tombstoneError(id); terr != nil {
			return Manifest{}, terr
		}
		return Manifest{}, fmt.Errorf("%w: it was already over", agentworkspace.ErrPlaceGone)
	}
	return mf, nil
}

// Derived lists the places derived from the place parent. See PeerPlaces.Derived.
// They are those whose manifest names parent, in the order of their ids, then those
// only a tombstone remembers, oldest first.
func (m *DockerMaker) Derived(ctx context.Context, parent string) ([]agentworkspace.DerivedChild, error) {
	if !placeIDPattern.MatchString(parent) {
		return nil, fmt.Errorf("checkout: place id %q is not twelve lowercase hex digits", parent)
	}
	found, err := m.derivedFrom(parent)
	if err != nil {
		return nil, err
	}
	var out []agentworkspace.DerivedChild
	seen := map[string]bool{}
	for _, d := range found {
		seen[d.id] = true
		st, since := childState(d.mf)
		c := agentworkspace.DerivedChild{ID: d.id, State: st, Since: since}
		if st == agentworkspace.StateHeld {
			c.Held = heldOf(d.mf)
		}
		if st == agentworkspace.StateGone {
			// How it ended, as the maker recorded it, before any guess.
			c.Reason = "abandoned"
			if d.mf.Brought {
				c.Reason = endBrought
			}
			if t, ok := m.readTombstone(d.id); ok {
				c.Reason, c.Since = t.Reason, t.At
			}
		}
		out = append(out, c)
	}
	for _, t := range m.tombstones() {
		if t.Parent == parent && !seen[t.ID] {
			out = append(out, agentworkspace.DerivedChild{ID: t.ID, State: agentworkspace.StateGone, Reason: t.Reason, Since: t.At})
		}
	}
	if len(out) == 0 {
		// Nothing was derived from it: that is an answer only for a place that is there.
		dir, err := m.placeDir(parent)
		if err != nil {
			return nil, err
		}
		if _, err := ReadManifest(dir); err != nil {
			return nil, fmt.Errorf("%w: %v", agentworkspace.ErrPlaceGone, err)
		}
	}
	return out, nil
}

// sweepDerived judges a derived place a sweep found that nobody holds and that has
// neither ended nor begun to end. lock is the place's directory lock, which this
// gives back. A place whose holder is gone starts to rest; a resting place is kept
// while it is younger than RestingMaxAge, and returned otherwise. Its work then
// reaches a branch in two sweeps: this one returns it, holding the work, and the
// next lands what is held, as sweepHeld does.
func (m *DockerMaker) sweepDerived(ctx context.Context, id, dir string, lock *Lock, mf Manifest) sweepOutcome {
	switch {
	case mf.RestingSince.IsZero():
		// Its session ended without Rest: it rests from now.
		if err := m.restOrphan(ctx, id, dir, mf); err != nil {
			return sweepDone(lock, sweepFailed, fmt.Errorf("checkout: sweep %s: %w", id, err))
		}
		o := sweepDone(lock, sweepKept, nil)
		o.why = "its session ended unreturned, so it rests"
		return o
	case time.Since(mf.RestingSince) < m.o.RestingMaxAge:
		o := sweepDone(lock, sweepKept, nil)
		o.why = "resting since " + mf.RestingSince.Format(time.RFC3339)
		return o
	}
	// Nobody came back for it: it is returned, as a place whose session ends is. What
	// it holds is held from when it began to rest, so the next sweep lands it.
	if err := lock.Unlock(); err != nil {
		return sweepOutcome{action: sweepFailed, err: fmt.Errorf("checkout: sweep %s: %w", id, err)}
	}
	sweepHook(id)
	o := m.sweepContainer(ctx, id, dir)
	o.why = "the resting bound passed"
	return o
}

// pinEarlier gives a derived place that has no pins of its own the ones Derive makes,
// so a place an earlier version derived stays whole when its source's pins go. Its
// manifest names no stash, so that is read from the source's while it is there. It
// returns what could not be pinned, or "".
func (m *DockerMaker) pinEarlier(ctx context.Context, id, dir string, mf *Manifest) string {
	if st, _ := childState(*mf); mf.DerivedFrom == "" || mf.Run || !mf.Made || st == agentworkspace.StateGone {
		return ""
	}
	var src Manifest
	if sdir, err := m.placeDir(mf.DerivedFrom); err == nil {
		src, _ = ReadManifest(sdir) // zero when the source is gone
	}
	var notes []string
	for i, mr := range mf.Repos {
		if mr.Clone == "" || len(mr.Pins) > 0 {
			continue
		}
		for _, s := range src.Repos {
			if s.Path == mr.Path {
				mr.Stash = s.Stash
			}
		}
		err := pinClone(ctx, m.o.Git, id, &mr) // fails when an object is gone
		if err == nil {
			err = recordRepo(dir, mf, i, func(r *ManifestRepo) { r.Pins, r.Stash = mr.Pins, mr.Stash })
		}
		if err != nil {
			notes = append(notes, fmt.Sprintf("%s could not be pinned: %v", relTo(mf.Location, mr.Path), err))
		}
	}
	return strings.Join(notes, "; ")
}

// sweepHeld judges a returned derived place a sweep found. lock is the place's
// directory lock, which this gives back, and the caller holds the place's turn. Held
// work is kept until it is brought, landed or dropped, and once it is older than
// RestingMaxAge a sweep lands it; a landing that fails keeps it, with the reason, and
// one refused for good is not tried again. Held work is never dropped here. Files a
// bring did not get to remove, its process having died, are removed and never landed:
// the work is in the other place as branches.
func (m *DockerMaker) sweepHeld(ctx context.Context, id, dir string, lock *Lock, mf Manifest) sweepOutcome {
	kept := func(why string) sweepOutcome {
		o := sweepDone(lock, sweepKept, nil)
		o.why = why
		return o
	}
	switch st, _ := childState(mf); {
	case mf.Brought && slices.ContainsFunc(mf.Repos, func(mr ManifestRepo) bool { return len(mr.Returned) > 0 }):
		notes, err := m.endDerived(ctx, id, dir, mf, endBrought)
		if err != nil {
			return sweepDone(lock, sweepFailed, fmt.Errorf("checkout: sweep %s: remove what was brought, so a later sweep can try again: %w", id, err))
		}
		action := sweepUnmade
		if _, serr := os.Lstat(dir); serr == nil {
			action = sweepKept // a refused repository's work stays
		}
		o := sweepDone(lock, action, nil)
		o.why = strings.Join(append([]string{"its work was brought, so what was held was removed"}, notes...), "; ")
		return o
	case st != agentworkspace.StateHeld:
		return kept(strings.Join(keptNotes(mf), "; "))
	case refusedForGood(mf) != "":
		return kept("its returned work cannot be landed, so it is kept: " + refusedForGood(mf))
	case mf.HeldSince.IsZero():
		// Returned before the time was recorded: the bound runs from now.
		if err := UpdateManifest(dir, func(d *Manifest) { d.HeldSince = time.Now().UTC() }); err != nil {
			return sweepDone(lock, sweepFailed, fmt.Errorf("checkout: sweep %s: %w", id, err))
		}
		return kept("its returned work is held until it is brought, landed or dropped")
	case time.Since(mf.HeldSince) < m.o.RestingMaxAge:
		return kept("its returned work is held until it is brought, landed or dropped")
	}
	out, err := m.landHeld(ctx, id, dir, mf)
	if err != nil {
		why := "its returned work was held past the bound and did not land, so it is kept"
		if now, rerr := ReadManifest(dir); rerr == nil && refusedForGood(now) != "" {
			why = "its returned work cannot be landed, so it is kept: " + refusedForGood(now)
		}
		o := kept(why)
		if o.err == nil {
			o.refused = cmp.Or(unlanded(out), err.Error())
			o.returned = &out
		}
		return o
	}
	o := sweepDone(lock, sweepReturned, nil)
	o.why = "its returned work was held past the bound, so it was landed as a branch"
	o.returned = &out
	return o
}
