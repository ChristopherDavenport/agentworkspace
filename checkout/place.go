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
	"strings"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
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

// Fetch brings files into the place id, as the request asks. It refuses a request
// that does not Check, and a place whose manifest says a return has begun on it:
// a return stops the place, and nothing may be brought in after that. Fetch is
// not built yet, so a valid request to a place that may take one is refused with
// that error.
func (m *DockerMaker) Fetch(ctx context.Context, id string, req agentworkspace.FetchRequest) (agentworkspace.FetchResult, error) {
	if err := req.Check(); err != nil {
		return agentworkspace.FetchResult{}, fmt.Errorf("checkout: the fetch request is refused: %w", err)
	}
	release, err := m.takeTurn(ctx, id)
	if err != nil {
		return agentworkspace.FetchResult{}, err
	}
	defer release()
	_, mf, err := m.place(ctx, id)
	if err != nil {
		return agentworkspace.FetchResult{}, err
	}
	if mf.Returning {
		return agentworkspace.FetchResult{}, fmt.Errorf("checkout: place %s is being returned", id)
	}
	return agentworkspace.FetchResult{}, errors.New("checkout: fetch is not built yet")
}

// Sweep finds the places left behind and recovers or removes them. It is not
// built yet, so it refuses with that error.
func (m *DockerMaker) Sweep(ctx context.Context) ([]agentworkspace.Swept, error) {
	return nil, errors.New("checkout: sweep is not built yet")
}

// Abandon ends the place id without landing anything, and keeps the work. It
// packs the place first, as Return does, so the agent's commits and uncommitted
// work are saved where they can be; a pack that fails is noted and Abandon goes
// on. Then, per repository, a clean one (nothing to keep) is unpinned and its
// clone removed. A repository with a saved bundle keeps the bundle and its pins,
// and loses its clone unless its commit failed. A repository with no bundle, or
// whose commit failed, keeps its clone and its pins. The container is closed and
// the overlays removed; the state directory is removed when nothing is kept,
// and otherwise stays with its manifest, marked Abandoned. Every repository is
// reported with the error "abandoned", since nothing landed.
func (m *DockerMaker) Abandon(ctx context.Context, id string) (agentworkspace.Returned, error) {
	release, err := m.takeTurn(ctx, id)
	if err != nil {
		return agentworkspace.Returned{}, err
	}
	defer release()
	lp, mf, err := m.place(ctx, id)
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
	var out agentworkspace.Returned
	if perr := m.pack(ctx, lp, dir, &mf); perr != nil {
		out.Notes = append(out.Notes, fmt.Sprintf("checkout: abandon %s: the place's work could not be packed, so only what was already saved is kept: %v", id, perr))
	}
	out.Notes = append(out.Notes, dropNotes(&mf)...)
	if mf.OutsideUpper != "" {
		dl, derr := Discards(ctx, mf.OutsideUpper, mf.Location, discardsMax)
		if derr != nil {
			out.Notes = append(out.Notes, fmt.Sprintf("checkout: the files changed outside the repositories could not all be listed: %v", derr))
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
	if err := lp.c.Close(cctx); err != nil {
		return out, fmt.Errorf("checkout: abandon %s: end the container: %w", id, err)
	}
	var errs []error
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
	errs = append(errs, removeTree(filepath.Join(dir, scratchDir)))
	// The bundles directory goes only when every bundle in it was removed.
	os.Remove(filepath.Join(dir, bundlesDir))
	if kept {
		if err := UpdateManifest(dir, func(d *Manifest) { d.Abandoned = true }); err != nil {
			errs = append(errs, err)
		}
	} else {
		errs = append(errs, removeTree(dir))
	}
	if err := errors.Join(errs...); err != nil {
		return out, fmt.Errorf("checkout: abandon %s: %w", id, err)
	}
	m.mu.Lock()
	delete(m.live, id)
	m.mu.Unlock()
	if err := lp.lock.Unlock(); err != nil {
		return out, fmt.Errorf("checkout: abandon %s: %w", id, err)
	}
	return out, nil
}
