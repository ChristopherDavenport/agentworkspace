package checkout

// The lock serialises the work on one state directory: a recovery, a return
// and a make of the same place must not run at once. LockDir takes it without
// waiting. The unix implementation is lock_unix.go, and lock_other.go refuses
// on the other systems.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// ErrLocked is what LockDir returns when another holder has the lock.
var ErrLocked = errors.New("checkout: the state directory is locked")

// lockName is the name of the lock file LockDir takes in the state directory.
const lockName = "lock"

// Lock is an exclusive lock on a state directory, held until Unlock. Build it
// with LockDir or lockState.
type Lock struct {
	file *os.File
}

// lockStateWait takes lockState's lock on the state directory dir, waiting for
// another holder to release it until ctx ends. The wait polls, starting at 50ms
// and doubling to 500ms. When ctx ends first it returns ctx's error, wrapped.
func lockStateWait(ctx context.Context, dir string) (*Lock, error) {
	delay := 50 * time.Millisecond
	for {
		l, err := lockState(dir)
		if !errors.Is(err, ErrLocked) {
			return l, err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("checkout: wait for the state directory lock on %s: %w", dir, ctx.Err())
		case <-timer.C:
		}
		delay = min(2*delay, 500*time.Millisecond)
	}
}
