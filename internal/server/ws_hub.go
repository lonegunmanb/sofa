package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/dapr/go-sdk/service/common"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/brand"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

// defaultWSClientBuffer is deliberately generous: a dashboard that pauses briefly (tab switch,
// GC, mobile radio wake-up) must ride out a streaming burst instead of being disconnected.
const defaultWSClientBuffer = 512

// WSEvent is the unified live event envelope streamed over /api/v1/ws.
type WSEvent struct {
	Topic     string          `json:"topic"`
	Type      string          `json:"type,omitempty"`
	RunID     string          `json:"run_id,omitempty"`
	NodeAddr  string          `json:"node_addr,omitempty"`
	Epoch     uint64          `json:"epoch,omitempty"`
	Timestamp time.Time       `json:"timestamp"`
	Payload   json.RawMessage `json:"payload"`
}

type wsClient struct {
	runID string
	// topics is the subscriber's topic whitelist; nil means "every topic".
	topics map[string]struct{}
	ch     chan []byte
	cancel context.CancelFunc
}

// parseWSTopics parses the ?topics= query grammar: comma separated names, surrounding whitespace
// ignored, empty entries dropped. An empty result means "all topics" and is returned as nil.
func parseWSTopics(raw string) map[string]struct{} {
	var topics map[string]struct{}
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		if topics == nil {
			topics = make(map[string]struct{}, 2)
		}
		topics[name] = struct{}{}
	}
	return topics
}

// WSHub fans out Dapr PubSub events to global and run_id-filtered WebSocket subscribers.
type WSHub struct {
	mu         sync.RWMutex
	clients    map[*wsClient]struct{}
	closed     bool
	bufferSize int

	qcVerdictMu sync.RWMutex
	onQCVerdict func(context.Context, mcpserver.QCVerdictEventInput)
}

// NewWSHub constructs a thread-safe WebSocket fan-out hub with bounded per-client buffers.
func NewWSHub(bufferSize int) *WSHub {
	if bufferSize <= 0 {
		bufferSize = defaultWSClientBuffer
	}
	return &WSHub{
		clients:    make(map[*wsClient]struct{}),
		bufferSize: bufferSize,
	}
}

func (h *WSHub) subscribe(runID string, topics map[string]struct{}, cancel context.CancelFunc) (*wsClient, <-chan []byte, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, nil, false
	}
	c := &wsClient{
		runID:  strings.TrimSpace(runID),
		topics: topics,
		ch:     make(chan []byte, h.bufferSize),
		cancel: cancel,
	}
	h.clients[c] = struct{}{}
	return c, c.ch, true
}

func (h *WSHub) unsubscribe(c *wsClient) {
	if c == nil {
		return
	}
	h.mu.Lock()
	if _, ok := h.clients[c]; ok {
		delete(h.clients, c)
		close(c.ch)
	}
	h.mu.Unlock()
}

// Publish broadcasts ev to all matching subscribers without blocking on slow clients.
func (h *WSHub) Publish(ev WSEvent) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return
	}

	var slow []*wsClient
	h.mu.RLock()
	if h.closed {
		h.mu.RUnlock()
		return
	}
	for c := range h.clients {
		if c.runID != "" && c.runID != ev.RunID {
			continue
		}
		if !c.wantsTopic(ev.Topic) {
			continue
		}
		select {
		case c.ch <- raw:
		default:
			// Streamed deltas are individually disposable: dropping the overflow keeps the
			// dashboard connected and it re-syncs from the REST snapshot instead.
			if isDroppableStreamingFrame(ev) {
				continue
			}
			slow = append(slow, c)
		}
	}
	h.mu.RUnlock()

	for _, c := range slow {
		if c.cancel != nil {
			c.cancel()
		}
	}
	if ev.Topic == runner.EventsTopic && ev.Type == runner.QCVerdictSummaryKind {
		h.scheduleQCVerdictFrame(ev)
	}
}

