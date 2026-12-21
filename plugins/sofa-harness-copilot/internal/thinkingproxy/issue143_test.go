package thinkingproxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordedUpstreamErrors struct {
	mu   sync.Mutex
	msgs []string
}

func (r *recordedUpstreamErrors) add(msg string) {
	r.mu.Lock()
	r.msgs = append(r.msgs, msg)
	r.mu.Unlock()
}

func (r *recordedUpstreamErrors) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.msgs...)
}

func TestIssue143ProxyNotifiesOnUpstreamErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		status     int
		wantNotify bool
	}{
		{name: "429 rate limited", status: http.StatusTooManyRequests, wantNotify: true},
		{name: "503 unavailable", status: http.StatusServiceUnavailable, wantNotify: true},
		{name: "500 internal", status: http.StatusInternalServerError, wantNotify: true},
		{name: "200 ok", status: http.StatusOK, wantNotify: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			t.Cleanup(upstream.Close)

			var got recordedUpstreamErrors
			ep := wrapForTest(t, WrapOptions{
				ProviderType:    "openai",
				WireAPI:         "responses",
				BaseURL:         upstream.URL + "/v1",
				OnUpstreamError: got.add,
			})

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
				strings.TrimRight(ep.BaseURL, "/")+"/responses", strings.NewReader(`{"model":"m","input":[]}`))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer super-secret-auth-token")
			resp, err := testHTTPClient().Do(req)
			require.NoError(t, err)
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			assert.Equal(t, tc.status, resp.StatusCode)

			msgs := got.snapshot()
			if !tc.wantNotify {
				assert.Empty(t, msgs, "successful response must not notify")
				return
			}
			require.Len(t, msgs, 1)
			assert.Contains(t, msgs[0], "upstream returned HTTP")
			assert.NotContains(t, msgs[0], "super-secret-auth-token")
		})
	}
}

func TestIssue143ProxyNotifiesOnTransportFailureWithoutLeakingSecrets(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := upstream.URL + "/v1"
	upstream.Close()

	var got recordedUpstreamErrors
	ep := wrapForTest(t, WrapOptions{
		ProviderType:    "openai",
		WireAPI:         "responses",
		BaseURL:         deadURL,
		OnUpstreamError: got.add,
	})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		strings.TrimRight(ep.BaseURL, "/")+"/responses", strings.NewReader(`{}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer super-secret-auth-token")
	req.Header.Set("x-api-key", "sk-should-never-leak-1234567890")
	resp, err := testHTTPClient().Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)

	msgs := got.snapshot()
	require.Len(t, msgs, 1, "transport failure must invoke OnUpstreamError")
	assert.Contains(t, msgs[0], "upstream request failed")
	assert.NotContains(t, msgs[0], "super-secret-auth-token")
	assert.NotContains(t, msgs[0], "sk-should-never-leak")
	assert.LessOrEqual(t, len(msgs[0]), maxUpstreamErrorMessageSize)
}

func TestIssue143ProxyNilCallbackIsSafe(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(upstream.Close)

	ep := wrapForTest(t, WrapOptions{
		ProviderType: "openai",
		WireAPI:      "responses",
		BaseURL:      upstream.URL + "/v1",
	})
	resp, err := testHTTPClient().Post(strings.TrimRight(ep.BaseURL, "/")+"/responses", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)

	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := closed.URL
	closed.Close()
	epDead := wrapForTest(t, WrapOptions{ProviderType: "openai", WireAPI: "responses", BaseURL: deadURL})
	resp, err = testHTTPClient().Post(strings.TrimRight(epDead.BaseURL, "/")+"/responses", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
}

func TestIssue143TruncateUpstreamErrorMessagePreservesUTF8(t *testing.T) {
	t.Parallel()

	cut := maxUpstreamErrorMessageSize - len("…")
	// Place the two-byte rune across the raw cutoff so truncating without
	// rune-boundary trimming would produce invalid UTF-8.
	long := strings.Repeat("a", cut-1) + "é" + strings.Repeat("b", 64)
	require.False(t, utf8.RuneStart(long[cut]), "fixture must split a multibyte rune at the cutoff")
	got := truncateUpstreamErrorMessage(long)
	assert.True(t, utf8.ValidString(got))
	assert.LessOrEqual(t, len(got), maxUpstreamErrorMessageSize)
	assert.Equal(t, maxUpstreamErrorMessageSize-1, len(got))
	assert.True(t, strings.HasSuffix(got, "…"))
}

func TestIssue143ProxyNotifiesOnMidStreamUpstreamBodyFailure(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = http.ReadRequest(bufio.NewReader(conn))
		chunk := "data: {\"type\":\"response.created\"}\n\n"
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
		_, _ = fmt.Fprintf(conn, "%x\r\n%s\r\n", len(chunk), chunk)
	}()

	var got recordedUpstreamErrors
	ep := wrapForTest(t, WrapOptions{
		ProviderType:    "openai",
		WireAPI:         "responses",
		BaseURL:         "http://" + listener.Addr().String() + "/v1",
		OnUpstreamError: got.add,
	})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		strings.TrimRight(ep.BaseURL, "/")+"/responses", strings.NewReader(`{"model":"m","input":[]}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "******")
	req.Header.Set("x-api-key", "sk-should-never-leak-1234567890")

	resp, err := testHTTPClient().Do(req)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(body), "response.created")

	require.Eventually(t, func() bool { return len(got.snapshot()) > 0 }, 2*time.Second, 10*time.Millisecond)
	msgs := got.snapshot()
	require.Len(t, msgs, 1)
	assert.Contains(t, msgs[0], "upstream response failed")
	assert.NotContains(t, msgs[0], "super-secret-auth-token")
	assert.NotContains(t, msgs[0], "sk-should-never-leak")
	assert.LessOrEqual(t, len(msgs[0]), maxUpstreamErrorMessageSize)
}

