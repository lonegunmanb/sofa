package domain

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

func eventLedgerState(status model.TaskStatus) State {
	rec := &TaskRecord{
		TaskID:     "task-1",
		Generation: 2,
		Attempt:    1,
		LeaseID:    "lease-1",
		Status:     status,
		Spec: model.TaskSpec{
			Payload: json.RawMessage(`{"run_id":"run-1","node_addr":"node-1","epoch":3}`),
		},
	}
	return State{Task: rec, PendingEvents: []tasktypes.PendingEvent{}}
}

func eventLedgerReq(events ...tasktypes.TaskLogEvent) *tasktypes.ReportTaskEventReq {
	return &tasktypes.ReportTaskEventReq{
		TaskID:     "task-1",
		Generation: 2,
		Attempt:    1,
		LeaseID:    "lease-1",
		Events:     events,
	}
}

func TestReportTaskEventsFencesAndDeduplicates(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	st := eventLedgerState(model.TaskStatusLaunching)
	req := eventLedgerReq(
		tasktypes.TaskLogEvent{EventID: "e1", Kind: "assistant_message_delta", Text: "hello"},
		tasktypes.TaskLogEvent{EventID: "e2", Kind: "tool_execution_start", Text: "run"},
	)
	resp := ReportTaskEvents(&st, req, now)
	require.True(t, resp.Accepted)
	assert.Equal(t, 2, resp.Reported)
	require.Len(t, st.LogEvents, 2)
	assert.Equal(t, "run-1", st.LogEvents[0].RunID)
	assert.Equal(t, "node-1", st.LogEvents[0].NodeAddr)
	assert.Equal(t, uint64(3), st.LogEvents[0].Epoch)
	assert.Equal(t, now, st.LogEvents[0].Timestamp)

	resp = ReportTaskEvents(&st, req, now.Add(time.Second))
	require.True(t, resp.Accepted)
	assert.Equal(t, 2, resp.Duplicates)
	assert.Len(t, st.LogEvents, 2)

	for _, mutate := range []func(*tasktypes.ReportTaskEventReq){
		func(r *tasktypes.ReportTaskEventReq) { r.Generation = 1 },
		func(r *tasktypes.ReportTaskEventReq) { r.Attempt = 2 },
		func(r *tasktypes.ReportTaskEventReq) { r.LeaseID = "other" },
		func(r *tasktypes.ReportTaskEventReq) {
			r.Events = []tasktypes.TaskLogEvent{{EventID: "e3"}}
			r.LeaseID = "other"
		},
	} {
		stale := *req
		stale.Events = append([]tasktypes.TaskLogEvent(nil), req.Events...)
		mutate(&stale)
		resp = ReportTaskEvents(&st, &stale, now)
		assert.False(t, resp.Accepted)
	}

	running := eventLedgerState(model.TaskStatusRunning)
	resp = ReportTaskEvents(&running, eventLedgerReq(tasktypes.TaskLogEvent{EventID: "e4", Kind: "assistant_message"}), now)
	require.True(t, resp.Accepted)
	require.Len(t, running.LogEvents, 1)

	for _, status := range []model.TaskStatus{
		model.TaskStatusQueued,
		model.TaskStatusPausing,
		model.TaskStatusWaitingHuman,
		model.TaskStatusSucceeded,
		model.TaskStatusFailed,
	} {
		state := eventLedgerState(status)
		resp = ReportTaskEvents(&state, eventLedgerReq(tasktypes.TaskLogEvent{EventID: "e5", Kind: "assistant_message"}), now)
		assert.False(t, resp.Accepted, status)
		assert.Empty(t, state.LogEvents, status)
	}
}

func TestReportTaskEventsBoundsRetentionAndRejectsOversizedRecords(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	st := eventLedgerState(model.TaskStatusRunning)
	events := make([]tasktypes.TaskLogEvent, tasktypes.MaxTaskLogEvents+1)
	for i := range events {
		events[i] = tasktypes.TaskLogEvent{EventID: "ev-" + string(rune('a'+i%26)) + time.Duration(i).String(), Kind: "assistant_message_delta", Text: "x"}
	}
	resp := ReportTaskEvents(&st, eventLedgerReq(events...), now)
	require.True(t, resp.Accepted)
	assert.Equal(t, tasktypes.MaxTaskLogEvents, len(st.LogEvents))
	assert.True(t, st.LogEventsTruncated)

	oversized := tasktypes.TaskLogEvent{
		EventID: "huge", Kind: "tool_shell_output", Text: strings.Repeat("x", tasktypes.MaxTaskLogEventBytes+1),
	}
	resp = ReportTaskEvents(&st, eventLedgerReq(oversized), now)
	require.True(t, resp.Accepted)
	assert.Equal(t, 1, resp.Dropped)
	assert.Equal(t, tasktypes.MaxTaskLogEvents, len(st.LogEvents))

	byteBound := eventLedgerState(model.TaskStatusRunning)
	large := strings.Repeat("y", 240*1024)
	for i := 0; i < 12; i++ {
		resp = ReportTaskEvents(&byteBound, eventLedgerReq(tasktypes.TaskLogEvent{
			EventID: "large-" + time.Duration(i).String(), Kind: "tool_shell_output", Text: large,
		}), now)
		require.True(t, resp.Accepted)
	}
	assert.LessOrEqual(t, byteBound.LogEventBytes, tasktypes.MaxTaskLogEventBytes)
	assert.True(t, byteBound.LogEventsTruncated)
}

func TestQueryTaskEventsFiltersByGenerationEpochAndTail(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	st := eventLedgerState(model.TaskStatusRunning)
	for _, ev := range []tasktypes.TaskLogEvent{
		{EventID: "e1", Kind: "assistant_message", Text: "one", Epoch: 1},
		{EventID: "e2", Kind: "assistant_message", Text: "two", Epoch: 2},
		{EventID: "e3", Kind: "assistant_message", Text: "three", Epoch: 2},
	} {
		require.True(t, ReportTaskEvents(&st, eventLedgerReq(ev), now).Accepted)
	}

	resp := QueryTaskEvents(&st, &tasktypes.GetTaskEventsReq{TaskID: "task-1", Generation: 2, Epoch: 2})
	require.True(t, resp.Found)
	require.Len(t, resp.Events, 2)
	assert.Equal(t, 2, resp.Total)
	assert.False(t, resp.Truncated)

	resp = QueryTaskEvents(&st, &tasktypes.GetTaskEventsReq{TaskID: "task-1", Generation: 2, Epoch: 2, TailLines: 1})
	require.True(t, resp.Found)
	require.Len(t, resp.Events, 1)
	assert.Equal(t, "e3", resp.Events[0].EventID)
	assert.True(t, resp.Truncated)

	resp = QueryTaskEvents(&st, &tasktypes.GetTaskEventsReq{TaskID: "task-1", Generation: 1})
	assert.False(t, resp.Found)
	assert.Empty(t, resp.Events)

	resp = QueryTaskEvents(&st, nil)
	assert.False(t, resp.Found)
}
