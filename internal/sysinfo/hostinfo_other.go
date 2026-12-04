//go:build !linux && !darwin && !windows

package sysinfo

import (
	"context"
	"fmt"
	"runtime"
)

func readVirtualMemory(context.Context) (uint64, error) {
	return 0, fmt.Errorf("sysinfo: memory probing unsupported on %s", runtime.GOOS)
}

func readCPUModel(context.Context) (string, error) {
	return "", nil
}
