package server_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/server"
)

func wsEndpoint(ts *httptest.Server) string {
	return "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws"
}

func TestWebSocketAuthBearerAndSubprotocol(t *testing.T) {
	srv := newTestServer(t, server.Config{})
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, resp, err := websocket.Dial(ctx, wsEndpoint(ts), nil)
	require.Error(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	_, resp, err = websocket.Dial(ctx, wsEndpoint(ts), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer wrong"}},
	})
	require.Error(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	conn, resp, err := websocket.Dial(ctx, wsEndpoint(ts)+"?topics="+server.TopicTaskEvents, &websocket.DialOptions{
		HTTPHeader:   http.Header{"Authorization": {"Bearer " + testAPIToken}},
		Subprotocols: []string{server.WebSocketSubprotocol},
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	assert.Equal(t, server.WebSocketSubprotocol, conn.Subprotocol())

	readCtx, stopRead := context.WithTimeout(ctx, 3*time.Second)
	defer stopRead()
	go publishTaskEventsUntilDone(srv, readCtx)

	_, raw, err := conn.Read(readCtx)
	require.NoError(t, err)
	var event client.WSEvent
	require.NoError(t, json.Unmarshal(raw, &event))
	assert.Equal(t, server.TopicTaskEvents, event.Topic)
	assert.Equal(t, "task_submitted", event.Type)
	require.NoError(t, conn.Close(websocket.StatusNormalClosure, "done"))
}

func publishTaskEventsUntilDone(srv *server.Server, ctx context.Context) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		srv.Hub().Publish(client.WSEvent{Topic: "sofa.worker.events", Type: "ignored", Payload: json.RawMessage(`{}`)})
		srv.Hub().Publish(client.WSEvent{Topic: server.TopicTaskEvents, Type: "task_submitted", Payload: json.RawMessage(`{"task_id":"t1"}`)})
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func TestWebSocketAuthViaSubprotocolBearerToken(t *testing.T) {
	srv := newTestServer(t, server.Config{})
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	encoded := base64.RawURLEncoding.EncodeToString([]byte(testAPIToken))
	conn, _, err := websocket.Dial(ctx, wsEndpoint(ts), &websocket.DialOptions{
		Subprotocols: []string{server.WebSocketSubprotocol, server.WebSocketBearerPrefix + encoded},
	})
	require.NoError(t, err)
	assert.Equal(t, server.WebSocketSubprotocol, conn.Subprotocol())
	require.NoError(t, conn.Close(websocket.StatusNormalClosure, "done"))

	wrong := base64.RawURLEncoding.EncodeToString([]byte("wrong-token"))
	_, resp, err := websocket.Dial(ctx, wsEndpoint(ts), &websocket.DialOptions{
		Subprotocols: []string{server.WebSocketSubprotocol, server.WebSocketBearerPrefix + wrong},
	})
	require.Error(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestWebSocketDevModeAllowsTokenlessLoopback(t *testing.T) {
	srv := newTestServer(t, server.Config{DevMode: true})
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsEndpoint(ts)+"?topics=nib.task.events", &websocket.DialOptions{
		Subprotocols: []string{server.WebSocketSubprotocol},
	})
	require.NoError(t, err)
	assert.Equal(t, server.WebSocketSubprotocol, conn.Subprotocol())
	require.NoError(t, conn.Close(websocket.StatusNormalClosure, "done"))
}

func TestServerStartPublicAndInternalLifecycle(t *testing.T) {
	srv := newTestServer(t, server.Config{
		PublicAddr:   "127.0.0.1:0",
		InternalAddr: "127.0.0.1:0",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, srv.Start(ctx))
	require.NotEmpty(t, srv.PublicAddr())
	require.NotEmpty(t, srv.InternalAddr())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+srv.PublicAddr()+"/healthz", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	require.NoError(t, srv.Stop(ctx))
}
