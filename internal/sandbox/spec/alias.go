// Package spec owns the HCL sandbox block schema. The pure runtime DTOs and
// scheduling helpers stay in nib/sandbox/spec so the nib sandbox runtime remains
// HCL-agnostic; the aliases below keep the internal schema and its callers using
// the exact same types without duplicating behavior.
package spec

import (
	nibspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
)

const (
	PodmanRuntime  = nibspec.PodmanRuntime
	DockerRuntime  = nibspec.DockerRuntime
	NerdctlRuntime = nibspec.NerdctlRuntime
	KataRuntime    = nibspec.KataRuntime
	HostRuntime    = nibspec.HostRuntime

	KataNerdctlDriver = nibspec.KataNerdctlDriver
	KataDockerDriver  = nibspec.KataDockerDriver

	DefaultNestedPodmanImage       = nibspec.DefaultNestedPodmanImage
	DefaultNestedDockerImage       = nibspec.DefaultNestedDockerImage
	DefaultNestedIsolatedDockerImg = nibspec.DefaultNestedIsolatedDockerImg
	DefaultNestingStartupTimeout   = nibspec.DefaultNestingStartupTimeout

	AttrRuntime       = nibspec.AttrRuntime
	AttrCPUNestedVirt = nibspec.AttrCPUNestedVirt
	AttrKataDriver    = nibspec.AttrKataDriver

	KataWindowsHostMountEntryLimit = nibspec.KataWindowsHostMountEntryLimit
)

type (
	MountSpec                  = nibspec.MountSpec
	ConstraintSpec             = nibspec.ConstraintSpec
	AffinitySpec               = nibspec.AffinitySpec
	DeviceSpec                 = nibspec.DeviceSpec
	AllocatedDevice            = nibspec.AllocatedDevice
	ResourcesSpec              = nibspec.ResourcesSpec
	ContainerNestingSpec       = nibspec.ContainerNestingSpec
	SandboxConfig              = nibspec.SandboxConfig
	SchedulerDemand            = nibspec.SchedulerDemand
	MountBudget                = nibspec.MountBudget
	DualRootMountBudgetOptions = nibspec.DualRootMountBudgetOptions
	MountBudgetExceededError   = nibspec.MountBudgetExceededError
	HostDirEntry               = nibspec.HostDirEntry
	HostDirectoryReader        = nibspec.HostDirectoryReader
	KataWindowsHostMountCheck  = nibspec.KataWindowsHostMountCheck
	KataWindowsHostMountError  = nibspec.KataWindowsHostMountError
)

var (
	IsIsolatedKernelRuntime                     = nibspec.IsIsolatedKernelRuntime
	DefaultSchedulerDemand                      = nibspec.DefaultSchedulerDemand
	SchedulerDemandFor                          = nibspec.SchedulerDemandFor
	NerdctlMountBudgetApplies                   = nibspec.NerdctlMountBudgetApplies
	NerdctlMountBudgetAppliesForDriver          = nibspec.NerdctlMountBudgetAppliesForDriver
	NerdctlMountBudget                          = nibspec.NerdctlMountBudget
	NerdctlMountBudgetForDriver                 = nibspec.NerdctlMountBudgetForDriver
	ValidateNerdctlMountBudget                  = nibspec.ValidateNerdctlMountBudget
	ValidateNerdctlMountBudgetForDriver         = nibspec.ValidateNerdctlMountBudgetForDriver
	DualRootNerdctlMountBudgetForDriver         = nibspec.DualRootNerdctlMountBudgetForDriver
	ValidateDualRootNerdctlMountBudgetForDriver = nibspec.ValidateDualRootNerdctlMountBudgetForDriver
	ReadHostDirectory                           = nibspec.ReadHostDirectory
	ValidateKataWindowsHostMounts               = nibspec.ValidateKataWindowsHostMounts
)

var validateConstraintAttribute = nibspec.ValidateConstraintAttribute
