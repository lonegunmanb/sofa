package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
)

// EmitTaskEvent stores one fenced task event and fans it out to WebSocket subscribers.
// It is the in-process TaskEventSink used by the embedded dev worker and is also fed by
// the Dapr PubSub subscription for standalone workers.
func (s *Server) EmitTaskEvent(_ context.Context, event task.TaskEvent) error {
	if s == nil {
		return nil
	}
	if strings.TrimSpace(event.Type) == client.TaskEventStage && !json.Valid(event.Payload) {
		event.Payload = nil
	}
	stored, accepted := s.appendAndProjectTaskEvent(event)
	if !accepted {
		return nil
	}
	if raw, ok := encodeTaskEventFrame(stored); ok && s.hub != nil {
		s.hub.publishTenant(WSEvent{
			Namespace: stored.Namespace,
			Topic:     TopicTaskLogs,
			Type:      stored.Type,
			RunID:     stored.RunID,
			NodeAddr:  stored.NodeAddr,
			Epoch:     stored.Epoch,
			Timestamp: stored.CreatedAt,
			Payload:   raw,
		}, stored.AuthNamespace)
	}
	return nil
}

// appendAndProjectTaskEvent serializes buffer acceptance with stage projection
// so the aggregator observes events in the exact order the buffer accepts them.
// Without that ordering a delayed older attempt can project after a newer retry
// start and resurrect a ghost stage.
func (s *Server) appendAndProjectTaskEvent(event task.TaskEvent) (task.TaskEvent, bool) {
	s.taskEventIngestMu.Lock()
	defer s.taskEventIngestMu.Unlock()
	stored, accepted := s.taskEventLog().Append(event, s.now())
	if !accepted {
		return task.TaskEvent{}, false
	}
	if s.afterTaskEventAppend != nil {
		s.afterTaskEventAppend()
	}
	s.stageAggregator().Observe(stored)
	return stored, true
}

// encodeTaskEventFrame marshals a task event for live fan-out. Malformed raw
// payload bytes are dropped instead of blocking the read-only event pipeline.
func encodeTaskEventFrame(ev task.TaskEvent) (json.RawMessage, bool) {
	raw, err := json.Marshal(ev)
	if err == nil {
		return raw, true
	}
	ev.Payload = nil
	raw, err = json.Marshal(ev)
	if err != nil {
		return nil, false
	}
	return raw, true
}

// ListTaskEvents returns the bounded retained event window for one task.
func (s *Server) ListTaskEvents(taskID string, generation uint64, tail int) (task.ListTaskEventsResp, bool) {
	if s == nil {
		return task.ListTaskEventsResp{}, false
	}
	currentGeneration, events, truncated := s.taskEventLog().List(taskID, generation, tail)
	if events == nil {
		return task.ListTaskEventsResp{TaskID: strings.TrimSpace(taskID), Generation: currentGeneration, Events: []task.TaskEvent{}}, false
	}
	return task.ListTaskEventsResp{
		TaskID:     strings.TrimSpace(taskID),
		Generation: currentGeneration,
		Events:     events,
		Truncated:  truncated,
	}, true
}

