package thinkingproxy_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa-harness-copilot/internal/thinkingproxy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestActivationAndNoopShim(t *testing.T) {
	t.Parallel()

	shim := thinkingproxy.NewShim()
	base := "https://api.example.test/v1"
	inactive := []struct {
		name         string
		providerType string
		wireAPI      string
		transport    string
		baseURL      string
	}{
		{name: "hosted copilot", baseURL: ""},
		{name: "azure", providerType: "azure", wireAPI: "responses", baseURL: base},
		{name: "openai completions", providerType: "openai", wireAPI: "completions", baseURL: base},
		{name: "openai default wire api", providerType: "openai", wireAPI: "", baseURL: base},
		{name: "openai responses websockets", providerType: "openai", wireAPI: "responses", transport: "websockets", baseURL: base},
		{name: "bad scheme", providerType: "openai", wireAPI: "responses", baseURL: "ftp://api.example.test/v1"},
		{name: "relative url", providerType: "anthropic", baseURL: "/v1"},
	}

	for _, tc := range inactive {
		t.Run(tc.name, func(t *testing.T) {
			childEnv := []string{"KEEP=1", "NO_PROXY=example.com"}
			wrapped, err := thinkingproxy.WrapForSession(t.Context(), shim, thinkingproxy.WrapOptions{
				ProviderType: tc.providerType,
				WireAPI:      tc.wireAPI,
				Transport:    tc.transport,
				BaseURL:      tc.baseURL,
				ChildEnv:     childEnv,
			})
			require.NoError(t, err)
			require.NotNil(t, wrapped)
			assert.Equal(t, tc.baseURL, wrapped.BaseURL)
			assert.Equal(t, childEnv, wrapped.ChildEnv)
			require.NoError(t, wrapped.Close())
		})
	}

	noop := thinkingproxy.Noop()
	wrappedURL, cleanup, err := noop.Wrap(t.Context(), "openai", "responses", base)
	require.NoError(t, err)
	assert.Equal(t, base, wrappedURL)
	if cleanup != nil {
		cleanup()
	}
}

func TestActivationTrimsWhitespace(t *testing.T) {
	t.Parallel()
	wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "  OpenAI  ",
		WireAPI:      "  Responses  ",
		Transport:    "  tcp ",
		BaseURL:      "  https://api.example.test/v1  ",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, wrapped.Close()) }()
	assert.True(t, strings.HasPrefix(wrapped.BaseURL, "http://127.0.0.1:"))
	assert.True(t, strings.HasSuffix(wrapped.BaseURL, "/v1"))

	websocket, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "  openai  ",
		WireAPI:      "  responses  ",
		Transport:    "  WebSockets  ",
		BaseURL:      " https://api.example.test/v1 ",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, websocket.Close()) }()
	assert.Equal(t, " https://api.example.test/v1 ", websocket.BaseURL)
}

func TestWrapActiveBindsLoopbackAndMapsPaths(t *testing.T) {
	t.Parallel()

	var gotPath, gotQuery, gotHost, gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotHost = r.Host
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	shim := thinkingproxy.NewShim()
	wrapped, err := thinkingproxy.WrapForSession(t.Context(), shim, thinkingproxy.WrapOptions{
		ProviderType: "openai",
		WireAPI:      "responses",
		BaseURL:      "  " + upstream.URL + "/v1?api-version=1  ",
	})
	require.NoError(t, err)
	require.NotNil(t, wrapped)
	defer func() { require.NoError(t, wrapped.Close()) }()

	assert.True(t, strings.HasPrefix(wrapped.BaseURL, "http://127.0.0.1:"), wrapped.BaseURL)
	assert.NotContains(t, wrapped.BaseURL, "api-version")
	assert.Contains(t, wrapped.BaseURL, "/_shim/")

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, wrapped.BaseURL+"/models?limit=2", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer secret-token")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "/v1/models", gotPath)
	assert.Equal(t, "api-version=1&limit=2", gotQuery)
	assert.Equal(t, strings.TrimPrefix(upstream.URL, "http://"), gotHost)
	assert.Equal(t, "Bearer secret-token", gotAuth)

	parsed, err := url.Parse(wrapped.BaseURL)
	require.NoError(t, err)
	token := strings.Split(strings.TrimPrefix(parsed.Path, "/_shim/"), "/")[0]
	require.NotEmpty(t, token)

	badURL := parsed.Scheme + "://" + parsed.Host + "/_shim/00000000000000000000000000000000/v1/models"
	badResp, err := http.Get(badURL)
	require.NoError(t, err)
	_ = badResp.Body.Close()
	assert.Equal(t, http.StatusForbidden, badResp.StatusCode)

	traversal := parsed.Scheme + "://" + parsed.Host + "/_shim/" + token + "/v1/%2e%2e/admin"
	travResp, err := http.Get(traversal)
	require.NoError(t, err)
	_ = travResp.Body.Close()
	assert.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, travResp.StatusCode)
}

