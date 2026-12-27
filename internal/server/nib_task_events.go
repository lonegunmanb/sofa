package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/brand"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
)

const (
	nibTaskEventMaxTasks         = 512
	nibTaskEventMaxPerTask       = 2048
	nibTaskEventBridgeInitial    = 100 * time.Millisecond
	nibTaskEventBridgeMaxBackoff = 2 * time.Second
)

// NibTaskEventReader is the optional nib/client surface used for authoritative event history.
type NibTaskEventReader interface {
	ListTaskEvents(ctx context.Context, taskID string, generation uint64, tailLines int) (*task.ListTaskEventsResp, error)
}

// NibTaskEventWatcher is the optional nib/client surface used for live event ingestion.
type NibTaskEventWatcher interface {
	WatchTaskEvents(ctx context.Context) (nibclient.TaskEventStream, error)
}

type nibTaskEventQuery struct {
	Found      bool
	Generation uint64
	Events     []task.TaskEvent
	Truncated  bool
}

type nibTaskHistoryScope struct {
	TaskID        string
	RunID         string
	CanonicalAddr string
	OriginalAddr  string
	Generation    uint64
	Epoch         uint64
}

type nibTaskActiveFence struct {
	Attempt uint64
	LeaseID string
}

type nibNodeLogPage struct {
	Lines     []string
	Epoch     uint64
	HasEpoch  bool
	Truncated bool
}

type taskEventPayloadFields struct {
	Kind          string                     `json:"kind"`
	Text          string                     `json:"text"`
	Result        json.RawMessage            `json:"result,omitempty"`
	Error         string                     `json:"error"`
	FailureReason string                     `json:"failure_reason"`
	PauseReason   string                     `json:"pause_reason"`
	ToolCallID    string                     `json:"tool_call_id"`
	ToolName      string                     `json:"tool_name"`
	SessionRole   string                     `json:"session_role"`
	Round         int                        `json:"round"`
	SessionID     string                     `json:"session_id"`
	Model         string                     `json:"model"`
	Usage         *harnessruntime.TokenUsage `json:"usage"`
}

func (s *Server) nibTaskEventLog() *task.TaskEventBuffer {
	if s == nil {
		return nil
	}
	s.taskEventsOnce.Do(func() {
		if s.taskEvents == nil {
			s.taskEvents = task.NewTaskEventBuffer(nibTaskEventMaxTasks, nibTaskEventMaxPerTask)
		}
	})
	return s.taskEvents
}

func (s *Server) nibTaskEventClock() time.Time {
	if s != nil && s.cfg.Clock != nil {
		return s.cfg.Clock().UTC()
	}
	return time.Now().UTC()
}

func (s *Server) handleNibTaskEvent(ctx context.Context, event task.TaskEvent) error {
	if s == nil {
		return nil
	}
	stored, accepted := s.nibTaskEventLog().Append(event, s.nibTaskEventClock())
	if !accepted {
		return nil
	}
	s.nibProxy().invalidateTask(stored.TaskID)
	if stored.Type == task.TaskEventTaskStarted || stored.Type == "sofa.worker.outcome" {
		s.invalidateRunCache(stored.RunID)
	}
	s.persistNibQCVerdictEvent(ctx, stored, "", "")
	s.publishNibTaskLog(stored)
	switch stored.Type {
	case task.TaskEventTaskStarted:
		s.publishNibTaskRunningStatus(stored)
	case "sofa.worker.outcome":
		s.handleNibWorkerOutcomeDecision(ctx, stored)
		s.publishNibWorkerOutcomeStatus(stored)
	}
	return nil
}

type nibWorkerOutcomeStatus struct {
	Status        string `json:"status"`
	OutcomeStatus string `json:"outcome_status"`
}

// publishNibWorkerOutcomeStatus publishes the terminal node_status frame immediately for nib
// worker outcomes so the run detail view updates without waiting for reconcile.
func (s *Server) publishNibWorkerOutcomeStatus(event task.TaskEvent) {
	if s == nil || len(event.Payload) == 0 {
		return
	}
	var payload nibWorkerOutcomeStatus
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return
	}
	status, ok := nibWorkerOutcomeNodeStatus(payload)
	if !ok || status == run.StatusWaitingHuman {
		// WAITING_HUMAN is published by handleNibWorkerOutcomeDecision after persisting the card.
		return
	}
	s.publishNibTaskStatus(event, status)
}

