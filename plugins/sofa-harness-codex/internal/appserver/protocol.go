// Package appserver implements the subset of the codex app-server JSON-RPC
// protocol that the sofa harness needs: initialize, thread lifecycle, turns,
// streaming notifications, and server-initiated approval requests.
package appserver

import "encoding/json"

// RPCError is a JSON-RPC error object returned by the app server.
type RPCError struct {
	Code    int64           `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// Notification is one server notification with its undecoded payload.
type Notification struct {
	Method string
	Params json.RawMessage
}

// envelope is the union of request, response, and notification frames.
type envelope struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *RPCError       `json:"error,omitempty"`
}

// ClientInfo identifies the app-server client during initialize.
type ClientInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

// InitializeParams is the initialize request payload.
type InitializeParams struct {
	ClientInfo   ClientInfo              `json:"clientInfo"`
	Capabilities *InitializeCapabilities `json:"capabilities,omitempty"`
}

// InitializeCapabilities declares optional client capabilities.
type InitializeCapabilities struct {
	ExperimentalAPI bool `json:"experimentalApi"`
}

// TextUserInput is a single text input item for turn/start.
type TextUserInput struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// SandboxPolicy mirrors codex's tagged SandboxPolicy union.
type SandboxPolicy struct {
	Type                string   `json:"type"`
	NetworkAccess       *bool    `json:"networkAccess,omitempty"`
	WritableRoots       []string `json:"writableRoots,omitempty"`
	ExcludeSlashTmp     *bool    `json:"excludeSlashTmp,omitempty"`
	ExcludeTmpdirEnvVar *bool    `json:"excludeTmpdirEnvVar,omitempty"`
}

// DangerFullAccess disables codex's own OS sandbox; the container is the sandbox.
func DangerFullAccess() *SandboxPolicy { return &SandboxPolicy{Type: "dangerFullAccess"} }

// ReadOnlySandbox lets codex read but never write.
func ReadOnlySandbox() *SandboxPolicy { return &SandboxPolicy{Type: "readOnly"} }

// WorkspaceWriteSandbox confines writes to the given roots.
func WorkspaceWriteSandbox(roots []string) *SandboxPolicy {
	return &SandboxPolicy{Type: "workspaceWrite", WritableRoots: roots}
}

// ThreadStartParams is the thread/start request payload.
type ThreadStartParams struct {
	Model                 string         `json:"model,omitempty"`
	ModelProvider         string         `json:"modelProvider,omitempty"`
	Cwd                   string         `json:"cwd,omitempty"`
	BaseInstructions      string         `json:"baseInstructions,omitempty"`
	DeveloperInstructions string         `json:"developerInstructions,omitempty"`
	ApprovalPolicy        string         `json:"approvalPolicy,omitempty"`
	Sandbox               string         `json:"sandbox,omitempty"`
	Ephemeral             *bool          `json:"ephemeral,omitempty"`
	Config                map[string]any `json:"config,omitempty"`
}

// ThreadResumeParams is the thread/resume request payload.
type ThreadResumeParams struct {
	ThreadID       string         `json:"threadId"`
	Model          string         `json:"model,omitempty"`
	ModelProvider  string         `json:"modelProvider,omitempty"`
	Cwd            string         `json:"cwd,omitempty"`
	ApprovalPolicy string         `json:"approvalPolicy,omitempty"`
	Sandbox        string         `json:"sandbox,omitempty"`
	Config         map[string]any `json:"config,omitempty"`
}

// ThreadForkParams is the thread/fork request payload. The fork source is the
// thread id; the response shape matches thread/start and thread/resume.
type ThreadForkParams struct {
	ThreadID              string         `json:"threadId"`
	Model                 string         `json:"model,omitempty"`
	ModelProvider         string         `json:"modelProvider,omitempty"`
	Cwd                   string         `json:"cwd,omitempty"`
	ApprovalPolicy        string         `json:"approvalPolicy,omitempty"`
	Sandbox               string         `json:"sandbox,omitempty"`
	DeveloperInstructions string         `json:"developerInstructions,omitempty"`
	Config                map[string]any `json:"config,omitempty"`
}

// TurnStartParams is the turn/start request payload.
type TurnStartParams struct {
	ThreadID       string          `json:"threadId"`
	Input          []TextUserInput `json:"input"`
	Model          string          `json:"model,omitempty"`
	Effort         string          `json:"effort,omitempty"`
	ApprovalPolicy string          `json:"approvalPolicy,omitempty"`
	SandboxPolicy  *SandboxPolicy  `json:"sandboxPolicy,omitempty"`
	Cwd            string          `json:"cwd,omitempty"`
}

// TurnInterruptParams is the turn/interrupt request payload.
type TurnInterruptParams struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId,omitempty"`
}

