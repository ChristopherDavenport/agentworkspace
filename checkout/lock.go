package checkout

// The lock serialises the work on one state directory: a recovery, a return
// and a make of the same place must not run at once. LockDir takes it without
// waiting. The unix implementation is lock_unix.go, and lock_other.go refuses
// on the other systems.

import (
	"errors"
	"os"
)

// ErrLocked is what LockDir returns when another holder has the lock.
var ErrLocked = errors.New("checkout: the state directory is locked")

// lockName is the name of the lock file LockDir takes in the state directory.
const lockName = "lock"

// Lock is an exclusive lock on a state directory, held until Unlock. Build it
// with LockDir.
type Lock struct {
	file *os.File
}
