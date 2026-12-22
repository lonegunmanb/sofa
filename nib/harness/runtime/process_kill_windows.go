//go:build windows

package runtime

import (
	"os"
	"os/exec"
	"syscall"
)

const createNewProcessGroup = 0x00000200

// configureProcessGroup starts the harness subprocess in a new Windows process group so it can be
// terminated independently of the host process tree.
func configureProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createNewProcessGroup
}

// killProcessTree terminates the harness process. Windows process-tree termination is bounded to
// the direct process here; the go-plugin client Kill path cleans up any remaining descendants.
func killProcessTree(pid int) {
	if pid <= 0 {
		return
	}
	if proc, err := os.FindProcess(pid); err == nil {
		_ = proc.Kill()
	}
}
