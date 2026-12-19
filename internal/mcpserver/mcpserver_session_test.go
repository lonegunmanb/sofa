package mcpserver_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/server"
)

// digestPrincipal is the contract's C2 principal for a bearer token: `token:` followed by the first
// 16 hex characters of the token's SHA-256 digest.
func digestPrincipal(token string) string {
	sum := sha256.Sum256([]byte(token))
	return mcpserver.TokenPrincipalPrefix + hex.EncodeToString(sum[:])[:16]
}

// seededSession performs a raw initialize handshake and returns the session id plus a response whose
// body has already been fully drained, so the server has finished registering the session.
func seededSession(t *testing.T, f *mcpFixture) string {
	t.Helper()
	resp := postMCP(t, f.endpoint(), map[string]string{
		"Authorization": "Bearer " + mcpTestToken,
		"Origin":        f.http.URL,
	}, mcpInitializeBody())
	drain(t, resp)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	sessionID := resp.Header.Get("Mcp-Session-Id")
	require.NotEmpty(t, sessionID, "initialize must hand out a session id")
	return sessionID
}

// drain reads and closes a response body so the server handler can run to completion.
func drain(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	if resp == nil || resp.Body == nil {
		return nil
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	return body
}

// sseStream is an open standalone Streamable HTTP GET stream.
type sseStream struct {
	resp *http.Response
	done chan error
}

// openSSEStream opens the server-initiated SSE stream for sessionID and fails the test unless the
// transport really upgraded the request to `text/event-stream`.
func openSSEStream(t *testing.T, f *mcpFixture, sessionID string) *sseStream {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, f.endpoint(), nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+mcpTestToken)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Mcp-Session-Id", sessionID)

	type result struct {
		resp *http.Response
		err  error
	}
	opened := make(chan result, 1)
	go func() {
		// No client timeout: the whole point is to hold the stream open until shutdown.
		resp, doErr := (&http.Client{}).Do(req)
		opened <- result{resp: resp, err: doErr}
	}()

	var got result
	select {
	case got = <-opened:
	case <-time.After(15 * time.Second):
		t.Fatal("the standalone SSE stream must open within 15s")
	}
	require.NoError(t, got.err)
	require.Equal(t, http.StatusOK, got.resp.StatusCode)
	require.Contains(t, got.resp.Header.Get("Content-Type"), "text/event-stream")

	stream := &sseStream{resp: got.resp, done: make(chan error, 1)}
	go func() {
		_, copyErr := io.Copy(io.Discard, got.resp.Body)
		_ = got.resp.Body.Close()
		stream.done <- copyErr
	}()
	return stream
}

// waitClosed asserts the server closed the stream within timeout. The body is always closed
// afterwards so a failing assertion cannot wedge the fixture teardown on a live connection.
func (s *sseStream) waitClosed(t *testing.T, timeout time.Duration) {
	t.Helper()
	defer func() { _ = s.resp.Body.Close() }()
	select {
	case err := <-s.done:
		_ = err
	case <-time.After(timeout):
		t.Fatal("an open SSE stream must terminate when the control plane shuts down")
	}
}

// TestMCPPrincipal_TokenDigestNeverRawCredential covers QC-002: the principal bound to the request
// context and the session registry is a SHA-256 digest, never credential bytes.
func TestMCPPrincipal_TokenDigestNeverRawCredential(t *testing.T) {
	want := digestPrincipal(mcpTestToken)

	t.Run("principal is the sha256 digest and is stable", func(t *testing.T) {
		assert.Equal(t, want, mcpserver.TokenPrincipal(mcpTestToken))
		assert.Equal(t, want, mcpserver.TokenPrincipal(mcpTestToken), "the same token must map to the same principal")
		assert.NotEqual(t, want, mcpserver.TokenPrincipal(mcpTestToken+"x"),
			"a different token must map to a different principal")
	})

	t.Run("a short token is not disclosed by its principal", func(t *testing.T) {
		const short = "abc"
		principal := mcpserver.TokenPrincipal(short)
		assert.Equal(t, digestPrincipal(short), principal)
		assert.True(t, strings.HasPrefix(principal, mcpserver.TokenPrincipalPrefix))
		assert.Len(t, strings.TrimPrefix(principal, mcpserver.TokenPrincipalPrefix), 16)
		assert.NotContains(t, principal, short)
	})

	t.Run("session records the digest principal and the client identity", func(t *testing.T) {
		f := newMCPFixture(t, nil)
		cs := connectMCP(t, f, mcpTestToken)
		// A round trip after the initialized notification keeps the assertion deterministic.
		_, err := cs.ListTools(context.Background(), nil)
		require.NoError(t, err)

		info, ok := f.srv.MCPSessionInfo(cs.ID())
		require.True(t, ok, "the session must be registered")
		assert.Equal(t, want, info.Principal)
		assert.Equal(t, "sofa-mcp-test", info.Client)
		assert.NotContains(t, info.Principal, mcpTestToken)
		assert.NotContains(t, info.Principal, mcpTestToken[:16])
	})

	t.Run("tokenless dev mode binds the dev principal", func(t *testing.T) {
		f := newMCPFixture(t, func(c *server.Config) {
			c.DevMode = true
			c.APIToken = ""
		})
		cs := connectMCP(t, f, "")
		_, err := cs.ListTools(context.Background(), nil)
		require.NoError(t, err)

		info, ok := f.srv.MCPSessionInfo(cs.ID())
		require.True(t, ok)
		assert.Equal(t, mcpserver.DevPrincipal, info.Principal)
	})
}

