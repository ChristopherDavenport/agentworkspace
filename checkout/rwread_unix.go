//go:build unix

package checkout

import "syscall"

// placeOpenFlags are the flags a host read of a place's file adds to os.O_RDONLY:
// the last element is not followed when it is a link, and an open of a FIFO does
// not block.
const placeOpenFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
