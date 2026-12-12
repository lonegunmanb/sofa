// Package runtime is the compatibility facade kept for the gradual Stage 12 migration to the
// nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain constant / function forward to
// github.com/lonegunmanb/sofa/nib/sandbox/runtime. New code must import the nib package directly;
// slice 191 deletes this package. The two engine constructors and NewDispatchEngine additionally
// keep the historical sofa default of an internal/git CLI workspace adapter so every existing
// caller and gatekeeper clean-worktree check behaves exactly as before.
package runtime

import (
	"github.com/lonegunmanb/sofa/internal/git"
	nibruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

const (
	ContainerExpert1PluginPort   = nibruntime.ContainerExpert1PluginPort
	ContainerExpert2PluginPort   = nibruntime.ContainerExpert2PluginPort
	ContainerHarnessDir          = nibruntime.ContainerHarnessDir
	ContainerNestingSocketDir    = nibruntime.ContainerNestingSocketDir
	ContainerNestingSocketPath   = nibruntime.ContainerNestingSocketPath
	ContainerNestingSocketURI    = nibruntime.ContainerNestingSocketURI
	ContainerNestingTCPPort      = nibruntime.ContainerNestingTCPPort
	ContainerNestingTLSClientDir = nibruntime.ContainerNestingTLSClientDir
	ContainerNestingTLSServerDir = nibruntime.ContainerNestingTLSServerDir
	ContainerPluginDir           = nibruntime.ContainerPluginDir
	ContainerPluginPort          = nibruntime.ContainerPluginPort
	ContainerPreviousEpochDir    = nibruntime.ContainerPreviousEpochDir
	ContainerSessionStoreDir     = nibruntime.ContainerSessionStoreDir
	ContainerSkillsDir           = nibruntime.ContainerSkillsDir
	ContainerToolIPCDir          = nibruntime.ContainerToolIPCDir
	ContainerToolsDir            = nibruntime.ContainerToolsDir
	DefaultContainerWorkingDir   = nibruntime.DefaultContainerWorkingDir
	DefaultMaxCapturedStdioBytes = nibruntime.DefaultMaxCapturedStdioBytes
	GatekeeperResultOutputLimit  = nibruntime.GatekeeperResultOutputLimit
	KataOCIRuntime               = nibruntime.KataOCIRuntime
	NestingTLSKeyBits            = nibruntime.NestingTLSKeyBits
	NodeContainerBlockingScript  = nibruntime.NodeContainerBlockingScript
	NodeExpert1Role              = nibruntime.NodeExpert1Role
	NodeExpert1ToolIPCDir        = nibruntime.NodeExpert1ToolIPCDir
	NodeExpert2Role              = nibruntime.NodeExpert2Role
	NodeExpert2ToolIPCDir        = nibruntime.NodeExpert2ToolIPCDir
	NodeQCRole                   = nibruntime.NodeQCRole
	NodeQCToolIPCDir             = nibruntime.NodeQCToolIPCDir
	NodeWorkRole                 = nibruntime.NodeWorkRole
	NodeWorkToolIPCDir           = nibruntime.NodeWorkToolIPCDir
)

type (
	BindMount             = nibruntime.BindMount
	CappedBuffer          = nibruntime.CappedBuffer
	CommandRunner         = nibruntime.CommandRunner
	ContainerBackend      = nibruntime.ContainerBackend
	DispatchEngine        = nibruntime.DispatchEngine
	DispatchEngineOptions = nibruntime.DispatchEngineOptions
	Engine                = nibruntime.Engine
	ExecResult            = nibruntime.ExecResult
	GatekeeperFailure     = nibruntime.GatekeeperFailure
	GatekeeperRunResult   = nibruntime.GatekeeperRunResult
	GatekeeperRunSpec     = nibruntime.GatekeeperRunSpec
	HostEngine            = nibruntime.HostEngine
	HostEngineOptions     = nibruntime.HostEngineOptions
	NodeContainerHandle   = nibruntime.NodeContainerHandle
	NodeContainerSpec     = nibruntime.NodeContainerSpec
	Platform              = nibruntime.Platform
	PodmanEngine          = nibruntime.PodmanEngine
	PodmanEngineOptions   = nibruntime.PodmanEngineOptions
	SessionMountLayout    = nibruntime.SessionMountLayout
	SidecarTLSBundle      = nibruntime.SidecarTLSBundle
	StreamCommandRunner   = nibruntime.StreamCommandRunner
	StreamingEngine       = nibruntime.StreamingEngine
	VolumeManager         = nibruntime.VolumeManager
)

var (
	ApplyHostDeviceVisibility        = nibruntime.ApplyHostDeviceVisibility
	BuildIsolatedSidecarRunArgs      = nibruntime.BuildIsolatedSidecarRunArgs
	BuildNodeContainerMounts         = nibruntime.BuildNodeContainerMounts
	BuildRegistryMirrorTOML          = nibruntime.BuildRegistryMirrorTOML
	BuildRunArgs                     = nibruntime.BuildRunArgs
	BuildSidecarRunArgs              = nibruntime.BuildSidecarRunArgs
	ComputeWorkspaceMounts           = nibruntime.ComputeWorkspaceMounts
	EnsureCapturedStdioBuffer        = nibruntime.EnsureCapturedStdioBuffer
	ExecOutputStreamsFromContext     = nibruntime.ExecOutputStreamsFromContext
	HostDeviceEnv                    = nibruntime.HostDeviceEnv
	HostDeviceVisibilityEnv          = nibruntime.HostDeviceVisibilityEnv
	NewCappedBuffer                  = nibruntime.NewCappedBuffer
	NewSafeStreamWriter              = nibruntime.NewSafeStreamWriter
	NodeContainerLayout              = nibruntime.NodeContainerLayout
	NormalizeAllocatedDevices        = nibruntime.NormalizeAllocatedDevices
	NormalizePublishedLoopbackAddr   = nibruntime.NormalizePublishedLoopbackAddr
	ParseRegistryMirror              = nibruntime.ParseRegistryMirror
	PrepareSidecarTLSBundle          = nibruntime.PrepareSidecarTLSBundle
	RelocateBundleCommandArgs        = nibruntime.RelocateBundleCommandArgs
	RelocateBundleCommandArgsForHost = nibruntime.RelocateBundleCommandArgsForHost
	RequiresTCPPluginTransport       = nibruntime.RequiresTCPPluginTransport
	ResolveContainerBackend          = nibruntime.ResolveContainerBackend
	ResolveContainerWorkDir          = nibruntime.ResolveContainerWorkDir
	ResolveHostWorkingDir            = nibruntime.ResolveHostWorkingDir
	ResolveSandboxBackend            = nibruntime.ResolveSandboxBackend
	SanitizeHostBaseEnv              = nibruntime.SanitizeHostBaseEnv
	SanitizeProcessOutput            = nibruntime.SanitizeProcessOutput
	WithExecOutputStreams            = nibruntime.WithExecOutputStreams
	WithHostDeviceEnv                = nibruntime.WithHostDeviceEnv
)

// defaultWorkspaceGit returns sofa's historical CLI-backed workspace adapter. The nib substrate
// has no built-in Git implementation, so the facade supplies it to preserve exact behavior.
func defaultWorkspaceGit() nibruntime.WorkspaceGit {
	return git.NewCLIAdapter(git.CLIAdapterOptions{})
}

// NewPodmanEngine constructs a PodmanEngine, defaulting the workspace Git adapter to sofa's CLI
// adapter exactly as it did before the nib extraction.
func NewPodmanEngine(opts PodmanEngineOptions) *PodmanEngine {
	if opts.GitAdapter == nil {
		opts.GitAdapter = defaultWorkspaceGit()
	}
	return nibruntime.NewPodmanEngine(opts)
}

// NewHostEngine constructs a HostEngine, defaulting the workspace Git adapter to sofa's CLI
// adapter exactly as it did before the nib extraction.
func NewHostEngine(opts HostEngineOptions) *HostEngine {
	if opts.GitAdapter == nil {
		opts.GitAdapter = defaultWorkspaceGit()
	}
	return nibruntime.NewHostEngine(opts)
}

// NewDispatchEngine constructs a DispatchEngine, defaulting each nil sub-engine through the facade
// constructors so both keep sofa's CLI workspace adapter default.
func NewDispatchEngine(opts DispatchEngineOptions) *DispatchEngine {
	if opts.Host == nil {
		opts.Host = NewHostEngine(HostEngineOptions{})
	}
	if opts.Container == nil {
		opts.Container = NewPodmanEngine(PodmanEngineOptions{})
	}
	return nibruntime.NewDispatchEngine(opts)
}

var _ nibruntime.WorkspaceGit = git.Adapter(nil)