func nibWorkerOutcomeNodeStatus(payload nibWorkerOutcomeStatus) (run.NodeStatus, bool) {
	if status, ok := outcomeStatusToNodeStatus(payload.OutcomeStatus); ok {
		return status, true
	}
	return taskStatusToNodeStatus(payload.Status)
}

func outcomeStatusToNodeStatus(raw string) (run.NodeStatus, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(runner.StatusSucceeded), "success":
		return run.StatusSucceeded, true
	case string(runner.StatusFailed), "failure":
		return run.StatusFailed, true
	case string(runner.StatusWaitingHuman):
		return run.StatusWaitingHuman, true
	case string(runner.StatusPaused):
		return run.StatusPaused, true
	case string(runner.StatusFallbackTriggered), "fallback":
		return run.StatusFallbackTriggered, true
	default:
		return "", false
	}
}

func taskStatusToNodeStatus(raw string) (run.NodeStatus, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case string(run.StatusSucceeded):
		return run.StatusSucceeded, true
	case string(run.StatusFailed):
		return run.StatusFailed, true
	case string(run.StatusWaitingHuman):
		return run.StatusWaitingHuman, true
	case string(run.StatusPaused):
		return run.StatusPaused, true
	case string(run.StatusFallbackTriggered):
		return run.StatusFallbackTriggered, true
	default:
		return "", false
	}
}

func (s *Server) handleNibTaskLogsPayload(ctx context.Context, raw []byte) error {
	var event task.TaskEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return fmt.Errorf("server: decode nib task event on %q: %w", task.TopicTaskLogs, err)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return s.handleNibTaskEvent(ctx, event)
}

func (s *Server) publishNibTaskLog(event task.TaskEvent) {
	if s == nil || s.hub == nil {
		return
	}
	logEvent := taskEventToDaemonLog(event)
	raw, err := json.Marshal(logEvent)
	if err != nil {
		return
	}
	s.hub.Publish(WSEvent{
		Topic:     runner.EventsTopic,
		Type:      logEvent.Kind,
		RunID:     logEvent.RunID,
		NodeAddr:  logEvent.NodeAddr,
		Epoch:     logEvent.Epoch,
		Timestamp: logEvent.Timestamp,
		Payload:   raw,
	})
}

func (s *Server) publishNibTaskRunningStatus(event task.TaskEvent) {
	s.publishNibTaskStatus(event, run.StatusRunning)
}

// publishNodeStatus broadcasts a node_status frame on sofa.run.events for decision-driven
// transitions (for example WAITING_HUMAN -> QUEUED_SLOT after an auto-resume) that do not pass
// through the nib task event log.
func (s *Server) publishNodeStatus(runID, nodeAddr string, status run.NodeStatus, epoch uint64) {
	if s == nil || strings.TrimSpace(runID) == "" || strings.TrimSpace(nodeAddr) == "" {
		return
	}
	s.publishNibTaskStatus(task.TaskEvent{
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     epoch,
		CreatedAt: s.nibTaskEventClock(),
	}, status)
}

func (s *Server) publishNibTaskStatus(event task.TaskEvent, status run.NodeStatus) {
	if s == nil || s.hub == nil || strings.TrimSpace(event.RunID) == "" || strings.TrimSpace(event.NodeAddr) == "" {
		return
	}
	payload, err := json.Marshal(struct {
		Kind     string `json:"kind"`
		RunID    string `json:"run_id"`
		NodeAddr string `json:"node_addr"`
		Status   string `json:"status"`
		Epoch    uint64 `json:"epoch"`
	}{
		Kind:     "node_status",
		RunID:    event.RunID,
		NodeAddr: event.NodeAddr,
		Status:   string(status),
		Epoch:    event.Epoch,
	})
	if err != nil {
		return
	}
	s.hub.Publish(WSEvent{
		Topic:     run.DefaultRunEventsTopic,
		Type:      "node_status",
		RunID:     event.RunID,
		NodeAddr:  event.NodeAddr,
		Epoch:     event.Epoch,
		Timestamp: taskEventTimestamp(event),
		Payload:   payload,
	})
}

