//go:build linux || android || darwin || freebsd || openbsd || netbsd || dragonfly

package runtime

import (
	"os"
	"syscall"
)

func pathOwnedAndControlled(_ string, info os.FileInfo) bool {
	if info == nil {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	euid := os.Geteuid()
	if euid < 0 || int64(stat.Uid) != int64(euid) {
		return false
	}
	return info.Mode().Perm()&0o022 == 0
}

func pathOwnedAndControlledHandle(_ *os.File, info os.FileInfo) bool {
	return pathOwnedAndControlled("", info)
}

// pathTrustedAncestor accepts a directory owned and exclusively writable by the current account,
// a protected administrator-owned directory (non-group/world writable), or a protected
// administrator-owned sticky directory such as /tmp that prevents other accounts from replacing
// our private child entry.
func pathTrustedAncestor(_ string, info os.FileInfo) bool {
	if info == nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	if pathOwnedAndControlled("", info) {
		return true
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 {
		return false
	}
	if info.Mode().Perm()&0o022 == 0 {
		return true
	}
	return info.Mode()&os.ModeSticky != 0
}

func secureCachePath(path string, mode os.FileMode, _ bool) error {
	return os.Chmod(path, mode)
}
