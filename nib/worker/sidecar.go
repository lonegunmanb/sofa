package worker

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

const (
	// SidecarEventsTopic is the Dapr pubsub topic that carries read-only sidecar streaming events.
	SidecarEventsTopic = "sofa.node.sidecar"

	SidecarErrorInvalidArgument    = "INVALID_ARGUMENT"
	SidecarErrorNodeNotRunning     = "NODE_NOT_RUNNING"
	SidecarErrorSessionNotFound    = "SESSION_NOT_FOUND"
	SidecarErrorUnsupported        = "UNSUPPORTED_CAPABILITY"
	SidecarErrorBusy               = "SIDECAR_BUSY"
	SidecarErrorInternal           = "INTERNAL"
	DefaultSidecarTurnTimeout      = 10 * time.Minute
	DefaultSidecarIdleTimeout      = 10 * time.Minute
	DefaultSidecarLifecycleTimeout = 30 * time.Second

	SidecarTurnRunning   = "running"
	SidecarTurnCompleted = "completed"
	SidecarTurnFailed    = "failed"

	SidecarEventTurnStarted    = "sidecar.turn_started"
	SidecarEventTurnCompleted  = "sidecar.turn_completed"
	SidecarEventTurnFailed     = "sidecar.turn_failed"
	SidecarEventDelta          = "sidecar.delta"
	SidecarEventReasoningDelta = "sidecar.reasoning_delta"
	SidecarEventToolStart      = "sidecar.tool_start"
	SidecarEventToolComplete   = "sidecar.tool_complete"
	SidecarEventSessionClosed  = "sidecar.session_closed"
)

var (
	ErrSidecarInvalidArgument = errors.New("nib worker: sidecar request is invalid")
	ErrSidecarNodeNotRunning  = errors.New("nib worker: node is not running")
	ErrSidecarSessionNotFound = errors.New("nib worker: no live harness session for the requested role")
	ErrSidecarUnsupported     = errors.New("nib worker: harness does not support native session fork")
	ErrSidecarBusy            = errors.New("nib worker: sidecar is busy")
)

// SidecarError carries the structured business code returned over the sidecar wire contract.
type SidecarError struct {
	Code    string
	Message string
	Err     error
}

func (e *SidecarError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Code
}

func (e *SidecarError) Unwrap() error { return e.Err }

// NewSidecarError builds a structured sidecar business error.
func NewSidecarError(code string, err error, formatAndArgs ...any) error {
	message := ""
	if len(formatAndArgs) > 0 {
		format, _ := formatAndArgs[0].(string)
		args := formatAndArgs[1:]
		if strings.TrimSpace(format) != "" {
			message = fmt.Sprintf(format, args...)
		}
	}
	return &SidecarError{Code: code, Message: message, Err: err}
}

// SidecarErrorCode reports the structured business code of err, if any.
func SidecarErrorCode(err error) (string, bool) {
	var sidecarErr *SidecarError
	if errors.As(err, &sidecarErr) && sidecarErr != nil {
		return sidecarErr.Code, true
	}
	return "", false
}

func sidecarErrorCode(err error) (string, string) {
	var sidecarErr *SidecarError
	if errors.As(err, &sidecarErr) && sidecarErr != nil {
		message := sidecarErr.Message
		if message == "" && sidecarErr.Err != nil {
			message = sidecarErr.Err.Error()
		}
		if message == "" {
			message = sidecarErr.Code
		}
		return sidecarErr.Code, message
	}
	if err != nil {
		return SidecarErrorInternal, err.Error()
	}
	return SidecarErrorInternal, ""
}

type SidecarAskRequest struct {
	RunID       string `json:"run_id"`
	NodeAddr    string `json:"node_addr"`
	Epoch       int64  `json:"epoch"`
	Question    string `json:"question"`
	LLMQuestion string `json:"llm_question,omitempty"`
	SessionRole string `json:"session_role,omitempty"`
	Reset       bool   `json:"reset,omitempty"`
}

type SidecarAskResponse struct {
	TurnID           string `json:"turn_id,omitempty"`
	SidecarSessionID string `json:"sidecar_session_id,omitempty"`
	SourceRole       string `json:"source_role,omitempty"`
	SourceSessionID  string `json:"source_session_id,omitempty"`
	ErrorCode        string `json:"error_code,omitempty"`
	Error            string `json:"error,omitempty"`
}

