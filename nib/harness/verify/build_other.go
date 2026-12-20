//go:build !windows

package verify

import (
	"context"
	"os/exec"
)

func newWindowsBatchCommand(ctx context.Context, shell, script string, args []string) *exec.Cmd {
	argv := append([]string{"/d", "/s", "/c", script}, args...)
	return exec.CommandContext(ctx, shell, argv...) //nolint:gosec // G204: shell is the platform ComSpec/cmd.exe for batch script invocation
}
