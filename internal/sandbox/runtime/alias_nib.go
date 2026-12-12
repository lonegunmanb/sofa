package runtime

// Transitional aliases onto the extracted nib substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/sandbox/runtime instead. This file only exists so that
// not-yet-migrated callers keep compiling; it will be removed once the
// imports are rewritten.

import runtime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"

var ApplyHostDeviceVisibility = runtime.ApplyHostDeviceVisibility

type BindMount = runtime.BindMount

var BuildIsolatedSidecarRunArgs = runtime.BuildIsolatedSidecarRunArgs

var BuildNodeContainerMounts = runtime.BuildNodeContainerMounts

var BuildRegistryMirrorTOML = runtime.BuildRegistryMirrorTOML

var BuildRunArgs = runtime.BuildRunArgs

var BuildSidecarRunArgs = runtime.BuildSidecarRunArgs

type CappedBuffer = runtime.CappedBuffer

type CommandRunner = runtime.CommandRunner

var ComputeWorkspaceMounts = runtime.ComputeWorkspaceMounts

type ContainerBackend = runtime.ContainerBackend

const ContainerExpert1PluginPort = runtime.ContainerExpert1PluginPort

const ContainerExpert2PluginPort = runtime.ContainerExpert2PluginPort

const ContainerHarnessDir = runtime.ContainerHarnessDir

const ContainerNestingSocketDir = runtime.ContainerNestingSocketDir

const ContainerNestingSocketPath = runtime.ContainerNestingSocketPath

const ContainerNestingSocketURI = runtime.ContainerNestingSocketURI

const ContainerNestingTCPPort = runtime.ContainerNestingTCPPort

const ContainerNestingTLSClientDir = runtime.ContainerNestingTLSClientDir

const ContainerNestingTLSServerDir = runtime.ContainerNestingTLSServerDir

const ContainerPluginDir = runtime.ContainerPluginDir

const ContainerPluginPort = runtime.ContainerPluginPort

const ContainerPreviousEpochDir = runtime.ContainerPreviousEpochDir

const ContainerSessionStoreDir = runtime.ContainerSessionStoreDir

const ContainerSkillsDir = runtime.ContainerSkillsDir

const ContainerToolIPCDir = runtime.ContainerToolIPCDir

const ContainerToolsDir = runtime.ContainerToolsDir

const DefaultContainerWorkingDir = runtime.DefaultContainerWorkingDir

const DefaultMaxCapturedStdioBytes = runtime.DefaultMaxCapturedStdioBytes

type DispatchEngine = runtime.DispatchEngine

type DispatchEngineOptions = runtime.DispatchEngineOptions

type Engine = runtime.Engine

var EnsureCapturedStdioBuffer = runtime.EnsureCapturedStdioBuffer

var ExecOutputStreamsFromContext = runtime.ExecOutputStreamsFromContext

type ExecResult = runtime.ExecResult

type GatekeeperFailure = runtime.GatekeeperFailure

const GatekeeperResultOutputLimit = runtime.GatekeeperResultOutputLimit

type GatekeeperRunResult = runtime.GatekeeperRunResult

type GatekeeperRunSpec = runtime.GatekeeperRunSpec

type GitAdapter = runtime.GitAdapter

var HostDeviceEnv = runtime.HostDeviceEnv

var HostDeviceVisibilityEnv = runtime.HostDeviceVisibilityEnv

type HostEngine = runtime.HostEngine

type HostEngineOptions = runtime.HostEngineOptions

var IsolatedNestingBackingImagePath = runtime.IsolatedNestingBackingImagePath

const KataOCIRuntime = runtime.KataOCIRuntime

const NestingTLSKeyBits = runtime.NestingTLSKeyBits

var NewCappedBuffer = runtime.NewCappedBuffer

var NewDispatchEngine = runtime.NewDispatchEngine

var NewHostEngine = runtime.NewHostEngine

var NewPodmanEngine = runtime.NewPodmanEngine

var NewSafeStreamWriter = runtime.NewSafeStreamWriter

const NodeContainerBlockingScript = runtime.NodeContainerBlockingScript

var NodeContainerBlockingScriptBody = runtime.NodeContainerBlockingScriptBody

type NodeContainerHandle = runtime.NodeContainerHandle

var NodeContainerLayout = runtime.NodeContainerLayout

type NodeContainerSpec = runtime.NodeContainerSpec

const NodeExpert1Role = runtime.NodeExpert1Role

const NodeExpert1ToolIPCDir = runtime.NodeExpert1ToolIPCDir

const NodeExpert2Role = runtime.NodeExpert2Role

const NodeExpert2ToolIPCDir = runtime.NodeExpert2ToolIPCDir

const NodeQCRole = runtime.NodeQCRole

const NodeQCToolIPCDir = runtime.NodeQCToolIPCDir

var NodeReapScript = runtime.NodeReapScript

const NodeWorkRole = runtime.NodeWorkRole

const NodeWorkToolIPCDir = runtime.NodeWorkToolIPCDir

var NormalizeAllocatedDevices = runtime.NormalizeAllocatedDevices

var NormalizePublishedLoopbackAddr = runtime.NormalizePublishedLoopbackAddr

var ParseRegistryMirror = runtime.ParseRegistryMirror

type Platform = runtime.Platform

type PodmanEngine = runtime.PodmanEngine

type PodmanEngineOptions = runtime.PodmanEngineOptions

var PrepareSidecarTLSBundle = runtime.PrepareSidecarTLSBundle

var RelocateBundleCommandArgs = runtime.RelocateBundleCommandArgs

var RelocateBundleCommandArgsForHost = runtime.RelocateBundleCommandArgsForHost

var RequiresTCPPluginTransport = runtime.RequiresTCPPluginTransport

var ResolveContainerBackend = runtime.ResolveContainerBackend

var ResolveContainerWorkDir = runtime.ResolveContainerWorkDir

var ResolveHostWorkingDir = runtime.ResolveHostWorkingDir

var ResolveSandboxBackend = runtime.ResolveSandboxBackend

var SanitizeHostBaseEnv = runtime.SanitizeHostBaseEnv

var SanitizeProcessOutput = runtime.SanitizeProcessOutput

type SessionMountLayout = runtime.SessionMountLayout

var SetDefaultGitAdapterFactory = runtime.SetDefaultGitAdapterFactory

type SidecarTLSBundle = runtime.SidecarTLSBundle

type StreamCommandRunner = runtime.StreamCommandRunner

type StreamingEngine = runtime.StreamingEngine

type VolumeManager = runtime.VolumeManager

var WithExecOutputStreams = runtime.WithExecOutputStreams

var WithHostDeviceEnv = runtime.WithHostDeviceEnv
