//go:build !linux && !android && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly && !windows

package installer

import (
	"errors"
	"os"
)

func openPluginRegularNoFollow(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY, 0)
}

func pluginPathOwnedAndControlled(string, os.FileInfo) bool         { return false }
func pluginPathOwnedAndControlledHandle(*os.File, os.FileInfo) bool { return false }
func pluginPathTrustedAncestor(string, os.FileInfo) bool            { return false }
func securePluginCachePath(string, os.FileMode, bool) error {
	return errors.New("plugin cache permission enforcement is unsupported on this platform")
}
