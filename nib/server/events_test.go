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
