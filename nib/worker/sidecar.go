package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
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
	Turns      []SidecarTurnRecord    `json:"turns,omitempty"`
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
	RunID            string `json:"run_id"`
	NodeAddr         string `json:"node_addr"`
	Epoch            int64  `json:"epoch"`
	Kind             string `json:"kind"`
	TurnID           string `json:"turn_id,omitempty"`
	SidecarSessionID string `json:"sidecar_session_id,omitempty"`
	SourceRole       string `json:"source_role,omitempty"`
	SourceSessionID  string `json:"source_session_id,omitempty"`
	ToolCallID       string `json:"tool_call_id,omitempty"`
	ToolName         string `json:"tool_name,omitempty"`
	SessionRole      string `json:"session_role,omitempty"`
	SessionID        string `json:"session_id,omitempty"`
	Text             string `json:"text,omitempty"`
	Error            string `json:"error,omitempty"`
	TimestampUnix    int64  `json:"timestamp_unix_nano,omitempty"`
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
}

type sidecarSlot struct {
	runID    string
	nodeAddr string
	epoch    int64
	ctx      context.Context
	sessions *executor.SessionRegistry
	redactor *redact.Redactor

	mu       sync.Mutex
	session  SidecarSession
	role     string
	sourceID string
	turns    []SidecarTurnRecord
	turnKey  map[string]int
	idle     *time.Timer
	running  int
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
		turnKey:  make(map[string]int),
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

func (m *SidecarManager) shutdownSlot(slot *sidecarSlot) {
	if slot == nil {
		return
	}
	slot.mu.Lock()
	session := slot.session
	slot.session = nil
	if slot.idle != nil {
		slot.idle.Stop()
		slot.idle = nil
	}
	slot.mu.Unlock()
	if session != nil {
		ctx, cancel := context.WithTimeout(context.Background(), m.lifecycleTimeout)
		defer cancel()
		_ = session.Close(ctx)
	}
}

func normalizeSidecarAskInput(req SidecarAskRequest) (role, runID, nodeAddr string, err error) {
	if strings.TrimSpace(req.Question) == "" && strings.TrimSpace(req.LLMQuestion) == "" {
		return "", "", "", NewSidecarError(SidecarErrorInvalidArgument, ErrSidecarInvalidArgument, "question is required")
	}
	role = strings.ToLower(strings.TrimSpace(req.SessionRole))
	if role != "" && role != "work" && role != "qc" {
		return "", "", "", NewSidecarError(SidecarErrorInvalidArgument, ErrSidecarInvalidArgument, "session_role must be work or qc")
	}
	runID, nodeAddr = strings.TrimSpace(req.RunID), strings.TrimSpace(req.NodeAddr)
	if runID == "" || nodeAddr == "" {
		return "", "", "", NewSidecarError(SidecarErrorInvalidArgument, ErrSidecarInvalidArgument, "run_id and node_addr are required")
	}
	return role, runID, nodeAddr, nil
}

// Ask accepts one operator question against a running node's live sidecar session.
func (m *SidecarManager) Ask(ctx context.Context, req SidecarAskRequest) (SidecarAskResponse, error) {
	resp := SidecarAskResponse{}
	question := req.Question
	role, runID, nodeAddr, err := normalizeSidecarAskInput(req)
	if err != nil {
		return resp, err
	}
	slot := m.slot(runID, nodeAddr, req.Epoch)
	if slot == nil {
		return resp, NewSidecarError(SidecarErrorNodeNotRunning, ErrSidecarNodeNotRunning)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rec, err := resolveSidecarRecord(slot, role)
	if err != nil {
		return resp, err
	}
	role = normalizeSidecarRecordRole(rec.Role)

	slot.mu.Lock()
	if slot.running > 0 {
		busyRole := slot.role
		slot.mu.Unlock()
		if !req.Reset {
			if busyRole == role {
				return resp, NewSidecarError(SidecarErrorBusy, ErrSidecarBusy)
			}
		}
	} else {
		slot.mu.Unlock()
	}
	if err := m.replaceSession(ctx, slot, req.Reset, role); err != nil {
		return resp, err
	}

	slot.mu.Lock()
	if slot.role != role {
		slot.mu.Unlock()
		return resp, NewSidecarError(SidecarErrorBusy, ErrSidecarBusy)
	}
	sessionID := ""
	if slot.session != nil {
		sessionID = slot.session.ID()
	}
	turnID := fmt.Sprintf("sturn-%d", time.Now().UnixNano())
	turn := SidecarTurnRecord{
		TurnID:           turnID,
		SidecarSessionID: sessionID,
		SourceRole:       role,
		SourceSessionID:  rec.SessionID,
		Question:         slot.redactor.Scrub(question),
		Status:           "running",
		StartedAt:        time.Now().UTC(),
	}
	slot.turnKey[turnID] = len(slot.turns)
	slot.turns = append(slot.turns, turn)
	slot.running++
	session := slot.session
	slot.mu.Unlock()

	if session == nil {
		return resp, NewSidecarError(SidecarErrorUnsupported, ErrSidecarUnsupported)
	}
	prompt := req.LLMQuestion
	if strings.TrimSpace(prompt) == "" {
		prompt = req.Question
	}
	go m.runTurn(slot, session, turnID, prompt)
	return SidecarAskResponse{
		TurnID:           turnID,
		SidecarSessionID: sessionID,
		SourceRole:       role,
		SourceSessionID:  rec.SessionID,
	}, nil
}

func normalizeSidecarRecordRole(role string) string {
	role = strings.ToLower(strings.TrimSpace(role))
	if role == "" {
		return "work"
	}
	return role
}

func resolveSidecarRecord(slot *sidecarSlot, role string) (executor.SessionRegistration, error) {
	var registrations []executor.SessionRegistration
	if slot != nil && slot.sessions != nil {
		registrations = slot.sessions.Snapshot()
	}
	if len(registrations) == 0 {
		return executor.SessionRegistration{}, NewSidecarError(SidecarErrorSessionNotFound, ErrSidecarSessionNotFound)
	}
	var chosen *executor.SessionRegistration
	for i := range registrations {
		normalized := normalizeSidecarRecordRole(registrations[i].Role)
		if role == "" || normalized == role {
			chosen = &registrations[i]
			if role != "" {
				break
			}
		}
	}
	if chosen == nil {
		return executor.SessionRegistration{}, NewSidecarError(SidecarErrorSessionNotFound, ErrSidecarSessionNotFound)
	}
	if !chosen.SupportsSessionFork {
		return executor.SessionRegistration{}, NewSidecarError(SidecarErrorUnsupported, ErrSidecarUnsupported)
	}
	return *chosen, nil
}

func (m *SidecarManager) replaceSession(ctx context.Context, slot *sidecarSlot, reset bool, role string) error {
	slot.mu.Lock()
	existing := slot.session
	existingRole := slot.role
	slot.mu.Unlock()
	if existing != nil && !reset && existingRole == role {
		return nil
	}
	if existing != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), m.lifecycleTimeout)
		_ = existing.Close(closeCtx)
		cancel()
		slot.mu.Lock()
		if slot.session == existing {
			slot.session = nil
			slot.role = ""
			slot.sourceID = ""
		}
		slot.mu.Unlock()
	}
	rec, err := resolveSidecarRecord(slot, role)
	if err != nil {
		return err
	}
	openCtx, cancel := context.WithTimeout(ctx, m.lifecycleTimeout)
	defer cancel()
	session, err := m.opener.Open(openCtx, SidecarOpenRecord{
		Role:                rec.Role,
		SessionID:           rec.SessionID,
		SupportsSessionFork: rec.SupportsSessionFork,
		HarnessName:         rec.HarnessName,
		RecordJSON:          append([]byte(nil), rec.RecordJSON...),
	})
	if err != nil {
		if _, ok := SidecarErrorCode(err); ok {
			return err
		}
		return NewSidecarError(SidecarErrorInternal, err)
	}
	slot.mu.Lock()
	slot.session = session
	slot.role = role
	slot.sourceID = rec.SessionID
	slot.mu.Unlock()
	return nil
}

