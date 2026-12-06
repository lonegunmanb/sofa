package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// handshakeOnlyService satisfies Config.Service without implementing the read surface: these tests
// only exercise the transport's session lifecycle, so no tool or resource is ever invoked.
type handshakeOnlyService struct{ Service }

// newSessionTestHandler serves the MCP handler on a real HTTP listener. A live SSE stream makes
// httptest.Server.Close block until the client connection is severed, so the cleanup severs it first.
func newSessionTestHandler(t *testing.T) (*Handler, *httptest.Server) {
	t.Helper()
	h, err := New(Config{Service: handshakeOnlyService{}})
	require.NoError(t, err)
	ts := httptest.NewServer(h)
	t.Cleanup(func() {
		_ = h.Close()
		ts.CloseClientConnections()
		ts.Close()
	})
	return h, ts
}

// initializeOnly performs the initialize handshake but deliberately never sends the
// notifications/initialized notification, which is the window QC-003 identified: the SDK has a live
// session while the wrapper's initialized callback has not run.
func initializeOnly(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"probe","version":"1"}}}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, ts.URL, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "initialize failed: %s", raw)
	sessionID := resp.Header.Get(sessionIDHeader)
	require.NotEmpty(t, sessionID, "initialize must hand out a session id")
	return sessionID
}

// deleteThroughTransport drives the transport's DELETE path directly, bypassing the shutting-down
// shim in ServeHTTP so the SDK's own answer is observable.
func deleteThroughTransport(t *testing.T, h *Handler, sessionID string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodDelete, MCPEndpointPath, nil)
	require.NoError(t, err)
	req.Header.Set(sessionIDHeader, sessionID)
	rec := httptest.NewRecorder()
	h.httpHandler.ServeHTTP(rec, req)
	return rec.Code
}

// TestCloseReleasesHandshakeOnlySessionInTransport pins C3's SDK-teardown rule: shutdown must reach
// the transport, not just clear the wrapper's registry. A session that completed initialize but never
// sent the initialized notification carries no SDK handle, so Close can only release it by driving
// the transport's own DELETE path; afterwards that path answers "session not found".
func TestCloseReleasesHandshakeOnlySessionInTransport(t *testing.T) {
	t.Run("a handshake-only session is live in the transport and in the registry", func(t *testing.T) {
		h, ts := newSessionTestHandler(t)
		sessionID := initializeOnly(t, ts)
		assert.Equal(t, 1, h.SessionCount())
		assert.Equal(t, http.StatusNoContent, deleteThroughTransport(t, h, sessionID),
			"control: a live session answers DELETE with 204, so a 404 below can only mean the SDK dropped it")
	})

	t.Run("Close releases the transport-side session", func(t *testing.T) {
		h, ts := newSessionTestHandler(t)
		sessionID := initializeOnly(t, ts)
		require.Equal(t, 1, h.SessionCount())

		require.NoError(t, h.Close())
		assert.Equal(t, 0, h.SessionCount(), "shutdown must clear the registry")

		assert.Equal(t, http.StatusNotFound, deleteThroughTransport(t, h, sessionID),
			"the SDK must have dropped the session, otherwise it outlives Close")
	})

	t.Run("a client-deleted session is not reported as a shutdown error", func(t *testing.T) {
		h, ts := newSessionTestHandler(t)
		sessionID := initializeOnly(t, ts)
		require.Equal(t, http.StatusNoContent, deleteThroughTransport(t, h, sessionID))
		require.NoError(t, h.Close(), "a session the client already released must not fail shutdown")
		assert.Equal(t, 0, h.SessionCount())
	})
}

// TestSessionTeardownIsIdempotent documents that Close is safe to repeat and that a session already
// released by its client is not reported as a shutdown error.
func TestSessionTeardownIsIdempotent(t *testing.T) {
	h, ts := newSessionTestHandler(t)
	sessionID := initializeOnly(t, ts)
	require.Equal(t, http.StatusNoContent, deleteThroughTransport(t, h, sessionID))

	require.NoError(t, h.Close())
	require.NoError(t, h.Close())

	body, err := json.Marshal(map[string]string{"jsonrpc": "2.0", "id": "2", "method": "ping"})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, ts.URL, strings.NewReader(string(body)))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(sessionIDHeader, sessionID)
	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}
