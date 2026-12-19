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
	// Starts counts the times the service was started: 1 after make, one more for each restart
	// and reset.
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
	// ErrServiceStarting is the error for a restart or a reset of a service that is starting.
	ErrServiceStarting = errors.New("agentworkspace: the service is starting")
)

// ServiceRunner is an optional interface of a Maker: it reads and controls the services of a
// place it made with MakeRequest.Services, keyed by the place's id as PeerPlaces is.
type ServiceRunner interface {
	// Services lists the place's services in the order they were given.
	Services(ctx context.Context, placeID string) ([]ServiceStatus, error)
	// ServiceLogs reads a service's output.
	ServiceLogs(ctx context.Context, placeID, name string, opts ServiceLogOptions) (ServiceLog, error)
	// RestartService restarts a service in its container, which keeps its volumes. It returns
	// when the service is ready again, or fails, within the maker's bound.
	RestartService(ctx context.Context, placeID, name string) (ServiceStatus, error)
	// ResetService removes a service's container and the volumes only it mounts and starts it
	// again, so it begins empty. A volume that two services mount refuses the reset, naming both.
	ResetService(ctx context.Context, placeID, name string) (ServiceStatus, error)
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
