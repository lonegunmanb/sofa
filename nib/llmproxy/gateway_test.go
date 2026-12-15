package llmproxy_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/llmproxy"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

const (
	testRealSecret = "sk-real-upstream-secret-211-abcdef0123456789"
	testOwnerNS    = "sofa"
)

func testOwner() model.OwnerRef {
	return model.OwnerRef{Namespace: testOwnerNS, Kind: "sofa.node", ID: "run-211", SubID: "node-1"}
}

func testSecretRefs() []model.SecretRef {
	return []model.SecretRef{{
		Name:   "llm",
		Source: "SOFA_LLM_KEY",
		Scope:  model.SecretScopeLLMProxy,
	}}
}

func testResolver(value string) secrets.SecretResolver {
	return secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_LLM_KEY" {
				return value, true
			}
			return "", false
		},
	})
}

func startTestAttempt(t *testing.T, upstreams ...llmproxy.Upstream) (*llmproxy.Manager, *llmproxy.Attempt) {
	t.Helper()
	mgr, err := llmproxy.NewManager(llmproxy.Config{
		Resolver:   testResolver(testRealSecret),
		Upstreams:  upstreams,
		SocketRoot: t.TempDir(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mgr.Close() })
	attempt, err := mgr.StartAttempt(t.Context(), llmproxy.AttemptRequest{
		Owner:      testOwner(),
		SecretRefs: testSecretRefs(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = attempt.Close() })
	return mgr, attempt
}

func stubUpstream(t *testing.T, host string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+testRealSecret {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"missing real credential"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"host":"`+host+`"}`)
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

func testEndpoint(attempt *llmproxy.Attempt) llmproxy.Endpoint {
	return llmproxy.Endpoint{
		SocketPath:   attempt.SocketPath(),
		UpstreamHost: attempt.PrimaryUpstreamHost(),
		VirtualToken: attempt.VirtualToken(),
	}
}

func TestAttemptIssuesHighEntropyVirtualTokenAndZeroRealKeyEnv(t *testing.T) {
	upstream := llmproxy.Upstream{Host: "llm-stub.test", BaseURL: "https://llm-stub.test", SecretName: "llm"}
	_, attempt := startTestAttempt(t, upstream)

	token := attempt.VirtualToken()
	assert.GreaterOrEqual(t, len(token), 40, "virtual token must be high entropy")
	assert.NotEqual(t, testRealSecret, token)
	assert.Equal(t, llmproxy.ContainerSocketPath, attempt.ContainerSocketPath())
	assert.Equal(t, "llm-stub.test", attempt.PrimaryUpstreamHost())

	env := attempt.ContainerEnv()
	assert.Contains(t, env, llmproxy.EnvSocket+"="+llmproxy.ContainerSocketPath)
	assert.Contains(t, env, llmproxy.EnvToken+"="+token)
	assert.Contains(t, env, llmproxy.EnvUpstream+"=llm-stub.test")
	for _, entry := range env {
		assert.NotContains(t, entry, testRealSecret, "container env must never contain the real key")
	}

	second, err := llmproxy.NewManager(llmproxy.Config{
		Resolver:   testResolver(testRealSecret),
		Upstreams:  []llmproxy.Upstream{upstream},
		SocketRoot: t.TempDir(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close() })
	other, err := second.StartAttempt(t.Context(), llmproxy.AttemptRequest{Owner: testOwner(), SecretRefs: testSecretRefs()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = other.Close() })
	assert.NotEqual(t, token, other.VirtualToken(), "each Attempt must get a unique token")
}

func TestAttemptForwardingInjectsRealCredentialAndHidesClientAuth(t *testing.T) {
	stub, calls := stubUpstream(t, "llm-stub.test")
	_, attempt := startTestAttempt(t, llmproxy.Upstream{
		Host:         "llm-stub.test",
		BaseURL:      stub.URL,
		SecretName:   "llm",
		AuthHeader:   "Authorization",
		AuthScheme:   "Bearer",
		AllowPrivate: true,
	})

	client, err := testEndpoint(attempt).NewHTTPClient()
	require.NoError(t, err)
	req, err := testEndpoint(attempt).NewRequest(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"stub"}`))
	require.NoError(t, err)
	req.Header.Set("X-Api-Key", testRealSecret)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(body), `"ok":true`)
	assert.Equal(t, int64(1), calls.Load())
}