// scheduleQCVerdictFrame copies the payload bytes and moves all verdict frame decoding and
// conversion off Publish's delivery path.
func (h *WSHub) scheduleQCVerdictFrame(ev WSEvent) {
	payload := append(json.RawMessage(nil), ev.Payload...)
	frame := ev
	frame.Payload = payload
	go h.observeQCVerdictFrame(frame)
}

func (h *WSHub) observeQCVerdictFrame(ev WSEvent) {
	var frame struct {
		RunID     string     `json:"run_id"`
		NodeAddr  string     `json:"node_addr"`
		Epoch     uint64     `json:"epoch"`
		Text      string     `json:"text"`
		Timestamp *time.Time `json:"timestamp"`
	}
	if err := json.Unmarshal(ev.Payload, &frame); err != nil {
		return
	}
	runID := frame.RunID
	if runID == "" {
		runID = ev.RunID
	}
	nodeAddr := frame.NodeAddr
	if nodeAddr == "" {
		nodeAddr = ev.NodeAddr
	}
	epoch := frame.Epoch
	if epoch == 0 {
		epoch = ev.Epoch
	}
	ts := ev.Timestamp
	if frame.Timestamp != nil && !frame.Timestamp.IsZero() {
		ts = frame.Timestamp.UTC()
	}
	h.observeQCVerdict(runID, nodeAddr, epoch, ts, frame.Text)
}

// wantsTopic reports whether the subscriber subscribed to topic; a nil whitelist accepts all.
func (c *wsClient) wantsTopic(topic string) bool {
	if len(c.topics) == 0 {
		return true
	}
	_, ok := c.topics[topic]
	return ok
}

// isDroppableStreamingFrame classifies high-frequency node-log streaming frames, which may be
// dropped under backpressure because they are individually replaceable by the next frame or the
// node-log REST tail.
func isDroppableStreamingFrame(ev WSEvent) bool {
	switch ev.Topic {
	case runner.SidecarEventsTopic:
		// Only the incremental sidecar frames are disposable: the control frames carry the turn
		// lifecycle and the final scrubbed answer, so they must never be dropped.
		return ev.Type == runner.SidecarEventDelta || ev.Type == runner.SidecarEventReasoningDelta
	case runner.EventsTopic:
		return strings.HasSuffix(ev.Type, "_delta") || ev.Type == "tool_shell_output"
	default:
		return false
	}
}

// Close closes all active subscriber streams.
func (h *WSHub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	clients := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
		delete(h.clients, c)
		close(c.ch)
	}
	h.mu.Unlock()

	for _, c := range clients {
		if c.cancel != nil {
			c.cancel()
		}
	}
}

// SetOnQCVerdict registers the best-effort observer invoked for each qc_verdict_summary node log.
// The callback runs asynchronously and must never call RunActor RPCs synchronously.
func (h *WSHub) SetOnQCVerdict(fn func(context.Context, mcpserver.QCVerdictEventInput)) {
	h.qcVerdictMu.Lock()
	h.onQCVerdict = fn
	h.qcVerdictMu.Unlock()
}

func (h *WSHub) qcVerdictObserver() func(context.Context, mcpserver.QCVerdictEventInput) {
	h.qcVerdictMu.RLock()
	fn := h.onQCVerdict
	h.qcVerdictMu.RUnlock()
	return fn
}