type SidecarGetRequest struct {
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr"`
	Epoch    int64  `json:"epoch"`
}

type SidecarSessionStatus struct {
	SessionID           string `json:"session_id"`
	Role                string `json:"role"`
	SupportsSessionFork bool   `json:"supports_session_fork"`
	Active              bool   `json:"active"`
}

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

type SidecarGetResponse struct {
	Running    bool                   `json:"running"`
	Supported  bool                   `json:"supported"`
	SessionID  string                 `json:"session_id,omitempty"`
	ActiveRole string                 `json:"active_role,omitempty"`
	Roles      []SidecarSessionStatus `json:"roles"`
	Turns      []SidecarTurnRecord    `json:"turns,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	ErrorCode  string                 `json:"error_code,omitempty"`
	Error      string                 `json:"error,omitempty"`
}

type SidecarResetRequest struct {
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr"`
	Epoch    int64  `json:"epoch"`
}

type SidecarResetResponse struct {
	Closed    bool   `json:"closed"`
	ErrorCode string `json:"error_code,omitempty"`
	Error     string `json:"error,omitempty"`
}

// SidecarEvent is one streaming sidecar event published to SidecarEventsTopic.
type SidecarEvent struct {
	RunID            string    `json:"run_id"`
	NodeAddr         string    `json:"node_addr"`
	Epoch            int64     `json:"epoch"`
	Kind             string    `json:"kind"`
	TurnID           string    `json:"turn_id,omitempty"`
	SidecarSessionID string    `json:"sidecar_session_id,omitempty"`
	SourceRole       string    `json:"source_role,omitempty"`
	SourceSessionID  string    `json:"source_session_id,omitempty"`
	ToolCallID       string    `json:"tool_call_id,omitempty"`
	ToolName         string    `json:"tool_name,omitempty"`
	SessionRole      string    `json:"session_role,omitempty"`
	SessionID        string    `json:"session_id,omitempty"`
	Text             string    `json:"text,omitempty"`
	Error            string    `json:"error,omitempty"`
	Timestamp        time.Time `json:"timestamp"`
}

// SidecarEventSink publishes sidecar streaming events. Nil disables publishing.
type SidecarEventSink interface {
	EmitSidecarEvent(ctx context.Context, event SidecarEvent) error
}

// SidecarSession is a read-only forked harness session.
type SidecarSession interface {
	ID() string
	RunTurn(ctx context.Context, prompt string, onEvent func(SidecarStreamEvent)) (SidecarTurnSummary, error)
	Close(ctx context.Context) error
}

type SidecarStreamEvent struct {
	Kind          string
	Text          string
	ToolCallID    string
	ToolName      string
	SessionRole   string
	SessionID     string
	Error         string
	TimestampUnix int64
}

type SidecarTurnSummary struct {
	TurnID       string
	FinalContent string
}

// SidecarOpenRecord is the fork source handed to a host sidecar opener.
type SidecarOpenRecord struct {
	Role                string
	SessionID           string
	SupportsSessionFork bool
	HarnessName         string
	RecordJSON          []byte
}

// SidecarOpener forks a live harness session into an independent read-only session.
type SidecarOpener interface {
	Open(ctx context.Context, rec SidecarOpenRecord) (SidecarSession, error)
}

type closedSidecarOpener struct{}

func (closedSidecarOpener) Open(context.Context, SidecarOpenRecord) (SidecarSession, error) {
	return nil, NewSidecarError(SidecarErrorUnsupported, ErrSidecarUnsupported)
}

// SidecarManagerOptions configures a SidecarManager.
type SidecarManagerOptions struct {
	Opener           SidecarOpener
	EventSink        SidecarEventSink
	TurnTimeout      time.Duration
	IdleTimeout      time.Duration
	LifecycleTimeout time.Duration
}

type SidecarNodeRegistration struct {
	RunID    string
	NodeAddr string
	Epoch    int64
	Context  context.Context
	Sessions *executor.SessionRegistry
	Redactor *redact.Redactor
	Secrets  *secrets.ResolvedSecrets
}

type sidecarSlot struct {
	runID    string
	nodeAddr string
	epoch    int64
	ctx      context.Context
	sessions *executor.SessionRegistry
	redactor *redact.Redactor
	secrets  *secrets.ResolvedSecrets

	opMu chan struct{}

	mu       sync.Mutex
	claim    *sidecarClaim
	session  SidecarSession
	role     string
	sourceID string
	turns    []SidecarTurnRecord
	idleSeq  uint64
	idle     *time.Timer
	removed  bool
}

