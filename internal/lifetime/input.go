package lifetime

import (
	"io"
	"sync"
	"time"
)

// Input is a started process's input, which knows when it was closed: a
// process that has had the end of its input for a grace, and still runs,
// is not one that leaves at it, so its end need not wait for that again.
type Input struct {
	io.WriteCloser

	mu sync.Mutex
	at time.Time // the first Close; zero while open
}

// ClosedInput is w as an Input first closed at at.
func ClosedInput(w io.WriteCloser, at time.Time) *Input { return &Input{WriteCloser: w, at: at} }

// Close closes the input, and notes when at the first call.
func (i *Input) Close() error {
	i.mu.Lock()
	if i.at.IsZero() {
		i.at = time.Now()
	}
	i.mu.Unlock()
	return i.WriteCloser.Close()
}

// Left is what is left of grace, counted from the first Close: all of it
// while the input is open, and nothing or less once it has passed.
func (i *Input) Left(grace time.Duration) time.Duration {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.at.IsZero() {
		return grace
	}
	return grace - time.Since(i.at)
}
