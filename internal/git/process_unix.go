//go:build !windows

package git

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

const gitCommandWaitDelay = 200 * time.Millisecond

// configureGitCommand makes Git run in its own process group so cancellation terminates the whole
// transport tree (git + ssh/helpers), and bounds Wait if an orphan still holds inherited pipes.
func configureGitCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = gitCommandWaitDelay
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