func (s *Server) consumeNibWorkerClientFrame(frame nibclient.WSEvent) {
	topic := strings.TrimSpace(frame.Topic)
	sofaTopic := brand.DefaultSofa().WorkerEventsTopic()
	if topic != "" && topic != registry.DefaultWorkerEventsTopic && topic != sofaTopic {
		return
	}
	if len(frame.Payload) == 0 {
		return
	}
	_ = s.HandlePubSubEvent(context.Background(), sofaTopic, frame.Payload)
}

// hasEmbeddedWorkerPublisher reports whether this process co-locates the nib worker that
// publishes worker lifecycle events directly to SOFA PubSub. The CLI wires WorkerShutdownHandler
// only for the embedded work plane; external --nib-endpoint and distributed deployments leave it
// nil, so their remote worker events must be forwarded through the nib client bridge.
func (s *Server) hasEmbeddedWorkerPublisher() bool {
	return s != nil && s.cfg.WorkerShutdownHandler != nil
}

func (s *Server) consumeNibClientFrame(frame nibclient.WSEvent) {
	topic := strings.TrimSpace(frame.Topic)
	if topic == registry.DefaultWorkerEventsTopic || topic == brand.DefaultSofa().WorkerEventsTopic() {
		if !s.hasEmbeddedWorkerPublisher() {
			s.consumeNibWorkerClientFrame(frame)
		}
		return
	}
	if topic != "" && topic != task.TopicTaskLogs {
		return
	}
	var event task.TaskEvent
	if err := json.Unmarshal(frame.Payload, &event); err != nil {
		return
	}
	if strings.TrimSpace(event.RunID) == "" {
		event.RunID = frame.RunID
	}
	if strings.TrimSpace(event.NodeAddr) == "" {
		event.NodeAddr = frame.NodeAddr
	}
	if event.Epoch == 0 {
		event.Epoch = frame.Epoch
	}
	if event.CreatedAt.IsZero() {
		event.CreatedAt = frame.Timestamp
	}
	_ = s.handleNibTaskEvent(context.Background(), event)
}

func (s *Server) startNibTaskEventBridgeLocked() {
	if s == nil || s.nibProxy().client == nil {
		return
	}
	watcher, ok := s.nibProxy().client.(NibTaskEventWatcher)
	if !ok || s.taskBridgeCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.taskBridgeCancel = cancel
	s.taskBridgeDone = done
	go func() {
		defer close(done)
		s.runNibTaskEventBridge(ctx, watcher)
	}()
}

func (s *Server) runNibTaskEventBridge(ctx context.Context, watcher NibTaskEventWatcher) {
	delay := nibTaskEventBridgeInitial
	for ctx.Err() == nil {
		stream, err := watcher.WatchTaskEvents(ctx)
		if err == nil && stream != nil {
			delay = nibTaskEventBridgeInitial
			s.drainNibTaskEventStream(ctx, stream)
			stream.CloseNow()
		}
		if !sleepNibTaskBridge(ctx, delay) {
			return
		}
		delay *= 2
		if delay > nibTaskEventBridgeMaxBackoff {
			delay = nibTaskEventBridgeMaxBackoff
		}
	}
}

func (s *Server) drainNibTaskEventStream(ctx context.Context, stream nibclient.TaskEventStream) {
	for ctx.Err() == nil {
		frame, err := stream.Next(ctx)
		if err != nil {
			return
		}
		s.consumeNibClientFrame(frame)
	}
}

