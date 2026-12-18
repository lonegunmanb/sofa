package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
)

// SidecarEventsTopic is the dedicated Dapr PubSub topic of the read-only sidecar conversation.
// Sidecar traffic must never share the node log topic: it is delta-granular, lossy by design,
// and never archived to the BlobStore.
const SidecarEventsTopic = "sofa.node.sidecar"

// Sidecar event kinds published to SidecarEventsTopic.
const (
	SidecarEventTurnStarted    = "sidecar.turn_started"
	SidecarEventDelta          = "sidecar.delta"
	SidecarEventReasoningDelta = "sidecar.reasoning_delta"
	SidecarEventToolStart      = "sidecar.tool_start"
	SidecarEventToolComplete   = "sidecar.tool_complete"
	SidecarEventTurnCompleted  = "sidecar.turn_completed"
	SidecarEventTurnFailed     = "sidecar.turn_failed"
	SidecarEventSessionClosed  = "sidecar.session_closed"
)

// SidecarTurnRecord statuses.
const (
	SidecarTurnRunning   = "running"
	SidecarTurnCompleted = "completed"
	SidecarTurnFailed    = "failed"
)

// Sidecar business error codes carried in response envelopes.
const (
	SidecarErrorInvalidArgument = "INVALID_ARGUMENT"
	SidecarErrorNodeNotRunning  = "NODE_NOT_RUNNING"
	SidecarErrorSessionNotFound = "SESSION_NOT_FOUND"
	SidecarErrorUnsupported     = "UNSUPPORTED_CAPABILITY"
	SidecarErrorBusy            = "SIDECAR_BUSY"
	SidecarErrorInternal        = "INTERNAL"
)

// Default lifecycle budgets of a sidecar session.
const (
	DefaultSidecarTurnTimeout      = 10 * time.Minute
	DefaultSidecarIdleTimeout      = 10 * time.Minute
	DefaultSidecarLifecycleTimeout = 30 * time.Second
	DefaultSidecarStreamHoldback   = 8192
)

var (
	ErrSidecarBusy            = errors.New("worker daemon: sidecar session is busy")
	ErrSidecarNodeNotRunning  = errors.New("worker daemon: node is not running")
	ErrSidecarInvalidArgument = errors.New("worker daemon: invalid sidecar request")
)

// SidecarEvent is one delta-granular event of the read-only sidecar conversation.
type SidecarEvent struct {
	RunID            string    `json:"run_id"`
	NodeAddr         string    `json:"node_addr"`
	Epoch            int64     `json:"epoch"`
	SidecarSessionID string    `json:"sidecar_session_id,omitempty"`
	SourceRole       string    `json:"source_role,omitempty"`
	SourceSessionID  string    `json:"source_session_id,omitempty"`
	TurnID           string    `json:"turn_id,omitempty"`
	Kind             string    `json:"kind"`
	Text             string    `json:"text,omitempty"`
	ToolCallID       string    `json:"tool_call_id,omitempty"`
	ToolName         string    `json:"tool_name,omitempty"`
	Error            string    `json:"error,omitempty"`
	Timestamp        time.Time `json:"timestamp"`
}

// SidecarTurnRecord is the completed (or in-flight) record of one sidecar turn.
type SidecarTurnRecord struct {
	TurnID           string     `json:"turn_id"`
	SidecarSessionID string     `json:"sidecar_session_id,omitempty"`
	SourceRole       string     `json:"source_role,omitempty"`
	SourceSessionID  string     `json:"source_session_id,omitempty"`
	Question         string     `json:"question,omitempty"`
	Answer           string     `json:"answer,omitempty"`
	Status           string     `json:"status"`
	Error            string     `json:"error,omitempty"`
	StartedAt        time.Time  `json:"started_at"`
	CompletedAt      *time.Time `json:"completed_at,omitempty"`
}

// SidecarAskRequest is the payload of the "sidecar_ask" Dapr Service Invocation.
type SidecarAskRequest struct {
	RunID       string `json:"run_id"`
	NodeAddr    string `json:"node_addr"`
	Epoch       int64  `json:"epoch"`
	Question    string `json:"question"`
	LLMQuestion string `json:"llm_question,omitempty"`
	SessionRole string `json:"session_role,omitempty"`
	Reset       bool   `json:"reset,omitempty"`
}

// SidecarAskResponse acknowledges one accepted sidecar turn.
type SidecarAskResponse struct {
	TurnID           string `json:"turn_id,omitempty"`
	SidecarSessionID string `json:"sidecar_session_id,omitempty"`
	SourceRole       string `json:"source_role,omitempty"`
	SourceSessionID  string `json:"source_session_id,omitempty"`
	ErrorCode        string `json:"error_code,omitempty"`
	Error            string `json:"error,omitempty"`
}

// SidecarSessionStatus describes one forkable live harness session of the node.
type SidecarSessionStatus struct {
	SessionID           string `json:"session_id"`
	Role                string `json:"role"`
	SupportsSessionFork bool   `json:"supports_session_fork"`
	Active              bool   `json:"active"`
}

