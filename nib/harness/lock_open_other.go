//go:build !linux && !android && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly && !windows

package harness

import "os"

func openLockFileNoFollow(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY, 0)
}
