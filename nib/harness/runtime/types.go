// Package runtime defines the pure Go host domain abstractions for AgentHarness sessions
// and implements the containerized hashicorp/go-plugin AutoMTLS gRPC bridge.
package runtime

import (
	"context"
	"fmt"
	"time"
)

// ToolHandler executes a host-managed tool invocation (sofa_*, go_tool, external_tool, sofa_read_mcp_resource).
type ToolHandler func(ctx context.Context, call ToolInvocation) (ToolOutput, error)

// FlushFunc requests a host-to-plugin pipeline drain barrier (FlushRequest -> FlushAck).
type FlushFunc func(ctx context.Context) error

// HostToolNamespace is the OpenSessionRequest.host_tool_namespace value used by plugins to
// namespace bridged host tools. Empty means the v2 SDK default ("nib_host").
type HostToolNamespace = string

// DefaultHostToolNamespace is the SDK default host tool namespace when the host leaves it empty.
const DefaultHostToolNamespace HostToolNamespace = "nib_host"

// ObservationChannel identifies which plugin channel observed a tool event.
type ObservationChannel int

const (
	ObservationChannelUnspecified ObservationChannel = iota
	ObservationChannelHook
	ObservationChannelStream
	ObservationChannelPermission
)

// PreToolUseHook gates and optionally rewrites or augments non-host tool calls before execution.
type PreToolUseHook func(ctx context.Context, input PreToolUseInput) (PreToolUseOutput, error)

// PreToolUseRewriteHook is invoked synchronously after PreToolUseHook admits a
// call with ModifiedArgumentsJSON and before the decision is sent to the plugin.
type PreToolUseRewriteHook func(ctx context.Context, input PreToolUseInput, modifiedArgumentsJSON []byte)

// PostToolUseHook observes non-host tool completion or failure for quota rollback and progress tracking.
type PostToolUseHook func(ctx context.Context, input PostToolUseInput) error

// PostToolUseOutput carries optional context appended by the host after a non-host tool completes.
type PostToolUseOutput struct {
	AdditionalContext string
}

// PostToolUseContextHook extends PostToolUseHook with trailing additional-context injection.
// When SessionConfig.PostToolUseContextHook is non-nil, it takes precedence over PostToolUseHook.
type PostToolUseContextHook func(ctx context.Context, input PostToolUseInput) (PostToolUseOutput, error)

// Session represents an open AgentHarness conversation session.
type Session interface {
	ID() string
	RunTurn(ctx context.Context, prompt string, onEvent func(Event)) (TurnSummary, error)
	Abort(ctx context.Context) error
	Resume(ctx context.Context) error
	ReadMCPResource(ctx context.Context, serverName, uri string) ([]MCPResourceContent, error)
	Close(ctx context.Context) error
}

// Flusher is implemented by sessions that support host-to-plugin pipeline drain barriers.
type Flusher interface {
	Flush(ctx context.Context) error
}

// Opener introspects harness capabilities and opens or resumes sessions.
type Opener interface {
	Capabilities(ctx context.Context) (Capabilities, error)
	Open(ctx context.Context, cfg SessionConfig) (Session, error)
}

// DenyFeedbackMode reports whether PreToolUse deny_reason reaches the active LLM turn inline.
type DenyFeedbackMode int

const (
	DenyFeedbackUnspecified DenyFeedbackMode = iota // Treated as Inline on the host for backward compatibility
	DenyFeedbackInline
	DenyFeedbackBlind
)

// EffectiveInline reports whether the harness delivers PreToolUse deny_reason inline in the active turn.
func (m DenyFeedbackMode) EffectiveInline() bool {
	return m != DenyFeedbackBlind
}

// ToolCategory classifies a non-host tool invocation at the PreToolUse boundary.
type ToolCategory int

const (
	ToolCategoryUnspecified ToolCategory = iota
	ToolCategoryRead
	ToolCategoryWrite
	ToolCategoryExec
	ToolCategoryMeta
)

// BuiltinToolSpec declares a plugin built-in tool and its TurnGate classification metadata.
type BuiltinToolSpec struct {
	Name               string
	Category           ToolCategory
	PathArgKeys        []string
	ExpectsStreamStart bool
}

