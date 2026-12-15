//go:build !unix

package checkout

// placeOpenFlags has no link or FIFO flags off Unix. readPlaceFile's Lstat and
// its check of the opened file still refuse a link or a non-regular file.
const placeOpenFlags = 0
