//go:build windows

package sysinfo

import (
	"context"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows/registry"
)

var (
	kernel32                 = syscall.NewLazyDLL("kernel32.dll")
	procGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")
)

// memoryStatusEx mirrors the Win32 MEMORYSTATUSEX layout.
type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

func readVirtualMemory(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var status memoryStatusEx
	status.Length = uint32(unsafe.Sizeof(status))
	result, _, err := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&status)))
	if result == 0 {
		return 0, err
	}
	return status.TotalPhys, nil
}

// readCPUModel reads the first processor's brand string from the registry, which is the
// same source the OS uses to populate the system CPU description.
func readCPUModel(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	const keyPath = `HARDWARE\DESCRIPTION\System\CentralProcessor\0`
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, keyPath, registry.QUERY_VALUE)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", keyPath, err)
	}
	defer func() { _ = key.Close() }()
	model, _, err := key.GetStringValue("ProcessorNameString")
	if err != nil {
		return "", fmt.Errorf("read ProcessorNameString: %w", err)
	}
	return normalizeCPUModel(model), nil
}
