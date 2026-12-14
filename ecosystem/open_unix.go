//go:build unix

package ecosystem

import "syscall"

// openNonblock is the flag that makes an open of a FIFO return at once, so a
// project file that is a FIFO is never waited on.
const openNonblock = syscall.O_NONBLOCK
