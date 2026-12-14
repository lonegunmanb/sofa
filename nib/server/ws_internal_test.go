package server

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/client"
)

func TestWSHubTopicFilteringAndBoundedSlowClientCancellation(t *testing.T) {
	hub := NewWSHub(1)
	ctx, cancel := context.WithCancel(context.Background())
	sub, ch, ok := hub.subscribe(parseWSTopics(" topic-a , , topic-b "), cancel)
	require.True(t, ok)
	defer hub.unsubscribe(sub)

	hub.Publish(client.WSEvent{Topic: "topic-c", Type: "filtered", Payload: json.RawMessage(`{}`)})
	select {
	case raw := <-ch:
		t.Fatalf("filtered topic delivered: %s", raw)
	default:
	}

	hub.Publish(client.WSEvent{Topic: "topic-a", Type: "first", Payload: json.RawMessage(`{"n":1}`)})
	raw := <-ch
	var got client.WSEvent
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.Equal(t, "topic-a", got.Topic)
	assert.Equal(t, "first", got.Type)
	assert.JSONEq(t, `{"n":1}`, string(got.Payload))
	assert.False(t, got.Timestamp.IsZero())

	hub.Publish(client.WSEvent{Topic: "topic-b", Payload: json.RawMessage(`{}`)})
	hub.Publish(client.WSEvent{Topic: "topic-b", Payload: json.RawMessage(`{}`)})
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("slow subscriber was not cancelled when its bounded buffer overflowed")
	}
}

func TestWSHubUnfilteredSubscriberAndClose(t *testing.T) {
	hub := NewWSHub(2)
	ctx, cancel := context.WithCancel(context.Background())
	sub, ch, ok := hub.subscribe(nil, cancel)
	require.True(t, ok)

	hub.Publish(client.WSEvent{Topic: "any.topic", Type: "evt", Payload: json.RawMessage(`{}`)})
	raw := <-ch
	var got client.WSEvent
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.Equal(t, "any.topic", got.Topic)

	hub.Close()
	_, open := <-ch
	assert.False(t, open)
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("Close did not cancel the subscriber")
	}
	hub.Close()
	_, _, ok = hub.subscribe(nil, nil)
	assert.False(t, ok)
	assert.NotNil(t, sub)
}

func TestWSHubHandleWorkerLifecycle(t *testing.T) {
	hub := NewWSHub(4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sub, ch, ok := hub.subscribe(parseWSTopics(registry.DefaultWorkerEventsTopic), cancel)
	require.True(t, ok)
	defer hub.unsubscribe(sub)

	require.NoError(t, hub.HandleWorkerLifecycle(registry.DefaultWorkerEventsTopic, nil))
	require.Error(t, hub.HandleWorkerLifecycle(registry.DefaultWorkerEventsTopic, []byte("{")))

	event := registry.WorkerLifecycleEvent{
		EventID:   "evt-1",
		Seq:       3,
		Kind:      "task_started",
		ProcessID: "proc-1",
		AppID:     "app-1",
		Timestamp: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
	}
	rawIn, err := json.Marshal(event)
	require.NoError(t, err)
	require.NoError(t, hub.HandleWorkerLifecycle(registry.DefaultWorkerEventsTopic, rawIn))

	rawOut := <-ch
	var got client.WSEvent
	require.NoError(t, json.Unmarshal(rawOut, &got))
	assert.Equal(t, registry.DefaultWorkerEventsTopic, got.Topic)
	assert.Equal(t, "task_started", got.Type)
	assert.Equal(t, event.Timestamp, got.Timestamp)
	assert.JSONEq(t, string(rawIn), string(got.Payload))
	select {
	case <-ctx.Done():
		t.Fatal("healthy subscriber was cancelled")
	default:
	}
}
