package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

// orderedResponseWriter records the order in which the capture talks to the transport.
type orderedResponseWriter struct {
	*httptest.ResponseRecorder
	events *[]string
}

func (o orderedResponseWriter) WriteHeader(status int) {
	*o.events = append(*o.events, "transport-headers")
	o.ResponseRecorder.WriteHeader(status)
}

func (o orderedResponseWriter) Write(p []byte) (int, error) {
	*o.events = append(*o.events, "transport-body")
	return o.ResponseRecorder.Write(p)
}

// TestSessionCaptureRegistersBeforeTheTransportSeesTheSessionID pins the ordering that makes a
// handshake immediately observable: the transport flushes the initialize response before ServeHTTP
// returns, so the registry has to learn the id while those headers are still inside the handler.
func TestSessionCaptureRegistersBeforeTheTransportSeesTheSessionID(t *testing.T) {
	t.Run("headers written explicitly", func(t *testing.T) {
		var events []string
		capture := &sessionCapture{
			ResponseWriter: orderedResponseWriter{ResponseRecorder: httptest.NewRecorder(), events: &events},
			onSession:      func(id string) { events = append(events, "register:"+id) },
		}
		capture.Header().Set(sessionIDHeader, "session-abc")
		capture.WriteHeader(http.StatusOK)
		_, err := capture.Write([]byte(`{"jsonrpc":"2.0"}`))
		require.NoError(t, err)

		id, status := capture.result()
		require.Equal(t, "session-abc", id)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, []string{"register:session-abc", "transport-headers", "transport-body"}, events,
			"the registry must know the id before the response leaves the handler")
	})

	t.Run("implicit headers from the first write", func(t *testing.T) {
		var events []string
		capture := &sessionCapture{
			ResponseWriter: orderedResponseWriter{ResponseRecorder: httptest.NewRecorder(), events: &events},
			onSession:      func(id string) { events = append(events, "register:"+id) },
		}
		capture.Header().Set(sessionIDHeader, "session-xyz")
		_, err := capture.Write([]byte(`{"jsonrpc":"2.0"}`))
		require.NoError(t, err)

		require.Equal(t, []string{"register:session-xyz", "transport-body"}, events)
	})

	t.Run("a session id is reported exactly once", func(t *testing.T) {
		var events []string
		capture := &sessionCapture{
			ResponseWriter: orderedResponseWriter{ResponseRecorder: httptest.NewRecorder(), events: &events},
			onSession:      func(id string) { events = append(events, "register:"+id) },
		}
		capture.Header().Set(sessionIDHeader, "session-once")
		capture.WriteHeader(http.StatusOK)
		_, err := capture.Write([]byte("first"))
		require.NoError(t, err)
		_, err = capture.Write([]byte("second"))
		require.NoError(t, err)
		_, _ = capture.result()

		assert.Equal(t, 1, strings.Count(strings.Join(events, ","), "register:session-once"),
			"re-registering would refresh lastSeen on every write")
	})

	t.Run("a request without a new session id reports nothing", func(t *testing.T) {
		var events []string
		capture := &sessionCapture{
			ResponseWriter: orderedResponseWriter{ResponseRecorder: httptest.NewRecorder(), events: &events},
			onSession:      func(id string) { events = append(events, "register:"+id) },
		}
		capture.WriteHeader(http.StatusAccepted)
		_, err := capture.Write([]byte("{}"))
		require.NoError(t, err)

		id, status := capture.result()
		assert.Empty(t, id)
		assert.Equal(t, http.StatusAccepted, status)
		assert.Equal(t, []string{"transport-headers", "transport-body"}, events)
	})
}

// TestReaperGoroutineEvictsExpiredSessions pins the ticker wiring that the external predicate test
// deliberately isolates: an entry backdated past the idle window must leave the registry through the
// goroutine started by New. Deleting the reap call from the tick branch of reapIdleSessions fails
// here immediately, while the predicate stays deterministically testable above.
func TestReaperGoroutineEvictsExpiredSessions(t *testing.T) {
	h, err := New(Config{Service: handshakeOnlyService{}, SessionTimeout: 80 * time.Millisecond})
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close() })

	h.mu.Lock()
	h.sessions["tick-expired"] = &sessionRecord{lastSeen: time.Now().Add(-time.Hour)}
	// Witness the insertion inside the same critical section: the reaper only mutates the registry
	// under h.mu, so reading len(h.sessions) here cannot race the first tick.
	registered := len(h.sessions)
	h.mu.Unlock()
	require.Equal(t, 1, registered, "the backdated record must be in the registry")

	require.Eventually(t, func() bool { return h.SessionCount() == 0 }, 10*time.Second, 5*time.Millisecond,
		"the reaper tick must evict a session that expired long before the test started")
}

// TestLateInitializedNotificationNeverResurrectsDeletedSession pins the race behind a DELETE-terminated
// session reappearing in the registry: the SDK answers notifications/initialized with 202 before
// dispatching it asynchronously, so DELETE can drop the record first; the late callback must enrich
// only an existing record instead of recreating a dead session.
func TestLateInitializedNotificationNeverResurrectsDeletedSession(t *testing.T) {
	h, ts := newSessionTestHandler(t)
	sessionID := initializeOnly(t, ts)
	require.Equal(t, 1, h.SessionCount())

	h.dropSession(sessionID)
	require.Equal(t, 0, h.SessionCount())

	closed := h.enrichInitializedSession(sessionID, nil, "principal-late", "late-client")
	assert.False(t, closed, "the handler is still running")
	assert.Equal(t, 0, h.SessionCount(), "a late initialized notification must not resurrect a deleted session")

	sessionID = initializeOnly(t, ts)
	require.Equal(t, 1, h.SessionCount())
	closed = h.enrichInitializedSession(sessionID, nil, "principal-ok", "client-ok")
	assert.False(t, closed)
	info, ok := h.SessionInfo(sessionID)
	require.True(t, ok)
	assert.Equal(t, "principal-ok", info.Principal)
	assert.Equal(t, "client-ok", info.Client)
}
