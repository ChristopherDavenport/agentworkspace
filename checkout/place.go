package checkout

// The docker maker's calls on a place it holds: Discards, Status and Abandon,
// with the stubs Fetch and Sweep that come later. Make is in docker.go, and
// Return, which Abandon shares its steps with, is in return.go. The design is
// docs/checkout.md.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// statusTimeout ends the status script that reads each repository of a place.
const statusTimeout = 60 * time.Second

// Discards lists the files the place id changed outside its repositories, which
// a return drops. It is Discards of the place's outside overlay, listed against
// the Location, the way Return lists it. A place with no outside overlay, whose
// Location is itself one repository, has none to list.
func (m *DockerMaker) Discards(ctx context.Context, id string) (agentworkspace.DiscardList, error) {
	release, err := m.takeTurn(ctx, id)
	if err != nil {
		return agentworkspace.DiscardList{}, err
	}
	defer release()
	_, mf, err := m.place(ctx, id)
	if err != nil {
		return agentworkspace.DiscardList{}, err
	}
	if mf.OutsideUpper == "" {
		return agentworkspace.DiscardList{}, nil
	}
	return Discards(ctx, mf.OutsideUpper, mf.Location, discardsMax)
}

// Status reports the place id's repositories: each one's head, branch, changed
// or untracked paths and commits past its start. It runs StatusScript in the
// place over the repositories that are cloned, and reports each one's path
// relative to the Location. A repository the script could not read has an
// empty Head and zero counts.
func (m *DockerMaker) Status(ctx context.Context, id string) (agentworkspace.PlaceStatus, error) {
	release, err := m.takeTurn(ctx, id)
	if err != nil {
		return agentworkspace.PlaceStatus{}, err
	}
	defer release()
	lp, mf, err := m.place(ctx, id)
	if err != nil {
		return agentworkspace.PlaceStatus{}, err
	}
	if lp.c == nil {
		// An rw place held with no container whose work is not packed has its work in
		// its git directories, in no saved bundle: only Abandon ends it.
		if mf.Mode == rwModeName && !packed(&mf) {
			return agentworkspace.PlaceStatus{}, fmt.Errorf("checkout: status of place %s: its container is stopped or gone, and its work was not packed, so it is in no saved bundle; only Abandon ends it, and keeps the work", id)
		}
		return agentworkspace.PlaceStatus{}, fmt.Errorf("checkout: status of place %s: its container is stopped or gone, and its work is in saved bundles; Return finishes it", id)
	}
	var repos []StatusRepo
	var dirs []string
	for _, mr := range mf.Repos {
		if mr.ReadOnly {
			continue
		}
		if strings.Contains(mr.Path, "\n") {
			return agentworkspace.PlaceStatus{}, fmt.Errorf("checkout: status of place %s: repository %q has a newline in its path", id, mr.Path)
		}
		repos = append(repos, StatusRepo{Dir: mr.Path, Starts: startOIDs(mr.StartRefs, mr.StartHead)})
		dirs = append(dirs, mr.Path)
	}
	if len(repos) == 0 {
		return agentworkspace.PlaceStatus{}, nil
	}
	sctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	argv := append([]string{"/bin/sh", "-c", StatusScript, "sh"}, StatusArgs(repos)...)
	out, _, exit, err := lp.c.Exec(sctx, argv, nil, "", nil)
	if terr := timedOut(ctx, sctx, "the status of the place's repositories", statusTimeout); terr != nil {
		return agentworkspace.PlaceStatus{}, terr
	}
	if err != nil {
		return agentworkspace.PlaceStatus{}, fmt.Errorf("checkout: status of place %s: %w", id, err)
	}
	if exit != 0 {
		return agentworkspace.PlaceStatus{}, fmt.Errorf("checkout: status of place %s: the script exited %d: %s", id, exit, lastLine(string(out)))
	}
	rows, err := ParseStatusOutput(out, dirs)
	if err != nil {
		return agentworkspace.PlaceStatus{}, fmt.Errorf("checkout: status of place %s: %w", id, err)
	}
	for i := range rows {
		rows[i].Path = relTo(mf.Location, dirs[i])
	}
	return agentworkspace.PlaceStatus{Repos: rows}, nil
}