// TestMCPSessionLifecycle_HandshakeDeleteShutdownAndStream covers QC-003: the registry has to mirror
// the SDK's real session lifecycle rather than only the initialized notification.
func TestMCPSessionLifecycle_HandshakeDeleteShutdownAndStream(t *testing.T) {
	t.Run("a session is tracked before the initialized notification", func(t *testing.T) {
		f := newMCPFixture(t, nil)
		sessionID := seededSession(t, f)

		assert.Equal(t, 1, f.srv.MCPSessionCount(),
			"the initialize handshake alone must register the session")

		info, ok := f.srv.MCPSessionInfo(sessionID)
		require.True(t, ok)
		assert.Equal(t, digestPrincipal(mcpTestToken), info.Principal,
			"the principal is bound from the authenticated request")
		assert.Empty(t, info.Client, "the client name only arrives with the initialized notification")
	})

	t.Run("shutdown tears down a pre-notification handshake", func(t *testing.T) {
		f := newMCPFixture(t, nil)
		sessionID := seededSession(t, f)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, f.srv.StopPublic(ctx))
		assert.Equal(t, 0, f.srv.MCPSessionCount())

		resp := postMCP(t, f.endpoint(), map[string]string{
			"Authorization":  "Bearer " + mcpTestToken,
			"Mcp-Session-Id": sessionID,
		}, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
		drain(t, resp)
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode,
			"a stopped control plane must refuse even a handshake-only session")
		// The 503 above only proves the wrapper stopped answering. That the SDK itself released the
		// session is pinned at the transport level by TestCloseReleasesHandshakeOnlySessionInTransport,
		// which drives the transport's own DELETE path after shutdown and requires "session not found".
	})

	t.Run("DELETE removes the session from the registry", func(t *testing.T) {
		f := newMCPFixture(t, nil)
		cs := connectMCP(t, f, mcpTestToken)
		require.Equal(t, 1, f.srv.MCPSessionCount())

		req, err := http.NewRequest(http.MethodDelete, f.endpoint(), nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+mcpTestToken)
		req.Header.Set("Mcp-Session-Id", cs.ID())
		resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
		require.NoError(t, err)
		drain(t, resp)
		require.Equal(t, http.StatusNoContent, resp.StatusCode)

		require.Eventually(t, func() bool { return f.srv.MCPSessionCount() == 0 }, time.Second, 5*time.Millisecond,
			"a DELETE-terminated session must not be retained")
	})

	t.Run("shutdown terminates an open standalone SSE stream", func(t *testing.T) {
		f := newMCPFixture(t, nil)
		sessionID := seededSession(t, f)
		stream := openSSEStream(t, f, sessionID)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, f.srv.StopPublic(ctx))

		stream.waitClosed(t, 10*time.Second)
	})

	t.Run("idle sessions are reaped when the transport times them out", func(t *testing.T) {
		f := newMCPFixture(t, func(c *server.Config) {
			// The idle window only defines the eviction predicate here: a full hour keeps the real
			// reaper ticker quiet for the whole test, so no scheduling stall can evict the session
			// between the handshake returning and the assertion below.
			c.MCPSessionTimeout = time.Hour
		})
		cs := connectMCP(t, f, mcpTestToken)
		require.Equal(t, 1, f.srv.MCPSessionCount())

		// A pass at the current instant must keep a session that is still live...
		f.srv.MCPHandler().ReapIdleSessionsNow(time.Now())
		assert.Equal(t, 1, f.srv.MCPSessionCount(),
			"a session inside the idle window must be retained")

		// ...while a pass past the window evicts it, mirroring the transport's own timeout.
		f.srv.MCPHandler().ReapIdleSessionsNow(time.Now().Add(2 * time.Hour))
		assert.Equal(t, 0, f.srv.MCPSessionCount(),
			"a session the transport timed out must not be retained forever")
		_ = cs.Close()
	})
}
