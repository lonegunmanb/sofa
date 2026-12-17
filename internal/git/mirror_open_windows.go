//go:build windows

package git

import "os"

// openMirrorRegularFile opens rel for the caller's regular-file and inode verification.
func openMirrorRegularFile(root *os.Root, rel string) (*os.File, error) {
	return root.Open(rel)
}