// Fetch brings the files of an ecosystem's fetch into the place id, as the
// request asks: the ecosystem the place was made with, and the directory and the
// packages it names. It refuses a request that does not Check, a place whose
// manifest says a return has begun on it, has been abandoned or has ended, and
// an ecosystem the place was not made with. A directory no clone holds, or one in
// an overlay, is a result with Failed set. The work is in fetch.go's fetchInto.
func (m *DockerMaker) Fetch(ctx context.Context, id string, req agentworkspace.FetchRequest) (agentworkspace.FetchResult, error) {
	if err := req.Check(); err != nil {
		return agentworkspace.FetchResult{}, fmt.Errorf("checkout: the fetch request is refused: %w", err)
	}
	release, err := m.takeTurn(ctx, id)
	if err != nil {
		return agentworkspace.FetchResult{}, err
	}
	defer release()
	lp, mf, err := m.place(ctx, id)
	if err != nil {
		return agentworkspace.FetchResult{}, err
	}
	switch {
	case mf.Returning, mf.Rerun:
		return agentworkspace.FetchResult{}, fmt.Errorf("checkout: place %s is being returned", id)
	case mf.Abandoning, mf.Abandoned:
		return agentworkspace.FetchResult{}, fmt.Errorf("checkout: place %s is abandoned", id)
	case mf.Ended:
		return agentworkspace.FetchResult{}, fmt.Errorf("checkout: place %s has ended", id)
	case !mf.Made:
		return agentworkspace.FetchResult{}, fmt.Errorf("checkout: place %s is not made: its Make did not finish, so Sweep unmakes it", id)
	case mf.Mode == rwModeName:
		return agentworkspace.FetchResult{}, errors.New("checkout: fetch in rw mode is not built yet")
	}
	if !slices.Contains(mf.Ecosystems, req.Ecosystem) {
		return agentworkspace.FetchResult{}, fmt.Errorf("checkout: place %s was not made with ecosystem %q", id, req.Ecosystem)
	}
	eco := m.ecosystemNamed(req.Ecosystem)
	if eco == nil {
		return agentworkspace.FetchResult{}, fmt.Errorf("checkout: ecosystem %q is not in the maker's config", req.Ecosystem)
	}
	repo, rel, ok := fetchSite(mf, req.Dir)
	if !ok {
		shown := req.Dir
		if shown == "" {
			shown = "."
		}
		return agentworkspace.FetchResult{Failed: shown + " is not in a cloned repository"}, nil
	}
	return m.fetchInto(ctx, id, lp, mf, eco, repo, rel, req.Add)
}

// The actions Sweep reports for a place.
const (
	sweepUnmade    = "unmade"
	sweepReturned  = "returned"
	sweepKept      = "kept"
	sweepBusy      = "busy"
	sweepFailed    = "failed"
	sweepAbandoned = "abandoned"
)

// Sweep finds the places in the state directory and finishes each one by its
// state, in id order. A place this maker holds is skipped and not listed. Any
// other place is listed with one of these actions:
//
//   - busy: its state directory's lock is held by another holder. Nothing is
//     touched. A place whose Make has not written its manifest yet is waited for
//     and then is busy; when ctx ends first, it is failed with ctx's error.
//   - failed: its manifest cannot be read, so nothing is touched; or it could
//     not be finished, and its error says whether a later sweep can try again.
//   - unmade: its Make did not finish. Its container, overlays and pins are
//     removed, then its clones and its state directory.
//   - kept: it ended, or was abandoned, with work kept in its state directory.
//     Nothing is done, so the bundles and clones stay for the person.
//   - returned: its container runs. Its return runs as the place's own call
//     would; a return that fails leaves the place held by this maker.
//   - returned, for a place whose container is gone (a stopped container is
//     removed first): its pack is rerun in fresh containers over its volumes,
//     and it ends as a return does. A rerun that fails is failed, and a later
//     sweep runs it again. An rw place has no rerun: when its container is gone
//     it is failed, with the not-recovered error, and everything is kept, unless
//     its Abandoning is set (see abandoned).
//   - abandoned: an Abandon began on it and a crash interrupted it. It is
//     finished as Abandon finishes: its work is packed, kept, and nothing lands.
//     An rw place whose container is stopped or gone is finished this way too,
//     packed or not, as Abandon finishes one with no container.
//
// A returned place carries what its return brought back in Returned, partial when
// the return failed. Its Err is set when a repository did not land, and names it.
//
// Sweep goes on past a failed place. It returns every listed place beside the
// errors.Join of the failures.
func (m *DockerMaker) Sweep(ctx context.Context) ([]agentworkspace.Swept, error) {
	stateDir, err := resolvedDir(m.o.StateDir)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		return nil, fmt.Errorf("checkout: sweep: read the state directory: %w", err)
	}
	var out []agentworkspace.Swept
	var errs []error
	if err := sweepDeriveTmp(stateDir); err != nil {
		errs = append(errs, fmt.Errorf("checkout: sweep: remove the temporary directories of derives: %w", err))
	}
	for _, e := range entries {
		id := e.Name()
		if !e.IsDir() || !placeIDPattern.MatchString(id) {
			continue
		}
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		o, listed := m.sweepPlace(ctx, id)
		if !listed {
			continue
		}
		s := agentworkspace.Swept{ID: id, Action: o.action, Returned: o.returned, Why: o.why}
		switch {
		case o.err != nil:
			s.Err = o.err.Error()
			errs = append(errs, o.err)
		case o.refused != "":
			s.Err = o.refused
		}
		out = append(out, s)
	}
	// After the places are finished, so a baseline a place named is judged by the
	// manifests that remain.
	m.pruneTombstones()
	if err := m.sweepBaselines(stateDir); err != nil {
		errs = append(errs, fmt.Errorf("checkout: sweep: remove baselines: %w", err))
	}
	return out, errors.Join(errs...)
}