func sleepNibTaskBridge(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *Server) stopNibTaskEventBridge() {
	if s == nil {
		return
	}
	s.mu.Lock()
	cancel := s.taskBridgeCancel
	done := s.taskBridgeDone
	s.taskBridgeCancel = nil
	s.taskBridgeDone = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

func taskEventToDaemonLog(event task.TaskEvent) runner.LogEvent {
	fields := parseTaskEventPayload(event.Payload)
	kind := taskEventKind(event, fields)
	role := fields.SessionRole
	if role == "" && strings.HasPrefix(kind, "gatekeeper_") {
		role = "gatekeeper"
	}
	errText := fields.Error
	if errText == "" {
		errText = fields.FailureReason
	}
	if errText == "" {
		errText = fields.PauseReason
	}
	text := fields.Text
	if text == "" && kind == runner.QCVerdictSummaryKind && len(fields.Result) > 0 {
		// The finite structured transport preserves the public LogEvent.Text JSON contract.
		text = strings.TrimSpace(string(fields.Result))
	}
	return runner.LogEvent{
		Timestamp:   taskEventTimestamp(event),
		RunID:       event.RunID,
		NodeAddr:    event.NodeAddr,
		Epoch:       event.Epoch,
		ProcessID:   event.ProcessID,
		EventID:     event.EventID,
		Kind:        kind,
		ToolCallID:  fields.ToolCallID,
		ToolName:    fields.ToolName,
		Text:        text,
		Error:       errText,
		Usage:       fields.Usage,
		SessionRole: role,
		Round:       fields.Round,
		SessionID:   fields.SessionID,
		Model:       fields.Model,
	}
}

func taskEventTimestamp(event task.TaskEvent) time.Time {
	if event.CreatedAt.IsZero() {
		return time.Unix(0, 0).UTC()
	}
	return event.CreatedAt.UTC()
}

func parseTaskEventPayload(raw json.RawMessage) taskEventPayloadFields {
	if len(raw) == 0 {
		return taskEventPayloadFields{}
	}
	var fields taskEventPayloadFields
	if err := json.Unmarshal(raw, &fields); err == nil {
		return fields
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		fields.Text = text
		return fields
	}
	fields.Text = string(raw)
	return fields
}

func taskEventKind(event task.TaskEvent, fields taskEventPayloadFields) string {
	if kind := strings.TrimSpace(fields.Kind); kind != "" {
		return kind
	}
	kind := strings.TrimSpace(event.Type)
	if strings.HasPrefix(kind, "harness.") {
		return strings.TrimPrefix(kind, "harness.")
	}
	if kind == "" {
		return "log"
	}
	return kind
}

func (s *Server) queryNibTaskHistory(
	ctx context.Context,
	scope nibTaskHistoryScope,
	tailLines int,
) (nibTaskEventQuery, error) {
	scope.TaskID = strings.TrimSpace(scope.TaskID)
	if scope.TaskID == "" {
		return nibTaskEventQuery{}, nil
	}
	latestGeneration, localEvents, _ := s.nibTaskEventLog().List(scope.TaskID, 0, 0)
	localUsable := len(localEvents) > 0 && (scope.Generation == 0 || scope.Generation == latestGeneration)
	reader, ok := s.nibProxy().taskEventReader()
	if !ok {
		return localTaskEventQuery(scope, nil, latestGeneration, localEvents, localUsable, tailLines), nil
	}
	resp, err := reader.ListTaskEvents(ctx, scope.TaskID, scope.Generation, 0)
	if err != nil {
		if nibTaskEventNotFound(err) {
			return nibTaskEventQuery{}, nil
		}
		if localUsable {
			return localTaskEventQuery(scope, nil, latestGeneration, localEvents, true, tailLines), nil
		}
		return nibTaskEventQuery{}, err
	}
	if resp != nil && (len(resp.Events) > 0 || resp.Generation > 0) {
		snapshot := s.nibTaskFenceSnapshot(ctx, scope.TaskID, scope.Generation)
		return nibTaskQueryFromEnvelope(resp, scope, snapshot, localUsable, latestGeneration, localEvents, tailLines), nil
	}
	snapshot, err := s.nibTaskSnapshot(ctx, scope.TaskID, scope.Generation)
	if err != nil || snapshot == nil {
		return nibTaskEventQuery{}, err
	}
	if scope.Generation > 0 && snapshot.Generation > 0 && scope.Generation != snapshot.Generation {
		return nibTaskEventQuery{Found: true, Generation: snapshot.Generation}, nil
	}
	var events []task.TaskEvent
	if localUsable && (snapshot.Generation == 0 || latestGeneration == snapshot.Generation) {
		events = localEvents
	}
	normalized, clipped := normalizeTaskEventHistory(scope.TaskID, events, scope, activeFenceFromSnapshot(snapshot, scope.Generation))
	taskGeneration := snapshot.Generation
	if taskGeneration == 0 {
		taskGeneration = scope.Generation
	}
	return windowTaskEvents(taskGeneration, normalized, scope.Generation, tailLines, clipped), nil
}

func localTaskEventQuery(
	scope nibTaskHistoryScope,
	snapshot *task.GetTaskResp,
	latestGeneration uint64,
	localEvents []task.TaskEvent,
	localUsable bool,
	tailLines int,
) nibTaskEventQuery {
	if !localUsable {
		return nibTaskEventQuery{}
	}
	normalized, clipped := normalizeTaskEventHistory(scope.TaskID, localEvents, scope, activeFenceFromSnapshot(snapshot, scope.Generation))
	return windowTaskEvents(latestGeneration, normalized, scope.Generation, tailLines, clipped)
}

func nibTaskQueryFromEnvelope(
	resp *task.ListTaskEventsResp,
	scope nibTaskHistoryScope,
	snapshot *task.GetTaskResp,
	localUsable bool,
	latestGeneration uint64,
	localEvents []task.TaskEvent,
	tailLines int,
) nibTaskEventQuery {
	if resp == nil {
		return localTaskEventQuery(scope, snapshot, latestGeneration, localEvents, localUsable, tailLines)
	}
	if returnedTaskID := strings.TrimSpace(resp.TaskID); returnedTaskID != "" && returnedTaskID != scope.TaskID {
		return localTaskEventQuery(scope, snapshot, latestGeneration, localEvents, localUsable, tailLines)
	}
	if scope.Generation > 0 && resp.Generation > 0 && scope.Generation != resp.Generation {
		if localUsable {
			return localTaskEventQuery(scope, snapshot, latestGeneration, localEvents, true, tailLines)
		}
		return nibTaskEventQuery{Found: true, Generation: resp.Generation, Truncated: resp.Truncated}
	}
	events := resp.Events
	if localUsable && len(localEvents) > 0 && (resp.Generation == 0 || latestGeneration == resp.Generation) {
		merged := make([]task.TaskEvent, 0, len(resp.Events)+len(localEvents))
		merged = append(merged, resp.Events...)
		merged = append(merged, localEvents...)
		events = merged
	}
	normalized, clipped := normalizeTaskEventHistory(scope.TaskID, events, scope, activeFenceFromSnapshot(snapshot, scope.Generation))
	generation := responseTaskGeneration(resp, snapshot, scope)
	return windowTaskEvents(generation, normalized, scope.Generation, tailLines, resp.Truncated || clipped)
}

func responseTaskGeneration(resp *task.ListTaskEventsResp, snapshot *task.GetTaskResp, scope nibTaskHistoryScope) uint64 {
	if resp != nil && resp.Generation > 0 {
		return resp.Generation
	}
	if snapshot != nil && snapshot.Found && snapshot.Generation > 0 {
		return snapshot.Generation
	}
	return scope.Generation
}

func activeFenceFromSnapshot(snapshot *task.GetTaskResp, requestedGeneration uint64) nibTaskActiveFence {
	if snapshot == nil || !snapshot.Found {
		return nibTaskActiveFence{}
	}
	if requestedGeneration > 0 && snapshot.Generation > 0 && snapshot.Generation != requestedGeneration {
		return nibTaskActiveFence{}
	}
	return nibTaskActiveFence{Attempt: snapshot.Attempt, LeaseID: strings.TrimSpace(snapshot.LeaseID)}
}

func (s *Server) nibTaskSnapshot(ctx context.Context, taskID string, generation uint64) (*task.GetTaskResp, error) {
	if !s.nibProxy().hasClient() {
		return nil, nil
	}
	resp, apiErr := s.nibProxy().getTask(ctx, taskID, generation)
	if apiErr != nil {
		if apiErr.Status == http.StatusNotFound {
			return nil, nil
		}
		return nil, wrapNibProxyError(apiErr)
	}
	if resp == nil || !resp.Found {
		return nil, nil
	}
	return resp, nil
}

func (s *Server) nibTaskFenceSnapshot(ctx context.Context, taskID string, generation uint64) *task.GetTaskResp {
	snapshot, err := s.nibTaskSnapshot(ctx, taskID, generation)
	if err != nil {
		return nil
	}
	return snapshot
}

func nibTaskQueryFromResponse(
	resp *task.ListTaskEventsResp,
	taskID string,
	generation uint64,
	tailLines int,
	localUsable bool,
	latestGeneration uint64,
	localEvents []task.TaskEvent,
) nibTaskEventQuery {
	scope := nibTaskHistoryScope{TaskID: strings.TrimSpace(taskID), Generation: generation}
	return nibTaskQueryFromEnvelope(resp, scope, nil, localUsable, latestGeneration, localEvents, tailLines)
}

func normalizeTaskEventHistory(taskID string, events []task.TaskEvent, scope nibTaskHistoryScope, fence nibTaskActiveFence) ([]task.TaskEvent, bool) {
	scope.TaskID = strings.TrimSpace(taskID)
	eligible := filterScopedTaskEvents(events, scope, fence)
	if len(eligible) == 0 {
		return nil, false
	}
	eligible = resolveTaskEventAttempt(eligible, fence.Attempt)
	sort.SliceStable(eligible, func(i, j int) bool {
		return sortableTaskEventTime(eligible[i]).Before(sortableTaskEventTime(eligible[j]))
	})
	eligible = resolveTaskEventLease(eligible, fence.LeaseID)
	eligible = dedupeTaskEvents(eligible)
	clipped := len(eligible) > nibTaskEventMaxPerTask
	if clipped {
		eligible = eligible[len(eligible)-nibTaskEventMaxPerTask:]
	}
	return eligible, clipped
}

func filterScopedTaskEvents(events []task.TaskEvent, scope nibTaskHistoryScope, fence nibTaskActiveFence) []task.TaskEvent {
	eligible := make([]task.TaskEvent, 0, len(events))
	for _, event := range events {
		event.TaskID = strings.TrimSpace(event.TaskID)
		if event.TaskID == "" {
			event.TaskID = scope.TaskID
		}
		if !taskEventMatchesScope(event, scope, fence) {
			continue
		}
		eligible = append(eligible, event)
	}
	return eligible
}

func taskEventMatchesScope(event task.TaskEvent, scope nibTaskHistoryScope, fence nibTaskActiveFence) bool {
	if scope.TaskID != "" && event.TaskID != scope.TaskID {
		return false
	}
	if scope.RunID != "" && event.RunID != "" && event.RunID != scope.RunID {
		return false
	}
	if event.NodeAddr != "" && (scope.CanonicalAddr != "" || scope.OriginalAddr != "") &&
		event.NodeAddr != scope.CanonicalAddr && event.NodeAddr != scope.OriginalAddr {
		return false
	}
	if scope.Generation > 0 && event.Generation != 0 && event.Generation != scope.Generation {
		return false
	}
	if scope.Epoch > 0 && event.Epoch != scope.Epoch {
		return false
	}
	if fence.Attempt > 0 && event.Attempt != fence.Attempt {
		return false
	}
	if leaseID := strings.TrimSpace(fence.LeaseID); leaseID != "" && strings.TrimSpace(event.LeaseID) != leaseID {
		return false
	}
	return true
}

func resolveTaskEventAttempt(events []task.TaskEvent, activeAttempt uint64) []task.TaskEvent {
	if activeAttempt == 0 {
		activeAttempt = maxTaskEventAttempt(events)
	}
	if activeAttempt == 0 {
		return events
	}
	filtered := make([]task.TaskEvent, 0, len(events))
	for _, event := range events {
		if event.Attempt == activeAttempt {
			filtered = append(filtered, event)
		}
	}
	return filtered
}

func resolveTaskEventLease(events []task.TaskEvent, activeLease string) []task.TaskEvent {
	leaseID := strings.TrimSpace(activeLease)
	if leaseID == "" {
		for _, event := range events {
			if candidate := strings.TrimSpace(event.LeaseID); candidate != "" {
				leaseID = candidate
				break
			}
		}
	}
	if leaseID == "" {
		return events
	}
	filtered := make([]task.TaskEvent, 0, len(events))
	for _, event := range events {
		if strings.TrimSpace(event.LeaseID) == leaseID {
			filtered = append(filtered, event)
		}
	}
	return filtered
}

func dedupeTaskEvents(events []task.TaskEvent) []task.TaskEvent {
	seen := make(map[string]struct{}, len(events))
	out := make([]task.TaskEvent, 0, len(events))
	for _, event := range events {
		key := taskEventDedupeKey(event)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, event)
	}
	return out
}