// HandlePubSubEvent normalizes raw Dapr PubSub payloads from sofa-events, sofa.run.events or
// sofa.worker.events and fans them out.
func (h *WSHub) HandlePubSubEvent(_ context.Context, topic string, rawData []byte) error {
	trimmed := strings.TrimSpace(string(rawData))
	if trimmed == "" {
		return nil
	}
	if topic == brand.DefaultSofa().WorkerEventsTopic() {
		return h.handleWorkerLifecycleEvent(topic, trimmed)
	}
	if topic == runner.SidecarEventsTopic {
		return h.handleSidecarEvent(topic, trimmed)
	}
	if topic == run.DefaultSystemEventsTopic {
		return h.handleSystemPauseStatusEvent(topic, trimmed)
	}
	var meta struct {
		RunID     string     `json:"run_id"`
		NodeAddr  string     `json:"node_addr"`
		Epoch     uint64     `json:"epoch"`
		Kind      string     `json:"kind"`
		Status    string     `json:"status"`
		Timestamp *time.Time `json:"timestamp"`
		UpdatedAt *time.Time `json:"updated_at"`
	}
	if err := json.Unmarshal([]byte(trimmed), &meta); err != nil {
		return fmt.Errorf("server: decode pubsub event on %q: %w", topic, err)
	}
	evType := meta.Kind
	if evType == "" && meta.Status != "" {
		evType = "run_status:" + meta.Status
	}
	ts := time.Now().UTC()
	if meta.Timestamp != nil && !meta.Timestamp.IsZero() {
		ts = meta.Timestamp.UTC()
	} else if meta.UpdatedAt != nil && !meta.UpdatedAt.IsZero() {
		ts = meta.UpdatedAt.UTC()
	}

	h.Publish(WSEvent{
		Topic:     topic,
		Type:      evType,
		RunID:     meta.RunID,
		NodeAddr:  meta.NodeAddr,
		Epoch:     meta.Epoch,
		Timestamp: ts,
		Payload:   json.RawMessage(trimmed),
	})
	return nil
}

// handleSystemPauseStatusEvent fans an authoritative global pause/resume progress snapshot out to
// WebSocket subscribers as a system_pause_changed frame.
func (h *WSHub) handleSystemPauseStatusEvent(topic, trimmed string) error {
	if !json.Valid([]byte(trimmed)) {
		return fmt.Errorf("server: decode system pause event on %q: invalid json", topic)
	}
	ts := time.Now().UTC()
	var meta struct {
		UpdatedAt time.Time `json:"updated_at"`
	}
	if err := json.Unmarshal([]byte(trimmed), &meta); err == nil && !meta.UpdatedAt.IsZero() {
		ts = meta.UpdatedAt.UTC()
	}
	h.Publish(WSEvent{
		Topic:     topic,
		Type:      "system_pause_changed",
		Timestamp: ts,
		Payload:   json.RawMessage(trimmed),
	})
	return nil
}

// observeQCVerdict forwards a qc_verdict_summary node log to the registered observer without
// blocking the PubSub delivery goroutine.
func (h *WSHub) observeQCVerdict(runID, nodeAddr string, epoch uint64, ts time.Time, text string) {
	observer := h.qcVerdictObserver()
	if observer == nil {
		return
	}
	summary, ok := runner.ParseQCRoundVerdictSummary(text)
	if !ok {
		return
	}
	issues := make([]mcpserver.QCVerdictIssueInput, 0, len(summary.Issues))
	for _, issue := range summary.Issues {
		issues = append(issues, mcpserver.QCVerdictIssueInput{
			ID:        issue.ID,
			Criterion: issue.Criterion,
			Code:      issue.Code,
			Severity:  issue.Severity,
			Message:   issue.Message,
			Path:      issue.Path,
		})
	}
	observedAt := summary.Timestamp
	if observedAt.IsZero() {
		observedAt = ts
	}
	input := mcpserver.QCVerdictEventInput{
		RunID:                     runID,
		NodeAddr:                  nodeAddr,
		VerdictID:                 strings.TrimSpace(summary.VerdictID),
		Epoch:                     epoch,
		Round:                     summary.Round,
		Decision:                  summary.Decision,
		Summary:                   summary.Summary,
		BlockerCount:              summary.BlockerCount,
		NitCount:                  summary.NitCount,
		OriginalDecision:          summary.OriginalDecision,
		TriagedDowngrades:         summary.TriagedDowngrades,
		TriageDowngradedIDs:       append([]string(nil), summary.TriageDowngradedIDs...),
		QCCircuitBroken:           summary.QCCircuitBroken,
		ConsecutivePedanticRounds: summary.ConsecutivePedanticRounds,
		Issues:                    issues,
		Timestamp:                 observedAt,
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		observer(ctx, input)
	}()
}