func (s *sidecarSlot) scrubStrict(value string) string {
	if s == nil || value == "" {
		return value
	}
	if s.secrets != nil {
		return s.secrets.ScrubStrict(value)
	}
	if s.redactor != nil {
		return s.redactor.ScrubStrict(value)
	}
	return value
}

// SidecarManager owns the single read-only sidecar session of every running node execution.
type SidecarManager struct {
	opener           SidecarOpener
	eventSink        SidecarEventSink
	turnTimeout      time.Duration
	idleTimeout      time.Duration
	lifecycleTimeout time.Duration

	mu    sync.Mutex
	nodes map[string]*sidecarSlot
}

func NewSidecarManager(opts SidecarManagerOptions) *SidecarManager {
	m := &SidecarManager{
		opener:           opts.Opener,
		eventSink:        opts.EventSink,
		turnTimeout:      opts.TurnTimeout,
		idleTimeout:      opts.IdleTimeout,
		lifecycleTimeout: opts.LifecycleTimeout,
		nodes:            make(map[string]*sidecarSlot),
	}
	if m.opener == nil {
		m.opener = closedSidecarOpener{}
	}
	if m.turnTimeout <= 0 {
		m.turnTimeout = DefaultSidecarTurnTimeout
	}
	if m.idleTimeout <= 0 {
		m.idleTimeout = DefaultSidecarIdleTimeout
	}
	if m.lifecycleTimeout <= 0 {
		m.lifecycleTimeout = DefaultSidecarLifecycleTimeout
	}
	return m
}

func sidecarSlotKey(runID, nodeAddr string, epoch int64) string {
	return fmt.Sprintf("%s\x00%s\x00%d", strings.TrimSpace(runID), strings.TrimSpace(nodeAddr), epoch)
}

func (m *SidecarManager) RegisterNode(reg SidecarNodeRegistration) {
	runID := strings.TrimSpace(reg.RunID)
	nodeAddr := strings.TrimSpace(reg.NodeAddr)
	if m == nil || runID == "" || nodeAddr == "" {
		return
	}
	ctx := reg.Context
	if ctx == nil {
		ctx = context.Background()
	}
	redactor := reg.Redactor
	if redactor == nil {
		redactor = redact.New(nil)
	}
	slot := &sidecarSlot{
		runID:    runID,
		nodeAddr: nodeAddr,
		epoch:    reg.Epoch,
		ctx:      ctx,
		sessions: reg.Sessions,
		redactor: redactor,
		secrets:  reg.Secrets,
		opMu:     make(chan struct{}, 1),
	}
	m.mu.Lock()
	if m.nodes == nil {
		m.nodes = make(map[string]*sidecarSlot)
	}
	previous := m.nodes[sidecarSlotKey(runID, nodeAddr, reg.Epoch)]
	m.nodes[sidecarSlotKey(runID, nodeAddr, reg.Epoch)] = slot
	m.mu.Unlock()
	if previous != nil {
		m.shutdownSlot(previous)
	}
}

func (m *SidecarManager) slot(runID, nodeAddr string, epoch int64) *sidecarSlot {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nodes[sidecarSlotKey(runID, nodeAddr, epoch)]
}

func (m *SidecarManager) CleanupNode(runID, nodeAddr string, epoch int64) {
	if m == nil {
		return
	}
	key := sidecarSlotKey(runID, nodeAddr, epoch)
	m.mu.Lock()
	slot := m.nodes[key]
	delete(m.nodes, key)
	m.mu.Unlock()
	if slot != nil {
		m.shutdownSlot(slot)
	}
}

func (m *SidecarManager) CleanupAll() {
	if m == nil {
		return
	}
	m.mu.Lock()
	slots := make([]*sidecarSlot, 0, len(m.nodes))
	for key, slot := range m.nodes {
		slots = append(slots, slot)
		delete(m.nodes, key)
	}
	m.mu.Unlock()
	for _, slot := range slots {
		m.shutdownSlot(slot)
	}
}

