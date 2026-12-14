//go:build !unix

package ecosystem

// openNonblock is no flag where there is no non-blocking open. Readers still
// refuse a non-regular file by Lstat before they open it.
const openNonblock = 0
