package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/brand"
)

// TestWSHubClientBufferIsGenerous guards the backpressure budget: 512 buffered frames absorb a
// burst of streamed deltas before any frame is dropped.
func TestWSHubClientBufferIsGenerous(t *testing.T) {
	assert.Equal(t, 512, defaultWSClientBuffer)
}

// TestWSHubTopicFilterDropsUnsubscribedTopics proves a topic-filtered subscriber never receives
// frames from topics it did not subscribe to, even when the publisher is flooding.
func TestWSHubTopicFilterDropsUnsubscribedTopics(t *testing.T) {
	hub := NewWSHub(defaultWSClientBuffer)
	defer hub.Close()

	var cancelled atomic.Bool
	_, ch, ok := hub.subscribe("", map[string]struct{}{run.DefaultRunEventsTopic: {}}, func() { cancelled.Store(true) })
	require.True(t, ok)

	for i := 0; i < 1000; i++ {
		hub.Publish(WSEvent{Topic: runner.EventsTopic, Type: "assistant_message_delta", Payload: json.RawMessage(`{}`)})
	}
	hub.Publish(WSEvent{Topic: run.DefaultRunEventsTopic, Type: "run_status:RUNNING", Payload: json.RawMessage(`{}`)})

	select {
	case raw, open := <-ch:
		require.True(t, open, "channel must stay open under a topic-filtered flood")
		var ev WSEvent
		require.NoError(t, json.Unmarshal(raw, &ev))
		assert.Equal(t, run.DefaultRunEventsTopic, ev.Topic, "only the subscribed topic may be delivered")
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the subscribed run event must still be delivered")
	}
	assert.False(t, cancelled.Load(), "a filtered-out flood must never cancel the subscriber")

	select {
	case extra := <-ch:
		require.FailNow(t, "unexpected extra frame", string(extra))
	default:
	}
}

// TestWSHubOverflowDropsStreamingDeltasWithoutKicking proves a delta flood beyond the buffer is
// silently dropped instead of disconnecting the dashboard.
func TestWSHubOverflowDropsStreamingDeltasWithoutKicking(t *testing.T) {
	hub := NewWSHub(defaultWSClientBuffer)
	defer hub.Close()

	var cancelled atomic.Bool
	_, ch, ok := hub.subscribe("", nil, func() { cancelled.Store(true) })
	require.True(t, ok)

	total := defaultWSClientBuffer + 200
	for i := 0; i < total; i++ {
		typ := "assistant_message_delta"
		if i%2 == 1 {
			typ = "tool_shell_output"
		}
		hub.Publish(WSEvent{Topic: runner.EventsTopic, Type: typ, Payload: json.RawMessage(`{}`)})
	}

	assert.False(t, cancelled.Load(), "dropping streaming deltas must not kick the subscriber")

	drained := 0
	for {
		select {
		case _, open := <-ch:
			require.True(t, open, "channel must remain open after delta drops")
			drained++
			continue
		default:
		}
		break
	}
	assert.Equal(t, defaultWSClientBuffer, drained, "buffer must hold exactly the preserved frames")
}

// TestWSHubOverflowKicksOnCriticalFrame proves a flood of non-delta frames still disconnects a
// genuinely stuck subscriber.
func TestWSHubOverflowKicksOnCriticalFrame(t *testing.T) {
	hub := NewWSHub(defaultWSClientBuffer)
	defer hub.Close()

	var cancelled atomic.Bool
	_, ch, ok := hub.subscribe("", nil, func() { cancelled.Store(true) })
	require.True(t, ok)

	total := defaultWSClientBuffer + 10
	for i := 0; i < total; i++ {
		hub.Publish(WSEvent{Topic: run.DefaultRunEventsTopic, Type: "run_status:RUNNING", Payload: json.RawMessage(`{}`)})
	}

	assert.True(t, cancelled.Load(), "a stuck subscriber must be kicked on critical frames")
	assert.Len(t, ch, defaultWSClientBuffer)
}