// Capabilities describes the feature matrix reported by a harness plugin.
type Capabilities struct {
	HarnessName            string
	HarnessVersion         string
	ProtocolVersion        uint32
	SupportedProviderTypes []string
	SupportsSessionResume  bool
	SupportsMCPServers     bool
	SupportsMCPResources   bool
	SupportsSkills         bool
	// SupportsSessionFork reports native session fork capability. False means OpenSession must
	// reject a non-empty ForkFromSessionID instead of degrading to transcript replay.
	SupportsSessionFork bool
	DenyFeedbackMode    DenyFeedbackMode
	// SupportsPostToolContext reports whether PostToolUseAck.AdditionalContext can be appended
	// synchronously to the model-visible tool result.
	SupportsPostToolContext bool
	// BuiltinTools lists plugin built-in tools and their categories from v2 GetCapabilities.
	// It is nil for legacy v1 plugins.
	BuiltinTools []BuiltinToolSpec
}

// SessionConfig configures an OpenSession call with materialized credentials and host hooks.
type SessionConfig struct {
	SessionID       string
	ResumeSessionID string
	// ForkFromSessionID natively forks an existing session. It is mutually exclusive with
	// ResumeSessionID; Open rejects a config that sets both.
	ForkFromSessionID     string
	Model                 string
	Profile               string
	ReasoningEffort       string
	SystemPrompt          string
	WorkingDirectory      string
	SessionStoreDirectory string
	PermissionMode        string
	HostToolNamespace     HostToolNamespace
	ContextWindowTokens   int64
	AutoCompactTokenLimit int64
	Provider              *ProviderConfig
	HarnessEnv            map[string]string
	// LLMProxy, when non-nil, rewrites the provider and HarnessEnv so the plugin
	// talks only to the host UDS gateway with the ephemeral virtual token.
	LLMProxy               *LLMProxyEndpoint
	HarnessOptionsJSON     []byte
	HostTools              []HostToolSpec
	AvailableTools         ToolFilter
	ExcludedTools          ToolFilter
	SkillDirectories       []string
	Skills                 []string
	DisabledSkills         []string
	MCPServers             []MCPServerConfig
	PreToolUseHook         PreToolUseHook
	PreToolUseRewriteHook  PreToolUseRewriteHook
	PostToolUseHook        PostToolUseHook
	PostToolUseContextHook PostToolUseContextHook
	ToolHandlers           map[string]ToolHandler
}

// ProviderConfig carries orthogonal model provider settings and materialized auth secrets.
type ProviderConfig struct {
	Type        string
	BaseURL     string
	WireAPI     string
	Transport   string
	Headers     map[string]string
	ModelID     string
	WireModel   string
	APIKey      string
	BearerToken string
}

// HostToolSpec declares a host-managed tool schema passed to the plugin.
type HostToolSpec struct {
	Name                 string
	Description          string
	ParametersJSONSchema []byte
	// RequiresNonHostDrain marks terminal/archive/pause/decision host tools that must drain
	// in-flight non-host tools before execution.
	RequiresNonHostDrain bool
}

// ToolFilter distinguishes an unconfigured filter (Configured=false) from an explicit empty list.
type ToolFilter struct {
	Configured bool
	Names      []string
}

// MCPServerConfig carries a credential-materialized MCP server definition.
type MCPServerConfig struct {
	Name    string
	Tools   []string
	Timeout time.Duration
	HTTP    *MCPHTTPConfig
	Stdio   *MCPStdioConfig
}

// MCPHTTPConfig configures an HTTP MCP server transport.
type MCPHTTPConfig struct {
	URL     string
	Headers map[string]string
}

// MCPStdioConfig configures a stdio MCP server transport.
type MCPStdioConfig struct {
	Command          string
	Args             []string
	Env              map[string]string
	WorkingDirectory string
}

// ToolInvocation carries a host tool call request from the plugin.
type ToolInvocation struct {
	ToolCallID    string
	ToolName      string
	ArgumentsJSON []byte
}

// HostToolResultType classifies host tool execution outcomes returned to the plugin.
type HostToolResultType int

const (
	HostToolResultUnspecified HostToolResultType = iota
	HostToolResultSuccess
	HostToolResultFailure
)

// ToolOutput carries the host tool handler response back to the plugin.
type ToolOutput struct {
	ResultType       HostToolResultType
	TextResultForLLM string
	HandlerError     string
}

// PreToolUseInput carries a non-host tool pre-execution hook request.
type PreToolUseInput struct {
	HookCallID     string
	ToolCallID     string
	ToolName       string
	ArgumentsJSON  []byte
	Category       ToolCategory
	CommandPreview string
	Channel        ObservationChannel
	SubagentID     string
}

// PreToolUseOutput carries the host gate decision for a non-host tool call.
type PreToolUseOutput struct {
	Allow                 bool
	DenyReason            string
	ModifiedArgumentsJSON []byte
	AdditionalContext     string
}

