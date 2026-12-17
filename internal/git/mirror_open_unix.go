//go:build unix

package git

import (
	"os"
	"syscall"
)

// openMirrorRegularFile opens rel without blocking on a FIFO that may replace a regular file
// between the caller's Lstat and Open. The caller still verifies the opened file's type and inode.
func openMirrorRegularFile(root *os.Root, rel string) (*os.File, error) {
	return root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
