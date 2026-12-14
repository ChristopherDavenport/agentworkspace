//go:build unix

package fetch

import "syscall"

// openNonblock makes an open of a FIFO or a device return at once, so that
// nothing blocks on it; the file is then checked to be regular.
const openNonblock = syscall.O_NONBLOCK
