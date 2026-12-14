package checkout

// The docker maker's calls on a place it holds: Discards, Status and Abandon,
// with the stubs Fetch and Sweep that come later. Make is in docker.go, and
// Return, which Abandon shares its steps with, is in return.go. The design is
// docs/checkout.md.

import (
	"context"

	"github.com/ChristopherDavenport/agentworkspace"
)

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
