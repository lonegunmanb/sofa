package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTaskEventsEndpointDeduplicatesTailsAndFanoutsLive(t *testing.T) {
	srv, err := New(Config{PublicAddr: "127.0.0.1:0", DevMode: true})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sub, frames, subscribed := srv.hub.subscribe(map[string]struct{}{TopicTaskLogs: {}}, cancel)
	require.True(t, subscribed)
	defer srv.hub.unsubscribe(sub)

	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	first := task.TaskEvent{
		EventID: "e1", TaskID: "task-1", Generation: 2, Attempt: 1, LeaseID: "lease-1",
		RunID: "run-1", NodeAddr: "worker.a", Epoch: 3,
		Type: task.TaskEventTaskStarted, Payload: json.RawMessage(`{"status":"RUNNING"}`), CreatedAt: now,
	}
	require.NoError(t, srv.EmitTaskEvent(ctx, first))
	require.NoError(t, srv.EmitTaskEvent(ctx, first))
	second := task.TaskEvent{
		EventID: "e2", TaskID: "task-1", Generation: 2, Attempt: 1, LeaseID: "lease-1",
		RunID: "run-1", NodeAddr: "worker.a", Epoch: 3,
		Type: "harness.assistant_message", Payload: json.RawMessage(`{"text":"hello"}`), CreatedAt: now.Add(time.Second),
	}
	require.NoError(t, srv.EmitTaskEvent(ctx, second))
	require.Eventually(t, func() bool { return len(frames) == 2 }, time.Second, 10*time.Millisecond)
	select {
	case raw := <-frames:
		var ev WSEvent
		require.NoError(t, json.Unmarshal(raw, &ev))
		assert.Equal(t, TopicTaskLogs, ev.Topic)
		assert.Equal(t, task.TaskEventTaskStarted, ev.Type)
		assert.Equal(t, "run-1", ev.RunID)
		assert.Equal(t, "worker.a", ev.NodeAddr)
		assert.Equal(t, uint64(3), ev.Epoch)
	case <-time.After(time.Second):
		t.Fatal("missing first task event frame")
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/task-1/events?tail_lines=1", nil)
	srv.PublicHandler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	var resp task.ListTaskEventsResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "task-1", resp.TaskID)
	assert.Equal(t, uint64(2), resp.Generation)
	assert.True(t, resp.Truncated)
	require.Len(t, resp.Events, 1)
	assert.Equal(t, "e2", resp.Events[0].EventID)

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/tasks/task-1/events?tail_lines=0", nil)
	srv.PublicHandler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/tasks/other-task/events", nil)
	srv.PublicHandler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Empty(t, resp.Events, "tasks must be isolated")

	rawPubSub, err := json.Marshal(task.TaskEvent{
		EventID: "e3", TaskID: "task-2", Generation: 1, Attempt: 1, Type: "harness.assistant_message",
		Payload: json.RawMessage(`{"text":"from pubsub"}`), CreatedAt: now.Add(2 * time.Second),
	})
	require.NoError(t, err)
	require.NoError(t, srv.handleTaskLogsPubSub(ctx, rawPubSub))
	listed, found := srv.ListTaskEvents("task-2", 0, 0)
	assert.True(t, found)
	require.Len(t, listed.Events, 1)
	assert.JSONEq(t, `{"text":"from pubsub"}`, string(listed.Events[0].Payload))
}

func TestTaskEventsRejectStaleGenerationOnIngest(t *testing.T) {
	srv, err := New(Config{PublicAddr: "127.0.0.1:0", DevMode: true})
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, srv.EmitTaskEvent(ctx, task.TaskEvent{EventID: "e2", TaskID: "task-1", Generation: 2, Attempt: 1, Type: "x"}))
	require.NoError(t, srv.EmitTaskEvent(ctx, task.TaskEvent{EventID: "e1", TaskID: "task-1", Generation: 1, Attempt: 2, Type: "x"}))
	resp, _ := srv.ListTaskEvents("task-1", 0, 0)
	require.Len(t, resp.Events, 1)
	assert.Equal(t, "e2", resp.Events[0].EventID)
}