// TestWSHubSubscribeParsesTopicList covers the ?topics= grammar: empty means "all topics".
func TestWSHubSubscribeParsesTopicList(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want map[string]struct{}
	}{
		{name: "empty means all topics", raw: "", want: nil},
		{name: "whitespace only", raw: "   ", want: nil},
		{name: "comma separated with blanks", raw: " sofa.run.events , ,sofa-events ", want: map[string]struct{}{
			run.DefaultRunEventsTopic: {},
			runner.EventsTopic:        {},
		}},
		{name: "duplicates collapse", raw: "sofa-events,sofa-events", want: map[string]struct{}{runner.EventsTopic: {}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, parseWSTopics(tc.raw))
		})
	}
}

// TestWebSocketTopicsQueryFilter is the end-to-end guard: 1000 streamed deltas must not
// disconnect a dashboard that only subscribed to run events.
func TestWebSocketTopicsQueryFilter(t *testing.T) {
	const token = "test-secret-token-123"
	srv := &Server{cfg: Config{APIToken: token}, hub: NewWSHub(defaultWSClientBuffer)}
	defer srv.hub.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/ws", srv.handleWebSocket)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws?topics=sofa.run.events"
	hdr := http.Header{
		"Sec-WebSocket-Protocol": []string{
			WebSocketSubprotocol + ", " + WebSocketBearerPrefix + base64.RawURLEncoding.EncodeToString([]byte(token)),
		},
	}
	// coder/websocket rejects a negotiated subprotocol it was not told to expect, so mirror the
	// bearer handshake through both the raw header and DialOptions.Subprotocols.
	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader:   hdr,
		Subprotocols: []string{WebSocketSubprotocol},
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Equal(t, WebSocketSubprotocol, resp.Header.Get("Sec-WebSocket-Protocol"))
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	readErr := make(chan error, 1)
	received := make(chan WSEvent, 8)
	go func() {
		for {
			_, data, rErr := conn.Read(ctx)
			if rErr != nil {
				readErr <- rErr
				return
			}
			var ev WSEvent
			if uErr := json.Unmarshal(data, &ev); uErr != nil {
				readErr <- uErr
				return
			}
			received <- ev
		}
	}()

	// A successful Ping proves the server registered the hub subscriber, so the flood below
	// cannot be silently lost into a not-yet-subscribed hub.
	require.NoError(t, conn.Ping(ctx), "the WebSocket must be subscribed before publishing")

	for i := 0; i < 1000; i++ {
		srv.hub.Publish(WSEvent{Topic: runner.EventsTopic, Type: "assistant_message_delta", Payload: json.RawMessage(`{}`)})
	}
	srv.hub.Publish(WSEvent{Topic: run.DefaultRunEventsTopic, Type: "run_status:RUNNING", Payload: json.RawMessage(`{}`)})

	select {
	case err := <-readErr:
		require.FailNow(t, "1000 filtered deltas must not disconnect the subscriber", err.Error())
	case ev := <-received:
		assert.Equal(t, run.DefaultRunEventsTopic, ev.Topic)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for the subscribed run event")
	}

	select {
	case err := <-readErr:
		require.FailNow(t, "connection dropped after the flood", err.Error())
	case ev := <-received:
		require.FailNow(t, "filtered delta leaked to the client", ev.Topic+" "+ev.Type)
	default:
	}
}

// errWSTestTimeout reports that no frame arrived inside the test's expect window.
var errWSTestTimeout = errors.New("ws test: timed out waiting for a frame")

// dialWorkerWSTestClient dials /ws with the bearer subprotocol handshake and the given query.
func dialWorkerWSTestClient(t *testing.T, baseURL, token, query string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	headers := http.Header{
		"Sec-WebSocket-Protocol": []string{
			WebSocketSubprotocol + ", " + WebSocketBearerPrefix + base64.RawURLEncoding.EncodeToString([]byte(token)),
		},
	}
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(baseURL, "http")+"/ws"+query, &websocket.DialOptions{
		HTTPHeader:   headers,
		Subprotocols: []string{WebSocketSubprotocol},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
	return conn
}

// wsFrameReader consumes one connection in the background so a negative assertion never cancels a
// read context, which would tear the connection down.
type wsFrameReader struct {
	frames chan WSEvent
	errs   chan error
}

func startWSFrameReader(t *testing.T, conn *websocket.Conn) *wsFrameReader {
	t.Helper()
	reader := &wsFrameReader{frames: make(chan WSEvent, 16), errs: make(chan error, 1)}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	go func() {
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				reader.errs <- err
				return
			}
			var ev WSEvent
			if unmarshalErr := json.Unmarshal(data, &ev); unmarshalErr != nil {
				reader.errs <- unmarshalErr
				return
			}
			reader.frames <- ev
		}
	}()
	return reader
}

