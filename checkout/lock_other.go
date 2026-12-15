//go:build !unix

package checkout

import "fmt"

// LockDir refuses on a system without flock, so a place is never made or
// recovered without its lock. It always returns an error and no Lock.
func LockDir(dir string) (*Lock, error) {
	return nil, fmt.Errorf("checkout: lock %s: the lock needs a Unix system", dir)
}

// lockState refuses on a system without flock, as LockDir does.
func lockState(dir string) (*Lock, error) {
	return nil, fmt.Errorf("checkout: lock %s: the lock needs a Unix system", dir)
}

// Unlock does nothing: LockDir never returns a Lock on this system.
func (l *Lock) Unlock() error {
	return nil
}
