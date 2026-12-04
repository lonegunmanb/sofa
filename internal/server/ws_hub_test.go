package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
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
		hub.Publish(WSEvent{Topic: daemon.EventsTopic, Type: "assistant_message_delta", Payload: json.RawMessage(`{}`)})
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
		hub.Publish(WSEvent{Topic: daemon.EventsTopic, Type: typ, Payload: json.RawMessage(`{}`)})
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
			daemon.EventsTopic:        {},
		}},
		{name: "duplicates collapse", raw: "sofa-events,sofa-events", want: map[string]struct{}{daemon.EventsTopic: {}}},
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
		srv.hub.Publish(WSEvent{Topic: daemon.EventsTopic, Type: "assistant_message_delta", Payload: json.RawMessage(`{}`)})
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
