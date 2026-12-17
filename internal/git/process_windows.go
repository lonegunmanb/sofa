//go:build windows

package git

import (
	"os/exec"
	"time"
)

const gitCommandWaitDelay = 200 * time.Millisecond

// configureGitCommand bounds Wait when a child process keeps inherited stdio pipes open after the
// direct Git process has exited or been terminated.
func configureGitCommand(cmd *exec.Cmd) {
	cmd.WaitDelay = gitCommandWaitDelay
}