func TestGatewayStripsClientAuthAndHopByHopHeadersAndInjectsExtraHeaders(t *testing.T) {
	var mu sync.Mutex
	var seen http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = r.Header.Clone()
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)

	_, attempt := startTestAttempt(t, llmproxy.Upstream{
		Host:         "llm-stub.test",
		BaseURL:      upstream.URL,
		SecretName:   "llm",
		ExtraHeaders: map[string]string{"X-Extra": "configured"},
		AllowPrivate: true,
	})
	client, err := testEndpoint(attempt).NewHTTPClient()
	require.NoError(t, err)
	req, err := testEndpoint(attempt).NewRequest(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	require.NoError(t, err)
	req.Header.Set("X-Api-Key", testRealSecret)
	req.Header.Set("X-Sofa-LLM-Proxy-Token", attempt.VirtualToken())
	req.Header.Set("Proxy-Authorization", "Basic c2VjcmV0")
	req.Header.Set("Connection", "X-Remove")
	req.Header.Set("X-Remove", "must-not-forward")
	req.Header.Set("X-Trace", "keep")
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, "Bearer "+testRealSecret, seen.Get("Authorization"))
	assert.Empty(t, seen.Get("X-Api-Key"))
	assert.Empty(t, seen.Get("X-Sofa-LLM-Proxy-Token"))
	assert.Empty(t, seen.Get("Proxy-Authorization"))
	assert.Empty(t, seen.Get("X-Remove"))
	assert.Equal(t, "keep", seen.Get("X-Trace"))
	assert.Equal(t, "configured", seen.Get("X-Extra"))
	assert.Equal(t, "identity", seen.Get("Accept-Encoding"))
}

func TestAttemptRejectsMissingWrongAndRevokedTokensWith401(t *testing.T) {
	stub, calls := stubUpstream(t, "llm-stub.test")
	_, attempt := startTestAttempt(t, llmproxy.Upstream{
		Host:         "llm-stub.test",
		BaseURL:      stub.URL,
		SecretName:   "llm",
		AllowPrivate: true,
	})
	client, err := llmproxy.NewHTTPClient(attempt.SocketPath())
	require.NoError(t, err)

	cases := []struct {
		name  string
		token string
	}{
		{name: "missing token", token: ""},
		{name: "wrong token", token: "wrong-token-value"},
		{name: "short random", token: "AAAA"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://llm-stub.test/v1/chat/completions", strings.NewReader(`{}`))
			require.NoError(t, reqErr)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			resp, doErr := client.Do(req)
			require.NoError(t, doErr)
			defer func() { _ = resp.Body.Close() }()
			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
			body, _ := io.ReadAll(resp.Body)
			assert.Contains(t, string(body), string(llmproxy.CodeInvalidToken))
		})
	}
	assert.Zero(t, calls.Load(), "unauthenticated requests must never reach the upstream")

	oldToken := attempt.VirtualToken()
	require.NoError(t, attempt.Revoke())
	assert.Empty(t, attempt.VirtualToken())

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://llm-stub.test/v1/chat/completions", strings.NewReader(`{}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+oldToken)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	body, _ := io.ReadAll(resp.Body)
	assert.Contains(t, string(body), string(llmproxy.CodeInvalidToken))
	assert.Zero(t, calls.Load())
}