func sortableTaskEventTime(event task.TaskEvent) time.Time {
	if event.CreatedAt.IsZero() {
		return time.Unix(0, 0).UTC()
	}
	return event.CreatedAt.UTC()
}

func windowTaskEvents(
	latestGeneration uint64,
	events []task.TaskEvent,
	generation uint64,
	tailLines int,
	truncated bool,
) nibTaskEventQuery {
	if generation > 0 && generation != latestGeneration {
		return nibTaskEventQuery{Found: true, Generation: latestGeneration}
	}
	window, trimmed := trimTaskEventTail(events, tailLines)
	return nibTaskEventQuery{
		Found:      true,
		Generation: latestGeneration,
		Events:     window,
		Truncated:  truncated || trimmed,
	}
}

func trimTaskEventTail(events []task.TaskEvent, tailLines int) ([]task.TaskEvent, bool) {
	if tailLines <= 0 || len(events) <= tailLines {
		return append([]task.TaskEvent(nil), events...), false
	}
	return append([]task.TaskEvent(nil), events[len(events)-tailLines:]...), true
}

func nibTaskEventNotFound(err error) bool {
	var apiErr *nibclient.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

func (s *Server) projectNibNodeLogs(
	ctx context.Context,
	runID, canonical, originalAddr string,
	sum *run.NodeRunSummary,
	epoch uint64,
	tailLines int,
) (nibNodeLogPage, bool, error) {
	if s == nil || sum == nil || strings.TrimSpace(sum.TaskID) == "" || !s.nibProxy().hasClient() {
		return nibNodeLogPage{}, false, nil
	}
	scope := nibTaskHistoryScope{
		TaskID:        sum.TaskID,
		RunID:         runID,
		CanonicalAddr: canonical,
		OriginalAddr:  originalAddr,
		Generation:    sum.Generation,
		Epoch:         epoch,
	}
	query, err := s.queryNibTaskHistory(ctx, scope, 0)
	if err != nil || !query.Found {
		return nibNodeLogPage{}, err != nil, err
	}
	events := query.Events
	s.persistNibQCVerdictEvents(ctx, events, runID, canonical)
	hasEpoch := epoch == 0 || len(events) > 0
	events, filtered := trimTaskEventTail(events, tailLines)
	page := nibNodeLogPage{
		Epoch:     epoch,
		HasEpoch:  hasEpoch,
		Truncated: query.Truncated || filtered,
	}
	if page.Epoch == 0 {
		page.Epoch = newestTaskEventEpoch(events, sum.CurrentEpoch)
	}
	page.Lines, err = taskEventLogLines(events)
	return page, true, err
}

// serveNibNodeLogs writes the projected nib log page for one node. It reports false when the node
// has no nib task event history so callers can fall back to the legacy BlobStore shards.
func (s *Server) serveNibNodeLogs(
	w http.ResponseWriter,
	r *http.Request,
	runID, canonical, originalAddr string,
	sum *run.NodeRunSummary,
	epoch uint64,
	tailLines int,
) (bool, error) {
	page, found, err := s.projectNibNodeLogs(r.Context(), runID, canonical, originalAddr, sum, epoch, tailLines)
	if err != nil || !found {
		return false, err
	}
	if epoch > 0 && !page.HasEpoch {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("logs not found for %s epoch %d", canonical, epoch))
		return true, nil
	}
	writeNodeLogs(w, encodeNodeLogLines(page.Lines), page.Truncated)
	return true, nil
}

