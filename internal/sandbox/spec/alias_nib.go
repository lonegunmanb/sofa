package spec

// Transitional aliases onto the extracted nib substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/sandbox/spec instead. This file only exists so that
// not-yet-migrated callers keep compiling; it will be removed once the
// imports are rewritten.

import spec "github.com/lonegunmanb/sofa/nib/sandbox/spec"

type AffinityBlock = spec.AffinityBlock

type AffinitySpec = spec.AffinitySpec

type AllocatedDevice = spec.AllocatedDevice

const AttrCPUNestedVirt = spec.AttrCPUNestedVirt

const AttrKataDriver = spec.AttrKataDriver

const AttrRuntime = spec.AttrRuntime

type ConstraintBlock = spec.ConstraintBlock

type ConstraintSpec = spec.ConstraintSpec

type ContainerNestingBlock = spec.ContainerNestingBlock

type ContainerNestingSpec = spec.ContainerNestingSpec

const ContainerdMountLabelByteLimit = spec.ContainerdMountLabelByteLimit

const ContainerdNerdctlMountsLabelKey = spec.ContainerdNerdctlMountsLabelKey

const DefaultNestedDockerImage = spec.DefaultNestedDockerImage

const DefaultNestedIsolatedDockerImg = spec.DefaultNestedIsolatedDockerImg

const DefaultNestedPodmanImage = spec.DefaultNestedPodmanImage

const DefaultNestingStartupTimeout = spec.DefaultNestingStartupTimeout

var DefaultSchedulerDemand = spec.DefaultSchedulerDemand

type DeviceBlock = spec.DeviceBlock

type DeviceSpec = spec.DeviceSpec

const DockerRuntime = spec.DockerRuntime

type HostDirEntry = spec.HostDirEntry

type HostDirectoryReader = spec.HostDirectoryReader

const HostRuntime = spec.HostRuntime

var IsIsolatedKernelRuntime = spec.IsIsolatedKernelRuntime

const KataDockerDriver = spec.KataDockerDriver

const KataNerdctlDriver = spec.KataNerdctlDriver

const KataRuntime = spec.KataRuntime

type KataWindowsHostMountCheck = spec.KataWindowsHostMountCheck

const KataWindowsHostMountEntryLimit = spec.KataWindowsHostMountEntryLimit

type KataWindowsHostMountError = spec.KataWindowsHostMountError

var MapAffinities = spec.MapAffinities

var MapConstraints = spec.MapConstraints

var MapRequestedDevices = spec.MapRequestedDevices

type MountBlock = spec.MountBlock

type MountBudget = spec.MountBudget

type MountBudgetExceededError = spec.MountBudgetExceededError

type MountSpec = spec.MountSpec

var NerdctlMountBudget = spec.NerdctlMountBudget

var NerdctlMountBudgetApplies = spec.NerdctlMountBudgetApplies

var NerdctlMountBudgetAppliesForDriver = spec.NerdctlMountBudgetAppliesForDriver

var NerdctlMountBudgetForDriver = spec.NerdctlMountBudgetForDriver

const NerdctlRuntime = spec.NerdctlRuntime

var Operator = spec.Operator

const PodmanRuntime = spec.PodmanRuntime

var ReadHostDirectory = spec.ReadHostDirectory

type ResourcesBlock = spec.ResourcesBlock

type ResourcesSpec = spec.ResourcesSpec

type SandboxBlock = spec.SandboxBlock

type SandboxConfig = spec.SandboxConfig

type SchedulerDemand = spec.SchedulerDemand

var SchedulerDemandFor = spec.SchedulerDemandFor

var ValidateKataWindowsHostMounts = spec.ValidateKataWindowsHostMounts

var ValidateNerdctlMountBudget = spec.ValidateNerdctlMountBudget

var ValidateNerdctlMountBudgetForDriver = spec.ValidateNerdctlMountBudgetForDriver

const WorstCaseMountHostPathBytes = spec.WorstCaseMountHostPathBytes
