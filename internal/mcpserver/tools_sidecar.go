package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lonegunmanb/sofa/internal/session"
)

// Tool names of the three read-only sidecar tools. They are default-on: a read-only fork can never
// mutate main-line node state, so no SOFA_MCP_ALLOW_* fuse gates them.
const (
	ToolSidecarAsk   = "sofa_sidecar_ask"
	ToolSidecarGet   = "sofa_sidecar_get"
	ToolSidecarReset = "sofa_sidecar_reset"
)

// CodeSidecarRejected is the JSON-RPC application error code of a structured sidecar rejection. The
// frozen sidecar code travels in the error `data.code` (and repeats in the message), so a client
// branches on the same string the REST surface returns.
const CodeSidecarRejected int64 = -32026

// Sidecar wait loop budgets of sofa_sidecar_ask.
const (
	// defaultSidecarTimeoutSeconds is the wait budget a caller gets when it omits timeout_seconds.
	defaultSidecarTimeoutSeconds = 120
	// maxSidecarTimeoutSeconds caps the wait budget so a tool call can never hold a session open
	// indefinitely.
	maxSidecarTimeoutSeconds = 300
	// sidecarPollInterval is the projection poll interval. It is short enough to feel synchronous
	// and cheap enough that a 10-minute worker turn does not flood the control plane.
	sidecarPollInterval = 250 * time.Millisecond
)

// Sidecar turn statuses mirrored from the worker projection. Only the terminal values end the wait.
const (
	sidecarTurnCompleted = "completed"
	sidecarTurnFailed    = "failed"
)

// registerSidecarTools installs the three default-on sidecar tools.
func registerSidecarTools(server *mcp.Server, h *Handler) {
	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolSidecarAsk,
		Title: "Ask the node sidecar",
		Description: "Ask a read-only sidecar fork of a running worker node a question and wait for the answer. " +
			"The fork never mutates main-line node state. An MCP-authored question is fenced before it reaches " +
			"the model while the stored question stays verbatim.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Ask the node sidecar",
			ReadOnlyHint:    true,
			DestructiveHint: annotationBool(false),
			IdempotentHint:  false,
		},
	}, h.sidecarAskTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolSidecarGet,
		Title: "Get node sidecar state",
		Description: "Read the live sidecar capability and in-memory turn history of one node. " +
			"`turns[].question` is always the raw question, never the fenced prompt.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Get node sidecar state",
			ReadOnlyHint:    true,
			DestructiveHint: annotationBool(false),
			IdempotentHint:  true,
		},
	}, h.sidecarGetTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolSidecarReset,
		Title: "Reset node sidecar",
		Description: "Close and reclaim the live sidecar session of one node. It is idempotent: a node " +
			"without a live sidecar answers `closed: false`.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Reset node sidecar",
			ReadOnlyHint:    false,
			DestructiveHint: annotationBool(false),
			IdempotentHint:  true,
		},
	}, h.sidecarResetTool)
}

// sidecarAskIn is the sofa_sidecar_ask input schema.
type sidecarAskIn struct {
	RunID          string `json:"run_id" jsonschema:"run id"`
	NodeID         string `json:"node_id" jsonschema:"node address, for example build or worker.alpha"`
	Question       string `json:"question" jsonschema:"question for the read-only sidecar fork"`
	SessionRole    string `json:"session_role,omitempty" jsonschema:"source role to fork from: work or qc; defaults to the active role"`
	Reset          bool   `json:"reset,omitempty" jsonschema:"preempt a live sidecar session instead of reusing it"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" jsonschema:"wait budget in seconds; defaults to 120, capped at 300"`
}

// sidecarGetIn is the sofa_sidecar_get input schema.
type sidecarGetIn struct {
	RunID  string `json:"run_id" jsonschema:"run id"`
	NodeID string `json:"node_id" jsonschema:"node address, for example build or worker.alpha"`
}

// sidecarResetIn is the sofa_sidecar_reset input schema.
type sidecarResetIn struct {
	RunID  string `json:"run_id" jsonschema:"run id"`
	NodeID string `json:"node_id" jsonschema:"node address, for example build or worker.alpha"`
}

// sidecarAskOut is the answer of one sidecar turn. Question is always the raw operator text; the
// fenced prompt never leaves the worker boundary.
type sidecarAskOut struct {
	TurnID           string `json:"turn_id"`
	SidecarSessionID string `json:"sidecar_session_id,omitempty"`
	SourceRole       string `json:"source_role,omitempty"`
	SourceSessionID  string `json:"source_session_id,omitempty"`
	Question         string `json:"question"`
	Answer           string `json:"answer,omitempty"`
	Status           string `json:"status"`
	Error            string `json:"error,omitempty"`
}

// sidecarResetOut is the sofa_sidecar_reset answer.
type sidecarResetOut struct {
	RunID  string `json:"run_id,omitempty"`
	NodeID string `json:"node_id,omitempty"`
	Closed bool   `json:"closed"`
}