// placeExists is whether the state directory of the place id is there.
func (m *DockerMaker) placeExists(id string) bool {
	dir, err := m.placeDir(id)
	if err != nil {
		return true
	}
	_, serr := os.Stat(dir)
	return serr == nil
}

// holds is whether this maker holds the place id.
func (m *DockerMaker) holds(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.live[id] != nil
}

// sweepOutcome is what a sweep did with one place: its action, the error of a
// failed action, the result of the return it ran (partial when that failed), and
// the refusals a return that finished recorded, as a Swept's Err.
type sweepOutcome struct {
	why      string // why the sweep did what it did, when it judged
	action   string
	err      error
	returned *agentworkspace.Returned
	refused  string
}

// sweepHook is called between a sweep's reading of a place's manifest and its
// taking the place again, so a test can change the place in that window. A run
// does nothing in it.
var sweepHook = func(id string) {}

// sweepPlace finishes the place id, which this maker does not hold, and returns
// its outcome, and whether the sweep lists it at all. It takes the place's turn
// first, so no call of this maker runs on the place meanwhile, and then rechecks
// that the maker does not hold it. It takes the place's state directory's lock
// without waiting, and holds it while it reads the manifest and decides.
func (m *DockerMaker) sweepPlace(ctx context.Context, id string) (sweepOutcome, bool) {
	// A place this maker holds is not swept. One it does not hold has no run of this
	// maker's, and its run turn is taken first all the same (the lock order is in
	// runTurnKey).
	if m.holds(id) {
		return sweepOutcome{}, false
	}
	runTurn, err := m.takeTurn(ctx, runTurnKey(id))
	if err != nil {
		return sweepOutcome{action: sweepFailed, err: fmt.Errorf("checkout: sweep %s: %w", id, err)}, true
	}
	defer runTurn()
	release, err := m.takeTurn(ctx, id)
	if err != nil {
		return sweepOutcome{action: sweepFailed, err: fmt.Errorf("checkout: sweep %s: %w", id, err)}, true
	}
	defer release()
	if m.holds(id) {
		return sweepOutcome{}, false
	}
	dir, err := m.placeDir(id)
	if err != nil {
		return sweepOutcome{action: sweepFailed, err: fmt.Errorf("checkout: sweep %s: %w", id, err)}, true
	}
	// A place with no manifest may be one a Make is making now, so its lock is not
	// touched here: sweepUnwritten waits for that Make first.
	if _, err := os.Lstat(manifestFile(dir)); errors.Is(err, os.ErrNotExist) {
		if o, listed, written := m.sweepUnwritten(ctx, id, dir); !written {
			return o, listed
		}
	}
	lock, err := LockDir(dir)
	if errors.Is(err, ErrLocked) {
		return sweepOutcome{action: sweepBusy}, true
	}
	if errors.Is(err, os.ErrNotExist) {
		// Another holder finished the place since the state directory was read.
		return sweepOutcome{}, false
	}
	if err != nil {
		return sweepOutcome{action: sweepFailed, err: fmt.Errorf("checkout: sweep %s: %w", id, err)}, true
	}
	mf, err := ReadManifest(dir)
	if err != nil {
		return sweepDone(lock, sweepFailed, fmt.Errorf("checkout: sweep %s: the manifest cannot be read, so nothing is touched: %w", id, err)), true
	}
	switch {
	case mf.Run:
		// A run's directory that nobody holds: what it made goes with it.
		if err := m.endRun(ctx, id, dir, mf.ImageID); err != nil {
			return sweepDone(lock, sweepFailed, fmt.Errorf("checkout: sweep %s: remove the run, so a later sweep can try again: %w", id, err)), true
		}
		return sweepDone(lock, sweepUnmade, nil), true
	case !mf.Made:
		if err := m.unmakeRecorded(ctx, id, dir, mf); err != nil {
			if errors.Is(err, container.ErrLocked) {
				return sweepDone(lock, sweepBusy, nil), true
			}
			return sweepDone(lock, sweepFailed, fmt.Errorf("checkout: sweep %s: unmake it, so a later sweep can try again: %w", id, err)), true
		}
		return sweepDone(lock, sweepUnmade, nil), true
	case mf.DerivedFrom != "" && mf.Ended && !mf.Abandoned && !m.placeExists(mf.DerivedFrom):
		// A returned derived place holds its work for Bring into running places, and
		// its source is gone: nothing can bring it, so it goes, and the heads dropped
		// are named.
		notes := heldDropNotes(mf)
		if err := removeTree(dir); err != nil {
			return sweepDone(lock, sweepFailed, fmt.Errorf("checkout: sweep %s: remove the returned place: %w", id, err)), true
		}
		o := sweepDone(lock, sweepAbandoned, nil)
		o.returned = &agentworkspace.Returned{Notes: notes}
		o.why = "its parent place is gone, so nothing can bring its held work"
		m.writeTombstone(tombstone{ID: id, Parent: mf.DerivedFrom, Kind: endParentGone})
		return o, true
	case mf.DerivedFrom != "" && mf.Ended && !mf.Abandoned:
		o := sweepDone(lock, sweepKept, nil)
		o.why = "its returned work is held for Bring while its parent place lives"
		return o, true
	case mf.DerivedFrom != "" && !mf.Ended && !mf.Abandoned && !mf.Abandoning && !mf.Returning && !mf.Rerun:
		return m.sweepDerived(ctx, id, dir, lock, mf), true
	case mf.Ended || mf.Abandoned:
		return sweepDone(lock, sweepKept, nil), true
	}
	// A persistent place whose container runs is left as it is: it was made to outlive
	// its session, so nothing is attached or ended. One that is being returned or
	// abandoned, or was rerun, is finished as any place is.
	if mf.Persistent && !mf.Returning && !mf.Abandoning && !mf.Rerun {
		running, rerr := m.containerRunning(ctx, mf.ContainerID)
		if rerr != nil {
			return sweepDone(lock, sweepFailed, fmt.Errorf("checkout: sweep %s: nothing is touched: %w", id, rerr)), true
		}
		if running {
			return sweepDone(lock, sweepKept, nil), true
		}
	}
	// The place's container is recorded. Its lock is given back, since the place
	// is taken again, and then it is returned or, when its container is gone, rerun.
	if err := lock.Unlock(); err != nil {
		return sweepOutcome{action: sweepFailed, err: fmt.Errorf("checkout: sweep %s: %w", id, err)}, true
	}
	sweepHook(id)
	return m.sweepContainer(ctx, id, dir), true
}