func (s *Server) handleListTaskEvents(w http.ResponseWriter, r *http.Request) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	taskID := strings.TrimSpace(chi.URLParam(r, "task_id"))
	if taskID == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_TASK_ID", "task_id is required")
		return
	}
	generation, err := parseUintQuery(r, "generation")
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "generation must be a non-negative integer")
		return
	}
	tailLines := 0
	query := q
	if query.Has("tail_lines") {
		rawTail := strings.TrimSpace(query.Get("tail_lines"))
		parsed, parseErr := strconv.Atoi(rawTail)
		if parseErr != nil || parsed <= 0 {
			writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", fmt.Sprintf("invalid tail_lines %q", rawTail))
			return
		}
		tailLines = parsed
	}
	principal := principalFromContext(r.Context())
	if principal == nil {
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}
	if principal.IsWildcard() {
		resp, _ := s.ListTaskEvents(taskID, generation, tailLines)
		writeJSON(w, http.StatusOK, resp)
		return
	}
	resp, ok := s.scopedTaskEventsResponse(w, r, taskID, generation, tailLines, principal)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) scopedTaskEventsResponse(
	w http.ResponseWriter,
	r *http.Request,
	taskID string,
	generation uint64,
	tailLines int,
	principal *AuthPrincipal,
) (task.ListTaskEventsResp, bool) {
	all := s.listAllTaskEvents(taskID, generation)
	if s.cfg.Tasks == nil {
		if !allTaskEventsAllowed(all.Events, principal) {
			writeAPIError(w, http.StatusForbidden, "FORBIDDEN_NAMESPACE", "principal cannot access task events in the requested namespace")
			return task.ListTaskEventsResp{}, false
		}
		return trimTaskEventWindow(all, tailLines), true
	}
	snap, err := s.cfg.Tasks.GetTask(r.Context(), &task.GetTaskReq{TaskID: taskID, Generation: generation})
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
		return task.ListTaskEventsResp{}, false
	}
	if snap == nil || !snap.Found {
		writeAPIError(w, http.StatusNotFound, "TASK_NOT_FOUND", "task not found")
		return task.ListTaskEventsResp{}, false
	}
	if !principal.AllowsNamespace(snap.Spec.Owner.Namespace) {
		writeAPIError(w, http.StatusForbidden, "FORBIDDEN_NAMESPACE", "principal cannot access task events in the requested namespace")
		return task.ListTaskEventsResp{}, false
	}
	all.Events = filterScopedTaskEvents(all.Events, principal)
	return trimTaskEventWindow(all, tailLines), true
}

func (s *Server) listAllTaskEvents(taskID string, generation uint64) task.ListTaskEventsResp {
	all, _ := s.ListTaskEvents(taskID, generation, 0)
	if all.Events == nil {
		all.Events = []task.TaskEvent{}
	}
	return all
}

func allTaskEventsAllowed(events []task.TaskEvent, principal *AuthPrincipal) bool {
	if len(events) == 0 {
		return false
	}
	for _, ev := range events {
		ns := ev.AuthNamespace
		if strings.TrimSpace(ns) == "" || !principal.AllowsNamespace(ns) {
			return false
		}
	}
	return true
}

func filterScopedTaskEvents(events []task.TaskEvent, principal *AuthPrincipal) []task.TaskEvent {
	filtered := make([]task.TaskEvent, 0, len(events))
	for _, ev := range events {
		ns := ev.AuthNamespace
		if strings.TrimSpace(ns) != "" && !principal.AllowsNamespace(ns) {
			continue
		}
		filtered = append(filtered, ev)
	}
	return filtered
}

func trimTaskEventWindow(resp task.ListTaskEventsResp, tailLines int) task.ListTaskEventsResp {
	events := resp.Events
	if events == nil {
		events = []task.TaskEvent{}
	}
	truncated := false
	if tailLines > 0 && len(events) > tailLines {
		events = events[len(events)-tailLines:]
		truncated = true
	}
	resp.Events = events
	resp.Truncated = truncated
	return resp
}

func (s *Server) taskEventLog() *task.TaskEventBuffer {
	s.taskEventsOnce.Do(func() {
		if s.taskEvents == nil {
			s.taskEvents = task.NewTaskEventBuffer(512, 2048)
		}
	})
	return s.taskEvents
}

func (s *Server) handleTaskLogsPubSub(ctx context.Context, raw []byte) error {
	event, err := decodeTaskLogsPubSubEvent(raw)
	if err != nil {
		return fmt.Errorf("nib server: decode task event on %q: %w", TopicTaskLogs, err)
	}
	return s.EmitTaskEvent(ctx, event)
}

func decodeTaskLogsPubSubEvent(raw []byte) (task.TaskEvent, error) {
	var wire struct {
		*task.TaskEvent
		AuthNamespace *string `json:"auth_namespace"`
	}
	event := &task.TaskEvent{}
	wire.TaskEvent = event
	if err := json.Unmarshal(raw, &wire); err != nil {
		return task.TaskEvent{}, err
	}
	if wire.AuthNamespace == nil {
		return event.WithAmbiguousAuthorizationProvenance(), nil
	}
	event.AuthNamespace = *wire.AuthNamespace
	return *event, nil
}
