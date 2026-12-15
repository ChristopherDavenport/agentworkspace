package checkout

// Persistent places. A place made with MakeRequest.Persistent lives across the
// sessions that use it: Sweep leaves it running while its container runs, and
// Persistent finds it again by its location. Make refuses an overlap with it
// (rwOverlap). The design is docs/checkout.md, Persistent places.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// persistentHook is called between findPersistent's reading of the state directory
// and Persistent's taking of the place it found, so a test can change the place in
// that window. A run does nothing in it.
var persistentHook = func(id string) {}

// Persistent finds the persistent place over location whose container runs, and
// takes it into this maker, so Fetch, Status, Return and Abandon work on it as on
// any place. It returns the place as the Make that made it returned it, the same
// place statement, descriptor, repositories, notes and hosts, read from the
// manifest Make recorded. Nothing is read from the person's repositories or from
// the container for it, so they may be in any state, an unfinished merge too.
// location is resolved as Make resolves its location, so a symlink to it finds the
// same place.
//
// It returns false, with no error, when no running persistent place is over it: a
// place whose container is stopped or gone is not found, and Sweep finishes it,
// after which a Make makes a new one. Make refuses an overlap with a persistent
// place, so two running ones over one location should not exist; if two are found
// anyway, the error names both.
//
// The place stays held by this maker until it is returned or abandoned, or the
// process ends, as a made place does. Its state directory is locked for the holder,
// so another process that finds the place gets ErrLocked until the holder exits or
// ends it.
func (m *DockerMaker) Persistent(ctx context.Context, location string) (agentworkspace.Made, bool, error) {
	if !filepath.IsAbs(location) {
		return agentworkspace.Made{}, false, fmt.Errorf("checkout: location %q is not an absolute path", location)
	}
	resolved, err := filepath.EvalSymlinks(location)
	if err != nil {
		return agentworkspace.Made{}, false, fmt.Errorf("checkout: location %s: %w", location, err)
	}
	stateDir, err := resolvedDir(m.o.StateDir)
	if err != nil {
		return agentworkspace.Made{}, false, err
	}
	id, found, err := m.findPersistent(ctx, stateDir, resolved)
	if err != nil || !found {
		return agentworkspace.Made{}, false, err
	}
	persistentHook(id)
	release, err := m.takeTurn(ctx, id)
	if err != nil {
		return agentworkspace.Made{}, false, err
	}
	defer release()
	return m.takePersistent(ctx, id, resolved)
}

// findPersistent is the id of the running persistent place over location, or
// found false when there is none. It reads the state directory under its lock,
// and a place whose manifest cannot be read is skipped, as rwOverlap skips it.
// Two running places are an error that names both.
func (m *DockerMaker) findPersistent(ctx context.Context, stateDir, location string) (id string, found bool, err error) {
	lock, err := lockStateWait(ctx, stateDir)
	if err != nil {
		return "", false, err
	}
	defer func() { err = errors.Join(err, lock.Unlock()) }()
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		return "", false, fmt.Errorf("checkout: read the state directory: %w", err)
	}
	var ids []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || !placeIDPattern.MatchString(name) {
			continue
		}
		mf, rerr := ReadManifest(filepath.Join(stateDir, name))
		if rerr != nil || !persistentLive(mf, location) {
			continue
		}
		running, rerr := m.containerRunning(ctx, mf.ContainerID)
		if rerr != nil {
			return "", false, rerr
		}
		if running {
			ids = append(ids, name)
		}
	}
	switch len(ids) {
	case 0:
		return "", false, nil
	case 1:
		return ids[0], true, nil
	}
	return "", false, fmt.Errorf("checkout: persistent places %s both run over %s; Return or Abandon all but one", strings.Join(ids, ", "), location)
}

// takePersistent takes the persistent place id, found over location, into the
// maker, and returns its recorded Made and true. A place this maker already holds
// is read and rechecked the same way. Otherwise the place's state directory is
// locked, its manifest read, and the place rechecked under that lock, before its
// container is attached and the place is kept: a place a return or an abandon
// began, a rerun, or whose container is not running is not taken, and nothing is
// held (false, no error). A container that is not running is found the same way
// when it stops between findPersistent and the attach.
func (m *DockerMaker) takePersistent(ctx context.Context, id, location string) (agentworkspace.Made, bool, error) {
	dir, err := m.placeDir(id)
	if err != nil {
		return agentworkspace.Made{}, false, err
	}
	m.mu.Lock()
	lp := m.live[id]
	m.mu.Unlock()
	if lp != nil {
		mf, err := ReadManifest(dir)
		if err != nil {
			return agentworkspace.Made{}, false, err
		}
		if lp.c == nil {
			return agentworkspace.Made{}, false, nil
		}
		return persistentRecord(mf, id, location)
	}
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return agentworkspace.Made{}, false, err
	}
	lock, err := LockDir(dir)
	if err != nil {
		return agentworkspace.Made{}, false, err
	}
	mf, err := ReadManifest(dir)
	if err != nil {
		return agentworkspace.Made{}, false, errors.Join(err, lock.Unlock())
	}
	made, ok, err := persistentRecord(mf, id, location)
	if err != nil || !ok {
		return agentworkspace.Made{}, false, errors.Join(err, lock.Unlock())
	}
	c, err := container.Attach(ctx, mf.ContainerID, container.WithDocker(m.o.Docker), container.WithLockDir(lockDir))
	if errors.Is(err, container.ErrNotRunning) {
		return agentworkspace.Made{}, false, lock.Unlock()
	}
	if err != nil {
		return agentworkspace.Made{}, false, errors.Join(err, lock.Unlock())
	}
	m.keep(id, &livePlace{c: c, lock: lock})
	return made, true, nil
}

// persistentRecord is the recorded Made of mf, with true, when mf is a persistent
// place over location that is still in use (persistentLive). It is false with no
// error when mf is not in use, and an error when an in-use persistent place has no
// record, as one made before the record was kept has none.
func persistentRecord(mf Manifest, id, location string) (agentworkspace.Made, bool, error) {
	if !persistentLive(mf, location) {
		return agentworkspace.Made{}, false, nil
	}
	if mf.Recorded == nil {
		return agentworkspace.Made{}, false, fmt.Errorf("checkout: persistent place %s has no recorded statement, as a place made before the statement was recorded has none; Return or Abandon it", id)
	}
	return *mf.Recorded, true, nil
}

// persistentLive is whether mf is a persistent place over location that is still
// in use: made, not ended, and not being returned, abandoned or rerun.
func persistentLive(mf Manifest, location string) bool {
	return mf.Persistent && mf.Made && !mf.Ended && !mf.Abandoning && !mf.Returning && !mf.Rerun && mf.Location == location
}
