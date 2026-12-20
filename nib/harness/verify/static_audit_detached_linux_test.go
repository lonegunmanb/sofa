//go:build linux

package verify

import (
	"os/exec"
	"syscall"
)

func helperDetachedSupported() bool { return true }

func configureHelperDetached(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
