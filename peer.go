package agentworkspace

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// A derived place is a peer's place: a copy of a running place that a peer works in,
// whose work reaches the parent only when the parent brings it. The design is
// docs/peer-place.md. A maker that keeps derived places across their sessions also
// implements PeerPlaces. Everything here is keyed by place id: the secrets and
// handles a harness gives its users are the harness's own.

// DerivedState is where a derived place is, as its parent sees it.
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

// DerivedChild is one derived place of a parent: its state, why it is gone when it
// is, and for a held or brought one the heads it holds, per repository.
type DerivedChild struct {
	// ID is the derived place's id.
	ID string `json:"id"`
	// State is where the place is.
	State DerivedState `json:"state"`
	// Reason says how a gone place ended: "abandoned", "dropped",
	// "returned work dropped", "parent returned", "parent abandoned",
	// "parent gone", "resting bound passed".
	Reason string `json:"reason,omitempty"`
	// Since is when the place took its state, when the maker knows.
	Since time.Time `json:"since,omitzero"`
	// Held are the heads of a held or brought place, as the host listed them: each
	// ref's name in the place's returned repository and its oid.
	Held []BroughtRepo `json:"held,omitempty"`
	// Refetchable is whether a brought place's work can still be brought again: the
	// maker holds it, and a repeated bring writes back a ref the parent lost. It is
	// false once the maker freed it to bound its disk.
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
	// that is working elsewhere, returned or gone, and ErrParentEnded when the place's
	// parent has ended.
	Reopen(ctx context.Context, id string) (Made, error)
	// Drop ends the derived place id in any state but gone: a working or resting place
	// is stopped and removed, held work is dropped. It reports what it ended.
	Drop(ctx context.Context, id string) (Dropped, error)
	// Derived lists each derived place of the place parent with its state, the places
	// that are gone included for as long as the maker remembers them.
	Derived(ctx context.Context, parent string) ([]DerivedChild, error)
}

var (
	// ErrNotResting is the error Reopen returns, wrapped with the state, for a derived
	// place that is not resting.
	ErrNotResting = errors.New("agentworkspace: place is not resting")
	// ErrDerivedDerives is wrapped, with ErrNotDerivable, in the error Derive returns
	// for a source that is itself a derived place.
	ErrDerivedDerives = errors.New("agentworkspace: a derived place derives nothing")
	// ErrPlaceGone is the error a call on a place that is over returns, wrapped with
	// how it ended when the maker remembers.
	ErrPlaceGone = errors.New("agentworkspace: place is gone")
	// ErrParentEnded is the error a call on a derived place returns once its parent
	// has ended. It is a *ParentEndedError.
	ErrParentEnded = errors.New("agentworkspace: the parent place has ended")
)

// ParentEndedError is what a derived place's holder gets, from Return, Status,
// ExecArgv, Rest, Reopen and the other calls on the place, once its parent ended.
// errors.Is(err, ErrParentEnded) is true.
type ParentEndedError struct {
	// Parent is the parent place's id.
	Parent string
	// Kind is how the parent ended: "returned", "abandoned" or "gone" (swept, or its
	// directory is missing).
	Kind string
	// At is when the child was ended.
	At time.Time
}

func (e *ParentEndedError) Error() string {
	return fmt.Sprintf("agentworkspace: the parent place %s ended (%s), so this place is over", e.Parent, e.Kind)
}

// Is makes errors.Is(err, ErrParentEnded) true.
func (e *ParentEndedError) Is(target error) bool { return target == ErrParentEnded }
