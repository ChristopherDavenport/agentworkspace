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
)

// Persistent finds the persistent place over location whose container runs, and
// takes it into this maker as Make does, so Fetch, Status, Return and Abandon work
// on it as on any place. location is resolved as Make resolves its location, so a
// symlink to it finds the same place. It returns the place and true, or false and
// no error when no running persistent place is over it: a place whose container is
// stopped or gone is not found, and Sweep finishes it, after which a Make makes a
// new one. Make refuses an overlap with a persistent place, so two running ones
// over one location should not exist; if two are found anyway, the error names
// both.
//
// The place stays held by this maker until it is returned or abandoned, or the
// process ends, as a made place does. It is taken only once it is found: the
// Made's place statement and descriptor are read from its running container.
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
	// The repositories are read from the location before the place is taken, so a
	// failure here leaves nothing held.
	tree, err := Walk(ctx, m.o.Git, resolved)
	if err != nil {
		return agentworkspace.Made{}, false, err
	}
	release, err := m.takeTurn(ctx, id)
	if err != nil {
		return agentworkspace.Made{}, false, err
	}
	defer release()
	lp, mf, err := m.place(ctx, id)
	if err != nil {
		return agentworkspace.Made{}, false, err
	}
	if lp.c == nil {
		return agentworkspace.Made{}, false, fmt.Errorf("checkout: persistent place %s has no running container", id)
	}
	// Each clonable repository's start is the manifest's, as Make reports it.
	startOf := map[string]ManifestRepo{}
	for _, mr := range mf.Repos {
		startOf[mr.Path] = mr
	}
	repos := make([]agentworkspace.Repo, 0, len(tree.Repos))
	for _, r := range tree.Repos {
		if r.Unclonable == "" {
			if mr, ok := startOf[filepath.Join(mf.Location, r.Path)]; ok {
				r.Head = mr.StartHead
				r.Branch = strings.TrimPrefix(mr.StartBranch, "refs/heads/")
			}
		}
		repos = append(repos, r)
	}
	return agentworkspace.Made{
		ID:         id,
		Workdir:    mf.Workdir,
		Descriptor: lp.c.Descriptor(),
		Place:      placeFiles(lp.c.Config().Place(), lp.c.Config().Mounts),
		Repos:      repos,
		DeepDirs:   tree.DeepDirs,
		FetchHosts: mf.FetchHosts,
		Persistent: true,
	}, true, nil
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

// persistentLive is whether mf is a persistent place over location that is still
// in use: made, not ended, and not being returned, abandoned or rerun.
func persistentLive(mf Manifest, location string) bool {
	return mf.Persistent && mf.Made && !mf.Ended && !mf.Abandoning && !mf.Returning && !mf.Rerun && mf.Location == location
}