func (m *SidecarManager) runTurn(slot *sidecarSlot, session SidecarSession, turnID, prompt string) {
	ctx, cancel := context.WithTimeout(slot.ctx, m.turnTimeout)
	defer cancel()
	m.publish(slot, turnID, "sidecar.turn_started", "", "")
	summary, err := session.RunTurn(ctx, prompt, func(ev SidecarStreamEvent) {
		kind := ev.Kind
		if !strings.HasPrefix(kind, "sidecar.") {
			kind = sidecarStreamKind(ev.Kind)
		}
		text := ev.Text
		if slot.redactor != nil {
			text = slot.redactor.Scrub(text)
		}
		m.publishEvent(slot, SidecarEvent{
			Kind:             kind,
			TurnID:           turnID,
			SidecarSessionID: session.ID(),
			ToolCallID:       ev.ToolCallID,
			ToolName:         ev.ToolName,
			SessionRole:      ev.SessionRole,
			SessionID:        ev.SessionID,
			Text:             text,
			Error:            ev.Error,
			TimestampUnix:    ev.TimestampUnix,
		})
	})
	slot.mu.Lock()
	if idx, ok := slot.turnKey[turnID]; ok {
		slot.turns[idx].Answer = slot.redactor.Scrub(summary.FinalContent)
		now := time.Now().UTC()
		slot.turns[idx].CompletedAt = &now
		if err != nil {
			slot.turns[idx].Status = "failed"
			code, message := sidecarErrorCode(err)
			_ = code
			slot.turns[idx].Error = message
		} else {
			slot.turns[idx].Status = "completed"
		}
	}
	slot.running--
	slot.mu.Unlock()
	if err != nil {
		m.publish(slot, turnID, "sidecar.turn_failed", "", err.Error())
		return
	}
	m.publish(slot, turnID, "sidecar.turn_completed", summary.FinalContent, "")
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

func (m *SidecarManager) publish(slot *sidecarSlot, turnID, kind, text, errText string) {
	m.publishEvent(slot, SidecarEvent{
		Kind:   kind,
		TurnID: turnID,
		Text:   text,
		Error:  errText,
	})
}

func (m *SidecarManager) publishEvent(slot *sidecarSlot, ev SidecarEvent) {
	if m == nil || m.eventSink == nil || slot == nil {
		return
	}
	ev.RunID = slot.runID
	ev.NodeAddr = slot.nodeAddr
	ev.Epoch = slot.epoch
	if ev.TimestampUnix == 0 {
		ev.TimestampUnix = time.Now().UnixNano()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = m.eventSink.EmitSidecarEvent(ctx, ev)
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
	w.sidecar.RegisterNode(SidecarNodeRegistration{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Epoch:    int64(epoch),
		Context:  act.ctx,
		Sessions: act.sessions,
		Redactor: redact.New(nil),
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
	w.sidecar.CleanupNode(runID, nodeAddr, int64(epoch))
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
	slot.mu.Lock()
	session := slot.session
	slot.session = nil
	slot.role = ""
	slot.sourceID = ""
	slot.mu.Unlock()
	if session == nil {
		return SidecarResetResponse{}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), m.lifecycleTimeout)
	defer cancel()
	_ = session.Close(ctx)
	return SidecarResetResponse{Closed: true}, nil
}
