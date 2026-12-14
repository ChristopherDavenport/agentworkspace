//go:build !unix

package fetch

// openNonblock is zero off Unix, where the open has no such flag. The file is
// still checked to be regular before it is read.
const openNonblock = 0