// ThreadRef is the thread object returned by thread/start and thread/resume.
type ThreadRef struct {
	ID string `json:"id"`
}

// ThreadStartResult is the thread/start and thread/resume response.
type ThreadStartResult struct {
	Thread         ThreadRef `json:"thread"`
	Model          string    `json:"model"`
	ModelProvider  string    `json:"modelProvider"`
	Cwd            string    `json:"cwd"`
	ApprovalPolicy any       `json:"approvalPolicy"`
}

// TurnRef is the turn object returned by turn/start.
type TurnRef struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// TurnStartResult is the turn/start response.
type TurnStartResult struct {
	Turn TurnRef `json:"turn"`
}

// TurnError is the error object carried by turn/completed and error notifications.
type TurnError struct {
	Message          string          `json:"message"`
	CodexErrorInfo   json.RawMessage `json:"codexErrorInfo,omitempty"`
	AdditionalDetail string          `json:"additionalDetails,omitempty"`
}

// Turn is the turn snapshot carried by turn/completed.
type Turn struct {
	ID         string     `json:"id"`
	Status     string     `json:"status"`
	Error      *TurnError `json:"error,omitempty"`
	DurationMs *int64     `json:"durationMs,omitempty"`
}

// ThreadItem is the subset of codex thread items the harness consumes.
type ThreadItem struct {
	ID               string          `json:"id"`
	Type             string          `json:"type"`
	Text             string          `json:"text,omitempty"`
	Command          json.RawMessage `json:"command,omitempty"`
	Cwd              string          `json:"cwd,omitempty"`
	Changes          json.RawMessage `json:"changes,omitempty"`
	Server           string          `json:"server,omitempty"`
	Tool             string          `json:"tool,omitempty"`
	Status           string          `json:"status,omitempty"`
	Arguments        json.RawMessage `json:"arguments,omitempty"`
	Output           json.RawMessage `json:"output,omitempty"`
	ExitCode         *int            `json:"exitCode,omitempty"`
	AggregatedOutput *string         `json:"aggregatedOutput,omitempty"`
	ErrMsg           string          `json:"errMsg,omitempty"`
	Error            json.RawMessage `json:"error,omitempty"`
	Query            string          `json:"query,omitempty"`
}

// ToolOutputDelta is the item/{commandExecution,fileChange}/outputDelta
// notification payload. Codex has used both delta and chunk field names while
// the app-server protocol evolved, so the struct accepts either and callers use
// TextDelta to pick the first non-empty value.
type ToolOutputDelta struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	ItemID   string `json:"itemId"`
	Delta    string `json:"delta,omitempty"`
	Chunk    string `json:"chunk,omitempty"`
	Text     string `json:"text,omitempty"`
	Output   string `json:"output,omitempty"`
}

// TextDelta returns the first non-empty output fragment in the payload.
func (d ToolOutputDelta) TextDelta() string {
	for _, text := range []string{d.Delta, d.Chunk, d.Text, d.Output} {
		if text != "" {
			return text
		}
	}
	return ""
}

// AgentMessageDelta is the item/agentMessage/delta notification payload.
type AgentMessageDelta struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	ItemID   string `json:"itemId"`
	Delta    string `json:"delta"`
}

// ReasoningTextDelta is the item/reasoning/textDelta notification payload.
type ReasoningTextDelta struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	ItemID   string `json:"itemId"`
	Delta    string `json:"delta"`
}

// ItemNotification is the item/started and item/completed notification payload.
type ItemNotification struct {
	ThreadID string     `json:"threadId"`
	TurnID   string     `json:"turnId"`
	Item     ThreadItem `json:"item"`
}

// TurnCompleted is the turn/completed notification payload.
type TurnCompleted struct {
	ThreadID string `json:"threadId"`
	Turn     Turn   `json:"turn"`
}

// ErrorNotification is the error notification payload.
type ErrorNotification struct {
	ThreadID  string     `json:"threadId"`
	TurnID    string     `json:"turnId"`
	Error     *TurnError `json:"error"`
	WillRetry bool       `json:"willRetry"`
}

// TokenUsageNotification is the thread/tokenUsage/updated payload subset.
type TokenUsageNotification struct {
	ThreadID   string `json:"threadId"`
	TurnID     string `json:"turnId"`
	TokenUsage struct {
		LastTokenUsage struct {
			InputTokens           int64 `json:"inputTokens"`
			OutputTokens          int64 `json:"outputTokens"`
			ReasoningOutputTokens int64 `json:"reasoningOutputTokens"`
			CachedInputTokens     int64 `json:"cachedInputTokens"`
			TotalTokens           int64 `json:"totalTokens"`
		} `json:"last_token_usage"`
		ModelContextWindow *int64 `json:"model_context_window"`
	} `json:"tokenUsage"`
}
