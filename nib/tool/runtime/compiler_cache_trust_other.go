//go:build !linux && !android && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly && !windows

package runtime

import (
	"errors"
	"os"
)

func pathOwnedAndControlled(string, os.FileInfo) bool         { return false }
func pathOwnedAndControlledHandle(*os.File, os.FileInfo) bool { return false }
func pathTrustedAncestor(string, os.FileInfo) bool            { return false }
func secureCachePath(string, os.FileMode, bool) error {
	return errors.New("cache path permission enforcement is unsupported on this platform")
}