func TestAttemptSwitchRevokesPreviousTokenBeforeNewAttempt(t *testing.T) {
	stub, calls := stubUpstream(t, "llm-stub.test")
	mgr, err := llmproxy.NewManager(llmproxy.Config{
		Resolver: testResolver(testRealSecret),
		Upstreams: []llmproxy.Upstream{{
			Host:         "llm-stub.test",
			BaseURL:      stub.URL,
			SecretName:   "llm",
			AllowPrivate: true,
		}},
		SocketRoot: t.TempDir(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mgr.Close() })
	const taskKey = "sofa/sofa.node/run-211/node-1"
	first, err := mgr.StartAttempt(t.Context(), llmproxy.AttemptRequest{
		TaskKey:    taskKey,
		Owner:      testOwner(),
		SecretRefs: testSecretRefs(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Close() })
	oldToken := first.VirtualToken()

	second, err := mgr.StartAttempt(t.Context(), llmproxy.AttemptRequest{
		TaskKey:    taskKey,
		Owner:      testOwner(),
		SecretRefs: testSecretRefs(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close() })
	assert.NotEqual(t, oldToken, second.VirtualToken())

	client, err := llmproxy.NewHTTPClient(first.SocketPath())
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://llm-stub.test/v1/chat/completions", strings.NewReader(`{}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+oldToken)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Zero(t, calls.Load())
}

func TestAttemptCloseRemovesSocketAndDirectory(t *testing.T) {
	_, attempt := startTestAttempt(t, llmproxy.Upstream{
		Host:       "llm-stub.test",
		BaseURL:    "https://llm-stub.test",
		SecretName: "llm",
	})
	socketPath := attempt.SocketPath()
	dir := attempt.HostSocketDir()
	require.FileExists(t, socketPath)

	require.NoError(t, attempt.Close())
	require.NoError(t, attempt.Close(), "Close must be idempotent")
	_, err := url.Parse(socketPath)
	require.NoError(t, err)
	assert.NoFileExists(t, socketPath)
	assert.NoDirExists(t, dir)
}

func TestGatewayRejectsNonAllowListedHostsAndMetadataAddresses(t *testing.T) {
	stub, calls := stubUpstream(t, "llm-stub.test")
	_, attempt := startTestAttempt(t, llmproxy.Upstream{
		Host:         "llm-stub.test",
		BaseURL:      stub.URL,
		SecretName:   "llm",
		AllowPrivate: true,
	})
	client, err := llmproxy.NewHTTPClient(attempt.SocketPath())
	require.NoError(t, err)

	for _, host := range []string{"evil.example.com", "169.254.169.254", "metadata.google.internal"} {
		t.Run(host, func(t *testing.T) {
			req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+host+"/v1/chat/completions", strings.NewReader(`{}`))
			require.NoError(t, reqErr)
			req.Header.Set("Authorization", "Bearer "+attempt.VirtualToken())
			resp, doErr := client.Do(req)
			require.NoError(t, doErr)
			defer func() { _ = resp.Body.Close() }()
			assert.Equal(t, http.StatusForbidden, resp.StatusCode)
			body, _ := io.ReadAll(resp.Body)
			assert.Contains(t, string(body), string(llmproxy.CodeUpstreamNotAllowed))
		})
	}
	assert.Zero(t, calls.Load())

	for _, bad := range []llmproxy.Upstream{
		{Host: "169.254.169.254", BaseURL: "http://169.254.169.254", SecretName: "llm"},
		{Host: "metadata.google.internal", BaseURL: "https://metadata.google.internal", SecretName: "llm"},
		{Host: "llm-stub.test", BaseURL: "http://169.254.169.254/latest", SecretName: "llm", AllowPrivate: true},
	} {
		_, err := llmproxy.NewManager(llmproxy.Config{Resolver: testResolver(testRealSecret), Upstreams: []llmproxy.Upstream{bad}})
		require.Error(t, err, "metadata upstream %+v must be rejected", bad)
	}
}

func TestGatewayRejectsConnectAndAbsoluteProxyRequests(t *testing.T) {
	stub, calls := stubUpstream(t, "llm-stub.test")
	_, attempt := startTestAttempt(t, llmproxy.Upstream{
		Host:         "llm-stub.test",
		BaseURL:      stub.URL,
		SecretName:   "llm",
		AllowPrivate: true,
	})
	token := attempt.VirtualToken()
	cases := []struct {
		name   string
		rawReq string
	}{
		{
			name:   "CONNECT tunnel",
			rawReq: "CONNECT llm-stub.test:443 HTTP/1.1\r\nHost: llm-stub.test:443\r\nAuthorization: Bearer " + token + "\r\n\r\n",
		},
		{
			name:   "absolute proxy form",
			rawReq: "GET http://llm-stub.test/v1/models HTTP/1.1\r\nHost: llm-stub.test\r\nAuthorization: Bearer " + token + "\r\n\r\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status := rawUnixRequestStatus(t, attempt.SocketPath(), tc.rawReq)
			assert.Equal(t, http.StatusForbidden, status)
		})
	}
	assert.Zero(t, calls.Load())
}

func rawUnixRequestStatus(t *testing.T, socketPath, rawRequest string) int {
	t.Helper()
	conn, err := net.Dial("unix", socketPath)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = io.WriteString(conn, rawRequest)
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	return resp.StatusCode
}

func TestGatewayBlocksUpstreamRedirectsWithoutContactingLocation(t *testing.T) {
	var canaryHits atomic.Int64
	canary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		canaryHits.Add(1)
		_, _ = io.WriteString(w, "stolen")
	}))
	t.Cleanup(canary.Close)

	var mu sync.Mutex
	var seenAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAuth = r.Header.Get("Authorization")
		mu.Unlock()
		http.Redirect(w, r, canary.URL+"/steal", http.StatusFound)
	}))
	t.Cleanup(upstream.Close)

	_, attempt := startTestAttempt(t, llmproxy.Upstream{
		Host:         "llm-stub.test",
		BaseURL:      upstream.URL,
		SecretName:   "llm",
		AllowPrivate: true,
	})
	client, err := testEndpoint(attempt).NewHTTPClient()
	require.NoError(t, err)
	req, err := testEndpoint(attempt).NewRequest(t.Context(), http.MethodGet, "/v1/redirect", nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)

	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	assert.Empty(t, resp.Header.Get("Location"))
	assert.Contains(t, string(body), string(llmproxy.CodeUpstreamRedirectBlocked))
	assert.Equal(t, int64(0), canaryHits.Load(), "redirect target must never be contacted")
	mu.Lock()
	assert.Equal(t, "Bearer "+testRealSecret, seenAuth)
	mu.Unlock()
}

