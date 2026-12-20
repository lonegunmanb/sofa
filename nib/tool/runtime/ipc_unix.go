//go:build !windows

package runtime

import (
	"errors"
	"os"
	"syscall"
)

// openRegularNoFollow opens name without ever following a symlink and without blocking on a FIFO,
// so a hostile tool cannot substitute a special file for the payload.
func openRegularNoFollow(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// checkRegularSingleLink rejects a hard-linked payload: a tool must not be able to make the
// worker read a file another principal still links to.
func checkRegularSingleLink(info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if uint64(stat.Nlink) != 1 {
		return errors.New("out-of-band tool result must not be hard linked")
	}
	return nil
}

// restrictHostIPCRoot limits the host-mode root to the current user.
func restrictHostIPCRoot(dir string) error {
	if err := os.Chmod(dir, HostToolIPCRootPerm); err != nil { //nolint:gosec // G302: private tool IPC directory requires the owner execute bit (0700)
		return errors.New("secure tool ipc directory failed")
	}
	return nil
}
