//go:build !windows

package runtime

import (
	"os/exec"
	"syscall"
)

// configureProcessGroup places the harness subprocess in its own process group so emergency stop
// can SIGKILL the whole harness tree (plugin + agent CLI + tool children) in one syscall.
func configureProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	if cmd.SysProcAttr.Setsid {
		return
	}
	cmd.SysProcAttr.Setpgid = true
}

// killProcessTree sends SIGKILL to the whole process group rooted at pid, falling back to the
// process itself when the group lookup fails.
func killProcessTree(pid int) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = syscall.Kill(pid, syscall.SIGKILL)
}