// handleWorkerLifecycleEvent fans one sofa.worker.events payload out. The registry only ever emits
// one of four kinds with a frozen shape, so the frame is projected explicitly instead of through the
// polymorphic run/daemon decoder: a worker frame is never run-status shaped.
func (h *WSHub) handleWorkerLifecycleEvent(topic, trimmed string) error {
	var ev registry.WorkerLifecycleEvent
	if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
		return fmt.Errorf("server: decode worker lifecycle event on %q: %w", topic, err)
	}
	ts := ev.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	runID, nodeAddr := "", ""
	// Only task_started carries a run scope, so only it may satisfy a ?run_id= subscription.
	if ev.Kind == registry.WorkerEventTaskStarted {
		runID, nodeAddr = ev.RunID, ev.NodeAddr
	}
	h.Publish(WSEvent{
		Topic:     topic,
		Type:      ev.Kind,
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Timestamp: ts.UTC(),
		Payload:   json.RawMessage(trimmed),
	})
	return nil
}

// handleSidecarEvent fans one sofa.node.sidecar payload out. Sidecar traffic is delta-granular and
// lives on its own topic, so it is projected explicitly: SidecarEvent.Kind becomes the WSEvent type
// and the run scope is always the emitting node's run.
func (h *WSHub) handleSidecarEvent(topic, trimmed string) error {
	var ev runner.SidecarEvent
	if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
		return fmt.Errorf("server: decode sidecar event on %q: %w", topic, err)
	}
	ts := ev.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	var epoch uint64
	if ev.Epoch > 0 {
		epoch = uint64(ev.Epoch)
	}
	h.Publish(WSEvent{
		Topic:     topic,
		Type:      ev.Kind,
		RunID:     ev.RunID,
		NodeAddr:  ev.NodeAddr,
		Epoch:     epoch,
		Timestamp: ts.UTC(),
		Payload:   json.RawMessage(trimmed),
	})
	return nil
}

// observeForEvents maps one raw pubsub frame onto the ingestor's projections. It is deliberately
// best-effort: the journal is an observability sidecar, not a control-plane dependency, so a decode
// or actor error is swallowed instead of redelivering the whole topic message.
func (s *Server) observeForEvents(ctx context.Context, topic string, rawData []byte) {
	if s.mcpEvents == nil {
		return
	}
	switch topic {
	case runner.SidecarEventsTopic:
		// The read-only sidecar conversation is live, delta-granular and never archived, so it must
		// never append to the SEP-3415 journal.
		return
	case daemonEventsTopicName:
		var frame struct {
			Kind                string     `json:"kind"`
			RunID               string     `json:"run_id"`
			NodeAddr            string     `json:"node_addr"`
			Epoch               uint64     `json:"epoch"`
			TimelineSeq         int64      `json:"timeline_seq"`
			EntryID             string     `json:"entry_id"`
			EventID             string     `json:"event_id"`
			WaitForConfirmation bool       `json:"wait_for_confirmation"`
			Timestamp           *time.Time `json:"timestamp"`
		}
		if err := json.Unmarshal(rawData, &frame); err != nil || frame.Kind != "board_message" {
			return
		}
		obs := mcpserver.BoardMessageObservation{
			RunID:               frame.RunID,
			NodeAddr:            frame.NodeAddr,
			Epoch:               frame.Epoch,
			TimelineSeq:         frame.TimelineSeq,
			EventID:             frame.EventID,
			EntryID:             frame.EntryID,
			WaitForConfirmation: frame.WaitForConfirmation,
		}
		if frame.Timestamp != nil {
			obs.Timestamp = frame.Timestamp.UTC()
		}
		_ = s.mcpEvents.ObserveBoardMessage(ctx, obs)
	case brand.DefaultSofa().WorkerEventsTopic():
		var frame registry.WorkerLifecycleEvent
		if err := json.Unmarshal(rawData, &frame); err != nil {
			return
		}
		_ = s.mcpEvents.ObserveWorkerEvent(ctx, frame)
	case run.DefaultRunEventsTopic:
		// Never call Backend.GetRunState / ListDecisions synchronously on the Dapr PubSub HTTP
		// delivery goroutine: RunActor publishes sofa.run.events while holding Dapr's single-
		// threaded actor turn lock (reentrancy is disabled), so a synchronous GetRunState call
		// after invalidateRunCache deadlocks the actor turn.
		s.enqueueRunObservation(rawData)
	}
}