func newestTaskEventEpoch(events []task.TaskEvent, fallback uint64) uint64 {
	for index := len(events) - 1; index >= 0; index-- {
		if events[index].Epoch > 0 {
			return events[index].Epoch
		}
	}
	if fallback > 0 {
		return fallback
	}
	return 1
}

func taskEventLogLines(events []task.TaskEvent) ([]string, error) {
	lines := make([]string, 0, len(events))
	for _, event := range events {
		raw, err := json.Marshal(taskEventToDaemonLog(event))
		if err != nil {
			return nil, err
		}
		lines = append(lines, string(raw))
	}
	return lines, nil
}

func encodeNodeLogLines(lines []string) []byte {
	if len(lines) == 0 {
		return nil
	}
	var body bytes.Buffer
	for _, line := range lines {
		body.WriteString(line)
		body.WriteByte('\n')
	}
	return body.Bytes()
}

func (s *Server) applyNibTaskRuntime(ctx context.Context, runID, canonical string, sum *run.NodeRunSummary, detail *NodeDetailResponse) {
	if s == nil || sum == nil || detail == nil || strings.TrimSpace(sum.TaskID) == "" || !s.nibProxy().hasClient() {
		return
	}
	scope := nibTaskHistoryScope{
		TaskID:        sum.TaskID,
		RunID:         runID,
		CanonicalAddr: canonical,
		OriginalAddr:  sum.Address,
		Generation:    sum.Generation,
	}
	query, err := s.queryNibTaskHistory(ctx, scope, 0)
	if err != nil || !query.Found {
		return
	}
	events := query.Events
	if snapshot, _ := s.nibTaskAuthoritative(ctx, scope.TaskID, scope.Generation); snapshot != nil && snapshot.Found {
		if structured := structuredWorkerOutcomeFromEvents(events, scope, snapshot); structured != nil {
			detail.Outcome = structured
		}
	}
	digest := runtimeDigestFromTaskEvents(events)
	if digest == nil {
		return
	}
	if digest.activePhase != "" {
		detail.ActivePhase = SessionPhase(digest.activePhase)
	}
	if digest.roles["worker"] != nil {
		clearSessionRuntime(detail.WorkerSession)
		applyNibSessionRuntime(&detail.WorkerSession, "worker", digest)
	}
	if digest.roles["qc"] != nil {
		clearSessionRuntime(detail.QCSession)
		applyNibSessionRuntime(&detail.QCSession, "qc", digest)
	}
}