func TestProxyEnvOverlayAndLoopbackBypass(t *testing.T) {
	t.Parallel()

	var proxyHits atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		http.Error(w, "proxy should not be used for loopback", http.StatusBadGateway)
	}))
	defer proxy.Close()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	shim := thinkingproxy.NewShim()
	wrapped, err := thinkingproxy.WrapForSession(t.Context(), shim, thinkingproxy.WrapOptions{
		ProviderType: "openai",
		WireAPI:      "responses",
		BaseURL:      upstream.URL + "/v1",
		HarnessEnv:   map[string]string{"HTTP_PROXY": proxy.URL, "HTTPS_PROXY": proxy.URL, "NO_PROXY": "127.0.0.1,localhost"},
		BaseEnv:      []string{"http_proxy=http://stale.invalid:1", "no_proxy="},
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, wrapped.Close()) }()

	resp, err := http.Get(wrapped.BaseURL + "/models")
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Zero(t, proxyHits.Load())
}

func TestProxyUsesSessionHarnessEnvOverStaleLowercase(t *testing.T) {
	t.Parallel()

	var proxyHits atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"via":"proxy"}`)
	}))
	defer proxy.Close()

	shim := thinkingproxy.NewShim()
	wrapped, err := thinkingproxy.WrapForSession(t.Context(), shim, thinkingproxy.WrapOptions{
		ProviderType: "openai",
		WireAPI:      "responses",
		BaseURL:      "http://remote.invalid/v1",
		HarnessEnv:   map[string]string{"HTTP_PROXY": proxy.URL, "NO_PROXY": ""},
		BaseEnv:      []string{"http_proxy=http://stale.invalid:1", "no_proxy=*"},
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, wrapped.Close()) }()

	resp, err := http.Get(wrapped.BaseURL + "/models")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Positive(t, proxyHits.Load())
}

func TestUDSForwardingForcesPlaintextAndUpstreamHost(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	socket := filepath.Join(dir, "llm.sock")
	lis, err := net.Listen("unix", socket)
	require.NoError(t, err)
	defer func() { _ = lis.Close() }()

	type observedRequest struct {
		host   string
		path   string
		isHTTP bool
	}
	observed := make(chan observedRequest, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed <- observedRequest{host: r.Host, path: r.URL.Path, isHTTP: r.TLS == nil}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})}
	go func() { _ = srv.Serve(lis) }()
	defer func() { _ = srv.Close() }()

	shim := thinkingproxy.NewShim()
	wrapped, err := thinkingproxy.WrapForSession(t.Context(), shim, thinkingproxy.WrapOptions{
		ProviderType: "openai",
		WireAPI:      "responses",
		BaseURL:      "https://api.deepseek.com/v1",
		HarnessEnv: map[string]string{
			"SOFA_LLM_PROXY_SOCKET":   socket,
			"SOFA_LLM_PROXY_UPSTREAM": "api.deepseek.com",
		},
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, wrapped.Close()) }()

	resp, err := http.Post(wrapped.BaseURL+"/responses", "application/json", strings.NewReader(`{"model":"m","input":[]}`))
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	select {
	case got := <-observed:
		assert.Equal(t, "api.deepseek.com", got.host)
		assert.Equal(t, "/v1/responses", got.path)
		assert.True(t, got.isHTTP)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for UDS upstream request")
	}
}

func TestStreamingPassThroughWithoutBufferingAndCompressionHeaders(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var gotAcceptEncoding string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAcceptEncoding = r.Header.Get("Accept-Encoding")
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"type\":\"ping\",\"n\":1}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		<-release
		_, _ = io.WriteString(w, "data: {\"type\":\"pong\",\"n\":2}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer upstream.Close()

	shim := thinkingproxy.NewShim()
	wrapped, err := thinkingproxy.WrapForSession(t.Context(), shim, thinkingproxy.WrapOptions{
		ProviderType: "openai",
		WireAPI:      "responses",
		BaseURL:      upstream.URL + "/v1",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, wrapped.Close()) }()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, wrapped.BaseURL+"/responses", strings.NewReader(`{"model":"m","stream":true,"input":[]}`))
	require.NoError(t, err)
	req.Header.Set("Accept-Encoding", "gzip, br")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	reader := bufio.NewReader(resp.Body)
	line, err := reader.ReadString('\n')
	require.NoError(t, err)
	assert.Contains(t, line, `"n":1`)

	close(release)
	rest, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Contains(t, string(rest), `"n":2`)
	assert.Equal(t, "identity", gotAcceptEncoding)
}

func TestCloseDoesNotLeakGoroutines(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	before := runtime.NumGoroutine()
	shim := thinkingproxy.NewShim()
	for i := 0; i < 4; i++ {
		wrapped, err := thinkingproxy.WrapForSession(t.Context(), shim, thinkingproxy.WrapOptions{
			ProviderType: "openai",
			WireAPI:      "responses",
			BaseURL:      upstream.URL,
		})
		require.NoError(t, err)
		resp, err := http.Get(wrapped.BaseURL + "/models")
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.NoError(t, wrapped.Close())
	}

	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > before+1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	assert.LessOrEqual(t, runtime.NumGoroutine(), before+2)
}

func TestProtectChildEnvAddsLoopbacksAndPreservesWildcard(t *testing.T) {
	t.Parallel()

	ctx := thinkingproxy.WithSession(t.Context(), thinkingproxy.SessionContextOptions{
		SessionID:  "s-env",
		HarnessEnv: map[string]string{"NO_PROXY": "corp.example.com"},
	})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer upstream.Close()

	wrapped, err := thinkingproxy.WrapProviderForSession(ctx, thinkingproxy.NewShim(), "openai", "responses", "", upstream.URL)
	require.NoError(t, err)
	defer func() { _ = wrapped.Close() }()

	env := thinkingproxy.ProtectChildEnv(ctx, []string{"NO_PROXY=corp.example.com", "no_proxy=other.example.com", "KEEP=1"})
	joined := strings.Join(env, "\n")
	assert.Contains(t, joined, "NO_PROXY=corp.example.com,other.example.com,127.0.0.1,localhost,::1")
	assert.Contains(t, joined, "no_proxy=corp.example.com,other.example.com,127.0.0.1,localhost,::1")
	assert.Contains(t, joined, "KEEP=1")

	wildcard := thinkingproxy.ProtectChildEnv(ctx, []string{"NO_PROXY=*", "KEEP=1"})
	wildJoined := strings.Join(wildcard, "\n")
	assert.Contains(t, wildJoined, "NO_PROXY=*")
	assert.Contains(t, wildJoined, "no_proxy=*")
	assert.NotContains(t, wildJoined, "*,127.0.0.1")
}

func TestChildEnvUnchangedForInactiveProvider(t *testing.T) {
	t.Parallel()
	ctx := thinkingproxy.WithSession(t.Context(), thinkingproxy.SessionContextOptions{SessionID: "s-inactive"})
	wrapped, err := thinkingproxy.WrapProviderForSession(ctx, thinkingproxy.NewShim(), "openai", "completions", "", "https://api.example.test")
	require.NoError(t, err)
	defer func() { _ = wrapped.Close() }()
	env := []string{"NO_PROXY=corp.example.com"}
	assert.Equal(t, env, thinkingproxy.ProtectChildEnv(ctx, env))
}

func TestJSONUnchangedRequestIsForwardedByteForByte(t *testing.T) {
	t.Parallel()

	body := []byte("{\n  \"zeta\": 1,\n  \"model\": \"m\",\n  \"tools\": [ {\"type\":\"function\",\"name\":\"b\"} , {\"type\":\"function\",\"name\":\"a\"} ],\n  \"input\": [\n    {\"role\":\"user\",\"content\":\"hi\"}\n  ]\n}")
	got := make(chan []byte, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got <- raw
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"output":[]}`)
	}))
	defer upstream.Close()

	wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "openai",
		WireAPI:      "responses",
		BaseURL:      upstream.URL + "/v1",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, wrapped.Close()) }()

	resp, err := http.Post(wrapped.BaseURL+"/responses", "application/json", strings.NewReader(string(body)))
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	select {
	case forward := <-got:
		assert.Equal(t, body, forward)
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive request")
	}
}

func TestWrapDirectInterfaceCleanupIsIdempotent(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer upstream.Close()
	wrappedURL, cleanup, err := thinkingproxy.NewShim().Wrap(t.Context(), "anthropic", "", upstream.URL+"/v1")
	require.NoError(t, err)
	require.NotEqual(t, upstream.URL+"/v1", wrappedURL)
	cleanup()
	cleanup()
}

func TestWrapShutsDownOnContextCancel(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer upstream.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	wrappedURL, cleanup, err := thinkingproxy.NewShim().Wrap(ctx, "openai", "responses", upstream.URL+"/v1")
	require.NoError(t, err)
	defer cleanup()

	parsed, err := url.Parse(wrappedURL)
	require.NoError(t, err)
	conn, err := net.DialTimeout("tcp", parsed.Host, time.Second)
	require.NoError(t, err)
	_ = conn.Close()

	cancel()
	require.Eventually(t, func() bool {
		c, dialErr := net.DialTimeout("tcp", parsed.Host, 100*time.Millisecond)
		if dialErr == nil {
			_ = c.Close()
			return false
		}
		return true
	}, 3*time.Second, 10*time.Millisecond, "proxy must shut down after context cancellation")
}
