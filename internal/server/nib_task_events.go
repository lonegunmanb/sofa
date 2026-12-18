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
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/nib/actor/task"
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

type nibNodeLogPage struct {
	Lines     []string
	Epoch     uint64
	HasEpoch  bool
	Truncated bool
}

type taskEventPayloadFields struct {
	Kind          string                     `json:"kind"`
	Text          string                     `json:"text"`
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

func (s *Server) handleNibTaskEvent(_ context.Context, event task.TaskEvent) error {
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
	s.publishNibTaskLog(stored)
	if stored.Type == task.TaskEventTaskStarted {
		s.publishNibTaskRunningStatus(stored)
	}
	return nil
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
		Topic:     daemon.EventsTopic,
		Type:      logEvent.Kind,
		RunID:     logEvent.RunID,
		NodeAddr:  logEvent.NodeAddr,
		Epoch:     logEvent.Epoch,
		Timestamp: logEvent.Timestamp,
		Payload:   raw,
	})
}

func (s *Server) publishNibTaskRunningStatus(event task.TaskEvent) {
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
		Status:   string(node.StatusRunning),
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

func (s *Server) consumeNibClientFrame(frame nibclient.WSEvent) {
	if frame.Topic != "" && frame.Topic != task.TopicTaskLogs {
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

func taskEventToDaemonLog(event task.TaskEvent) daemon.LogEvent {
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
	return daemon.LogEvent{
		Timestamp:   taskEventTimestamp(event),
		RunID:       event.RunID,
		NodeAddr:    event.NodeAddr,
		Epoch:       event.Epoch,
		ProcessID:   event.ProcessID,
		EventID:     event.EventID,
		Kind:        kind,
		ToolCallID:  fields.ToolCallID,
		ToolName:    fields.ToolName,
		Text:        fields.Text,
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

func (s *Server) queryNibTaskEvents(
	ctx context.Context,
	taskID string,
	generation uint64,
	tailLines int,
) (nibTaskEventQuery, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nibTaskEventQuery{}, nil
	}
	latestGeneration, localEvents, _ := s.nibTaskEventLog().List(taskID, 0, 0)
	localUsable := len(localEvents) > 0 && (generation == 0 || generation == latestGeneration)
	reader, ok := s.nibProxy().taskEventReader()
	if !ok {
		if localUsable {
			return windowTaskEvents(latestGeneration, localEvents, generation, tailLines, false), nil
		}
		return nibTaskEventQuery{}, nil
	}
	resp, err := reader.ListTaskEvents(ctx, taskID, generation, 0)
	if err != nil {
		if nibTaskEventNotFound(err) {
			return nibTaskEventQuery{}, nil
		}
		if localUsable {
			return windowTaskEvents(latestGeneration, localEvents, generation, tailLines, false), nil
		}
		return nibTaskEventQuery{}, err
	}
	if resp != nil && (len(resp.Events) > 0 || resp.Generation > 0) {
		return nibTaskQueryFromResponse(resp, taskID, generation, tailLines,
			localUsable, latestGeneration, localEvents), nil
	}
	found, taskGeneration, err := s.nibTaskExists(ctx, taskID, generation)
	if err != nil || !found {
		return nibTaskEventQuery{}, err
	}
	if generation > 0 && taskGeneration > 0 && generation != taskGeneration {
		return nibTaskEventQuery{Found: true, Generation: taskGeneration}, nil
	}
	var events []task.TaskEvent
	if localUsable && (taskGeneration == 0 || latestGeneration == taskGeneration) {
		events = localEvents
	}
	return windowTaskEvents(taskGeneration, events, generation, tailLines, false), nil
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
	if returnedTaskID := strings.TrimSpace(resp.TaskID); returnedTaskID != "" && returnedTaskID != taskID {
		return nibTaskEventQuery{}
	}
	if generation > 0 && resp.Generation > 0 && generation != resp.Generation {
		return nibTaskEventQuery{Found: true, Generation: resp.Generation, Truncated: resp.Truncated}
	}
	var events []task.TaskEvent
	truncated := resp.Truncated
	if localUsable && len(localEvents) > 0 && (resp.Generation == 0 || latestGeneration == resp.Generation) {
		var clipped bool
		events, clipped = mergeTaskEventHistories(taskID, resp.Events, localEvents)
		truncated = truncated || clipped
	} else {
		var clipped bool
		events, clipped = fenceTaskEventHistory(taskID, resp.Events)
		truncated = truncated || clipped
	}
	return windowTaskEvents(resp.Generation, events, generation, tailLines, truncated)
}

func mergeTaskEventHistories(taskID string, remote, local []task.TaskEvent) ([]task.TaskEvent, bool) {
	all := make([]task.TaskEvent, 0, len(remote)+len(local))
	all = append(all, remote...)
	all = append(all, local...)
	return fenceTaskEventHistory(taskID, all)
}

func fenceTaskEventHistory(taskID string, events []task.TaskEvent) ([]task.TaskEvent, bool) {
	taskID = strings.TrimSpace(taskID)
	filtered := make([]task.TaskEvent, 0, len(events))
	originalIDs := make(map[string]struct{}, len(events))
	for _, event := range events {
		event.TaskID = strings.TrimSpace(event.TaskID)
		if event.TaskID == "" {
			event.TaskID = taskID
		}
		if event.TaskID != taskID {
			continue
		}
		if id := strings.TrimSpace(event.EventID); id != "" {
			originalIDs[id] = struct{}{}
		}
		filtered = append(filtered, event)
	}
	sort.SliceStable(filtered, func(i, j int) bool {
		return sortableTaskEventTime(filtered[i]).Before(sortableTaskEventTime(filtered[j]))
	})
	clipped := len(filtered) > nibTaskEventMaxPerTask
	buffer := task.NewTaskEventBuffer(1, nibTaskEventMaxPerTask)
	for _, event := range filtered {
		_, _ = buffer.Append(event, time.Unix(0, 0).UTC())
	}
	_, fenced, _ := buffer.List(taskID, 0, 0)
	deduped := make([]task.TaskEvent, 0, len(fenced))
	seen := make(map[string]struct{}, len(fenced))
	for _, event := range fenced {
		if _, preserved := originalIDs[event.EventID]; !preserved {
			event.EventID = ""
		}
		key := taskEventDedupeKey(event)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		deduped = append(deduped, event)
	}
	return deduped, clipped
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

func (s *Server) nibTaskExists(ctx context.Context, taskID string, generation uint64) (bool, uint64, error) {
	if !s.nibProxy().hasClient() {
		return false, 0, nil
	}
	resp, apiErr := s.nibProxy().getTask(ctx, taskID, generation)
	if apiErr != nil {
		if apiErr.Status == http.StatusNotFound {
			return false, 0, nil
		}
		return false, 0, wrapNibProxyError(apiErr)
	}
	if resp == nil || !resp.Found {
		return false, 0, nil
	}
	return true, resp.Generation, nil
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
	query, err := s.queryNibTaskEvents(ctx, sum.TaskID, sum.Generation, 0)
	if err != nil || !query.Found {
		return nibNodeLogPage{}, err != nil, err
	}
	events := filterTaskEventsForNode(query.Events, runID, canonical, originalAddr, sum.Generation, epoch)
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

func filterTaskEventsForNode(
	events []task.TaskEvent,
	runID, canonical, originalAddr string,
	generation, epoch uint64,
) []task.TaskEvent {
	out := make([]task.TaskEvent, 0, len(events))
	for _, event := range events {
		if event.RunID != "" && runID != "" && event.RunID != runID {
			continue
		}
		if event.NodeAddr != "" && event.NodeAddr != canonical && event.NodeAddr != originalAddr {
			continue
		}
		if generation > 0 && event.Generation != 0 && event.Generation != generation {
			continue
		}
		if epoch > 0 && event.Epoch != epoch {
			continue
		}
		out = append(out, event)
	}
	return out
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
	query, err := s.queryNibTaskEvents(ctx, sum.TaskID, sum.Generation, 0)
	if err != nil || !query.Found {
		return
	}
	events := filterTaskEventsForNode(query.Events, runID, canonical, sum.Address, sum.Generation, 0)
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