func (h *Handler) sidecarAskTool(ctx context.Context, request *mcp.CallToolRequest, in sidecarAskIn) (*mcp.CallToolResult, sidecarAskOut, error) {
	var zero sidecarAskOut
	runID, err := requiredID(in.RunID, "run_id")
	if err != nil {
		return nil, zero, err
	}
	nodeID, err := requiredID(in.NodeID, "node_id")
	if err != nil {
		return nil, zero, err
	}
	question := strings.TrimSpace(in.Question)
	if question == "" {
		return nil, zero, invalidParams("question is required")
	}
	role, err := normalizeSidecarRole(in.SessionRole)
	if err != nil {
		return nil, zero, err
	}
	timeout, err := clampSidecarTimeout(in.TimeoutSeconds)
	if err != nil {
		return nil, zero, err
	}

	// Storage and prompt are separated on purpose: the port persists the raw question and hands the
	// fenced prompt to RunTurn.
	identity := callerIdentity(request)
	accepted, err := h.svc.MCPSidecarAsk(ctx, SidecarAskQuery{
		RunID:       runID,
		NodeAddr:    nodeID,
		Question:    question,
		LLMQuestion: session.FormatSidecarQuestionForLLM(question, callerSourceOf(identity)),
		SessionRole: role,
		Reset:       in.Reset,
		Caller:      identity,
	})
	if err != nil {
		return nil, zero, sidecarToolError(err)
	}

	out := sidecarAskOut{Question: question}
	if accepted != nil {
		out.TurnID = accepted.TurnID
		out.SidecarSessionID = accepted.SidecarSessionID
		out.SourceRole = accepted.SourceRole
		out.SourceSessionID = accepted.SourceSessionID
	}

	turn, err := h.awaitSidecarTurn(ctx, runID, nodeID, out.TurnID, out.SidecarSessionID, timeout)
	if err != nil {
		return nil, zero, err
	}
	if turn != nil {
		out.Status = turn.Status
		out.Answer = turn.Answer
		out.Error = turn.Error
	}
	return nil, out, nil
}

func (h *Handler) sidecarGetTool(ctx context.Context, _ *mcp.CallToolRequest, in sidecarGetIn) (*mcp.CallToolResult, SidecarStatusView, error) {
	var zero SidecarStatusView
	runID, err := requiredID(in.RunID, "run_id")
	if err != nil {
		return nil, zero, err
	}
	nodeID, err := requiredID(in.NodeID, "node_id")
	if err != nil {
		return nil, zero, err
	}
	view, err := h.svc.MCPSidecarGet(ctx, SidecarGetQuery{RunID: runID, NodeAddr: nodeID})
	if err != nil {
		return nil, zero, sidecarToolError(err)
	}
	if view == nil {
		view = &SidecarStatusView{Roles: []SidecarRoleView{}, Turns: []SidecarTurnView{}}
	}
	if view.Roles == nil {
		view.Roles = []SidecarRoleView{}
	}
	if view.Turns == nil {
		view.Turns = []SidecarTurnView{}
	}
	return nil, *view, nil
}

func (h *Handler) sidecarResetTool(ctx context.Context, _ *mcp.CallToolRequest, in sidecarResetIn) (*mcp.CallToolResult, sidecarResetOut, error) {
	runID, err := requiredID(in.RunID, "run_id")
	if err != nil {
		return nil, sidecarResetOut{}, err
	}
	nodeID, err := requiredID(in.NodeID, "node_id")
	if err != nil {
		return nil, sidecarResetOut{}, err
	}
	result, err := h.svc.MCPSidecarReset(ctx, SidecarResetQuery{RunID: runID, NodeAddr: nodeID})
	if err != nil {
		return nil, sidecarResetOut{}, sidecarToolError(err)
	}
	out := sidecarResetOut{RunID: runID, NodeID: nodeID}
	if result != nil {
		out.Closed = result.Closed
	}
	return nil, out, nil
}

// callerSourceOf turns the trusted MCP caller identity into a session provenance record.
func callerSourceOf(identity CallerIdentity) session.CallerSource {
	kind := identity.Kind
	if kind == "" {
		kind = session.CallerKindMCP
	}
	return session.CallerSource{Kind: kind, ClientName: identity.ClientName}
}

// normalizeSidecarRole validates the optional role pin. An empty role resolves to the node's active
// role inside the worker daemon.
func normalizeSidecarRole(raw string) (string, error) {
	role := strings.ToLower(strings.TrimSpace(raw))
	switch role {
	case "", "work", "qc":
		return role, nil
	default:
		return "", invalidParams("session_role must be empty, %q or %q", "work", "qc")
	}
}

