//go:build !windows

package workspace

import (
	"os/exec"
	"syscall"
)

// setProcessGroup makes cancellation kill the whole process tree, not just
// the shell, so interrupted test runs don't leave orphans behind.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
