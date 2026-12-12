package runtime

// Transitional aliases onto the extracted nib substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/harness/runtime instead. This file only exists so that
// not-yet-migrated callers keep compiling; it will be removed once the
// imports are rewritten.

import runtime "github.com/lonegunmanb/sofa/nib/harness/runtime"

type Capabilities = runtime.Capabilities

type ContainerRunner = runtime.ContainerRunner

type ErrorCategory = runtime.ErrorCategory

const ErrorCategoryAuthentication = runtime.ErrorCategoryAuthentication

const ErrorCategoryAuthorization = runtime.ErrorCategoryAuthorization

const ErrorCategoryContextLimit = runtime.ErrorCategoryContextLimit

const ErrorCategoryInternal = runtime.ErrorCategoryInternal

const ErrorCategoryQuota = runtime.ErrorCategoryQuota

const ErrorCategoryRateLimit = runtime.ErrorCategoryRateLimit

const ErrorCategorySessionNotFound = runtime.ErrorCategorySessionNotFound

const ErrorCategoryTransient = runtime.ErrorCategoryTransient

const ErrorCategoryUnspecified = runtime.ErrorCategoryUnspecified

const ErrorCategoryUnsupportedCapability = runtime.ErrorCategoryUnsupportedCapability

type Event = runtime.Event

const EventAssistantMessage = runtime.EventAssistantMessage

const EventAssistantMessageDelta = runtime.EventAssistantMessageDelta

const EventAssistantReasoning = runtime.EventAssistantReasoning

const EventAssistantReasoningDelta = runtime.EventAssistantReasoningDelta

const EventAssistantToolCallDelta = runtime.EventAssistantToolCallDelta

const EventAssistantUsage = runtime.EventAssistantUsage

const EventBoardMessage = runtime.EventBoardMessage

const EventGatekeeperFailure = runtime.EventGatekeeperFailure

const EventGatekeeperResult = runtime.EventGatekeeperResult

const EventGatekeeperStart = runtime.EventGatekeeperStart

const EventHumanInterjection = runtime.EventHumanInterjection

type EventKind = runtime.EventKind

const EventSessionIdle = runtime.EventSessionIdle

const EventSessionWarning = runtime.EventSessionWarning

const EventSubagentCompleted = runtime.EventSubagentCompleted

const EventSubagentFailed = runtime.EventSubagentFailed

const EventSubagentStarted = runtime.EventSubagentStarted

const EventToolExecutionComplete = runtime.EventToolExecutionComplete

const EventToolExecutionProgress = runtime.EventToolExecutionProgress

const EventToolExecutionStart = runtime.EventToolExecutionStart

const EventToolShellOutput = runtime.EventToolShellOutput

const EventUnspecified = runtime.EventUnspecified

var ExecClientConfig = runtime.ExecClientConfig

type ExecContainerRunner = runtime.ExecContainerRunner

type ExecRunnerSpec = runtime.ExecRunnerSpec

type GRPCClientOpener = runtime.GRPCClientOpener

type GRPCSession = runtime.GRPCSession

type HarnessError = runtime.HarnessError

const HostToolResultFailure = runtime.HostToolResultFailure

const HostToolResultSuccess = runtime.HostToolResultSuccess

type HostToolResultType = runtime.HostToolResultType

const HostToolResultUnspecified = runtime.HostToolResultUnspecified

type HostToolSpec = runtime.HostToolSpec

var IsSessionNotFound = runtime.IsSessionNotFound

var IsUnsupportedCapability = runtime.IsUnsupportedCapability

type MCPHTTPConfig = runtime.MCPHTTPConfig

type MCPResourceContent = runtime.MCPResourceContent

type MCPServerConfig = runtime.MCPServerConfig

type MCPStdioConfig = runtime.MCPStdioConfig

var MarshalHarnessOptions = runtime.MarshalHarnessOptions

var MaterializeHarnessEnv = runtime.MaterializeHarnessEnv

var MaterializeMCPServerConfig = runtime.MaterializeMCPServerConfig

var MaterializeProviderConfig = runtime.MaterializeProviderConfig

var NewClientConfig = runtime.NewClientConfig

var NewContainerOpener = runtime.NewContainerOpener

var NewContainerRunnerFunc = runtime.NewContainerRunnerFunc

var NewExecContainerOpener = runtime.NewExecContainerOpener

var NewExecContainerRunnerFunc = runtime.NewExecContainerRunnerFunc

var NewGRPCClientOpener = runtime.NewGRPCClientOpener

var NewHostSubprocessOpener = runtime.NewHostSubprocessOpener

var NewLocalSubprocessOpener = runtime.NewLocalSubprocessOpener

var NewLocalSubprocessOpenerWithOptions = runtime.NewLocalSubprocessOpenerWithOptions

var NewOpenerFromClientConfig = runtime.NewOpenerFromClientConfig

type Opener = runtime.Opener

type OpenerOptions = runtime.OpenerOptions

type PostToolUseHook = runtime.PostToolUseHook

type PostToolUseInput = runtime.PostToolUseInput

type PreToolUseHook = runtime.PreToolUseHook

type PreToolUseInput = runtime.PreToolUseInput

type PreToolUseOutput = runtime.PreToolUseOutput

type ProviderConfig = runtime.ProviderConfig

var SanitizeHostBaseEnv = runtime.SanitizeHostBaseEnv

type Session = runtime.Session

type SessionConfig = runtime.SessionConfig

type StderrStreams = runtime.StderrStreams

type TokenUsage = runtime.TokenUsage

type ToolFilter = runtime.ToolFilter

type ToolHandler = runtime.ToolHandler

type ToolInvocation = runtime.ToolInvocation

type ToolOutput = runtime.ToolOutput

type TurnSummary = runtime.TurnSummary