const runObservationTimeout = 15 * time.Second

// enqueueRunObservation coalesces run-level observation work by run_id and schedules it on a
// background worker bounded by the server's stop lifecycle.
func (s *Server) enqueueRunObservation(rawData []byte) {
	if s.mcpEvents == nil || s.cfg.Backend == nil {
		return
	}
	var meta struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal(rawData, &meta); err != nil || strings.TrimSpace(meta.RunID) == "" {
		return
	}
	runID := strings.TrimSpace(meta.RunID)
	copied := bytes.Clone(rawData)

	s.runObsMu.Lock()
	if s.runObsClosed {
		s.runObsMu.Unlock()
		return
	}
	if s.runObsPending == nil {
		s.runObsPending = make(map[string][]byte)
		s.runObsWake = make(chan struct{}, 1)
		s.runObsCtx, s.runObsCancel = context.WithCancel(context.Background())
		s.runObsDone = make(chan struct{})
		go s.runObservationLoop()
	}
	if _, exists := s.runObsPending[runID]; !exists {
		s.runObsOrder = append(s.runObsOrder, runID)
	}
	s.runObsPending[runID] = copied
	wake := s.runObsWake
	s.runObsMu.Unlock()

	select {
	case wake <- struct{}{}:
	default:
	}
}

func (s *Server) runObservationLoop() {
	defer close(s.runObsDone)
	for {
		payload, ok := s.popRunObservation()
		if ok {
			obsCtx, cancel := context.WithTimeout(s.runObsCtx, runObservationTimeout)
			obs, err := s.runObservation(obsCtx, payload)
			if err == nil {
				_ = s.mcpEvents.ObserveRun(obsCtx, obs)
			}
			cancel()
			continue
		}
		select {
		case <-s.runObsCtx.Done():
			return
		case <-s.runObsWake:
		}
	}
}

func (s *Server) popRunObservation() ([]byte, bool) {
	s.runObsMu.Lock()
	defer s.runObsMu.Unlock()
	if s.runObsClosed || len(s.runObsOrder) == 0 {
		return nil, false
	}
	runID := s.runObsOrder[0]
	s.runObsOrder = s.runObsOrder[1:]
	payload, ok := s.runObsPending[runID]
	delete(s.runObsPending, runID)
	return payload, ok
}

