// Package spec is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain constant /
// function forward to github.com/lonegunmanb/sofa/nib/sandbox/spec. New code must
// import the nib package directly; slice 191 deletes this package.
package spec

import (
	nibspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	nibsched "github.com/lonegunmanb/sofa/nib/sched"
)

const (
	ContainerdMountLabelByteLimit   = nibspec.ContainerdMountLabelByteLimit
	ContainerdNerdctlMountsLabelKey = nibspec.ContainerdNerdctlMountsLabelKey
	WorstCaseMountHostPathBytes     = nibspec.WorstCaseMountHostPathBytes
	PodmanRuntime                   = nibspec.PodmanRuntime
	DockerRuntime                   = nibspec.DockerRuntime
	NerdctlRuntime                  = nibspec.NerdctlRuntime
	KataRuntime                     = nibspec.KataRuntime
	HostRuntime                     = nibspec.HostRuntime
	KataNerdctlDriver               = nibspec.KataNerdctlDriver
	KataDockerDriver                = nibspec.KataDockerDriver
	DefaultNestedPodmanImage        = nibspec.DefaultNestedPodmanImage
	DefaultNestedDockerImage        = nibspec.DefaultNestedDockerImage
	DefaultNestedIsolatedDockerImg  = nibspec.DefaultNestedIsolatedDockerImg
	DefaultNestingStartupTimeout    = nibspec.DefaultNestingStartupTimeout
	AttrRuntime                     = nibspec.AttrRuntime
	AttrCPUNestedVirt               = nibspec.AttrCPUNestedVirt
	AttrKataDriver                  = nibspec.AttrKataDriver
	KataWindowsHostMountEntryLimit  = nibspec.KataWindowsHostMountEntryLimit
)

type (
	AffinityBlock             = nibspec.AffinityBlock
	AffinitySpec              = nibspec.AffinitySpec
	AllocatedDevice           = nibspec.AllocatedDevice
	ConstraintBlock           = nibspec.ConstraintBlock
	ConstraintSpec            = nibspec.ConstraintSpec
	ContainerNestingBlock     = nibspec.ContainerNestingBlock
	ContainerNestingSpec      = nibspec.ContainerNestingSpec
	DeviceBlock               = nibspec.DeviceBlock
	DeviceSpec                = nibspec.DeviceSpec
	HostDirEntry              = nibspec.HostDirEntry
	HostDirectoryReader       = nibspec.HostDirectoryReader
	KataWindowsHostMountCheck = nibspec.KataWindowsHostMountCheck
	KataWindowsHostMountError = nibspec.KataWindowsHostMountError
	MountBlock                = nibspec.MountBlock
	MountBudget               = nibspec.MountBudget
	MountBudgetExceededError  = nibspec.MountBudgetExceededError
	MountSpec                 = nibspec.MountSpec
	ResourcesBlock            = nibspec.ResourcesBlock
	ResourcesSpec             = nibspec.ResourcesSpec
	SandboxBlock              = nibspec.SandboxBlock
	SandboxConfig             = nibspec.SandboxConfig
	SchedulerDemand           = nibspec.SchedulerDemand
)

func DefaultSchedulerDemand() SchedulerDemand { return nibspec.DefaultSchedulerDemand() }

func IsIsolatedKernelRuntime(runtimeName string) bool {
	return nibspec.IsIsolatedKernelRuntime(runtimeName)
}

func MapAffinities(in []AffinitySpec) []nibsched.Affinity { return nibspec.MapAffinities(in) }

func MapConstraints(in []ConstraintSpec) []nibsched.Constraint { return nibspec.MapConstraints(in) }

func MapRequestedDevices(in []DeviceSpec) []nibsched.RequestedDevice {
	return nibspec.MapRequestedDevices(in)
}

func NerdctlMountBudgetApplies(runtimeName string) bool {
	return nibspec.NerdctlMountBudgetApplies(runtimeName)
}

func NerdctlMountBudgetAppliesForDriver(runtimeName, driver string) bool {
	return nibspec.NerdctlMountBudgetAppliesForDriver(runtimeName, driver)
}

func NerdctlMountBudget(runtimeName string, sandboxMounts []MountSpec, writablePaths []string, hostPathBytes int) MountBudget {
	return nibspec.NerdctlMountBudget(runtimeName, sandboxMounts, writablePaths, hostPathBytes)
}

func NerdctlMountBudgetForDriver(runtimeName, driver string, sandboxMounts []MountSpec, writablePaths []string, hostPathBytes int) MountBudget {
	return nibspec.NerdctlMountBudgetForDriver(runtimeName, driver, sandboxMounts, writablePaths, hostPathBytes)
}

func Operator(operator string) string { return nibspec.Operator(operator) }

func ReadHostDirectory(dir string) ([]HostDirEntry, error) { return nibspec.ReadHostDirectory(dir) }

func SchedulerDemandFor(cfg SandboxConfig) SchedulerDemand { return nibspec.SchedulerDemandFor(cfg) }

func ValidateKataWindowsHostMounts(runtimeName string, mounts []MountSpec, check KataWindowsHostMountCheck) error {
	return nibspec.ValidateKataWindowsHostMounts(runtimeName, mounts, check)
}

func ValidateNerdctlMountBudget(runtimeName string, sandboxMounts []MountSpec, writablePaths []string, hostPathBytes int) error {
	return nibspec.ValidateNerdctlMountBudget(runtimeName, sandboxMounts, writablePaths, hostPathBytes)
}

func ValidateNerdctlMountBudgetForDriver(runtimeName, driver string, sandboxMounts []MountSpec, writablePaths []string, hostPathBytes int) error {
	return nibspec.ValidateNerdctlMountBudgetForDriver(runtimeName, driver, sandboxMounts, writablePaths, hostPathBytes)
}
