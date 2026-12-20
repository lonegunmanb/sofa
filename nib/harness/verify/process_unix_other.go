//go:build !windows && !linux

package verify

import (
	"syscall"
)

func descendantPIDs(_ int) []int {
	return nil
}

func markerPIDs(_ string) []int {
	return nil
}

func processPresent(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

func processAlive(pid int) bool {
	return processPresent(pid)
}