// sweepUnwritten finishes the place id, whose directory dir has no manifest. A
// Make makes the directory, locks it and writes the manifest under the state
// directory's lock, so this takes that lock first, waiting for a Make under way;
// without it, the sweep could take the new place's lock before the Make does, or
// remove the directory under it. written is true when the manifest is there once
// the lock is held: the place is then swept as any other is, and nothing was
// done here. A directory that is gone is not listed.
func (m *DockerMaker) sweepUnwritten(ctx context.Context, id, dir string) (o sweepOutcome, listed, written bool) {
	failed := func(err error) sweepOutcome {
		return sweepOutcome{action: sweepFailed, err: fmt.Errorf("checkout: sweep %s: %w", id, err)}
	}
	stateLock, err := lockStateWait(ctx, filepath.Dir(dir))
	if err != nil {
		return failed(err), true, false
	}
	defer func() {
		if err := stateLock.Unlock(); err != nil {
			o, listed, written = failed(errors.Join(o.err, err)), true, false
		}
	}()
	if _, err := os.Lstat(manifestFile(dir)); err == nil {
		return sweepOutcome{}, false, true
	}
	lock, err := LockDir(dir)
	switch {
	case errors.Is(err, ErrLocked):
		return sweepOutcome{action: sweepBusy}, true, false
	case errors.Is(err, os.ErrNotExist):
		return sweepOutcome{}, false, false
	case err != nil:
		return failed(err), true, false
	}
	// A place whose Make stopped before it wrote the manifest made nothing yet: its
	// directory holds the lock alone, and that goes.
	empty, err := holdsOnlyLock(dir)
	if err != nil {
		return sweepDone(lock, sweepFailed, fmt.Errorf("checkout: sweep %s: %w", id, err)), true, false
	}
	if !empty {
		return sweepDone(lock, sweepFailed, fmt.Errorf("checkout: sweep %s: it has no manifest and holds other files, so nothing is touched", id)), true, false
	}
	return removeEmptyPlace(dir, lock), true, false
}

