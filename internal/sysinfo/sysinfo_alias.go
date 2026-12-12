// Package sysinfo is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain constant /
// variable / function forward to github.com/lonegunmanb/sofa/nib/sysinfo. New code must
// import the nib package directly; slice 191 deletes this package.
package sysinfo

import (
	"context"
	sched "github.com/lonegunmanb/sofa/nib/sched"

	nibsysinfo "github.com/lonegunmanb/sofa/nib/sysinfo"
)

const (
	NVIDIACDIKind   = nibsysinfo.NVIDIACDIKind
	NestedVirtAuto  = nibsysinfo.NestedVirtAuto
	NestedVirtFalse = nibsysinfo.NestedVirtFalse
	NestedVirtTrue  = nibsysinfo.NestedVirtTrue
)

var (
	DefaultCDISearchDirs = nibsysinfo.DefaultCDISearchDirs
)

type (
	CDIOptions          = nibsysinfo.CDIOptions
	Capacity            = nibsysinfo.Capacity
	ContainerVMProbe    = nibsysinfo.ContainerVMProbe
	DockerRuntimeReader = nibsysinfo.DockerRuntimeReader
	GPUCommandRunner    = nibsysinfo.GPUCommandRunner
	GPUProbeOptions     = nibsysinfo.GPUProbeOptions
	HostInfo            = nibsysinfo.HostInfo
	HostReader          = nibsysinfo.HostReader
	IPReader            = nibsysinfo.IPReader
	NestedVirtMode      = nibsysinfo.NestedVirtMode
	ProbeOptions        = nibsysinfo.ProbeOptions
	ReserveOptions      = nibsysinfo.ReserveOptions
	VirtReader          = nibsysinfo.VirtReader
)

func ComputeCapacity(p0 HostInfo, p1 ReserveOptions) (Capacity, error) {
	r0, r1 := nibsysinfo.ComputeCapacity(p0, p1)
	return r0, r1
}

func EnsureNVIDIACDI(p0 CDIOptions) error {
	return nibsysinfo.EnsureNVIDIACDI(p0)
}

func HasContainerRuntime(p0 map[string]string) bool {
	return nibsysinfo.HasContainerRuntime(p0)
}

func NormalizeAdvertiseIP(p0 string) (string, error) {
	r0, r1 := nibsysinfo.NormalizeAdvertiseIP(p0)
	return r0, r1
}

func ParseMeta(p0 []string) (map[string]string, error) {
	r0, r1 := nibsysinfo.ParseMeta(p0)
	return r0, r1
}

func ParseNestedVirtMode(p0 string) (NestedVirtMode, error) {
	r0, r1 := nibsysinfo.ParseNestedVirtMode(p0)
	return r0, r1
}

func Probe(p0 context.Context, p1 ProbeOptions) (HostInfo, error) {
	r0, r1 := nibsysinfo.Probe(p0, p1)
	return r0, r1
}

func ProbeAppleGPU(p0 context.Context, p1 GPUProbeOptions) ([]sched.NodeDeviceGroup, error) {
	r0, r1 := nibsysinfo.ProbeAppleGPU(p0, p1)
	return r0, r1
}

func ProbeGPUs(p0 context.Context, p1 GPUProbeOptions) ([]sched.NodeDeviceGroup, error) {
	r0, r1 := nibsysinfo.ProbeGPUs(p0, p1)
	return r0, r1
}

func ProbeNVIDIADevices(p0 context.Context, p1 GPUProbeOptions) ([]sched.NodeDeviceGroup, error) {
	r0, r1 := nibsysinfo.ProbeNVIDIADevices(p0, p1)
	return r0, r1
}

func ValidateCPUReserve(p0 int64, p1 string) error {
	return nibsysinfo.ValidateCPUReserve(p0, p1)
}

func ValidateReserveLiterals(p0 ReserveOptions) error {
	return nibsysinfo.ValidateReserveLiterals(p0)
}