// stopRunObserver cancels and drains the async run-event observer. It is idempotent and safe when
// no run events were ever enqueued.
func (s *Server) stopRunObserver() {
	s.runObsMu.Lock()
	s.runObsClosed = true
	cancel := s.runObsCancel
	done := s.runObsDone
	s.runObsPending = nil
	s.runObsOrder = nil
	s.runObsMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// runObservation builds the minimal run projection the ingestor diffs. Card question, context and
// widget HTML are intentionally never copied: they must not be able to reach an event payload.
func (s *Server) runObservation(ctx context.Context, rawData []byte) (mcpserver.RunObservation, error) {
	var meta struct {
		RunID  string `json:"run_id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(rawData, &meta); err != nil || strings.TrimSpace(meta.RunID) == "" {
		return mcpserver.RunObservation{}, errRunObservationUnavailable
	}
	if s.cfg.Backend == nil {
		return mcpserver.RunObservation{}, errRunObservationUnavailable
	}
	// DELETING and DELETED must never be masked by the active-run TTL: an async (no_wait) deletion
	// publishes DELETING before the cleanup finishes, and the DELETED transition has to be visible to
	// the event journal, otherwise `sofa events watch` never sees the run terminate.
	if status := run.RunStatus(strings.ToUpper(strings.TrimSpace(meta.Status))); status == run.RunStatusDeleting || status == run.RunStatusDeleted {
		if invalidator, ok := s.cfg.Backend.(RunCacheInvalidator); ok {
			invalidator.InvalidateRun(meta.RunID)
		}
	}
	state, err := s.cfg.Backend.GetRunState(ctx, meta.RunID)
	if err != nil || state == nil {
		return mcpserver.RunObservation{}, errRunObservationUnavailable
	}
	obs := mcpserver.RunObservation{
		RunID:     meta.RunID,
		Namespace: state.Namespace,
		Status:    string(state.Status),
		PlanSHA:   state.PlanSHA256,
	}
	for _, nodeState := range state.Nodes {
		addr := strings.TrimSpace(nodeState.CanonicalAddress)
		if addr == "" {
			addr = strings.TrimSpace(nodeState.Address)
		}
		obs.Nodes = append(obs.Nodes, mcpserver.NodeObservation{
			NodeAddr:   addr,
			NodeKind:   nodeState.Kind,
			Status:     string(nodeState.Status),
			Epoch:      nodeState.CurrentEpoch,
			WorkBranch: nodeState.WorkBranch,
			// The error message is a run summary field, not card text, so it is safe to project.
			ErrorMessage: nodeState.ErrorMessage,
			// The Run snapshot carries the execution epoch, and every rework bumps it by one, so the
			// rework count is derived instead of paying a per-node Actor read just to observe it.
			ReworkCount: clampEpochToInt(nodeState.CurrentEpoch) - 1,
		})
	}
	// A run with no cards yet answers an empty page. A failed read is not an empty page: treating it
	// as one would forget the pending cards this process already knew about and silently drop their
	// later resolution, so the observation is skipped and the previous state survives.
	decisions, err := s.cfg.Backend.ListDecisions(ctx, meta.RunID, &run.ListDecisionsReq{})
	if err != nil {
		return mcpserver.RunObservation{}, errRunObservationUnavailable
	}
	if decisions != nil {
		for _, card := range decisions.Decisions {
			obs.Decisions = append(obs.Decisions, mcpserver.DecisionObservation{
				CardID:    card.CardID,
				NodeAddr:  card.NodeAddr,
				Kind:      string(card.Kind),
				Category:  string(card.Category),
				Tags:      append([]string(nil), card.Tags...),
				HasWidget: card.HasWidget || card.WidgetBlobKey != "" || card.WidgetHTML != "",
				Status:    string(card.Status),
			})
		}
	}
	return obs, nil
}

// pubSubSubscription is one internal-topic handler registration.
type pubSubSubscription struct {
	topic  string
	route  string
	handle func(ctx context.Context, e *common.TopicEvent) (bool, error)
}

// pubSubSubscriptions is the internal topic table: sofa-events, sofa.run.events, the Stage 9 Track E
// worker lifecycle topic, and (when a relay bus is configured) the actor outbox/wake topics. It is a
// separate function so the wiring is unit-testable without standing up a Dapr service.
func (s *Server) pubSubSubscriptions() []pubSubSubscription {
	subs := []pubSubSubscription{
		{topic: runner.EventsTopic, route: "/pubsub/sofa-events", handle: func(ctx context.Context, e *common.TopicEvent) (bool, error) {
			return false, s.HandlePubSubEvent(ctx, runner.EventsTopic, e.RawData)
		}},
		{topic: run.DefaultRunEventsTopic, route: "/pubsub/sofa-run-events", handle: func(ctx context.Context, e *common.TopicEvent) (bool, error) {
			return false, s.HandlePubSubEvent(ctx, run.DefaultRunEventsTopic, e.RawData)
		}},
		// One handler serves both sinks on the SOFA brand worker topic: HandlePubSubEvent fans the
		// frame out to /api/v1/ws and journals it through observeForEvents, so a WebSocket
		// subscriber and a SEP-3415 poller see the same worker transition. The nib client bridge
		// normalizes a remote nib.worker.events frame onto this SOFA topic before delivery.
		{topic: brand.DefaultSofa().WorkerEventsTopic(), route: "/pubsub/sofa-worker-events", handle: func(ctx context.Context, e *common.TopicEvent) (bool, error) {
			return false, s.HandlePubSubEvent(ctx, brand.DefaultSofa().WorkerEventsTopic(), e.RawData)
		}},
		// The read-only sidecar conversation rides its own topic: it is delta-granular, lossy by
		// design and never shares the node log topic.
		{topic: runner.SidecarEventsTopic, route: "/pubsub/sofa-node-sidecar", handle: func(ctx context.Context, e *common.TopicEvent) (bool, error) {
			return false, s.HandlePubSubEvent(ctx, runner.SidecarEventsTopic, e.RawData)
		}},
		// Authoritative global pause/resume progress broadcast by OperatorActor so connected
		// dashboards converge on background target outcomes without a manual reload.
		{topic: run.DefaultSystemEventsTopic, route: "/pubsub/sofa-system-events", handle: func(ctx context.Context, e *common.TopicEvent) (bool, error) {
			return false, s.HandlePubSubEvent(ctx, run.DefaultSystemEventsTopic, e.RawData)
		}},
		{topic: task.TopicTaskLogs, route: "/pubsub/nib-task-logs", handle: func(ctx context.Context, e *common.TopicEvent) (bool, error) {
			return false, s.HandlePubSubEvent(ctx, task.TopicTaskLogs, e.RawData)
		}},
	}
	if s.cfg.RelayBus != nil {
		subs = append(subs,
			pubSubSubscription{topic: protocol.TopicActorBus, route: "/pubsub/sofa-actor-bus", handle: s.cfg.RelayBus.HandleOutboxEvent},
			pubSubSubscription{topic: protocol.TopicActorWake, route: "/pubsub/sofa-actor-wake", handle: s.cfg.RelayBus.HandleWakeEvent},
		)
	}
	return subs
}

// registerPubSubHandlers subscribes the internal Dapr service to every pubSubSubscriptions entry.
// Every handler is mounted on the internal callback service only.
func (s *Server) registerPubSubHandlers(svc common.Service) error {
	subs := s.pubSubSubscriptions()
	for _, sub := range subs {
		handler := sub.handle
		if err := svc.AddTopicEventHandler(&common.Subscription{
			PubsubName: daprhost.PubSubComponentName,
			Topic:      sub.topic,
			Route:      sub.route,
		}, func(ctx context.Context, e *common.TopicEvent) (bool, error) {
			if e == nil {
				return false, nil
			}
			return handler(ctx, e)
		}); err != nil {
			return fmt.Errorf("server: subscribe topic %q: %w", sub.topic, err)
		}
	}
	return nil
}

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	var subprotocols []string
	if s.cfg.APIToken != "" {
		tok, offerSofaV1, hasToken := extractWebSocketAuth(r)
		if !hasToken || !constantTimeEqual(tok, s.cfg.APIToken) {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if offerSofaV1 {
			subprotocols = []string{WebSocketSubprotocol}
		}
	} else {
		_, offerSofaV1, _ := extractWebSocketAuth(r)
		if offerSofaV1 {
			subprotocols = []string{WebSocketSubprotocol}
		}
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: subprotocols,
	})
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()

	connCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	runID := strings.TrimSpace(q.Get("run_id"))
	topics := parseWSTopics(q.Get("topics"))
	client, ch, ok := s.hub.subscribe(runID, topics, cancel)
	if !ok {
		_ = conn.Close(websocket.StatusGoingAway, "server shutting down")
		return
	}
	defer s.hub.unsubscribe(client)

	// Drain client control/incoming frames so pings, pongs, and close frames are processed promptly.
	go func() {
		defer cancel()
		for {
			if _, _, err := conn.Read(connCtx); err != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-connCtx.Done():
			_ = conn.Close(websocket.StatusNormalClosure, "")
			return
		case msg, open := <-ch:
			if !open {
				_ = conn.Close(websocket.StatusGoingAway, "hub closed")
				return
			}
			writeCtx, writeCancel := context.WithTimeout(connCtx, 5*time.Second)
			wErr := conn.Write(writeCtx, websocket.MessageText, msg)
			writeCancel()
			if wErr != nil {
				return
			}
		}
	}
}
