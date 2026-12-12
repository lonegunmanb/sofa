//go:build !linux && !darwin && !windows

package sysinfo

import (
	"context"
	"fmt"
	"runtime"
)

// defaultHostReader on the platforms without a pure-Go gopsutil capacity backend keeps the
// pre-adoption stub semantics: memory probing reports an unsupported error and the CPU
// model is an empty, non-erroring read, so Probe degrades gracefully without extra warnings.
type defaultHostReader struct{}

func (defaultHostReader) VirtualMemory(ctx context.Context) (uint64, error) {
	if err := ctxErr(ctx, "memory probing"); err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("sysinfo: memory probing unsupported on %s", runtime.GOOS)
}

func (defaultHostReader) CPUModel(ctx context.Context) (string, error) {
	if err := ctxErr(ctx, "cpu model probing"); err != nil {
		return "", err
	}
	return "", nil
}
