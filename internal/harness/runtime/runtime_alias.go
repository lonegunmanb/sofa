// Package runtime is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain constant /
// function forward to github.com/lonegunmanb/sofa/nib/harness/runtime. New code
// must import the nib package directly; slice 191 deletes this package.
package runtime

import nibruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"

const (
	ErrorCategoryUnspecified           = nibruntime.ErrorCategoryUnspecified
	ErrorCategoryTransient             = nibruntime.ErrorCategoryTransient
	ErrorCategoryRateLimit             = nibruntime.ErrorCategoryRateLimit
	ErrorCategoryAuthentication        = nibruntime.ErrorCategoryAuthentication
	ErrorCategoryAuthorization         = nibruntime.ErrorCategoryAuthorization
	ErrorCategoryQuota                 = nibruntime.ErrorCategoryQuota
	ErrorCategoryContextLimit          = nibruntime.ErrorCategoryContextLimit
	ErrorCategorySessionNotFound       = nibruntime.ErrorCategorySessionNotFound
	ErrorCategoryUnsupportedCapability = nibruntime.ErrorCategoryUnsupportedCapability
	ErrorCategoryInternal              = nibruntime.ErrorCategoryInternal

	EventUnspecified             = nibruntime.EventUnspecified
	EventAssistantMessageDelta   = nibruntime.EventAssistantMessageDelta
	EventAssistantMessage        = nibruntime.EventAssistantMessage
	EventAssistantReasoningDelta = nibruntime.EventAssistantReasoningDelta
	EventAssistantReasoning      = nibruntime.EventAssistantReasoning
	EventAssistantUsage          = nibruntime.EventAssistantUsage
	EventAssistantToolCallDelta  = nibruntime.EventAssistantToolCallDelta
	EventToolExecutionStart      = nibruntime.EventToolExecutionStart
	EventToolExecutionProgress   = nibruntime.EventToolExecutionProgress
	EventToolShellOutput         = nibruntime.EventToolShellOutput
	EventToolExecutionComplete   = nibruntime.EventToolExecutionComplete
	EventSubagentStarted         = nibruntime.EventSubagentStarted
	EventSubagentCompleted       = nibruntime.EventSubagentCompleted
	EventSubagentFailed          = nibruntime.EventSubagentFailed
	EventSessionWarning          = nibruntime.EventSessionWarning
	EventSessionIdle             = nibruntime.EventSessionIdle
	EventGatekeeperStart         = nibruntime.EventGatekeeperStart
	EventGatekeeperFailure       = nibruntime.EventGatekeeperFailure
	EventGatekeeperResult        = nibruntime.EventGatekeeperResult
	EventHumanInterjection       = nibruntime.EventHumanInterjection
	EventBoardMessage            = nibruntime.EventBoardMessage

	HostToolResultUnspecified = nibruntime.HostToolResultUnspecified
	HostToolResultSuccess     = nibruntime.HostToolResultSuccess
	HostToolResultFailure     = nibruntime.HostToolResultFailure
)

type (
	Capabilities        = nibruntime.Capabilities
	ContainerRunner     = nibruntime.ContainerRunner
	ErrorCategory       = nibruntime.ErrorCategory
	Event               = nibruntime.Event
	EventKind           = nibruntime.EventKind
	ExecContainerRunner = nibruntime.ExecContainerRunner
	ExecRunnerSpec      = nibruntime.ExecRunnerSpec
	GRPCClientOpener    = nibruntime.GRPCClientOpener
	GRPCSession         = nibruntime.GRPCSession
	HarnessError        = nibruntime.HarnessError
	HostToolResultType  = nibruntime.HostToolResultType
	HostToolSpec        = nibruntime.HostToolSpec
	MCPHTTPConfig       = nibruntime.MCPHTTPConfig
	MCPResourceContent  = nibruntime.MCPResourceContent
	MCPServerConfig     = nibruntime.MCPServerConfig
	MCPStdioConfig      = nibruntime.MCPStdioConfig
	Opener              = nibruntime.Opener
	OpenerOptions       = nibruntime.OpenerOptions
	PostToolUseHook     = nibruntime.PostToolUseHook
	PostToolUseInput    = nibruntime.PostToolUseInput
	PreToolUseHook      = nibruntime.PreToolUseHook
	PreToolUseInput     = nibruntime.PreToolUseInput
	PreToolUseOutput    = nibruntime.PreToolUseOutput
	ProviderConfig      = nibruntime.ProviderConfig
	Session             = nibruntime.Session
	SessionConfig       = nibruntime.SessionConfig
	StderrStreams       = nibruntime.StderrStreams
	TokenUsage          = nibruntime.TokenUsage
	ToolFilter          = nibruntime.ToolFilter
	ToolHandler         = nibruntime.ToolHandler
	ToolInvocation      = nibruntime.ToolInvocation
	ToolOutput          = nibruntime.ToolOutput
	TurnSummary         = nibruntime.TurnSummary
)

var (
	ExecClientConfig                    = nibruntime.ExecClientConfig
	IsSessionNotFound                   = nibruntime.IsSessionNotFound
	IsUnsupportedCapability             = nibruntime.IsUnsupportedCapability
	MarshalHarnessOptions               = nibruntime.MarshalHarnessOptions
	MaterializeHarnessEnv               = nibruntime.MaterializeHarnessEnv
	MaterializeMCPServerConfig          = nibruntime.MaterializeMCPServerConfig
	MaterializeProviderConfig           = nibruntime.MaterializeProviderConfig
	NewClientConfig                     = nibruntime.NewClientConfig
	NewContainerOpener                  = nibruntime.NewContainerOpener
	NewContainerRunnerFunc              = nibruntime.NewContainerRunnerFunc
	NewExecContainerOpener              = nibruntime.NewExecContainerOpener
	NewExecContainerRunnerFunc          = nibruntime.NewExecContainerRunnerFunc
	NewGRPCClientOpener                 = nibruntime.NewGRPCClientOpener
	NewHostSubprocessOpener             = nibruntime.NewHostSubprocessOpener
	NewLocalSubprocessOpener            = nibruntime.NewLocalSubprocessOpener
	NewLocalSubprocessOpenerWithOptions = nibruntime.NewLocalSubprocessOpenerWithOptions
	NewOpenerFromClientConfig           = nibruntime.NewOpenerFromClientConfig
	SanitizeHostBaseEnv                 = nibruntime.SanitizeHostBaseEnv
)