// holdsOnlyLock is whether dir holds no file but its lock file.
func holdsOnlyLock(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if e.Name() != lockName {
			return false, nil
		}
	}
	return true, nil
}

// removeEmptyPlace removes the state directory dir of a place whose Make never
// wrote its manifest. The caller holds lock: the lock file goes, the lock is
// given back, and then the directory, which the action unmade reports.
func removeEmptyPlace(dir string, lock *Lock) sweepOutcome {
	if err := os.Remove(filepath.Join(dir, lockName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return sweepDone(lock, sweepFailed, fmt.Errorf("checkout: sweep: remove the lock of %s: %w", dir, err))
	}
	if err := lock.Unlock(); err != nil {
		return sweepOutcome{action: sweepFailed, err: err}
	}
	if err := os.Remove(dir); err != nil {
		return sweepOutcome{action: sweepFailed, err: fmt.Errorf("checkout: sweep: remove %s: %w", dir, err)}
	}
	return sweepOutcome{action: sweepUnmade}
}

// sweepDone gives back a place's lock and returns the outcome of action with err.
// A failed unlock is a failure, with the error of the unlock joined in.
func sweepDone(lock *Lock, action string, err error) sweepOutcome {
	if uerr := lock.Unlock(); uerr != nil {
		return sweepOutcome{action: sweepFailed, err: errors.Join(err, uerr)}
	}
	return sweepOutcome{action: action, err: err}
}

// unlanded is the summary of the repositories a return did not land, from each
// repository's error, or "" when every one landed.
func unlanded(out agentworkspace.Returned) string {
	var parts []string
	for _, r := range out.Repos {
		if r.Err != "" {
			parts = append(parts, fmt.Sprintf("%s (%s)", r.Path, r.Err))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "checkout: these repositories did not land: " + strings.Join(parts, "; ")
}

// sweepContainer finishes the made place id, whose container the sweep read the
// state of. The caller holds the place's turn. The state directory's lock is taken
// again, and the manifest read again under it, before anything is done: a place
// that ended, was abandoned or was not made in the meantime is kept, not acted on.
// Its container is attached and the place returned, and a return that fails leaves
// the place held by this maker. A container that is gone, or stopped, is removed
// and the place is rerun instead.
func (m *DockerMaker) sweepContainer(ctx context.Context, id, dir string) sweepOutcome {
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return sweepOutcome{action: sweepFailed, err: fmt.Errorf("checkout: sweep %s: %w", id, err)}
	}
	lock, err := LockDir(dir)
	if errors.Is(err, ErrLocked) {
		return sweepOutcome{action: sweepBusy}
	}
	if err != nil {
		return sweepOutcome{action: sweepFailed, err: fmt.Errorf("checkout: sweep %s: %w", id, err)}
	}
	mf, err := ReadManifest(dir)
	if err != nil {
		return sweepDone(lock, sweepFailed, fmt.Errorf("checkout: sweep %s: %w", id, err))
	}
	if !mf.Made || mf.Ended || mf.Abandoned {
		return sweepDone(lock, sweepKept, nil)
	}
	lp := &livePlace{lock: lock}
	c, err := container.Attach(ctx, mf.ContainerID, container.WithDocker(m.o.Docker), container.WithLockDir(lockDir))
	switch {
	case err == nil:
		lp.c = c
		m.keep(id, lp)
		return m.sweepFinish(ctx, id, dir, lp, mf)
	case errors.Is(err, container.ErrLocked):
		return sweepDone(lock, sweepBusy, nil)
	case errors.Is(err, container.ErrNotRunning) && mf.Mode == rwModeName && (mf.Abandoning || packed(&mf)):
		// Its work is all in saved bundles, so nothing is left to stop or pack: the
		// return finishes it with no container (rwreturn.go). An abandon a crash
		// interrupted finishes so too, packed or not: abandonPlace ends an unpacked
		// one without recovering anything (rwAbandonUnpacked), as Abandon does.
		return m.sweepFinish(ctx, id, dir, lp, mf)
	case errors.Is(err, container.ErrNotRunning) && mf.Mode == rwModeName:
		// An rw place has no rerun: its processes cannot be stopped from here, so
		// nothing is returned, and its work stays in its git directories.
		return sweepDone(lock, sweepFailed, fmt.Errorf("checkout: sweep %s: %w", id, rwNotRecovered(dir, nil)))
	case errors.Is(err, container.ErrNotRunning):
		return m.rerunGone(ctx, id, dir, lp, mf)
	default:
		return sweepDone(lock, sweepFailed, fmt.Errorf("checkout: sweep %s: %w; a later sweep can try again", id, err))
	}
}

// rerunGone reruns the made place id, whose container is gone or stopped, with
// the state directory's lock lp holds and the manifest mf read under it. A stopped
// container is removed first, as container.Remove ends it. The place is not held
// by the maker: a return that fails leaves nothing held, and its lock is given back.
func (m *DockerMaker) rerunGone(ctx context.Context, id, dir string, lp *livePlace, mf Manifest) sweepOutcome {
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return sweepDone(lp.lock, sweepFailed, fmt.Errorf("checkout: sweep %s: %w", id, err))
	}
	// A container that docker does not hold is gone only on this machine.
	if err := m.checkEndpoint(ctx); err != nil {
		return sweepDone(lp.lock, sweepFailed, fmt.Errorf("checkout: sweep %s: nothing is touched: %w", id, err))
	}
	if err := container.Remove(ctx, mf.ContainerName, container.WithDocker(m.o.Docker), container.WithLockDir(lockDir)); err != nil {
		if errors.Is(err, container.ErrLocked) {
			return sweepDone(lp.lock, sweepBusy, nil)
		}
		return sweepDone(lp.lock, sweepFailed, fmt.Errorf("checkout: sweep %s: remove the stopped container, so a later sweep can try again: %w", id, err))
	}
	if err := m.removeServicesOf(ctx, id, mf); err != nil {
		return sweepDone(lp.lock, sweepFailed, fmt.Errorf("checkout: sweep %s: remove the services, so a later sweep can try again: %w", id, err))
	}
	return m.sweepFinish(ctx, id, dir, lp, mf)
}

// sweepFinish ends the made place id that a sweep attached (lp holds its container,
// which the maker keeps) or found gone (lp holds none, so the place is not held).
// A place whose Abandoning is set is abandoned, and any other is returned. A failure
// leaves an attached place held by this maker, and a gone one unheld, with its lock
// given back. The outcome carries the partial result of the return or abandon.
func (m *DockerMaker) sweepFinish(ctx context.Context, id, dir string, lp *livePlace, mf Manifest) sweepOutcome {
	action := sweepReturned
	var out agentworkspace.Returned
	var err error
	if mf.Abandoning {
		action = sweepAbandoned
		out, err = m.abandonPlace(ctx, id, dir, lp, mf)
	} else {
		out, err = m.returnPlace(ctx, id, lp, mf)
	}
	if err == nil {
		o := sweepOutcome{action: action, returned: &out}
		if action == sweepReturned {
			o.refused = unlanded(out)
		}
		return o
	}
	ferr := fmt.Errorf("checkout: sweep %s: %s failed: %w", id, action, err)
	if lp.c == nil {
		o := sweepDone(lp.lock, sweepFailed, fmt.Errorf("%w; a later sweep can try again", ferr))
		o.returned = &out
		return o
	}
	retry := "Return or Abandon can try it again"
	if mf.Abandoning {
		retry = "Abandon can try it again"
	}
	return sweepOutcome{action: sweepFailed, err: fmt.Errorf("%w; the place stays held by this maker, so %s", ferr, retry), returned: &out}
}

// unmakeRecorded removes what a place whose Make did not finish left behind: its
// container by name, running or stopped, then what a failed Make removes (its
// overlays, the pins of each clone and its state directory; see unmake). The
// caller holds the place's state directory's lock.
func (m *DockerMaker) unmakeRecorded(ctx context.Context, id, dir string, mf Manifest) error {
	if mf.ContainerName == "" {
		return errors.New("the manifest names no container")
	}
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return err
	}
	if err := container.Remove(ctx, mf.ContainerName, container.WithDocker(m.o.Docker), container.WithLockDir(lockDir)); err != nil {
		return err
	}
	if err := m.removeServicesOf(ctx, id, mf); err != nil {
		return err
	}
	st := &makeState{id: id, name: mf.ContainerName, image: mf.ImageID, dir: dir, overlays: filepath.Join(dir, overlaysDir), caches: mf.Caches}
	for _, mr := range mf.Repos {
		if mr.Clone != "" || mf.Mode == rwModeName {
			st.cloned = append(st.cloned, mr.Path)
		}
	}
	return m.unmake(ctx, st)
}

