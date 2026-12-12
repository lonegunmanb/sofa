//go:build linux || darwin || windows

package sysinfo

import (
	"context"
	"errors"
	"fmt"
	"runtime"

	"github.com/shirou/gopsutil/v4/common"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/mem"
)

// errNilVirtualMemoryStat reports a gopsutil backend that returned neither a stat nor an
// error.
var errNilVirtualMemoryStat = errors.New("gopsutil returned a nil virtual memory stat")

// hostProbeSupported reports whether gopsutil has a usable pure-Go capacity backend. Every
// other GOOS keeps the pre-existing graceful no-capacity degradation via reader_stub.go.
func hostProbeSupported(goos string) bool {
	switch goos {
	case "linux", "darwin", "windows":
		return true
	default:
		return false
	}
}

// pinnedHostRoots forces the local procfs/sysfs roots through gopsutil's context
// environment override, which takes precedence over HOST_PROC/HOST_SYS in the process
// environment so an inherited override cannot redirect or suppress capacity probing.
func pinnedHostRoots(ctx context.Context) context.Context {
	return context.WithValue(ctx, common.EnvKey, common.EnvMap{
		common.HostProcEnvKey: "/proc",
		common.HostSysEnvKey:  "/sys",
	})
}

// defaultHostReader reads the real host through the standard library and gopsutil. The
// function fields are test seams; nil selects the real gopsutil call.
type defaultHostReader struct {
	virtualMemory func(context.Context) (*mem.VirtualMemoryStat, error)
	cpuInfo       func(context.Context) ([]cpu.InfoStat, error)
	hostGOOS      func() string
}

func (r defaultHostReader) goos() string {
	if r.hostGOOS != nil {
		return r.hostGOOS()
	}
	return runtime.GOOS
}

func (r defaultHostReader) VirtualMemory(ctx context.Context) (uint64, error) {
	if err := ctxErr(ctx, "gopsutil virtual memory"); err != nil {
		return 0, err
	}
	if goos := r.goos(); !hostProbeSupported(goos) {
		return 0, fmt.Errorf("sysinfo: memory probing unsupported on %s", goos)
	}
	read := r.virtualMemory
	if read == nil {
		read = func(ctx context.Context) (*mem.VirtualMemoryStat, error) {
			return mem.VirtualMemoryWithContext(pinnedHostRoots(ctx))
		}
	}
	stat, err := read(ctx)
	if err == nil && stat == nil {
		err = errNilVirtualMemoryStat
	}
	if err != nil {
		return 0, fmt.Errorf("sysinfo: gopsutil virtual memory: %w", err)
	}
	return stat.Total, nil
}

func (r defaultHostReader) CPUModel(ctx context.Context) (string, error) {
	if err := ctxErr(ctx, "gopsutil cpu info"); err != nil {
		return "", err
	}
	if goos := r.goos(); !hostProbeSupported(goos) {
		return "", nil
	}
	read := r.cpuInfo
	if read == nil {
		read = func(ctx context.Context) ([]cpu.InfoStat, error) {
			return cpu.InfoWithContext(pinnedHostRoots(ctx))
		}
	}
	infos, err := read(ctx)
	if err != nil {
		return "", fmt.Errorf("sysinfo: gopsutil cpu info: %w", err)
	}
	for _, info := range infos {
		if model := normalizeCPUModel(info.ModelName); model != "" {
			return model, nil
		}
	}
	return "", nil
}