// clampSidecarTimeout resolves the wait budget: zero selects the default, anything else is capped so
// a tool call cannot pin a session for an unbounded time.
func clampSidecarTimeout(seconds int) (time.Duration, error) {
	if seconds < 0 {
		return 0, invalidParams("timeout_seconds must not be negative")
	}
	if seconds == 0 {
		return defaultSidecarTimeoutSeconds * time.Second, nil
	}
	if seconds > maxSidecarTimeoutSeconds {
		seconds = maxSidecarTimeoutSeconds
	}
	return time.Duration(seconds) * time.Second, nil
}

// awaitSidecarTurn polls the sidecar projection until the accepted turn reaches a terminal state.
//
// A dead node or a preempted session ends the wait immediately: waiting out the budget would report a
// timeout for a condition the caller can never recover from. The same applies to a node that stops
// reporting the sidecar capability at all.
func (h *Handler) awaitSidecarTurn(ctx context.Context, runID, nodeID, turnID, sidecarSessionID string, timeout time.Duration) (*SidecarTurnView, error) {
	if turnID == "" {
		// The port acknowledged the turn without an id we could track; there is nothing to await.
		return nil, nil
	}
	deadline := time.Now().Add(timeout)
	for {
		view, err := h.svc.MCPSidecarGet(ctx, SidecarGetQuery{RunID: runID, NodeAddr: nodeID})
		if err != nil {
			return nil, sidecarToolError(err)
		}
		turn, done, err := classifySidecarPoll(view, turnID, sidecarSessionID)
		if err != nil {
			return nil, err
		}
		if done {
			return turn, nil
		}

		if !time.Now().Before(deadline) {
			return nil, sidecarToolError(NewSidecarError("SIDECAR_TIMEOUT",
				fmt.Sprintf("sidecar turn %q did not finish within %s", turnID, timeout)))
		}
		wait := sidecarPollInterval
		if remaining := time.Until(deadline); remaining < wait {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, sidecarToolError(NewSidecarError("SIDECAR_TIMEOUT",
				fmt.Sprintf("sidecar turn %q was abandoned: %v", turnID, ctx.Err())))
		case <-timer.C:
		}
	}
}

// classifySidecarPoll reads one projection poll. done reports that the wait can stop, either because
// the turn reached a terminal state (turn) or because the sidecar can no longer produce it.
func classifySidecarPoll(view *SidecarStatusView, turnID, sidecarSessionID string) (*SidecarTurnView, bool, error) {
	if view == nil {
		return nil, false, nil
	}
	if !view.Running {
		return nil, false, sidecarToolError(NewSidecarError("NODE_NOT_RUNNING",
			"the node stopped running before the sidecar turn finished"))
	}
	if turn := findSidecarTurn(view, turnID); turn != nil {
		switch turn.Status {
		case sidecarTurnCompleted, sidecarTurnFailed:
			return turn, true, nil
		}
		return nil, false, nil
	}
	if sidecarSessionID != "" && view.SessionID != "" && view.SessionID != sidecarSessionID {
		// The session we asked on is gone and the turn is no longer recorded: the fork was preempted.
		return nil, false, sidecarToolError(NewSidecarError("SIDECAR_SESSION_CLOSED",
			"the sidecar session was closed or preempted before the turn finished"))
	}
	return nil, false, nil
}

// findSidecarTurn locates the accepted turn in the projection.
func findSidecarTurn(view *SidecarStatusView, turnID string) *SidecarTurnView {
	if view == nil || turnID == "" {
		return nil
	}
	for i := range view.Turns {
		if view.Turns[i].TurnID == turnID {
			return &view.Turns[i]
		}
	}
	return nil
}

// sidecarToolError converts a structured sidecar rejection into a JSON-RPC error. The frozen code is
// repeated in the message and in `data.code` so a client can branch on it without parsing prose.
func sidecarToolError(err error) error {
	if err == nil {
		return nil
	}
	var sidecarErr *SidecarError
	if !errors.As(err, &sidecarErr) {
		return &jsonrpc.Error{
			Code:    CodeSidecarRejected,
			Message: "WORKER_UNAVAILABLE",
			Data:    json.RawMessage(`{"code":"WORKER_UNAVAILABLE"}`),
		}
	}
	code := sidecarErr.Code
	if strings.TrimSpace(code) == "" {
		code = "WORKER_UNAVAILABLE"
	}
	payload := map[string]string{"code": code}
	if msg := strings.TrimSpace(sidecarErr.Message); msg != "" {
		payload["error"] = msg
	}
	data, marshalErr := json.Marshal(payload)
	if marshalErr != nil {
		data = json.RawMessage(`{"code":"WORKER_UNAVAILABLE"}`)
		code = "WORKER_UNAVAILABLE"
	}
	message := code
	if msg := strings.TrimSpace(sidecarErr.Message); msg != "" {
		message = code + ": " + msg
	}
	return &jsonrpc.Error{Code: CodeSidecarRejected, Message: message, Data: data}
}
