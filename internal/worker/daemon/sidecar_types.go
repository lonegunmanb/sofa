package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// SidecarEventsTopic is the dedicated Dapr PubSub topic of the read-only sidecar conversation.
// Sidecar traffic must never share the node log topic (EventsTopic): it is delta-granular, lossy
// by design, and never archived to the BlobStore.
const SidecarEventsTopic = "sofa.node.sidecar"

// Sidecar event kinds published to SidecarEventsTopic.
const (
	SidecarEventTurnStarted    = "sidecar.turn_started"
	SidecarEventDelta          = "sidecar.delta"
	SidecarEventReasoningDelta = "sidecar.reasoning_delta"
	SidecarEventToolStart      = "sidecar.tool_start"
	SidecarEventToolComplete   = "sidecar.tool_complete"
	// SidecarEventTurnCompleted carries the whole scrubbed answer in Text so a subscriber that
	// dropped delta frames can still render the final message.
	SidecarEventTurnCompleted = "sidecar.turn_completed"
	SidecarEventTurnFailed    = "sidecar.turn_failed"
	SidecarEventSessionClosed = "sidecar.session_closed"
)

// SidecarTurnRecord statuses.
const (
	SidecarTurnRunning   = "running"
	SidecarTurnCompleted = "completed"
	SidecarTurnFailed    = "failed"
)

// Sidecar business error codes. They travel inside the response envelope (ErrorCode) instead of a
// Dapr transport error so the control plane can map them onto 400/404/409/422.
const (
	SidecarErrorInvalidArgument = "INVALID_ARGUMENT"
	SidecarErrorNodeNotRunning  = "NODE_NOT_RUNNING"
	SidecarErrorSessionNotFound = "SESSION_NOT_FOUND"
	SidecarErrorUnsupported     = "UNSUPPORTED_CAPABILITY"
	SidecarErrorBusy            = "SIDECAR_BUSY"
	// SidecarErrorInternal is the fallback code of an unclassified failure, so the control plane
	// always receives a typed envelope instead of a bare transport error.
	SidecarErrorInternal = "INTERNAL"
)

// Default lifecycle budgets of a sidecar session.
const (
	// DefaultSidecarTurnTimeout bounds one sidecar turn.
	DefaultSidecarTurnTimeout = 10 * time.Minute
	// DefaultSidecarIdleTimeout closes a sidecar session that stayed idle this long.
	DefaultSidecarIdleTimeout = 10 * time.Minute
	// DefaultSidecarLifecycleTimeout bounds one preemption or cleanup handshake.
	DefaultSidecarLifecycleTimeout = 30 * time.Second
	// DefaultSidecarStreamHoldback caps the streaming redaction hold-back window.
	DefaultSidecarStreamHoldback = 8192
	// sidecarPublishTimeout bounds one sidecar PubSub publish.
	sidecarPublishTimeout = 2 * time.Second
)

var (
	// ErrSidecarBusy reports that the node already runs a sidecar turn for the requested role.
	ErrSidecarBusy = errors.New("worker daemon: sidecar session is busy")
	// ErrSidecarNodeNotRunning reports that no live node execution matches the request identity.
	ErrSidecarNodeNotRunning = errors.New("worker daemon: node is not running")
	// ErrSidecarSessionNotFound reports that no live harness session backs the requested role.
	ErrSidecarSessionNotFound = errors.New("worker daemon: no live harness session for the requested role")
	// ErrSidecarUnsupported reports that the harness cannot serve a native session fork.
	ErrSidecarUnsupported = errors.New("worker daemon: harness does not support native session fork")
	// ErrSidecarInvalidArgument reports a malformed sidecar request.
	ErrSidecarInvalidArgument = errors.New("worker daemon: invalid sidecar request")
)

// SidecarEvent is one delta-granular event of the read-only sidecar conversation.
type SidecarEvent struct {
	RunID            string `json:"run_id"`
	NodeAddr         string `json:"node_addr"`
	Epoch            int64  `json:"epoch"`
	SidecarSessionID string `json:"sidecar_session_id,omitempty"`
	SourceRole       string `json:"source_role,omitempty"`
	SourceSessionID  string `json:"source_session_id,omitempty"`
	// TurnID is the manager-minted "sturn-" id shared by the ask response, the turn record and
	// every event of the same turn.
	TurnID     string    `json:"turn_id,omitempty"`
	Kind       string    `json:"kind"`
	Text       string    `json:"text,omitempty"`
	ToolCallID string    `json:"tool_call_id,omitempty"`
	ToolName   string    `json:"tool_name,omitempty"`
	Error      string    `json:"error,omitempty"`
	Timestamp  time.Time `json:"timestamp"`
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
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr"`
	Epoch    int64  `json:"epoch"`
	// Question is the operator's original question. It is scrubbed before it reaches the turn
	// record and never drives the model directly.
	Question string `json:"question"`
	// LLMQuestion overrides the prompt handed to the forked session when it is non-empty, so the
	// MCP layer can fence the model without changing what the operator typed.
	LLMQuestion string `json:"llm_question,omitempty"`
	// SessionRole pins the source role ("work" or "qc"). Empty resolves to the active role.
	SessionRole string `json:"session_role,omitempty"`
	// Reset preempts a live sidecar session instead of reusing it.
	Reset bool `json:"reset,omitempty"`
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
	// Active reports whether the live sidecar session forked from this record.
	Active bool `json:"active"`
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

// sidecarBusinessError attaches one structured business code to a sentinel error.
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

func newSidecarError(code string, err error, formatAndArgs ...any) error {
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

// closedSidecarOpener is the fail-closed default when the host injects no sidecar opener.
type closedSidecarOpener struct{}

// Open always reports that no sidecar session can be opened.
func (closedSidecarOpener) Open(context.Context, LiveSessionRecord) (SidecarSession, error) {
	return nil, newSidecarError(SidecarErrorUnsupported, ErrSidecarUnsupported)
}
