//go:build windows

package verify

import (
	"context"
	"os/exec"
	"syscall"
)

func newWindowsBatchCommand(ctx context.Context, shell, script string, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, shell)
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CmdLine = formatWindowsBatchCommandLine(shell, script, args)
	return cmd
}