func clearSessionRuntime(detail *NodeSessionDetail) {
	if detail != nil {
		detail.Runtime = nil
	}
}

func applyNibSessionRuntime(target **NodeSessionDetail, role string, digest *runtimeDigest) {
	if digest == nil || digest.roles[role] == nil {
		return
	}
	if *target == nil {
		*target = &NodeSessionDetail{}
	}
	applySessionRuntime(*target, role, digest)
}

func runtimeDigestFromTaskEvents(events []task.TaskEvent) *runtimeDigest {
	if len(events) == 0 {
		return nil
	}
	attempt := maxTaskEventAttempt(events)
	seen := make(map[string]struct{}, len(events))
	var digest *runtimeDigest
	for _, event := range events {
		if attempt > 0 && event.Attempt != attempt {
			continue
		}
		key := taskEventDedupeKey(event)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		if event.Type == task.TaskEventTaskStarted {
			digest = ensureRuntimeDigest(digest)
			if digest.activePhase == "" {
				digest.activePhase = string(SessionPhaseWork)
			}
			continue
		}
		digest = accumulateSessionRuntimeLogEvent(digest, taskEventToDaemonLog(event))
	}
	return digest
}

func maxTaskEventAttempt(events []task.TaskEvent) uint64 {
	var attempt uint64
	for _, event := range events {
		if event.Attempt > attempt {
			attempt = event.Attempt
		}
	}
	return attempt
}

func ensureRuntimeDigest(digest *runtimeDigest) *runtimeDigest {
	if digest == nil {
		return &runtimeDigest{roles: map[string]*roleRuntimeDigest{}}
	}
	if digest.roles == nil {
		digest.roles = map[string]*roleRuntimeDigest{}
	}
	return digest
}

func taskEventDedupeKey(event task.TaskEvent) string {
	if id := strings.TrimSpace(event.EventID); id != "" {
		return id
	}
	return event.Type + "\x00" + event.CreatedAt.UTC().Format(time.RFC3339Nano) + "\x00" + string(event.Payload)
}

func (p *nibProxy) taskEventReader() (NibTaskEventReader, bool) {
	if p == nil || p.client == nil {
		return nil, false
	}
	reader, ok := p.client.(NibTaskEventReader)
	return reader, ok
}
