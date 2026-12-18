package domain

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

type taskEventMeta struct {
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr"`
	Epoch    uint64 `json:"epoch"`
}

// ReportTaskEvents appends a fenced batch to the bounded task event ledger.
// The operation is idempotent by event_id, rejects stale attempt fences and
// never mutates a task that is no longer launching or running.
func ReportTaskEvents(st *State, req *tasktypes.ReportTaskEventReq, now time.Time) *tasktypes.ReportTaskEventResp {
	if st == nil || req == nil || st.Task == nil {
		return &tasktypes.ReportTaskEventResp{Reason: "task does not exist"}
	}
	rec := st.Task
	if !taskEventFenceActive(rec, req) {
		return &tasktypes.ReportTaskEventResp{Reason: "execution fence is not active"}
	}
	if len(req.Events) == 0 {
		return &tasktypes.ReportTaskEventResp{Accepted: true}
	}
	meta := parseTaskEventMeta(rec.Spec.Payload)
	seen := make(map[string]struct{}, len(st.LogEvents)+len(req.Events))
	for _, existing := range st.LogEvents {
		if existing.EventID != "" {
			seen[existing.EventID] = struct{}{}
		}
	}
	resp := &tasktypes.ReportTaskEventResp{Accepted: true}
	for _, event := range req.Events {
		if event.EventID != "" {
			if _, duplicate := seen[event.EventID]; duplicate {
				resp.Duplicates++
				continue
			}
		}
		normalized, kept := normalizeTaskLogEvent(st, rec, event, meta, now)
		if !kept {
			resp.Dropped++
			continue
		}
		seen[normalized.EventID] = struct{}{}
		appendBoundedTaskLogEvent(st, normalized)
		resp.Appended = append(resp.Appended, cloneTaskLogEvent(normalized))
		resp.Reported++
	}
	return resp
}

func taskEventFenceActive(rec *TaskRecord, req *tasktypes.ReportTaskEventReq) bool {
	if rec == nil || rec.TaskID != req.TaskID || rec.Generation != req.Generation ||
		rec.Attempt != req.Attempt || rec.LeaseID == "" || rec.LeaseID != req.LeaseID {
		return false
	}
	return rec.Status == model.TaskStatusLaunching || rec.Status == model.TaskStatusRunning
}

func parseTaskEventMeta(raw json.RawMessage) taskEventMeta {
	if len(raw) == 0 {
		return taskEventMeta{}
	}
	var meta taskEventMeta
	_ = json.Unmarshal(raw, &meta)
	return meta
}

func normalizeTaskLogEvent(
	st *State,
	rec *TaskRecord,
	event tasktypes.TaskLogEvent,
	meta taskEventMeta,
	now time.Time,
) (tasktypes.TaskLogEvent, bool) {
	if event.Timestamp.IsZero() {
		event.Timestamp = now.UTC()
	} else {
		event.Timestamp = event.Timestamp.UTC()
	}
	if event.RunID == "" {
		event.RunID = meta.RunID
	}
	if event.NodeAddr == "" {
		event.NodeAddr = meta.NodeAddr
	}
	if event.Epoch == 0 {
		event.Epoch = meta.Epoch
	}
	seqBefore := st.NextLogSeq
	if event.EventID == "" {
		st.NextLogSeq++
		event.EventID = fmt.Sprintf("%s/%d/log/%d", rec.TaskID, rec.Generation, st.NextLogSeq)
	}
	if taskLogEventSize(event) > tasktypes.MaxTaskLogEventLineBytes {
		st.NextLogSeq = seqBefore
		return event, false
	}
	return cloneTaskLogEvent(event), true
}

func taskLogEventSize(event tasktypes.TaskLogEvent) int {
	raw, err := json.Marshal(event)
	if err != nil {
		return tasktypes.MaxTaskLogEventLineBytes + 1
	}
	return len(raw) + 1
}

func appendBoundedTaskLogEvent(st *State, event tasktypes.TaskLogEvent) {
	if st == nil {
		return
	}
	size := taskLogEventSize(event)
	st.LogEvents = append(st.LogEvents, event)
	st.LogEventBytes += size
	for len(st.LogEvents) > tasktypes.MaxTaskLogEvents || st.LogEventBytes > tasktypes.MaxTaskLogEventBytes {
		removed := st.LogEvents[0]
		st.LogEventBytes -= taskLogEventSize(removed)
		if st.LogEventBytes < 0 {
			st.LogEventBytes = 0
		}
		copy(st.LogEvents, st.LogEvents[1:])
		st.LogEvents[len(st.LogEvents)-1] = tasktypes.TaskLogEvent{}
		st.LogEvents = st.LogEvents[:len(st.LogEvents)-1]
		st.LogEventsTruncated = true
	}
}

// QueryTaskEvents returns the bounded event window for one task generation,
// optionally filtered by epoch and capped to the newest tail_lines records.
func QueryTaskEvents(st *State, req *tasktypes.GetTaskEventsReq) *tasktypes.GetTaskEventsResp {
	if req == nil || st == nil || st.Task == nil || st.Task.TaskID != req.TaskID ||
		(req.Generation != 0 && st.Task.Generation != req.Generation) {
		return &tasktypes.GetTaskEventsResp{Found: false, Events: []tasktypes.TaskLogEvent{}}
	}
	rec := st.Task
	resp := &tasktypes.GetTaskEventsResp{
		Found:      true,
		TaskID:     rec.TaskID,
		Generation: rec.Generation,
		Status:     rec.Status,
		Events:     make([]tasktypes.TaskLogEvent, 0, len(st.LogEvents)),
		Truncated:  st.LogEventsTruncated,
	}
	for _, event := range st.LogEvents {
		if req.Epoch > 0 && event.Epoch != req.Epoch {
			continue
		}
		resp.Events = append(resp.Events, cloneTaskLogEvent(event))
	}
	resp.Total = len(resp.Events)
	if req.TailLines > 0 && req.TailLines < len(resp.Events) {
		start := len(resp.Events) - req.TailLines
		resp.Events = append([]tasktypes.TaskLogEvent(nil), resp.Events[start:]...)
		resp.Truncated = true
	}
	return resp
}

// TaskLogEventLines renders the retained events as newline-terminated JSON
// records compatible with the legacy node log archive format.
func TaskLogEventLines(events []tasktypes.TaskLogEvent) []string {
	lines := make([]string, 0, len(events))
	for _, event := range events {
		raw, err := json.Marshal(event)
		if err != nil {
			continue
		}
		lines = append(lines, strings.TrimSpace(string(raw)))
	}
	return lines
}
