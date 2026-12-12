// Package runtime is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain constant /
// function forward to github.com/lonegunmanb/sofa/nib/tool/runtime. New code
// must import the nib package directly; slice 191 deletes this package.
package runtime

import nibruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"

const (
	ContainerToolIPCDir       = nibruntime.ContainerToolIPCDir
	ContainerToolIPCMountPerm = nibruntime.ContainerToolIPCMountPerm
	DefaultMaxToolResultBytes = nibruntime.DefaultMaxToolResultBytes
	HostToolIPCRootPerm       = nibruntime.HostToolIPCRootPerm
	MCPResourceToolName       = nibruntime.MCPResourceToolName
	MaxStreamEvents           = nibruntime.MaxStreamEvents
	MaxStreamLineBytes        = nibruntime.MaxStreamLineBytes
	MaxStreamTotalBytes       = nibruntime.MaxStreamTotalBytes
	ReservedToolEnvPrefix     = nibruntime.ReservedToolEnvPrefix
	StreamTruncatedNotice     = nibruntime.StreamTruncatedNotice
	ToolResultPathEnv         = nibruntime.ToolResultPathEnv
)

type (
	BuildFunc           = nibruntime.BuildFunc
	CompiledTool        = nibruntime.CompiledTool
	Compiler            = nibruntime.Compiler
	CompilerOptions     = nibruntime.CompilerOptions
	ContainerExecFunc   = nibruntime.ContainerExecFunc
	Executor            = nibruntime.Executor
	ExecutorOptions     = nibruntime.ExecutorOptions
	InvocationResult    = nibruntime.InvocationResult
	Issue               = nibruntime.Issue
	MCPResourceReadFunc = nibruntime.MCPResourceReadFunc
	MCPResourceSpec     = nibruntime.MCPResourceSpec
	MCPResourceTool     = nibruntime.MCPResourceTool
	ToolBinding         = nibruntime.ToolBinding
	ToolOutputChunk     = nibruntime.ToolOutputChunk
)

var (
	GenerateGoToolWrapper         = nibruntime.GenerateGoToolWrapper
	HostToolSpec                  = nibruntime.HostToolSpec
	IsReservedToolEnvKey          = nibruntime.IsReservedToolEnvKey
	NewCompiler                   = nibruntime.NewCompiler
	NewExecutor                   = nibruntime.NewExecutor
	NewMCPResourceReader          = nibruntime.NewMCPResourceReader
	NewPodmanContainerExec        = nibruntime.NewPodmanContainerExec
	RestrictHostToolIPCDir        = nibruntime.RestrictHostToolIPCDir
	ScrubToolIPCDir               = nibruntime.ScrubToolIPCDir
	StageToolsDir                 = nibruntime.StageToolsDir
	ToolOutputObserverFromContext = nibruntime.ToolOutputObserverFromContext
	WithToolOutputObserver        = nibruntime.WithToolOutputObserver
)
