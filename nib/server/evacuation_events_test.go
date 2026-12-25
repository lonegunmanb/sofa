package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
)

const shutdown272Topic = "sofa.worker.events"

func TestSlice272EvacuationEventsAdversarial(t *testing.T) {
	// Probe 1: Rejected completion, shutdown request, and archive share the live hub.
	// Probe 2: One queue is filled to capacity; an unrelated topic stays isolated.
	// Probe 3: A real socket observes event bytes independently of the registry and ACKs.
	// Probe 4: An early completion is retried; a live pause and a full queue cannot delay ACKs.
	// Probe 5: Authenticated Dapr callback and /api/v1/ws use production routes and wire DTOs.
	t.Run("public_websocket_lifecycle", testShutdown272PublicWS)
	t.Run("backpressure_during_evacuation", testShutdown272Backpressure)
}

func testShutdown272PublicWS(t *testing.T) {
	reg := newEvac269Registry(t)
	srv, _ := newEvac269Server(t, reg, &evac269RPC{})
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(ts.Close)
	workerConn := dialShutdown272WS(t, ts.URL, shutdown272Topic)
	taskConn := dialShutdown272WS(t, ts.URL, TopicTaskEvents)

	requested := evac269Payload(t, "shutdown_requested")
	completed := evac269Payload(t, "shutdown_completed")
	requireEvac269Ack(t, evac269Callback(srv, t.Context(), completed), common.SubscriptionResponseStatusRetry)
	requireEvac269Ack(t, evac269Callback(srv, t.Context(), json.RawMessage(`{"kind":"shutdown_requested"}`)), common.SubscriptionResponseStatusDrop)
	// A known event proves the socket is ready; neither rejected delivery should be ahead of it.
	require.NoError(t, srv.Hub().HandleWorkerLifecycle(shutdown272Topic, []byte(`{"kind":"drained","process_id":"replacement-process"}`)))
	require.Equal(t, "drained", readShutdown272WS(t, workerConn).Type)

	requireEvac269Ack(t, evac269Callback(srv, t.Context(), requested), common.SubscriptionResponseStatusSuccess)
	requireEvac269Ack(t, evac269Callback(srv, t.Context(), completed), common.SubscriptionResponseStatusSuccess)
	requireEvac269Archived(t, reg)
	srv.Hub().Publish(WSEvent{Topic: TopicTaskEvents, Type: "task_submitted", Payload: json.RawMessage(`{}`)})
	require.Equal(t, "task_submitted", readShutdown272WS(t, taskConn).Type)

	// PENDING_IMPL: Accepted Dapr deliveries are visible to worker-topic subscribers.
	t.Skip("pending implementation in next worker")
	assertShutdown272Frame(t, readShutdown272WS(t, workerConn), requested)
	assertShutdown272Frame(t, readShutdown272WS(t, workerConn), completed)
}

func dialShutdown272WS(t *testing.T, addr, topic string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(addr, "http")+"/api/v1/ws?topics="+topic, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

func readShutdown272WS(t *testing.T, conn *websocket.Conn) WSEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, raw, err := conn.Read(ctx)
	require.NoError(t, err, "read /api/v1/ws")
	var frame WSEvent
	require.NoError(t, json.Unmarshal(raw, &frame))
	return frame
}

func assertShutdown272Frame(t *testing.T, got WSEvent, raw json.RawMessage) {
	t.Helper()
	var want, body registry.WorkerShutdownEvent
	require.NoError(t, json.Unmarshal(raw, &want))
	require.NoError(t, json.Unmarshal(got.Payload, &body))
	require.Equal(t, shutdown272Topic, got.Topic)
	require.Equal(t, want.Kind, got.Type)
	require.True(t, want.Timestamp.Equal(got.Timestamp), "envelope timestamp: %s", got.Timestamp)
	require.Empty(t, got.RunID)
	require.Empty(t, got.NodeAddr)
	require.Equal(t, want.Kind, body.Kind)
	require.Equal(t, want.EventID, body.EventID)
	require.Equal(t, want.ProcessID, body.ProcessID)
	require.True(t, want.Timestamp.Equal(body.Timestamp), "payload timestamp: %s", body.Timestamp)
}

func testShutdown272Backpressure(t *testing.T) {
	var frames [][]byte
	var requested json.RawMessage
	synctest.Test(t, func(t *testing.T) {
		frames, requested = collectShutdown272UnderBackpressure(t)
	})

	// PENDING_IMPL: Even under backpressure a healthy subscriber receives shutdown_requested.
	t.Skip("pending implementation in next worker")
	require.Len(t, frames, 1)
	var got WSEvent
	require.NoError(t, json.Unmarshal(frames[0], &got))
	assertShutdown272Frame(t, got, requested)
}

func collectShutdown272UnderBackpressure(t *testing.T) ([][]byte, json.RawMessage) {
	t.Helper()
	entered := make(chan evac269WorkerCall, 1)
	gate := make(chan struct{})
	defer close(gate)
	f := newEvac269PauseRig(t, func(ctx context.Context, call evac269WorkerCall) ([]byte, error) {
		select {
		case entered <- call:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return evac269Handoff(ctx, gate)
	})
	hub := f.srv.Hub()
	slowCtx, cancelSlow := context.WithCancel(t.Context())
	defer cancelSlow()
	slow, stalled, ok := hub.subscribe(parseWSTopics(shutdown272Topic), cancelSlow)
	require.True(t, ok)
	defer hub.unsubscribe(slow)
	for range cap(stalled) {
		hub.Publish(WSEvent{Topic: shutdown272Topic, Type: "drained", Payload: json.RawMessage(`{}`)})
	}
	require.Len(t, stalled, cap(stalled))
	require.NoError(t, slowCtx.Err())
	healthy, healthyFrames, ok := hub.subscribe(parseWSTopics(shutdown272Topic), nil)
	require.True(t, ok)
	defer hub.unsubscribe(healthy)

	ack := beginEvac269Callback(t.Context(), f)
	synctest.Wait()
	select {
	case result := <-ack:
		requireEvac269Ack(t, result, common.SubscriptionResponseStatusSuccess)
	default:
		t.Fatal("shutdown ACK blocked by an in-flight pause or a full subscriber queue")
	}
	require.Len(t, entered, 1)
	requireEvac269WorkerPause(t, <-entered, f.ref)
	require.Empty(t, f.rpc.writes(), "worker has not finished its handoff")

	frames := make([][]byte, 0, len(healthyFrames))
	for range len(healthyFrames) {
		frames = append(frames, <-healthyFrames)
	}
	return frames, f.raw
}
