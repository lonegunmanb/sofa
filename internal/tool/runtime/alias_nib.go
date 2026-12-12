package runtime

// Transitional aliases onto the extracted nib substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/tool/runtime instead. This file only exists so that
// not-yet-migrated callers keep compiling; it will be removed once the
// imports are rewritten.

import runtime "github.com/lonegunmanb/sofa/nib/tool/runtime"

type BuildFunc = runtime.BuildFunc

type CompiledTool = runtime.CompiledTool

type Compiler = runtime.Compiler

type CompilerOptions = runtime.CompilerOptions

type ContainerExecFunc = runtime.ContainerExecFunc

const ContainerToolIPCDir = runtime.ContainerToolIPCDir

const ContainerToolIPCMountPerm = runtime.ContainerToolIPCMountPerm

const DefaultMaxToolResultBytes = runtime.DefaultMaxToolResultBytes

type Executor = runtime.Executor

type ExecutorOptions = runtime.ExecutorOptions

var GenerateGoToolWrapper = runtime.GenerateGoToolWrapper

const HostToolIPCRootPerm = runtime.HostToolIPCRootPerm

var HostToolSpec = runtime.HostToolSpec

type InvocationResult = runtime.InvocationResult

var IsReservedToolEnvKey = runtime.IsReservedToolEnvKey

type Issue = runtime.Issue

type MCPResourceReadFunc = runtime.MCPResourceReadFunc

type MCPResourceSpec = runtime.MCPResourceSpec

type MCPResourceTool = runtime.MCPResourceTool

const MCPResourceToolName = runtime.MCPResourceToolName

const MaxStreamEvents = runtime.MaxStreamEvents

const MaxStreamLineBytes = runtime.MaxStreamLineBytes

const MaxStreamTotalBytes = runtime.MaxStreamTotalBytes

var NewCompiler = runtime.NewCompiler

var NewExecutor = runtime.NewExecutor

var NewMCPResourceReader = runtime.NewMCPResourceReader

var NewPodmanContainerExec = runtime.NewPodmanContainerExec

const ReservedToolEnvPrefix = runtime.ReservedToolEnvPrefix

var RestrictHostToolIPCDir = runtime.RestrictHostToolIPCDir

var ScrubToolIPCDir = runtime.ScrubToolIPCDir

var StageToolsDir = runtime.StageToolsDir

const StreamTruncatedNotice = runtime.StreamTruncatedNotice

type ToolBinding = runtime.ToolBinding

type ToolOutputChunk = runtime.ToolOutputChunk

var ToolOutputObserverFromContext = runtime.ToolOutputObserverFromContext

const ToolResultPathEnv = runtime.ToolResultPathEnv

var WithToolOutputObserver = runtime.WithToolOutputObserver