func TestGatewayScrubsRealSecretFromStreamedUpstreamResponse(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: prefix-"+testRealSecret[:7])
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = io.WriteString(w, testRealSecret[7:]+"-suffix\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	t.Cleanup(upstream.Close)

	_, attempt := startTestAttempt(t, llmproxy.Upstream{
		Host:         "llm-stub.test",
		BaseURL:      upstream.URL,
		SecretName:   "llm",
		AllowPrivate: true,
	})
	client, err := testEndpoint(attempt).NewHTTPClient()
	require.NoError(t, err)
	req, err := testEndpoint(attempt).NewRequest(t.Context(), http.MethodPost, "/v1/stream", strings.NewReader(`{}`))
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.Contains(t, string(body), "[redacted]")
	assert.NotContains(t, string(body), testRealSecret)
	assert.Contains(t, string(body), "prefix-")
	assert.Contains(t, string(body), "-suffix")
}

func TestGatewayRejectsNonLLMProxySecretScopes(t *testing.T) {
	mgr, err := llmproxy.NewManager(llmproxy.Config{
		Resolver:   testResolver(testRealSecret),
		Upstreams:  []llmproxy.Upstream{{Host: "llm-stub.test", BaseURL: "https://llm-stub.test", SecretName: "llm"}},
		SocketRoot: t.TempDir(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mgr.Close() })

	_, err = mgr.StartAttempt(t.Context(), llmproxy.AttemptRequest{
		Owner: testOwner(),
		SecretRefs: []model.SecretRef{{
			Name:   "git",
			Source: "SOFA_GIT_KEY",
			Scope:  model.SecretScopeGitCredHelper,
		}},
	})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), testRealSecret)
}

func TestGatewayBlocksPrivateUpstreamUnlessExplicitlyAllowed(t *testing.T) {
	stub, calls := stubUpstream(t, "llm-stub.test")
	_, attempt := startTestAttempt(t, llmproxy.Upstream{
		Host:       "llm-stub.test",
		BaseURL:    stub.URL,
		SecretName: "llm",
	})
	client, err := testEndpoint(attempt).NewHTTPClient()
	require.NoError(t, err)
	req, err := testEndpoint(attempt).NewRequest(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	assert.Contains(t, string(body), string(llmproxy.CodeUpstreamFailed))
	assert.Zero(t, calls.Load())
}

func TestGatewayRejectsUnencodableUpstreamResponses(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte{0x1f, 0x8b, 0x08, 0x00})
	}))
	t.Cleanup(upstream.Close)

	_, attempt := startTestAttempt(t, llmproxy.Upstream{
		Host:         "llm-stub.test",
		BaseURL:      upstream.URL,
		SecretName:   "llm",
		AllowPrivate: true,
	})
	client, err := testEndpoint(attempt).NewHTTPClient()
	require.NoError(t, err)
	req, err := testEndpoint(attempt).NewRequest(t.Context(), http.MethodGet, "/v1/compressed", nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	assert.Contains(t, string(body), string(llmproxy.CodeUpstreamFailed))
}

func TestGatewayAcceptanceViaXApiKeyHeader(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testRealSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(upstream.Close)

	_, attempt := startTestAttempt(t, llmproxy.Upstream{
		Host:         "llm-stub.test",
		BaseURL:      upstream.URL,
		SecretName:   "llm",
		AllowPrivate: true,
	})
	client, err := llmproxy.NewHTTPClient(attempt.SocketPath())
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://llm-stub.test/v1/messages", strings.NewReader(`{}`))
	require.NoError(t, err)
	req.Header.Set("x-api-key", attempt.VirtualToken())
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestManagerRequiresAtLeastOneUpstreamAndValidBaseURL(t *testing.T) {
	_, err := llmproxy.NewManager(llmproxy.Config{Resolver: testResolver(testRealSecret)})
	require.Error(t, err)

	_, err = llmproxy.NewManager(llmproxy.Config{
		Resolver:  testResolver(testRealSecret),
		Upstreams: []llmproxy.Upstream{{Host: "llm-stub.test", BaseURL: "ftp://llm-stub.test", SecretName: "llm"}},
	})
	require.Error(t, err)
}

func TestGatewayErrorEnvelopeIsValidJSON(t *testing.T) {
	_, attempt := startTestAttempt(t, llmproxy.Upstream{
		Host:       "llm-stub.test",
		BaseURL:    "https://llm-stub.test",
		SecretName: "llm",
	})
	client, err := llmproxy.NewHTTPClient(attempt.SocketPath())
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://llm-stub.test/v1/models", nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&envelope))
	assert.Equal(t, string(llmproxy.CodeInvalidToken), envelope.Error.Code)
	assert.NotEmpty(t, envelope.Error.Message)
}
