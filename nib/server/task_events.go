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
)

// EmitTaskEvent stores one fenced task event and fans it out to WebSocket subscribers.
// It is the in-process TaskEventSink used by the embedded dev worker and is also fed by
// the Dapr PubSub subscription for standalone workers.
func (s *Server) EmitTaskEvent(_ context.Context, event task.TaskEvent) error {
	if s == nil {
		return nil
	}
	stored, accepted := s.taskEventLog().Append(event, s.now())
	if !accepted {
		return nil
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return fmt.Errorf("nib server: encode task event: %w", err)
	}
	if s.hub != nil {
		s.hub.Publish(WSEvent{
			Topic:     TopicTaskLogs,
			Type:      stored.Type,
			RunID:     stored.RunID,
			NodeAddr:  stored.NodeAddr,
			Epoch:     stored.Epoch,
			Timestamp: stored.CreatedAt,
			Payload:   raw,
		})
	}
	return nil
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
	resp, _ := s.ListTaskEvents(taskID, generation, tailLines)
	writeJSON(w, http.StatusOK, resp)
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
	var event task.TaskEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return fmt.Errorf("nib server: decode task event on %q: %w", TopicTaskLogs, err)
	}
	return s.EmitTaskEvent(ctx, event)
}
