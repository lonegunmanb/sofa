package worker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	taskEventBatchSize  = 64
	taskEventQueueSize  = 256
	taskEventFlushDelay = 20 * time.Millisecond
)

type executorEventPayload struct {
	EventID     string             `json:"event_id,omitempty"`
	Kind        string             `json:"kind,omitempty"`
	Text        string             `json:"text,omitempty"`
	Error       string             `json:"error,omitempty"`
	ToolCallID  string             `json:"tool_call_id,omitempty"`
	ToolName    string             `json:"tool_name,omitempty"`
	SessionRole string             `json:"session_role,omitempty"`
	Round       int                `json:"round,omitempty"`
	SessionID   string             `json:"session_id,omitempty"`
	Model       string             `json:"model,omitempty"`
	Usage       *task.TaskLogUsage `json:"usage,omitempty"`
}

type sessionRecordHints struct {
	SessionID string `json:"session_id"`
	Model     string `json:"model"`
}

type taskEventMeta struct {
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr"`
	Epoch    uint64 `json:"epoch"`
}

type taskEventMapper struct {
	assign    executor.AssignedTask
	processID string
	sessions  *executor.SessionRegistry
	clock     func() time.Time
	nonce     string
	mu        sync.Mutex
	seq       uint64
}

func newTaskEventMapper(w *TaskWorker, act *activeTask) *taskEventMapper {
	processID := strings.TrimSpace(act.assign.ProcessID)
	if processID == "" && w != nil {
		w.mu.Lock()
		processID = strings.TrimSpace(w.processID)
		w.mu.Unlock()
	}
	clock := time.Now
	if w != nil && w.opts.Clock != nil {
		clock = w.opts.Clock
	}
	return &taskEventMapper{
		assign:    act.assign,
		processID: processID,
		sessions:  act.sessions,
		clock:     clock,
		nonce:     randomEventNonce(),
	}
}

func randomEventNonce() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return hex.EncodeToString(raw[:])
	}
	return fmt.Sprintf("%x", time.Now().UnixNano())
}

func (m *taskEventMapper) nextEventID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	return fmt.Sprintf("%s/%d/%d/%s/%d", m.assign.TaskID, m.assign.Generation, m.assign.Attempt, m.nonce, m.seq)
}

func (m *taskEventMapper) mapEvent(event executor.Event) task.TaskLogEvent {
	payload := decodeExecutorEventPayload(event.Payload)
	kind := strings.TrimSpace(payload.Kind)
	if kind == "" {
		kind = eventKindFromType(event.Type)
	}
	eventID := strings.TrimSpace(payload.EventID)
	if eventID == "" {
		eventID = m.nextEventID()
	}
	createdAt := event.CreatedAt
	if createdAt.IsZero() && m.clock != nil {
		createdAt = m.clock()
	}
	meta := decodeTaskEventMeta(m.assign.Spec.Payload)
	runID := firstNonEmptyString(meta.RunID, m.assign.Spec.Owner.ID)
	nodeAddr := firstNonEmptyString(meta.NodeAddr, m.assign.Spec.Owner.SubID)
	sessionID, model := m.sessionAttribution(payload.SessionRole, payload.SessionID, payload.Model)
	return task.TaskLogEvent{
		Timestamp:   createdAt.UTC(),
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Epoch:       meta.Epoch,
		ProcessID:   m.processID,
		EventID:     eventID,
		Kind:        kind,
		ToolCallID:  payload.ToolCallID,
		ToolName:    payload.ToolName,
		Text:        strings.ToValidUTF8(payload.Text, "\uFFFD"),
		Error:       strings.ToValidUTF8(payload.Error, "\uFFFD"),
		Usage:       cloneTaskLogUsage(payload.Usage),
		SessionRole: payload.SessionRole,
		Round:       payload.Round,
		SessionID:   sessionID,
		Model:       model,
	}
}

func decodeExecutorEventPayload(raw json.RawMessage) executorEventPayload {
	var payload executorEventPayload
	if len(raw) == 0 {
		return payload
	}
	if err := json.Unmarshal(raw, &payload); err == nil {
		return payload
	}
	payload.Text = string(raw)
	return payload
}

func eventKindFromType(eventType string) string {
	trimmed := strings.TrimSpace(eventType)
	if strings.HasPrefix(trimmed, "harness.") {
		return strings.TrimPrefix(trimmed, "harness.")
	}
	return trimmed
}

func decodeTaskEventMeta(raw json.RawMessage) taskEventMeta {
	var meta taskEventMeta
	if len(raw) == 0 {
		return meta
	}
	_ = json.Unmarshal(raw, &meta)
	return meta
}