// SnapshotCleanup captures the exact sidecar slots that exist at E-Stop time and returns a
// cleanup closure that shuts down only those slots. Slots created after Resume are never
// touched, even if an older E-Stop's phase-two cleanup was blocked on teardown.
func (m *SidecarManager) SnapshotCleanup() func() {
	if m == nil {
		return nil
	}
	type slotRef struct {
		key  string
		slot *sidecarSlot
	}
	m.mu.Lock()
	refs := make([]slotRef, 0, len(m.nodes))
	for key, slot := range m.nodes {
		refs = append(refs, slotRef{key: key, slot: slot})
	}
	m.mu.Unlock()
	return func() {
		for _, ref := range refs {
			m.mu.Lock()
			if m.nodes[ref.key] != ref.slot {
				m.mu.Unlock()
				continue
			}
			delete(m.nodes, ref.key)
			m.mu.Unlock()
			m.shutdownSlot(ref.slot)
		}
	}
}

func normalizeSidecarRequestRole(role string) (string, error) {
	role = strings.ToLower(strings.TrimSpace(role))
	if role != "" && role != "work" && role != "qc" {
		return "", NewSidecarError(SidecarErrorInvalidArgument, ErrSidecarInvalidArgument, "session_role must be work or qc")
	}
	return role, nil
}