func (r *wsFrameReader) next(timeout time.Duration) (WSEvent, error) {
	select {
	case ev := <-r.frames:
		return ev, nil
	case err := <-r.errs:
		return WSEvent{}, err
	case <-time.After(timeout):
		return WSEvent{}, errWSTestTimeout
	}
}

// dialWorkerWS dials, starts the background reader and then pings. The successful pong proves the
// server registered the hub subscriber, so the publish below cannot race the subscription.
func dialWorkerWS(t *testing.T, baseURL, token, query string) *wsFrameReader {
	t.Helper()
	conn := dialWorkerWSTestClient(t, baseURL, token, query)
	reader := startWSFrameReader(t, conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, conn.Ping(ctx), "the WebSocket must be subscribed before publishing")
	return reader
}

// TestWorkerLifecycleEventsFanOutToWebSocketSubscribers pins the slice 149 fan-out contract: worker
// lifecycle frames are topic- and run-scoped like every other control-plane event.
func TestWorkerLifecycleEventsFanOutToWebSocketSubscribers(t *testing.T) {
	const token = "worker-lifecycle-token"
	srv := &Server{cfg: Config{APIToken: token}, hub: NewWSHub(defaultWSClientBuffer)}
	defer srv.hub.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/ws", srv.handleWebSocket)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	global := dialWorkerWS(t, ts.URL, token, "?topics=sofa.worker.events")
	other := dialWorkerWS(t, ts.URL, token, "?topics=sofa-events")
	scoped := dialWorkerWS(t, ts.URL, token, "?topics=sofa.worker.events&run_id=run-1")

	drained := []byte(`{"event_id":"evt_wdrain_w1_3","seq":3,"kind":"drained","process_id":"w1",` +
		`"hostname":"w1-host","timestamp":"2026-07-28T10:00:00Z","active_slots":0,"max_concurrency":16,` +
		`"taints":["maint"],"tainted":true,"reason":"tainted_while_idle"}`)
	require.NoError(t, srv.HandlePubSubEvent(context.Background(), sofaWorkerTopic281b(t), drained))

	ev, err := global.next(10 * time.Second)
	require.NoError(t, err)
	assert.Equal(t, sofaWorkerTopic281b(t), ev.Topic)
	assert.Equal(t, registry.WorkerEventDrained, ev.Type)
	assert.Empty(t, ev.RunID, "a drained frame is cluster scoped")
	assert.Contains(t, string(ev.Payload), "evt_wdrain_w1_3")
	assert.Equal(t, "2026-07-28T10:00:00Z", ev.Timestamp.UTC().Format(time.RFC3339))

	_, err = other.next(300 * time.Millisecond)
	assert.ErrorIs(t, err, errWSTestTimeout, "a sofa-events subscriber must not receive worker frames")
	_, err = scoped.next(300 * time.Millisecond)
	assert.ErrorIs(t, err, errWSTestTimeout, "a run-scoped connection must not receive a cluster-level drained frame")

	started := []byte(`{"event_id":"evt_wtask_w1_4","seq":4,"kind":"task_started","process_id":"w1",` +
		`"run_id":"run-1","node_addr":"node-a","timestamp":"2026-07-28T10:00:01Z","active_slots":1,` +
		`"max_concurrency":16,"taints":[],"tainted":false,"task_kind":"worker"}`)
	require.NoError(t, srv.HandlePubSubEvent(context.Background(), sofaWorkerTopic281b(t), started))

	// The run-scoped connection only ever sees the run-scoped kind.
	ev, err = scoped.next(10 * time.Second)
	require.NoError(t, err)
	assert.Equal(t, registry.WorkerEventTaskStarted, ev.Type)
	assert.Equal(t, "run-1", ev.RunID)
	assert.Equal(t, "node-a", ev.NodeAddr)

	ev, err = global.next(10 * time.Second)
	require.NoError(t, err)
	assert.Equal(t, registry.WorkerEventTaskStarted, ev.Type)
}