// PostToolUseInput carries a non-host tool completion/failure notification.
type PostToolUseInput struct {
	HookCallID     string
	ToolCallID     string
	ToolName       string
	Succeeded      bool
	ErrorMessage   string
	CommandPreview string
	ExitCode       int32
	HasExitCode    bool
	Channel        ObservationChannel
	SubagentID     string
	ArgumentsJSON  []byte
}

// EventKind identifies streaming session event types emitted during RunTurn.
type EventKind int

const (
	EventUnspecified EventKind = iota
	EventAssistantMessageDelta
	EventAssistantMessage
	EventAssistantReasoningDelta
	EventAssistantReasoning
	EventAssistantUsage
	EventAssistantToolCallDelta
	EventToolExecutionStart
	EventToolExecutionProgress
	EventToolShellOutput
	EventToolExecutionComplete
	EventSubagentStarted
	EventSubagentCompleted
	EventSubagentFailed
	EventSessionWarning
	EventSessionIdle
	EventGatekeeperStart
	EventGatekeeperFailure
	EventGatekeeperResult
	EventHumanInterjection
	EventBoardMessage
	EventContextPressure
	EventCompactionCompleted
	EventModelStepStarted
)

// TokenUsage reports model token accounting metrics.
type TokenUsage struct {
	Model            string `json:"model,omitempty"`
	APICallID        string `json:"api_call_id,omitempty"`
	InputTokens      int64  `json:"input_tokens,omitempty"`
	OutputTokens     int64  `json:"output_tokens,omitempty"`
	ReasoningTokens  int64  `json:"reasoning_tokens,omitempty"`
	CacheReadTokens  int64  `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64  `json:"cache_write_tokens,omitempty"`
}

// ContextPressure reports normalized single-request context window pressure from a harness plugin.
type ContextPressure struct {
	Known                     bool    `json:"known"`
	CurrentContextTokens      int64   `json:"current_context_tokens"`
	ReportedWindowTokens      int64   `json:"reported_window_tokens"`
	EffectiveAutoCompactLimit int64   `json:"effective_auto_compact_limit"`
	FillRatio                 float64 `json:"fill_ratio"`
}

// Event represents a single streaming event from a RunTurn execution.
type Event struct {
	EventID           string
	TimestampUnixNano int64
	Kind              EventKind
	MessageID         string
	ToolCallID        string
	ToolName          string
	SubagentName      string
	Text              string
	ArgumentsJSON     []byte
	ResultJSON        []byte
	ErrorMessage      string
	Usage             *TokenUsage
	RawSDKEventJSON   []byte
	ContextPressure   *ContextPressure

	// Host-only session attribution. These fields never cross the gRPC harness plugin boundary:
	// events are converted host-side and forwarded to the daemon log pipeline. Zero values keep
	// legacy, unattributed event behavior intact.
	SessionRole string
	Round       int
	SessionID   string
	Model       string
}

// TurnSummary captures the final response metadata of a completed RunTurn.
type TurnSummary struct {
	TurnID             string
	AssistantMessageID string
	FinalContent       string
}

// MCPResourceContent represents one content item returned by ReadMCPResource.
type MCPResourceContent struct {
	URI      string
	MIMEType string
	Text     string
	Blob     []byte
	Meta     map[string]string
}

// ErrorCategory classifies plugin and model errors for RetryPolicy decisions.
type ErrorCategory int

const (
	ErrorCategoryUnspecified ErrorCategory = iota
	ErrorCategoryTransient
	ErrorCategoryRateLimit
	ErrorCategoryAuthentication
	ErrorCategoryAuthorization
	ErrorCategoryQuota
	ErrorCategoryContextLimit
	ErrorCategorySessionNotFound
	ErrorCategoryUnsupportedCapability
	ErrorCategoryInternal
)

// HarnessError represents a structured business or model error returned by a harness plugin.
type HarnessError struct {
	Category       ErrorCategory
	HTTPStatusCode int32
	Message        string
}

// Error implements the standard error interface.
func (e *HarnessError) Error() string {
	if e == nil {
		return ""
	}
	if e.HTTPStatusCode > 0 {
		return fmt.Sprintf("harness error (category=%d status=%d): %s", e.Category, e.HTTPStatusCode, e.Message)
	}
	return fmt.Sprintf("harness error (category=%d): %s", e.Category, e.Message)
}

// ProviderInput is the pure Go provider configuration accepted by
// MaterializeProviderConfig. HCL/cty decoding happens in internal/harness.
type ProviderInput struct {
	Type           string
	Endpoint       string
	WireAPI        *string
	Transport      *string
	Headers        map[string]string
	APIKey         *string
	APIKeyRef      *string
	BearerToken    *string
	BearerTokenRef *string
}
