package server

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestWithTaskTerminalEventsPublishesWSAndChains(t *testing.T) {
	srv, err := New(Config{
		PublicAddr:     "127.0.0.1:0",
		InternalAddr:   "127.0.0.1:0",
		APIToken:       "token",
		BlobSigningKey: []byte("events-test-signing-key"),
	})
	require.NoError(t, err)
	_, cancel := context.WithCancel(context.Background())
	cancel()
	client, ch, ok := srv.hub.subscribe(map[string]struct{}{TopicTaskEvents: {}}, cancel)
	require.True(t, ok)
	defer srv.hub.unsubscribe(client)

	chained := false
	notifier := srv.withTaskTerminalEvents(func(receipt task.TerminalReceipt, owner model.OwnerRef) {
		chained = receipt.TaskID == "task-1" && owner.ID == "run-1"
	})
	notifier(task.TerminalReceipt{
		TaskID: "task-1", Generation: 2, Status: model.TaskStatusSucceeded,
	}, model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"})

	select {
	case raw := <-ch:
		var event WSEvent
		require.NoError(t, json.Unmarshal(raw, &event))
		assert.Equal(t, TopicTaskEvents, event.Topic)
		assert.Equal(t, "task_terminal", event.Type)
		assert.Contains(t, string(event.Payload), `"task_id":"task-1"`)
		assert.Contains(t, string(event.Payload), `"status":"SUCCEEDED"`)
	case <-time.After(time.Second):
		t.Fatal("expected task_terminal WebSocket event")
	}
	assert.True(t, chained)
}

func TestWithTaskEventsPublishesScopedWSFramesAndChains(t *testing.T) {
	srv, err := New(Config{
		PublicAddr:     "127.0.0.1:0",
		InternalAddr:   "127.0.0.1:0",
		APIToken:       "token",
		BlobSigningKey: []byte("task-events-signing-key"),
	})
	require.NoError(t, err)
	_, cancel := context.WithCancel(context.Background())
	cancel()
	sub, ch, ok := srv.hub.subscribe(map[string]struct{}{TopicTaskEvents: {}}, cancel)
	require.True(t, ok)
	defer srv.hub.unsubscribe(sub)

	chained := 0
	notifier := srv.withTaskEvents(func(task.TaskEventNotification) { chained++ })
	notifier(task.TaskEventNotification{
		Type: "task_running", TaskID: "task-1", Generation: 2,
		Status: model.TaskStatusRunning, RunID: "run-1", NodeAddr: "worker.one", Epoch: 3,
	})
	first := readWSEvent(t, ch)
	assert.Equal(t, TopicTaskEvents, first.Topic)
	assert.Equal(t, "task_running", first.Type)
	assert.Equal(t, "run-1", first.RunID)
	assert.Equal(t, "worker.one", first.NodeAddr)
	assert.Equal(t, uint64(3), first.Epoch)
	assert.Contains(t, string(first.Payload), `"task_id":"task-1"`)
	assert.Contains(t, string(first.Payload), `"status":"RUNNING"`)

	eventTS := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	notifier(task.TaskEventNotification{
		Type: "task_log", TaskID: "task-1", Generation: 2, Status: model.TaskStatusRunning,
		RunID: "run-1", NodeAddr: "worker.one", Epoch: 3,
		Event: &task.TaskLogEvent{
			Timestamp: eventTS, EventID: "ev-1", Kind: "assistant_message_delta", Text: "hello",
		},
	})
	second := readWSEvent(t, ch)
	assert.Equal(t, "task_log", second.Type)
	assert.Equal(t, eventTS, second.Timestamp)
	var payload struct {
		TaskID     string            `json:"task_id"`
		Generation uint64            `json:"generation"`
		Event      task.TaskLogEvent `json:"event"`
	}
	require.NoError(t, json.Unmarshal(second.Payload, &payload))
	assert.Equal(t, "task-1", payload.TaskID)
	assert.Equal(t, uint64(2), payload.Generation)
	assert.Equal(t, "ev-1", payload.Event.EventID)
	assert.Equal(t, "hello", payload.Event.Text)
	assert.Equal(t, 2, chained)
}

func readWSEvent(t *testing.T, ch <-chan []byte) WSEvent {
	t.Helper()
	select {
	case raw := <-ch:
		var event WSEvent
		require.NoError(t, json.Unmarshal(raw, &event))
		return event
	case <-time.After(time.Second):
		t.Fatal("expected task event WebSocket frame")
		return WSEvent{}
	}
}