// sofaWorkerTopic281b is independent of the Nib registry default.
func sofaWorkerTopic281b(t *testing.T) string {
	t.Helper()
	const want = "sofa.worker.events"
	if cfg, ok := any(brand.DefaultSofa()).(interface{ WorkerEventsTopic() string }); ok {
		require.Equal(t, want, cfg.WorkerEventsTopic())
		return cfg.WorkerEventsTopic()
	}
	return want
}

// TestWorkerLifecycleFramesAreNeverDroppable pins the blueprint prohibition: the four lifecycle kinds
// are low-frequency control-plane state transitions, so back-pressure must never silently discard
// them the way it discards daemon streaming deltas.
func TestWorkerLifecycleFramesAreNeverDroppable(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{
		registry.WorkerEventTaskStarted,
		registry.WorkerEventDrained,
		registry.WorkerEventTaintsCleared,
		registry.WorkerEventLivenessChanged,
	} {
		assert.False(t, isDroppableStreamingFrame(WSEvent{Topic: sofaWorkerTopic281b(t), Type: kind}), kind)
	}
}

// TestPubSubSubscriptionsBridgeWorkerLifecycleTopic pins the Dapr subscription that turns
// sofa.worker.events into both a WebSocket fan-out and a SEP-3415 journaled event.
func TestPubSubSubscriptionsBridgeWorkerLifecycleTopic(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 7, 28, 10, 0, 0, 0, time.UTC)
	journal := mcpjournal.NewMemoryJournal()
	journal.SetClock(func() time.Time { return now })
	ingestor := mcpserver.NewEventIngestor(mcpserver.EventIngestorOptions{
		Journal: journal,
		Now:     func() time.Time { return now },
	})
	srv := &Server{cfg: Config{}, hub: NewWSHub(defaultWSClientBuffer), mcpEvents: ingestor}
	defer srv.hub.Close()

	var worker *pubSubSubscription
	for _, sub := range srv.pubSubSubscriptions() {
		candidate := sub
		if candidate.topic == sofaWorkerTopic281b(t) {
			worker = &candidate
		}
	}
	require.NotNil(t, worker, "the server must subscribe sofa.worker.events")
	assert.Equal(t, "/pubsub/sofa-worker-events", worker.route)

	_, frames, subscribed := srv.hub.subscribe("", map[string]struct{}{sofaWorkerTopic281b(t): {}}, nil)
	require.True(t, subscribed)

	raw := []byte(`{"event_id":"evt_wtclear_w1_9","seq":9,"kind":"taints_cleared","process_id":"w1",` +
		`"hostname":"w1-host","timestamp":"2026-07-28T10:00:00Z","active_slots":0,"max_concurrency":16,` +
		`"taints":[],"tainted":false,"previous_taints":["maint"]}`)
	retry, err := worker.handle(ctx, &common.TopicEvent{RawData: raw})
	require.NoError(t, err)
	assert.False(t, retry)

	select {
	case msg := <-frames:
		var frame WSEvent
		require.NoError(t, json.Unmarshal(msg, &frame))
		assert.Equal(t, sofaWorkerTopic281b(t), frame.Topic)
		assert.Equal(t, registry.WorkerEventTaintsCleared, frame.Type)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the worker subscription must fan the frame out to /api/v1/ws")
	}

	res := pollWorkerEvents(t, ingestor, mcpserver.EventWorkerTaintsCleared)
	require.Len(t, res.Events, 1, "the same frame must be journaled for poll/stream/webhook subscribers")
	assert.Equal(t, "evt_wtclear_w1_9", res.Events[0].EventID)
}
