//go:build !unix

package ecosystem

import "os/exec"

// ownGroup is the default here: there are no process groups to kill, so the
// command's own process is killed when its context ends, and a child it left
// running is not reached.
func ownGroup(*exec.Cmd) {}