// Ask accepts one operator question against a running node's live sidecar session.
func (m *SidecarManager) Ask(ctx context.Context, req SidecarAskRequest) (SidecarAskResponse, error) {
	resp := SidecarAskResponse{}
	question := req.Question
	if strings.TrimSpace(question) == "" && strings.TrimSpace(req.LLMQuestion) == "" {
		return resp, NewSidecarError(SidecarErrorInvalidArgument, ErrSidecarInvalidArgument, "question is required")
	}
	role, err := normalizeSidecarRequestRole(req.SessionRole)
	if err != nil {
		return resp, err
	}
	slot := m.slot(req.RunID, req.NodeAddr, req.Epoch)
	if slot == nil {
		return resp, NewSidecarError(SidecarErrorNodeNotRunning, ErrSidecarNodeNotRunning)
	}
	if !req.Reset && role != "" {
		if busyRole, busy := slot.busyRole(); busy && busyRole == role {
			return resp, NewSidecarError(SidecarErrorBusy, ErrSidecarBusy)
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	opCtx, cancel := context.WithTimeout(context.Background(), m.lifecycleTimeout)
	acquireErr := slot.acquireOp(opCtx)
	cancel()
	if acquireErr != nil {
		return resp, NewSidecarError(SidecarErrorBusy, ErrSidecarBusy, "sidecar slot is busy")
	}
	claim, opened, claimErr := m.claimSlot(slot, role, req.Reset, question, req.LLMQuestion)
	slot.releaseOp()
	if claimErr != nil {
		return resp, claimErr
	}
	return m.waitClaimOpened(ctx, claim, opened, resp)
}

func (m *SidecarManager) waitClaimOpened(
	ctx context.Context,
	claim *sidecarClaim,
	opened <-chan sidecarOpened,
	resp SidecarAskResponse,
) (SidecarAskResponse, error) {
	select {
	case info := <-opened:
		return sidecarOpenedResponse(resp, info)
	case <-claim.done:
		select {
		case info := <-opened:
			return sidecarOpenedResponse(resp, info)
		default:
			return resp, NewSidecarError(SidecarErrorBusy, ErrSidecarBusy, "sidecar fork was cancelled")
		}
	case <-ctx.Done():
		claim.cancel()
		return resp, NewSidecarError(SidecarErrorBusy, ErrSidecarBusy, "sidecar fork was cancelled")
	}
}

func sidecarOpenedResponse(resp SidecarAskResponse, info sidecarOpened) (SidecarAskResponse, error) {
	if info.err != nil {
		return resp, info.err
	}
	resp.TurnID = info.turnID
	resp.SidecarSessionID = info.sessionID
	resp.SourceRole = info.role
	resp.SourceSessionID = info.sourceID
	return resp, nil
}

func normalizeSidecarRecordRole(role string) string {
	role = strings.ToLower(strings.TrimSpace(role))
	if role == "" {
		return "work"
	}
	return role
}

func sidecarStreamKind(kind string) string {
	switch kind {
	case "delta", "assistant_message_delta":
		return "sidecar.delta"
	case "reasoning_delta", "assistant_reasoning_delta":
		return "sidecar.reasoning_delta"
	case "tool_start", "tool_execution_start":
		return "sidecar.tool_start"
	case "tool_complete", "tool_execution_complete", "tool_shell_output":
		return "sidecar.tool_complete"
	default:
		if strings.TrimSpace(kind) == "" {
			return "sidecar.delta"
		}
		return kind
	}
}

// Get projects the sidecar state of one node execution.
func (m *SidecarManager) Get(_ context.Context, req SidecarGetRequest) (SidecarGetResponse, error) {
	resp := SidecarGetResponse{Roles: []SidecarSessionStatus{}}
	runID, nodeAddr := strings.TrimSpace(req.RunID), strings.TrimSpace(req.NodeAddr)
	if runID == "" || nodeAddr == "" {
		return resp, NewSidecarError(SidecarErrorInvalidArgument, ErrSidecarInvalidArgument, "run_id and node_addr are required")
	}
	slot := m.slot(runID, nodeAddr, req.Epoch)
	if slot == nil {
		return resp, nil
	}
	var registrations []executor.SessionRegistration
	if slot.sessions != nil {
		registrations = slot.sessions.Snapshot()
	}
	slot.mu.Lock()
	activeRole := slot.role
	session := slot.session
	turns := append([]SidecarTurnRecord(nil), slot.turns...)
	slot.mu.Unlock()
	for i := range turns {
		turns[i].Question = slot.scrubStrict(turns[i].Question)
		turns[i].Answer = slot.scrubStrict(turns[i].Answer)
		turns[i].Error = slot.scrubStrict(turns[i].Error)
	}
	if session != nil {
		resp.Running = true
		resp.SessionID = session.ID()
		resp.ActiveRole = activeRole
	}
	for _, rec := range registrations {
		if rec.SupportsSessionFork {
			resp.Supported = true
		}
		role := normalizeSidecarRecordRole(rec.Role)
		resp.Roles = append(resp.Roles, SidecarSessionStatus{
			SessionID:           rec.SessionID,
			Role:                role,
			SupportsSessionFork: rec.SupportsSessionFork,
			Active:              activeRole != "" && role == activeRole,
		})
	}
	if len(turns) > 0 {
		resp.Turns = turns
	}
	return resp, nil
}

func (w *TaskWorker) registerSidecarNode(act *activeTask) {
	if w == nil || w.sidecar == nil || act == nil {
		return
	}
	runID, nodeAddr, epoch := assignmentRouting(act.assign)
	if strings.TrimSpace(runID) == "" || strings.TrimSpace(nodeAddr) == "" {
		return
	}
	epochValue, ok := sidecarEpochFromGeneration(epoch)
	if !ok {
		return
	}
	w.sidecar.RegisterNode(SidecarNodeRegistration{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Epoch:    epochValue,
		Context:  act.ctx,
		Sessions: act.sessions,
		Redactor: redact.New(nil),
		Secrets:  act.secrets,
	})
}

func (w *TaskWorker) cleanupSidecarNode(act *activeTask) {
	if w == nil || w.sidecar == nil || act == nil {
		return
	}
	runID, nodeAddr, epoch := assignmentRouting(act.assign)
	if strings.TrimSpace(runID) == "" || strings.TrimSpace(nodeAddr) == "" {
		return
	}
	epochValue, ok := sidecarEpochFromGeneration(epoch)
	if !ok {
		return
	}
	w.sidecar.CleanupNode(runID, nodeAddr, epochValue)
}

// Reset tears the node's live sidecar session down.
func (m *SidecarManager) Reset(_ context.Context, req SidecarResetRequest) (SidecarResetResponse, error) {
	runID, nodeAddr := strings.TrimSpace(req.RunID), strings.TrimSpace(req.NodeAddr)
	if runID == "" || nodeAddr == "" {
		return SidecarResetResponse{}, NewSidecarError(SidecarErrorInvalidArgument, ErrSidecarInvalidArgument, "run_id and node_addr are required")
	}
	slot := m.slot(runID, nodeAddr, req.Epoch)
	if slot == nil {
		return SidecarResetResponse{}, nil
	}
	opCtx, cancel := context.WithTimeout(context.Background(), m.lifecycleTimeout)
	defer cancel()
	if err := slot.acquireOp(opCtx); err != nil {
		return SidecarResetResponse{}, NewSidecarError(SidecarErrorBusy, ErrSidecarBusy, "sidecar slot is busy")
	}
	closed := m.preemptSlot(slot)
	slot.releaseOp()
	return SidecarResetResponse{Closed: closed}, nil
}

func sidecarEpochFromGeneration(generation uint64) (int64, bool) {
	if generation > math.MaxInt64 {
		return 0, false
	}
	return int64(generation), true
}