// Abandon ends the place id without landing anything, and keeps the work. It
// packs the place first, as Return does, so the agent's commits and uncommitted
// work are saved where they can be, and a container that cannot be stopped or is
// gone is packed in fresh containers; a pack that fails is noted and Abandon goes
// on. Abandon records that it began before it packs, so a sweep that finds an
// abandon a crash interrupted finishes it by abandoning, never by returning it.
// Then, per repository, a clean one (nothing to keep) is unpinned and its clone
// removed. A repository with a saved bundle keeps the bundle and its pins,
// and loses its clone unless its commit failed. A repository with no bundle, or
// whose commit failed, keeps its clone and its pins. The container is closed and
// the overlays removed; the state directory is removed when nothing is kept,
// and otherwise stays with its manifest, marked Abandoned and Ended. Every
// repository is reported with the error "abandoned", since nothing landed.
func (m *DockerMaker) Abandon(ctx context.Context, id string) (agentworkspace.Returned, error) {
	// The runs on the place end first (the lock order is in runTurnKey). The place is
	// marked first, so a run that starts now is refused and not waited for.
	defer m.markEnding(id)()
	m.cancelRuns(id)
	runTurn, err := m.takeTurn(ctx, runTurnKey(id))
	if err != nil {
		return agentworkspace.Returned{}, err
	}
	defer runTurn()
	release, err := m.takeTurn(ctx, id)
	if err != nil {
		return agentworkspace.Returned{}, err
	}
	release = sync.OnceFunc(release)
	defer release()
	// A derived place that was returned holds its work for Bring: abandoning it
	// drops that work.
	if dropped, source, handled, rerr := m.removeReturnedDerived(ctx, id, ""); handled || rerr != nil {
		release()
		if rerr == nil {
			m.writeTombstone(tombstone{ID: id, Parent: source, Kind: endHeldDropped})
			m.unlistDerived(ctx, source, id)
		}
		return agentworkspace.Returned{Notes: dropped}, rerr
	}
	lp, mf, err := m.placeHeld(ctx, id, true)
	if err != nil {
		return agentworkspace.Returned{}, err
	}
	if !mf.Made {
		return agentworkspace.Returned{}, fmt.Errorf("checkout: place %s is not made: its Make did not finish, so Sweep unmakes it", id)
	}
	dir, err := m.placeDir(id)
	if err != nil {
		return agentworkspace.Returned{}, err
	}
	out, err := m.abandonPlace(ctx, id, dir, lp, mf)
	if err == nil && mf.DerivedFrom != "" {
		// The source's turn is taken after this place's is given back, so two
		// calls on the two places never wait for each other.
		release()
		m.writeTombstone(tombstone{ID: id, Parent: mf.DerivedFrom, Kind: endAbandoned})
		m.unlistDerived(ctx, mf.DerivedFrom, id)
	}
	return out, err
}

