package agentworkspace

import (
	"context"
	"errors"
	"time"
)

// ServiceState is where a service is, as a place reads it.
type ServiceState string

const (
	// ServiceStateStarting: the container runs, and a healthcheck it has has not passed yet.
	ServiceStateStarting ServiceState = "starting"
	// ServiceStateReady: the container runs and its healthcheck, when it has one, passes. A
	// service with no healthcheck is ready when it runs.
	ServiceStateReady ServiceState = "ready"
	// ServiceStateUnhealthy: the container runs and its healthcheck fails.
	ServiceStateUnhealthy ServiceState = "unhealthy"
	// ServiceStateEnded: the container exited.
	ServiceStateEnded ServiceState = "ended"
	// ServiceStateFailed: the container could not be started, or was killed for running out of memory.
	ServiceStateFailed ServiceState = "failed"
)

// ServiceStatus is one service as a place reads it: nothing in it is the service's own
// claim except Health, which is its healthcheck's output, clipped and cleaned.
type ServiceStatus struct {
	// Name is the service's name, which is also the name the place reaches it by.
	Name string `json:"name"`
	// State is where it is.
	State ServiceState `json:"state"`
	// Address is the name that resolves to the service from the place: its name.
	Address string `json:"address"`
	// Expose are the ports the service documents. Nothing is published.
	Expose []int `json:"expose,omitempty"`
	// Image is the image reference as the file named it.
	Image string `json:"image"`
	// Starts counts the times the service was started: 1 after make, one more for each restart.
	Starts int `json:"starts"`
	// Since is when the service took its state's container up (the last start).
	Since time.Time `json:"since,omitzero"`
	// ExitCode is the exit code of an ended service.
	ExitCode *int `json:"exit_code,omitempty"`
	// OutOfMemory is whether the service was killed for passing its memory limit.
	OutOfMemory bool `json:"out_of_memory,omitempty"`
	// Health is the output of the last healthcheck run, at most 2 KiB with control characters
	// replaced.
	Health string `json:"health,omitempty"`
	// Dependents are the services that depend on this one.
	Dependents []string `json:"dependents,omitempty"`
}

// ServiceLogOptions bound a read of a service's output.
type ServiceLogOptions struct {
	// Since is the cursor a previous ServiceLog gave as Next: only output after it is
	// returned. Empty is from the start of what docker kept.
	Since string `json:"since,omitempty"`
	// MaxBytes bounds the text returned. Zero is the maker's default, and no value passes the
	// maker's ceiling: the last bytes are returned, with Truncated set.
	MaxBytes int `json:"max_bytes,omitempty"`
}

// ServiceLog is a service's output, standard output and standard error merged in the order
// docker kept them, with control characters other than newline and tab replaced.
type ServiceLog struct {
	// Text is the output.
	Text string `json:"text"`
	// Truncated is whether older output was left out because of MaxBytes.
	Truncated bool `json:"truncated,omitempty"`
	// Next is the cursor to give as Since to read what follows.
	Next string `json:"next,omitempty"`
}

var (
	// ErrNoService is the error for a service the place has none of: an unknown name, or a place
	// that has no services.
	ErrNoService = errors.New("agentworkspace: no such service")
	// ErrServiceStarting is the error for a restart of a service that is starting.
	ErrServiceStarting = errors.New("agentworkspace: the service is starting")
)

// ServiceRunner is an optional interface of a Maker: it reads and controls the services of a
// place it made with MakeRequest.Services, keyed by the place's id as PeerPlaces is.
type ServiceRunner interface {
	// Services lists the place's services in the order they were given.
	Services(ctx context.Context, placeID string) ([]ServiceStatus, error)
	// ServiceLogs reads a service's output.
	ServiceLogs(ctx context.Context, placeID, name string, opts ServiceLogOptions) (ServiceLog, error)
	// RestartService ends a service's container and starts a new one from the image it was
	// made with, empty: every directory a service writes is in memory, so a restart starts the
	// service with none of what it wrote. The volumes only it mounts are made anew; a volume
	// another running service mounts too keeps its contents. Dependents are not restarted.
	// It returns when the service is ready again, or fails, within the maker's bound.
	RestartService(ctx context.Context, placeID, name string) (ServiceStatus, error)
}

// PlaceService is a service as the place statement lists it: what the place may count on,
// at make.
type PlaceService struct {
	// Name is the service's name and the name the place reaches it by.
	Name string `json:"name"`
	// Expose are the ports the service documents.
	Expose []int `json:"expose,omitempty"`
	// State is the state the service was in when make returned.
	State ServiceState `json:"state"`
}

// ServiceErrorKind says which way a request for services failed, so a caller tells them
// apart without reading text.
type ServiceErrorKind string

const (
	// ServiceImageNotListed: a service's image is not in the program's list of images.
	ServiceImageNotListed ServiceErrorKind = "image_not_listed"
	// ServiceImageMissing: a service's image is not on the host, and a maker never pulls.
	ServiceImageMissing ServiceErrorKind = "image_missing"
	// ServiceNotReady: a service did not become ready, or could not be started.
	ServiceNotReady ServiceErrorKind = "not_ready"
	// ServiceTooMany: more services (or volumes) than a request may name, or than the maker
	// holds (MaxHeld).
	ServiceTooMany ServiceErrorKind = "too_many"
	// ServiceUnknown: a plan names a service the place does not have.
	ServiceUnknown ServiceErrorKind = "unknown"
)

// ServiceError is a failure of a service request that a caller may act on by kind. Its text
// is Err's, so what a person reads is what it always was; the fields name no environment
// value, host path or place id. Find one with errors.As, or all of them in a joined or wrapped
// error with ServiceErrors.
type ServiceError struct {
	// Kind is the way it failed.
	Kind ServiceErrorKind
	// Service is the service concerned, when one is. For a plan that names services to a
	// place that has none, the first name.
	Service string
	// Image is the image concerned (ServiceImageNotListed and ServiceImageMissing).
	Image string
	// State is the state the service reached (ServiceNotReady).
	State ServiceState
	// Output is the service's last output, cleaned and clipped to 2 KiB (ServiceNotReady).
	Output string
	// Err is the underlying error, whose text is the error's.
	Err error
}

func (e *ServiceError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return "agentworkspace: service " + e.Service + ": " + string(e.Kind)
}

func (e *ServiceError) Unwrap() error { return e.Err }

// ServiceErrors returns every *ServiceError in err, walking wrapped and joined errors, in
// order. It does not look inside one it finds.
func ServiceErrors(err error) []*ServiceError {
	var out []*ServiceError
	var walk func(error)
	walk = func(err error) {
		switch e := err.(type) {
		case nil:
		case *ServiceError:
			out = append(out, e)
		case interface{ Unwrap() []error }:
			for _, x := range e.Unwrap() {
				walk(x)
			}
		case interface{ Unwrap() error }:
			walk(e.Unwrap())
		}
	}
	walk(err)
	return out
}
