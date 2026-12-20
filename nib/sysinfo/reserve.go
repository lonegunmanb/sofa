package sysinfo

import (
	"fmt"
	"strings"

	"github.com/lonegunmanb/sofa/nib/sched"
)

const (
	defaultReserveMemoryCapBytes uint64 = 1 << 30
	defaultReserveMemoryDivisor  uint64 = 10
)

// ReserveOptions carries the raw CLI reserve literals. An empty MemoryReserve selects the
// automatic safety formula; empty or "0" CPUReserve selects zero reservation.
type ReserveOptions struct {
	MemoryReserve string
	CPUReserve    string
}

// Capacity is the resolved total/reserve/allocatable triple reported on registration.
type Capacity struct {
	TotalMilliCPU          int64
	ReserveMilliCPU        int64
	AllocatableMilliCPU    int64
	TotalMemoryBytes       uint64
	ReserveMemoryBytes     uint64
	AllocatableMemoryBytes uint64
}

// ComputeCapacity applies the default safety reserve formula and validates that the
// allocatable remainder is strictly positive on both dimensions.
func ComputeCapacity(info HostInfo, opts ReserveOptions) (Capacity, error) {
	reserveMemory, err := resolveMemoryReserve(info.TotalMemoryBytes, opts.MemoryReserve)
	if err != nil {
		return Capacity{}, err
	}
	if reserveMemory >= info.TotalMemoryBytes {
		return Capacity{}, fmt.Errorf(
			"sysinfo: memory reserve %d bytes must be less than total memory %d bytes",
			reserveMemory, info.TotalMemoryBytes,
		)
	}

	reserveCPU, err := resolveCPUReserve(opts.CPUReserve)
	if err != nil {
		return Capacity{}, err
	}
	if reserveCPU >= info.TotalMilliCPU {
		return Capacity{}, fmt.Errorf(
			"sysinfo: cpu reserve %d milli-cpu must be less than total %d milli-cpu",
			reserveCPU, info.TotalMilliCPU,
		)
	}

	return Capacity{
		TotalMilliCPU:          info.TotalMilliCPU,
		ReserveMilliCPU:        reserveCPU,
		AllocatableMilliCPU:    info.TotalMilliCPU - reserveCPU,
		TotalMemoryBytes:       info.TotalMemoryBytes,
		ReserveMemoryBytes:     reserveMemory,
		AllocatableMemoryBytes: info.TotalMemoryBytes - reserveMemory,
	}, nil
}

// ValidateReserveLiterals parses both reserve literals without consulting host totals.
// It lets startup reject invalid flags even when hardware probing degrades, while leaving
// the "reserve must be less than total" check to ComputeCapacity when totals are known.
func ValidateReserveLiterals(opts ReserveOptions) error {
	if _, err := parseMemoryReserveLiteral(opts.MemoryReserve); err != nil {
		return err
	}
	if _, err := parseCPUReserveLiteral(opts.CPUReserve); err != nil {
		return err
	}
	return nil
}

// ValidateCPUReserve enforces the CPU reserve bound against a known total. It is used on
// the degraded memory-probe path where ComputeCapacity cannot run.
func ValidateCPUReserve(totalMilliCPU int64, raw string) error {
	reserve, err := parseCPUReserveLiteral(raw)
	if err != nil {
		return err
	}
	if totalMilliCPU > 0 && reserve >= totalMilliCPU {
		return cpuReserveExceedsTotalError(reserve, totalMilliCPU)
	}
	return nil
}

func cpuReserveExceedsTotalError(reserve, total int64) error {
	return fmt.Errorf("sysinfo: cpu reserve %d milli-cpu must be less than total %d milli-cpu", reserve, total)
}

// parseMemoryReserveLiteral returns the explicit reserve, or the zero value when the flag
// is unset (the total-dependent default is applied by resolveMemoryReserve).
func parseMemoryReserveLiteral(raw string) (uint64, error) {
	raw = strings.TrimSpace(raw)
	switch raw {
	case "":
		return 0, nil
	case "0":
		return 0, nil
	default:
		bytes, err := sched.ParseMemoryBytes(raw)
		if err != nil {
			return 0, fmt.Errorf("sysinfo: invalid --memory-reserve %q: %w", raw, err)
		}
		if bytes <= 0 {
			return 0, fmt.Errorf("sysinfo: invalid --memory-reserve %q: must be greater than zero", raw)
		}
		return uint64(bytes), nil
	}
}

func resolveMemoryReserve(total uint64, raw string) (uint64, error) {
	if strings.TrimSpace(raw) == "" {
		reserve := total / defaultReserveMemoryDivisor
		if reserve > defaultReserveMemoryCapBytes {
			reserve = defaultReserveMemoryCapBytes
		}
		return reserve, nil
	}
	return parseMemoryReserveLiteral(raw)
}

func resolveCPUReserve(raw string) (int64, error) {
	return parseCPUReserveLiteral(raw)
}

func parseCPUReserveLiteral(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "0" {
		return 0, nil
	}
	milli, err := sched.ParseMilliCPU(raw)
	if err != nil {
		return 0, fmt.Errorf("sysinfo: invalid --cpu-reserve %q: %w", raw, err)
	}
	return milli, nil
}
