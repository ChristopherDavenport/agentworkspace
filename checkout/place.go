package checkout

// The docker maker's calls on a place it holds: Discards, Status and Abandon,
// with the stubs Fetch and Sweep that come later. Make is in docker.go, and
// Return, which Abandon shares its steps with, is in return.go. The design is
// docs/checkout.md.

import (
	"context"
	"fmt"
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
	argv := append([]string{"sh", "-c", StatusScript, "sh"}, StatusArgs(repos)...)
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