func (m *taskEventMapper) sessionAttribution(role, sessionID, model string) (string, string) {
	if sessionID != "" || model != "" || m.sessions == nil {
		return sessionID, model
	}
	lookupRole := sessionLookupRole(role)
	if lookupRole == "" {
		return sessionID, model
	}
	registration, err := m.sessions.Resolve(lookupRole)
	if err != nil {
		return sessionID, model
	}
	if sessionID == "" {
		sessionID = strings.TrimSpace(registration.SessionID)
	}
	var hints sessionRecordHints
	if len(registration.RecordJSON) > 0 && json.Unmarshal(registration.RecordJSON, &hints) == nil {
		if sessionID == "" {
			sessionID = strings.TrimSpace(hints.SessionID)
		}
		if model == "" {
			model = strings.TrimSpace(hints.Model)
		}
	}
	return sessionID, model
}

func sessionLookupRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "worker", "work":
		return "work"
	case "qc":
		return "qc"
	default:
		return ""
	}
}

func cloneTaskLogUsage(in *task.TaskLogUsage) *task.TaskLogUsage {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

type taskEventReporter struct {
	mapper *taskEventMapper
	client TaskEventReporter
	assign executor.AssignedTask

	mu        sync.Mutex
	closed    bool
	queue     chan executor.Event
	done      chan struct{}
	closeOnce sync.Once
}

func newTaskEventReporter(w *TaskWorker, act *activeTask) *taskEventReporter {
	if w == nil || w.opts.Tasks == nil || act == nil {
		return nil
	}
	client, ok := w.opts.Tasks.(TaskEventReporter)
	if !ok || client == nil {
		return nil
	}
	reporter := &taskEventReporter{
		mapper: newTaskEventMapper(w, act),
		client: client,
		assign: act.assign,
		queue:  make(chan executor.Event, taskEventQueueSize),
		done:   make(chan struct{}),
	}
	go reporter.run()
	return reporter
}

func (r *taskEventReporter) Emit(_ context.Context, event executor.Event) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if !r.closed {
		select {
		case r.queue <- event:
		default:
		}
	}
	r.mu.Unlock()
	return nil
}

func (r *taskEventReporter) Close(ctx context.Context) {
	if r == nil {
		return
	}
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		close(r.queue)
		r.mu.Unlock()
	})
	if ctx == nil {
		<-r.done
		return
	}
	select {
	case <-r.done:
	case <-ctx.Done():
	}
}

func (r *taskEventReporter) run() {
	defer close(r.done)
	for {
		event, ok := <-r.queue
		if !ok {
			return
		}
		batch := []executor.Event{event}
		timer := time.NewTimer(taskEventFlushDelay)
		batch = r.drainBatch(batch, timer)
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		r.report(batch)
	}
}

func (r *taskEventReporter) drainBatch(batch []executor.Event, timer *time.Timer) []executor.Event {
	for len(batch) < taskEventBatchSize {
		select {
		case event, ok := <-r.queue:
			if !ok {
				return batch
			}
			batch = append(batch, event)
		case <-timer.C:
			return batch
		}
	}
	return batch
}

func (r *taskEventReporter) report(events []executor.Event) {
	if len(events) == 0 {
		return
	}
	req := &task.ReportTaskEventReq{
		TaskID:     r.assign.TaskID,
		Generation: r.assign.Generation,
		Attempt:    r.assign.Attempt,
		LeaseID:    r.assign.LeaseID,
		Events:     make([]task.TaskLogEvent, 0, len(events)),
	}
	for _, event := range events {
		req.Events = append(req.Events, r.mapper.mapEvent(event))
	}
	for attempt := 0; attempt < 3; attempt++ {
		ctx, cancel := protocol.NewStepContext(context.Background(), protocol.DefaultStepRPCTimeout)
		resp, err := r.client.ReportTaskEvent(ctx, req)
		cancel()
		if err == nil {
			if resp != nil && !resp.Accepted {
				return
			}
			return
		}
		if attempt == 2 {
			return
		}
		time.Sleep(time.Duration(attempt+1) * 20 * time.Millisecond)
	}
}

type fanoutEventSink struct {
	primary   executor.EventSink
	secondary executor.EventSink
}

func (s fanoutEventSink) Emit(ctx context.Context, event executor.Event) error {
	var firstErr error
	if s.primary != nil {
		firstErr = s.primary.Emit(ctx, event)
	}
	if s.secondary != nil {
		_ = s.secondary.Emit(ctx, event)
	}
	return firstErr
}