type failingResponseWriter struct {
	header http.Header
}

func (w *failingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *failingResponseWriter) WriteHeader(int) {}

func (w *failingResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("downstream write failed")
}

type errorReader struct {
	err error
}

func (r errorReader) Read([]byte) (int, error) {
	return 0, r.err
}

func TestIssue143ProxyResponseBodyErrorClassification(t *testing.T) {
	t.Parallel()

	t.Run("upstream read failure reports on non-capture path", func(t *testing.T) {
		t.Parallel()
		var got recordedUpstreamErrors
		server := &proxyServer{onUpstreamError: got.add}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(io.MultiReader(strings.NewReader("partial"), errorReader{err: errors.New("upstream body reset")})),
		}
		recorder := httptest.NewRecorder()
		server.writeResponse(recorder, resp, requestPlan{})
		msgs := got.snapshot()
		require.Len(t, msgs, 1)
		assert.Contains(t, msgs[0], "upstream response failed")
		assert.Contains(t, msgs[0], "upstream body reset")
	})

	t.Run("downstream write failure does not report", func(t *testing.T) {
		t.Parallel()
		var got recordedUpstreamErrors
		server := &proxyServer{onUpstreamError: got.add}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader("partial")),
		}
		server.writeResponse(&failingResponseWriter{}, resp, requestPlan{})
		assert.Empty(t, got.snapshot())
	})

	t.Run("canceled request does not report", func(t *testing.T) {
		t.Parallel()
		var got recordedUpstreamErrors
		server := &proxyServer{onUpstreamError: got.add}
		req := httptest.NewRequest(http.MethodPost, "http://upstream.test/v1/responses", nil)
		ctx, cancel := context.WithCancel(req.Context())
		cancel()
		req = req.WithContext(ctx)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(errorReader{err: context.Canceled}),
			Request:    req,
		}
		server.writeResponse(httptest.NewRecorder(), resp, requestPlan{})
		assert.Empty(t, got.snapshot())
	})

	t.Run("status error already reported does not report body failure twice", func(t *testing.T) {
		t.Parallel()
		var got recordedUpstreamErrors
		server := &proxyServer{onUpstreamError: got.add}
		resp := &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(errorReader{err: errors.New("unexpected EOF")}),
		}
		server.writeResponse(httptest.NewRecorder(), resp, requestPlan{})
		assert.Empty(t, got.snapshot())
	})
}
