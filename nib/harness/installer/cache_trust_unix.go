//go:build linux || android || darwin || freebsd || openbsd || netbsd || dragonfly

package installer

import (
	"os"
	"syscall"
)

func openPluginRegularNoFollow(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

func pluginPathOwnedAndControlled(_ string, info os.FileInfo) bool {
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

func pluginPathOwnedAndControlledHandle(_ *os.File, info os.FileInfo) bool {
	return pluginPathOwnedAndControlled("", info)
}

func pluginPathTrustedAncestor(_ string, info os.FileInfo) bool {
	if info == nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	if pluginPathOwnedAndControlled("", info) {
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

func securePluginCachePath(path string, mode os.FileMode, _ bool) error {
	return os.Chmod(path, mode)
}
