package agentworkspace

import (
	"context"
	"errors"
	"time"
)

// A derived place is a peer's place: a copy of a running place that a peer works in,
// whose work reaches another place only when it is brought, or the person's
// repository only when it is landed. The design is docs/peer-place.md. It depends on
// the place it was derived from for the snapshot alone: how that place ends changes
// nothing about it. A maker that keeps derived places across their sessions also
// implements PeerPlaces. Everything here is keyed by place id: the secrets and
// handles a harness gives its users are the harness's own.

// DerivedState is where a derived place is.
type DerivedState string

const (
	// StateWorking: a session holds the place.
	StateWorking DerivedState = "working"
	// StateResting: its session ended unreturned. The place is kept, counts against
	// the cap, and can be reopened.
	StateResting DerivedState = "resting"
	// StateHeld: the child returned, and its work is held, not yet brought.
	StateHeld DerivedState = "held"
	// StateBrought: the held work was brought into a running place.
	StateBrought DerivedState = "brought"
	// StateGone: the place is over, and DerivedChild.Reason says how.
	StateGone DerivedState = "gone"
)

// DerivedChild is one place derived from another: its state, why it is gone when it
// is, and for a held or brought one the heads it holds, per repository.
type DerivedChild struct {
	// ID is the derived place's id.
	ID string `json:"id"`
	// State is where the place is.
	State DerivedState `json:"state"`
	// Reason says how a gone place ended: "abandoned", "dropped",
	// "returned work dropped", "resting bound passed", "landed", "brought",
	// "returned" (it returned and held nothing). A place an earlier
	// version ended with the place it was derived from says "parent returned",
	// "parent abandoned" or "parent gone".
	Reason string `json:"reason,omitempty"`
	// Since is when the place took its state, when the maker knows.
	Since time.Time `json:"since,omitzero"`
	// Held are the heads of a held or brought place, as the host listed them: each
	// ref's name in the place's returned repository and its oid.
	Held []BroughtRepo `json:"held,omitempty"`
	// Refetchable is whether a brought place's work can still be brought again: the
	// maker holds it, and a repeated bring writes back a ref the other place lost. It
	// is false once the maker freed it to bound its disk.
	Refetchable bool `json:"refetchable,omitempty"`
}

// Dropped is what Drop ended.
type Dropped struct {
	// ID is the place's id.
	ID string `json:"id"`
	// State is the state the place was in when it was dropped.
	State DerivedState `json:"state"`
	// Held are the heads that were dropped with a held place, as Derived lists them.
	Held []BroughtRepo `json:"held,omitempty"`
	// Notes name what stays of the place: the bundle or clone of a repository its
	// return refused, by repository and path.
	Notes []string `json:"notes,omitempty"`
}

// PeerPlaces is an optional interface of a Maker: what a harness needs to keep a
// peer's derived places across their sessions.
type PeerPlaces interface {
	// Rest ends the session that holds the derived place id without returning it: its
	// container is stopped, not removed, and the place rests, kept and counted against
	// the cap, for the maker's bound. The state the place keeps (its work tree, its
	// overlays) survives; the container's memory mounts (/tmp and the home directory)
	// do not.
	Rest(ctx context.Context, id string) error
	// Reopen takes a resting derived place again: its container is started and the
	// place is held by this maker. It returns the place statement as the Derive that
	// made it returned it. It is ErrNotResting, wrapped with the state, for a place
	// that is working elsewhere or returned, and ErrPlaceGone for one that is over.
	Reopen(ctx context.Context, id string) (Made, error)
	// Drop ends the derived place id in any state but gone: a working or resting place
	// is stopped and removed, its runs ended first, and held work is dropped. It reports
	// what it ended. A place that is gone is ErrPlaceGone, and whatever it keeps (a
	// bundle or a clone of work that did not return) stays, as does that of a
	// repository a held place's return refused.
	Drop(ctx context.Context, id string) (Dropped, error)
	// Derived lists each place derived from the place parent with its state, the
	// places that are gone included for as long as the maker remembers them. It
	// answers whatever became of parent.
	Derived(ctx context.Context, parent string) ([]DerivedChild, error)
}

// HeldLander is an optional interface of a Maker: it lands the work a returned
// derived place holds in the person's repository, as a place's own return does.
type HeldLander interface {
	// LandHeld lands each repository's held work on a branch of the person's
	// repository, with the branch names, checks, review items and refusals of a
	// return. The branch holds the snapshot commit the place began from, since the
	// work is on top of it. Once every repository is landed the place is over. When
	// one fails, the place keeps holding all its work, the result says which failed,
	// with an error, and a later call tries again without landing the others twice;
	// one refused for good (ReturnedRepo.Retryable false) is not tried again.
	// A place that holds no work is an error that names its state, and so is one
	// whose brought work the maker has freed. A place that is over is ErrPlaceGone.
	LandHeld(ctx context.Context, id string) (Returned, error)
}

var (
	// ErrNotResting is the error Reopen returns, wrapped with the state, for a derived
	// place that is not resting.
	ErrNotResting = errors.New("agentworkspace: place is not resting")
	// ErrPlaceGone is the error a call on a place that is over returns, wrapped with
	// how it ended when the maker remembers.
	ErrPlaceGone = errors.New("agentworkspace: place is gone")
)