// SidecarGetRequest is the payload of the "sidecar_get" Dapr Service Invocation.
type SidecarGetRequest struct {
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr"`
	Epoch    int64  `json:"epoch"`
}

// SidecarGetResponse is the read-only projection of one node's sidecar state.
type SidecarGetResponse struct {
	Running    bool                   `json:"running"`
	Supported  bool                   `json:"supported"`
	SessionID  string                 `json:"session_id,omitempty"`
	ActiveRole string                 `json:"active_role,omitempty"`
	Roles      []SidecarSessionStatus `json:"roles"`
	Turns      []SidecarTurnRecord    `json:"turns,omitempty"`
	ErrorCode  string                 `json:"error_code,omitempty"`
	Error      string                 `json:"error,omitempty"`
}

// SidecarResetRequest is the payload of the "sidecar_reset" Dapr Service Invocation.
type SidecarResetRequest struct {
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr"`
	Epoch    int64  `json:"epoch"`
}

// SidecarResetResponse reports whether a live sidecar session was torn down.
type SidecarResetResponse struct {
	Closed    bool   `json:"closed"`
	ErrorCode string `json:"error_code,omitempty"`
	Error     string `json:"error,omitempty"`
}

// Sidecar service invocation method names served by the worker daemon.
const (
	SidecarAskMethod   = "sidecar_ask"
	SidecarGetMethod   = "sidecar_get"
	SidecarResetMethod = "sidecar_reset"
)

// SidecarRPCError is a sidecar business rejection returned inside the response envelope.
type SidecarRPCError struct {
	Code    string
	Message string
}

func (e *SidecarRPCError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return fmt.Sprintf("worker daemon: sidecar request rejected: %s", e.Code)
	}
	return fmt.Sprintf("worker daemon: sidecar request rejected: %s: %s", e.Code, e.Message)
}

type sidecarBusinessError struct {
	code string
	err  error
}

func (e *sidecarBusinessError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *sidecarBusinessError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// NewSidecarBusinessError attaches one structured business code to a sentinel error.
func NewSidecarBusinessError(code string, err error, formatAndArgs ...any) error {
	if err == nil {
		err = errors.New(code)
	}
	if len(formatAndArgs) > 0 {
		if format, ok := formatAndArgs[0].(string); ok && format != "" {
			err = fmt.Errorf("%w: "+format, append([]any{err}, formatAndArgs[1:]...)...)
		}
	}
	return &sidecarBusinessError{code: code, err: err}
}

// SidecarErrorCode reports the structured business code of err, if it carries one.
func SidecarErrorCode(err error) (string, bool) {
	var biz *sidecarBusinessError
	if errors.As(err, &biz) && biz.code != "" {
		return biz.code, true
	}
	return "", false
}

// InvokeSidecarAsk asks the worker daemon that owns the node for one new sidecar turn.
func InvokeSidecarAsk(ctx context.Context, c daprclient.Client, appID string, req SidecarAskRequest) (SidecarAskResponse, error) {
	var resp SidecarAskResponse
	if err := invokeSidecarRPC(ctx, c, appID, SidecarAskMethod, req, &resp); err != nil {
		return SidecarAskResponse{}, err
	}
	if resp.ErrorCode != "" {
		return resp, &SidecarRPCError{Code: resp.ErrorCode, Message: resp.Error}
	}
	return resp, nil
}

// InvokeSidecarGet reads the sidecar projection of one node execution.
func InvokeSidecarGet(ctx context.Context, c daprclient.Client, appID string, req SidecarGetRequest) (SidecarGetResponse, error) {
	var resp SidecarGetResponse
	if err := invokeSidecarRPC(ctx, c, appID, SidecarGetMethod, req, &resp); err != nil {
		return SidecarGetResponse{}, err
	}
	if resp.ErrorCode != "" {
		return resp, &SidecarRPCError{Code: resp.ErrorCode, Message: resp.Error}
	}
	return resp, nil
}

// InvokeSidecarReset tears the node's live sidecar session down.
func InvokeSidecarReset(ctx context.Context, c daprclient.Client, appID string, req SidecarResetRequest) (SidecarResetResponse, error) {
	var resp SidecarResetResponse
	if err := invokeSidecarRPC(ctx, c, appID, SidecarResetMethod, req, &resp); err != nil {
		return SidecarResetResponse{}, err
	}
	if resp.ErrorCode != "" {
		return resp, &SidecarRPCError{Code: resp.ErrorCode, Message: resp.Error}
	}
	return resp, nil
}

func invokeSidecarRPC(ctx context.Context, c daprclient.Client, appID, method string, req, out any) error {
	if c == nil {
		return errors.New("worker daemon: dapr client is not configured")
	}
	if strings.TrimSpace(appID) == "" {
		return errors.New("worker daemon: sidecar invocation requires a target app id")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("worker daemon: encode %s request: %w", method, err)
	}
	data, err := c.InvokeMethodWithContent(ctx, appID, method, "POST", &daprclient.DataContent{
		Data:        payload,
		ContentType: "application/json",
	})
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("worker daemon: decode %s response: %w", method, err)
	}
	return nil
}
