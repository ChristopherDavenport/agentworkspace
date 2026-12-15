//go:build unix

package ecosystem

import (
	"os/exec"
	"syscall"
)

// ownGroup runs cmd in a process group of its own and, when its context ends,
// kills the whole group, so a background child the command left running dies with
// it and does not keep the command's output open.
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
