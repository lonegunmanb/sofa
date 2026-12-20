//go:build linux || android || darwin || freebsd || openbsd || netbsd || dragonfly

package harness

import (
	"os"
	"syscall"
)

func openLockFileNoFollow(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
