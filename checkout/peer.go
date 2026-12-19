package checkout

// A peer's place: a derived place that rests when its session ends, opens again,
// ends with its parent and tells its holder so, and that its parent lists and drops.
// The design is docs/peer-place.md. Everything here is keyed by place id; the secrets
// and handles of a harness are its own.

import (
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
var _ agentworkspace.PeerPlaces = (*DockerMaker)(nil)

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

// The kinds of a tombstone: how a derived place ended.
const (
	endParentReturned  = "parent-returned"
	endParentAbandoned = "parent-abandoned"
	endParentGone      = "parent-gone"
	endAbandoned       = "abandoned"
	endDropped         = "dropped"
	endHeldDropped     = "held-dropped"
	endRestingBound    = "resting-bound"
)

// tombstone records that a derived place is over, for the holder that calls on it
// afterwards and for its parent's list.
type tombstone struct {
	ID     string    `json:"id"`
	Parent string    `json:"parent"`
	Kind   string    `json:"kind"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

func (t tombstone) parentEnded() bool { return strings.HasPrefix(t.Kind, "parent-") }

func tombstoneReason(kind string) string {
	switch kind {
	case endParentReturned:
		return "parent returned"
	case endParentAbandoned:
		return "parent abandoned"
	case endParentGone:
		return "parent gone"
	case endAbandoned:
		return "abandoned"
	case endDropped:
		return "dropped"
	case endHeldDropped:
		return "returned work dropped"
	case endRestingBound:
		return "resting bound passed"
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
// there (cause): a *ParentEndedError when its parent ended, ErrPlaceGone with how it
// ended when the maker remembers, and cause otherwise.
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
	if t.parentEnded() {
		return &agentworkspace.ParentEndedError{Parent: t.Parent, Kind: strings.TrimPrefix(t.Kind, "parent-"), At: t.At}
	}
	return fmt.Errorf("%w: %s", agentworkspace.ErrPlaceGone, t.Reason)
}

// parentLives is whether the place id exists and has not ended.
func (m *DockerMaker) parentLives(id string) bool {
	dir, err := m.placeDir(id)
	if err != nil {
		return false
	}
	mf, err := ReadManifest(dir)
	return err == nil && mf.Made && !mf.Ended && !mf.Abandoned && !mf.Abandoning && !mf.Returning
}

// childState is the state of the derived place whose manifest is mf.
func childState(mf Manifest) (agentworkspace.DerivedState, time.Time) {
	switch {
	case mf.Abandoned:
		return agentworkspace.StateGone, time.Time{}
	case mf.Ended:
		for _, mr := range mf.Repos {
			if len(mr.Returned) > 0 {
				if mf.Brought {
					return agentworkspace.StateBrought, time.Time{}
				}
				return agentworkspace.StateHeld, time.Time{}
			}
		}
		return agentworkspace.StateGone, time.Time{}
	case !mf.RestingSince.IsZero():
		return agentworkspace.StateResting, mf.RestingSince
	}
	return agentworkspace.StateWorking, time.Time{}
}

// heldOf is the heads a derived place holds, per repository, as the host listed them.
func heldOf(mf Manifest) []agentworkspace.BroughtRepo {
	if mf.Brought && len(mf.BroughtRefs) > 0 {
		return slices.Clone(mf.BroughtRefs) // freed once brought: the record is what there is
	}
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

// endChild ends the derived place did, in any state but gone: a place a session
// holds, here or at rest, is stopped and removed with its state; held work is
// dropped. The caller holds the parent's turn. It records a tombstone of kind, and
// returns the place as it was, with notes naming any held work dropped.
func (m *DockerMaker) endChild(ctx context.Context, did, parent, kind string) (agentworkspace.DerivedChild, []string, error) {
	dir, err := m.placeDir(did)
	if err != nil {
		return agentworkspace.DerivedChild{}, nil, err
	}
	release, err := m.takeTurn(ctx, did)
	if err != nil {
		return agentworkspace.DerivedChild{}, nil, err
	}
	defer release()
	mf, err := ReadManifest(dir)
	if errors.Is(err, os.ErrNotExist) {
		return agentworkspace.DerivedChild{ID: did, State: agentworkspace.StateGone}, nil, nil
	}
	if err != nil {
		return agentworkspace.DerivedChild{}, nil, err
	}
	st, since := childState(mf)
	child := agentworkspace.DerivedChild{ID: did, State: st, Since: since, Held: heldOf(mf)}
	var notes []string
	if st == agentworkspace.StateHeld || st == agentworkspace.StateBrought {
		notes = heldDropNotes(mf)
	}

	// Take the place down: the container goes, then what it made, then the directory.
	m.mu.Lock()
	lp := m.live[did]
	delete(m.live, did)
	m.mu.Unlock()
	var lock *Lock
	if lp != nil {
		if lp.c != nil && !lp.ended {
			if err := lp.c.Close(context.WithoutCancel(ctx)); err != nil {
				m.keep(did, lp)
				return child, nil, fmt.Errorf("checkout: end the container of %s: %w", did, err)
			}
			lp.ended = true
		}
		lock = lp.lock
	} else if lock, err = LockDir(dir); err != nil {
		if errors.Is(err, ErrLocked) {
			return child, nil, fmt.Errorf("checkout: place %s is held by another process: %w", did, err)
		}
		return child, nil, err
	}
	if mf.Made && !mf.Ended && mf.ContainerName != "" {
		err = m.unmakeRecorded(context.WithoutCancel(ctx), did, dir, mf)
	} else {
		err = removeTree(dir)
	}
	err = errors.Join(err, lock.Unlock())
	if err != nil {
		return child, notes, fmt.Errorf("checkout: end the derived place %s: %w", did, err)
	}
	m.writeTombstone(tombstone{ID: did, Parent: parent, Kind: kind})
	return child, notes, nil
}

// endChildren ends each derived place of the parent mf, as the parent ends (kind is
// endParentReturned or endParentAbandoned), and reports the notes and the places as
// they were. The caller holds the parent's turn.
func (m *DockerMaker) endChildren(ctx context.Context, mf Manifest, kind string) ([]string, []agentworkspace.DerivedChild) {
	var notes []string
	var out []agentworkspace.DerivedChild
	for _, did := range mf.Derived {
		child, held, err := m.endChild(ctx, did, mf.ID, kind)
		if err != nil {
			notes = append(notes, scrubText(fmt.Sprintf("checkout: a derived place was not abandoned: %v", err), did))
			continue
		}
		if child.State == agentworkspace.StateGone {
			continue
		}
		child.Reason = tombstoneReason(kind)
		out = append(out, child)
		notes = append(notes, held...)
		if child.State == agentworkspace.StateWorking || child.State == agentworkspace.StateResting {
			notes = append(notes, "checkout: a derived place had not been returned, so it was abandoned with its source")
		}
	}
	return notes, out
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
	case !mf.Made || mf.Returning || mf.Rerun || mf.Abandoning || mf.Abandoned || mf.Ended:
		return fmt.Errorf("checkout: place %s is being returned or has ended, so it does not rest", id)
	case !m.parentLives(mf.DerivedFrom):
		return &agentworkspace.ParentEndedError{Parent: mf.DerivedFrom, Kind: "gone", At: time.Now()}
	}
	if lp.c != nil && !lp.ended {
		if err := lp.c.Stop(ctx); err != nil {
			return fmt.Errorf("checkout: stop the container of %s: %w", id, err)
		}
		lp.ended = true
	}
	// Its services end with the session: their data does not survive a rest. The network
	// stays, which the stopped container still points at.
	if err := m.restServicesOf(ctx, id, mf); err != nil {
		return fmt.Errorf("checkout: end the services of %s: %w", id, err)
	}
	if err := UpdateManifest(dir, func(d *Manifest) { d.RestingSince, d.Stopped = time.Now().UTC(), true }); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.live, id)
	m.mu.Unlock()
	return lp.lock.Unlock()
}

// Reopen takes the resting derived place id again. See PeerPlaces.Reopen. Its
// container is started with the container package's WithStart, the place's own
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
	if st, _ := childState(mf); st != agentworkspace.StateResting {
		if st == agentworkspace.StateGone {
			if terr := m.tombstoneError(id); terr != nil {
				return fail(terr)
			}
		}
		return fail(fmt.Errorf("%w: it is %s", agentworkspace.ErrNotResting, st))
	}
	if !m.parentLives(mf.DerivedFrom) {
		return fail(&agentworkspace.ParentEndedError{Parent: mf.DerivedFrom, Kind: "gone", At: time.Now()})
	}
	if mf.Recorded == nil {
		return fail(fmt.Errorf("checkout: place %s recorded no statement", id))
	}
	if err := container.CheckLocalEndpoint(ctx, m.o.Docker); err != nil {
		return fail(fmt.Errorf("checkout: %w", err))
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
	if mf.Services != nil {
		statement.Place.Services = placeServices
	}
	if err := UpdateManifest(dir, func(d *Manifest) {
		d.RestingSince, d.Stopped, d.SleepPID = time.Time{}, false, pid
		if d.Recorded != nil && mf.Services != nil {
			d.Recorded.Place.Services = placeServices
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
	mf, err := ReadManifest(dir)
	if err != nil {
		if e := m.goneError(id, err); !errors.Is(e, err) || e != err {
			return agentworkspace.Dropped{}, e
		}
		return agentworkspace.Dropped{}, fmt.Errorf("%w: %v", agentworkspace.ErrPlaceGone, err)
	}
	if mf.DerivedFrom == "" {
		return agentworkspace.Dropped{}, fmt.Errorf("checkout: place %s is not a derived place", id)
	}
	// The parent's turn first, then the place's: the order an ending parent takes.
	parent := mf.DerivedFrom
	if m.placeExists(parent) {
		release, err := m.takeTurn(ctx, parent)
		if err != nil {
			return agentworkspace.Dropped{}, err
		}
		defer release()
	}
	child, _, err := m.endChild(ctx, id, parent, endDropped)
	if err != nil {
		return agentworkspace.Dropped{}, err
	}
	if child.State == agentworkspace.StateGone {
		return agentworkspace.Dropped{}, fmt.Errorf("%w: it was already over", agentworkspace.ErrPlaceGone)
	}
	m.unlistDerivedLocked(parent, id)
	return agentworkspace.Dropped{ID: id, State: child.State, Held: child.Held}, nil
}

// unlistDerivedLocked removes id from the Derived list of the place from, whose turn
// the caller holds.
func (m *DockerMaker) unlistDerivedLocked(from, id string) {
	dir, err := m.placeDir(from)
	if err != nil {
		return
	}
	if _, err := os.Stat(dir); err != nil {
		return
	}
	_ = UpdateManifest(dir, func(mf *Manifest) {
		mf.Derived = slices.DeleteFunc(mf.Derived, func(d string) bool { return d == id })
	})
}

// Derived lists the derived places of the place parent. See PeerPlaces.Derived.
func (m *DockerMaker) Derived(ctx context.Context, parent string) ([]agentworkspace.DerivedChild, error) {
	if !placeIDPattern.MatchString(parent) {
		return nil, fmt.Errorf("checkout: place id %q is not twelve lowercase hex digits", parent)
	}
	dir, err := m.placeDir(parent)
	if err != nil {
		return nil, err
	}
	pmf, perr := ReadManifest(dir)
	var out []agentworkspace.DerivedChild
	seen := map[string]bool{}
	if perr == nil {
		for _, did := range pmf.Derived {
			seen[did] = true
			ddir, err := m.placeDir(did)
			if err != nil {
				continue
			}
			mf, err := ReadManifest(ddir)
			if err != nil {
				c := agentworkspace.DerivedChild{ID: did, State: agentworkspace.StateGone, Reason: "unknown"}
				if t, ok := m.readTombstone(did); ok {
					c.Reason, c.Since = t.Reason, t.At
				}
				out = append(out, c)
				continue
			}
			st, since := childState(mf)
			c := agentworkspace.DerivedChild{ID: did, State: st, Since: since, Held: heldOf(mf)}
			if st == agentworkspace.StateBrought {
				if _, serr := os.Stat(filepath.Join(ddir, returnedDir)); serr == nil && !mf.Freed {
					c.Refetchable = true
				}
			}
			if st == agentworkspace.StateGone {
				// How it ended, as the maker recorded it, before any guess.
				c.Reason = "abandoned"
				if t, ok := m.readTombstone(did); ok {
					c.Reason, c.Since = t.Reason, t.At
				}
			}
			out = append(out, c)
		}
	}
	found := perr == nil
	for _, t := range m.tombstones() {
		if t.Parent == parent && !seen[t.ID] {
			found = true
			out = append(out, agentworkspace.DerivedChild{ID: t.ID, State: agentworkspace.StateGone, Reason: t.Reason, Since: t.At})
		}
	}
	if !found {
		return nil, fmt.Errorf("%w: %v", agentworkspace.ErrPlaceGone, perr)
	}
	return out, nil
}

// sweepDerived judges a derived place a sweep found that nobody holds and that has
// neither ended nor begun to end. lock is the place's directory lock, which this
// gives back. A place whose holder is gone starts to rest; a resting place is kept
// while its parent lives and it is younger than RestingMaxAge, and abandoned
// otherwise, with the reason in the outcome.
func (m *DockerMaker) sweepDerived(ctx context.Context, id, dir string, lock *Lock, mf Manifest) sweepOutcome {
	alive := m.parentLives(mf.DerivedFrom)
	resting := !mf.RestingSince.IsZero()
	why := ""
	switch {
	case !alive:
		why = "its parent place is gone"
	case resting && time.Since(mf.RestingSince) >= m.o.RestingMaxAge:
		why = "the resting bound passed"
	case !resting:
		// Its session ended without Rest: it rests from now.
		if mf.ContainerID != "" {
			runDocker(ctx, m.o.Docker, nil, "stop", mf.ContainerID)
		}
		if err := UpdateManifest(dir, func(d *Manifest) { d.RestingSince, d.Stopped = time.Now().UTC(), true }); err != nil {
			return sweepDone(lock, sweepFailed, fmt.Errorf("checkout: sweep %s: %w", id, err))
		}
		o := sweepDone(lock, sweepKept, nil)
		o.why = "its session ended unreturned, so it rests while its parent place lives"
		return o
	default:
		o := sweepDone(lock, sweepKept, nil)
		o.why = fmt.Sprintf("resting since %s, and its parent place lives", mf.RestingSince.Format(time.RFC3339))
		return o
	}
	// It is abandoned, not returned: nobody is left to bring its work in.
	if err := UpdateManifest(dir, func(d *Manifest) { d.Abandoning = true }); err != nil {
		return sweepDone(lock, sweepFailed, fmt.Errorf("checkout: sweep %s: %w", id, err))
	}
	if err := lock.Unlock(); err != nil {
		return sweepOutcome{action: sweepFailed, err: fmt.Errorf("checkout: sweep %s: %w", id, err)}
	}
	sweepHook(id)
	o := m.sweepContainer(ctx, id, dir)
	o.why = why
	if o.err == nil && o.action == sweepAbandoned {
		kind := endRestingBound
		if !alive {
			kind = endParentGone
		}
		m.writeTombstone(tombstone{ID: id, Parent: mf.DerivedFrom, Kind: kind})
		if alive {
			m.unlistDerived(ctx, mf.DerivedFrom, id)
		}
	}
	return o
}