// abandonPlace is Abandon's work on the made place id, which the caller holds with
// lp and the manifest mf. It records Abandoning before it packs anything, so a crash
// in the middle leaves a place that a sweep abandons, never returns. Its pack runs as
// a return's does (stopAndPack), with the same fallback to fresh containers.
func (m *DockerMaker) abandonPlace(ctx context.Context, id, dir string, lp *livePlace, mf Manifest) (agentworkspace.Returned, error) {
	notes, children := m.endChildren(ctx, mf, endParentAbandoned)
	out, err := m.abandonSource(ctx, id, dir, lp, mf)
	out.Notes = append(notes, out.Notes...)
	out.Derived = children
	return out, err
}

// abandonSource is abandonPlace after the places derived from the place have
// been abandoned.
func (m *DockerMaker) abandonSource(ctx context.Context, id, dir string, lp *livePlace, mf Manifest) (agentworkspace.Returned, error) {
	if mf.Mode == rwModeName {
		return m.rwAbandonPlace(ctx, id, dir, lp, mf)
	}
	if !lp.noContainer() {
		if err := m.checkEndpoint(ctx); err != nil {
			return agentworkspace.Returned{}, err
		}
	}
	if err := UpdateManifest(dir, func(d *Manifest) { d.Abandoning = true }); err != nil {
		return agentworkspace.Returned{}, err
	}
	mf.Abandoning = true
	out, perr := m.stopAndPack(ctx, id, dir, lp, &mf)
	out.LostWorktrees = slices.Clone(mf.LostWorktrees)
	if perr != nil {
		out.Notes = append(out.Notes, fmt.Sprintf("checkout: abandon %s: the place's work could not be packed, so only what was already saved is kept: %s", id, strconv.Quote(perr.Error())))
	}
	out.Notes = append(out.Notes, dropNotes(&mf)...)
	if mf.OutsideUpper != "" {
		dl, derr := Discards(ctx, mf.OutsideUpper, mf.Location, discardsMax)
		if derr != nil {
			out.Notes = append(out.Notes, fmt.Sprintf("checkout: the files changed outside the repositories could not all be listed: %s", strconv.Quote(derr.Error())))
		}
		out.Discards = dl
	}

	// What each repository keeps is decided before anything is removed. A
	// repository that is clean has nothing to keep; its bundle, if it has one,
	// goes with its clone, as Return does for a landed repository.
	clean := make([]bool, len(mf.Repos))
	keepClone := make([]bool, len(mf.Repos))
	kept := false
	out.Repos = make([]agentworkspace.ReturnedRepo, len(mf.Repos))
	for i, mr := range mf.Repos {
		clean[i] = isClean(mr)
		rr := agentworkspace.ReturnedRepo{Path: relTo(mf.Location, mr.Path), Head: mr.StartHead, Err: "abandoned"}
		if !clean[i] {
			keepClone[i] = keepsClone(mr)
			if mr.Bundle != "" {
				rr.Bundle = mr.Bundle
				kept = true
			}
			if keepClone[i] {
				rr.Clone = mr.Clone
				kept = true
			}
		}
		out.Repos[i] = rr
	}

	// The container goes first, then the overlays, then each repository's files
	// and pins, the scratch directory and the state directory, as Return ends a
	// place. An error keeps the place held, as Return does.
	cctx := context.WithoutCancel(ctx)
	if lp.c != nil && !lp.ended {
		if err := lp.c.Close(cctx); err != nil {
			return out, fmt.Errorf("checkout: abandon %s: end the container: %w", id, err)
		}
		lp.ended = true
	}
	var errs []error
	if err := removeCaches(cctx, m.o.Docker, dir, &mf); err != nil {
		errs = append(errs, err)
	}
	note, err := m.endOverlays(cctx, id, &mf, dir)
	if note != "" {
		out.Notes = append(out.Notes, note)
	}
	if err != nil {
		errs = append(errs, err)
	}
	for i, mr := range mf.Repos {
		switch {
		case clean[i]:
			if err := Unpin(cctx, m.o.Git, mr.Path, id); err != nil {
				errs = append(errs, err)
			}
			errs = append(errs, removeTree(mr.Clone))
			if mr.Bundle != "" {
				errs = append(errs, removeTree(mr.Bundle))
			}
		case !keepClone[i]:
			errs = append(errs, removeTree(mr.Clone))
		}
	}
	errs = append(errs, removeTree(filepath.Join(dir, scratchDir)), removeTree(filepath.Join(dir, runsDir)))
	// The bundles directory goes only when every bundle in it was removed.
	os.Remove(filepath.Join(dir, bundlesDir))
	// As Return does, the place ends only when its cleanup had no error.
	if err := errors.Join(errs...); err != nil {
		return out, fmt.Errorf("checkout: abandon %s: %w", id, err)
	}
	if !kept {
		if err := removeTree(dir); err != nil {
			return out, fmt.Errorf("checkout: abandon %s: %w", id, err)
		}
	} else if err := UpdateManifest(dir, func(d *Manifest) { d.Abandoned, d.Ended = true, true }); err != nil {
		return out, fmt.Errorf("checkout: abandon %s: %w", id, err)
	}
	m.mu.Lock()
	delete(m.live, id)
	m.dropServicesLocked(id)
	m.mu.Unlock()
	if err := lp.lock.Unlock(); err != nil {
		return out, fmt.Errorf("checkout: abandon %s: %w", id, err)
	}
	return out, nil
}
