package runtime_test

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/llmproxy"
)

const (
	testLLMProxyRealProviderKey = "sk-real-provider-key-must-never-leave-host"
	testLLMProxyVirtualToken    = "VmlydHVhbFRva2VuRm9yU2xpY2UyMTExMjM0NTY3ODk"
)

func stringPtr(value string) *string { return &value }

func testLLMProxyEndpoint() harnessruntime.LLMProxyEndpoint {
	return harnessruntime.LLMProxyEndpoint{
		SocketPath:   "/.nib/llm-proxy.sock",
		VirtualToken: testLLMProxyVirtualToken,
		UpstreamHost: "api.openai.com",
	}
}

func TestLLMProxyContractMatchesGatewayConstants(t *testing.T) {
	assert.Equal(t, llmproxy.ContainerSocketPath, harnessruntime.DefaultContainerLLMProxySocket)
	assert.Equal(t, llmproxy.EnvSocket, harnessruntime.EnvLLMProxySocket)
	assert.Equal(t, llmproxy.EnvToken, harnessruntime.EnvLLMProxyToken)
	assert.Equal(t, llmproxy.EnvUpstream, harnessruntime.EnvLLMProxyUpstream)
}

func TestApplyLLMProxyToSessionRewritesProviderAndEnvWithoutMutatingInput(t *testing.T) {
	originalProvider := &harnessruntime.ProviderConfig{
		Type:        "openai",
		BaseURL:     "https://api.openai.com/v1",
		APIKey:      testLLMProxyRealProviderKey,
		WireAPI:     "responses",
		Headers:     map[string]string{"Authorization": "Bearer " + testLLMProxyRealProviderKey, "X-Trace": "keep"},
		ModelID:     "profile-1",
		WireModel:   "gpt-5",
		BearerToken: "",
	}
	originalEnv := map[string]string{"KEEP": "1", "OPENAI_API_KEY": testLLMProxyRealProviderKey}
	cfg := harnessruntime.SessionConfig{
		SessionID:  "session-1",
		Provider:   originalProvider,
		HarnessEnv: originalEnv,
	}

	adapted, err := harnessruntime.ApplyLLMProxyToSession(cfg, testLLMProxyEndpoint())
	require.NoError(t, err)

	require.NotNil(t, adapted.Provider)
	assert.Equal(t, "http://api.openai.com/v1", adapted.Provider.BaseURL)
	assert.Equal(t, testLLMProxyVirtualToken, adapted.Provider.APIKey)
	assert.Empty(t, adapted.Provider.BearerToken)
	assert.Equal(t, "keep", adapted.Provider.Headers["X-Trace"])
	assert.Equal(t, "Bearer "+testLLMProxyVirtualToken, adapted.Provider.Headers["Authorization"])
	assert.Equal(t, "1", adapted.HarnessEnv["KEEP"])
	assert.Equal(t, "/.nib/llm-proxy.sock", adapted.HarnessEnv[harnessruntime.EnvLLMProxySocket])
	assert.Equal(t, testLLMProxyVirtualToken, adapted.HarnessEnv[harnessruntime.EnvLLMProxyToken])
	assert.Equal(t, "api.openai.com", adapted.HarnessEnv[harnessruntime.EnvLLMProxyUpstream])

	encoded, err := json.Marshal(adapted.Provider)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), testLLMProxyRealProviderKey)
	assert.Contains(t, string(encoded), testLLMProxyVirtualToken)

	assert.Equal(t, testLLMProxyRealProviderKey, originalProvider.APIKey, "input provider must not be mutated")
	assert.Equal(t, "Bearer "+testLLMProxyRealProviderKey, originalProvider.Headers["Authorization"])
	assert.Equal(t, testLLMProxyRealProviderKey, originalEnv["OPENAI_API_KEY"])
	_, adaptedHasOriginalKey := adapted.HarnessEnv["OPENAI_API_KEY"]
	assert.False(t, adaptedHasOriginalKey, "real-key env entries must not be carried into the proxy session")
}

func TestApplyLLMProxyToSessionDefaultsToContainerSocketAndAnthropicAPIKey(t *testing.T) {
	cfg := harnessruntime.SessionConfig{
		Provider: &harnessruntime.ProviderConfig{Type: "anthropic", BaseURL: "https://api.anthropic.com/v1"},
	}
	endpoint := harnessruntime.LLMProxyEndpoint{VirtualToken: testLLMProxyVirtualToken}
	adapted, err := harnessruntime.ApplyLLMProxyToSession(cfg, endpoint)
	require.NoError(t, err)
	assert.Equal(t, harnessruntime.DefaultContainerLLMProxySocket, adapted.HarnessEnv[harnessruntime.EnvLLMProxySocket])
	assert.Equal(t, "http://api.anthropic.com/v1", adapted.Provider.BaseURL)
	assert.Equal(t, testLLMProxyVirtualToken, adapted.Provider.APIKey)
	assert.Empty(t, adapted.Provider.BearerToken)
}

func TestApplyLLMProxyToSessionRejectsInvalidEndpoints(t *testing.T) {
	cfg := harnessruntime.SessionConfig{
		Provider: &harnessruntime.ProviderConfig{Type: "openai", BaseURL: "https://api.openai.com/v1"},
	}
	cases := []struct {
		name     string
		cfg      harnessruntime.SessionConfig
		endpoint harnessruntime.LLMProxyEndpoint
	}{
		{name: "empty token", cfg: cfg, endpoint: harnessruntime.LLMProxyEndpoint{UpstreamHost: "api.openai.com"}},
		{
			name:     "missing upstream",
			cfg:      harnessruntime.SessionConfig{Provider: &harnessruntime.ProviderConfig{Type: "openai"}},
			endpoint: harnessruntime.LLMProxyEndpoint{VirtualToken: testLLMProxyVirtualToken},
		},
		{name: "mismatched upstream", cfg: cfg, endpoint: harnessruntime.LLMProxyEndpoint{VirtualToken: testLLMProxyVirtualToken, UpstreamHost: "evil.example.com"}},
		{name: "token with whitespace", cfg: cfg, endpoint: harnessruntime.LLMProxyEndpoint{VirtualToken: "bad token", UpstreamHost: "api.openai.com"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := harnessruntime.ApplyLLMProxyToSession(tc.cfg, tc.endpoint)
			require.Error(t, err)
		})
	}
}

func TestMaterializeProviderConfigForLLMProxyNeverReadsRealKey(t *testing.T) {
	cfg := harnessruntime.ProviderInput{
		Type:      "anthropic",
		Endpoint:  "https://api.anthropic.com",
		APIKeyRef: stringPtr("ANTHROPIC_API_KEY_THAT_DOES_NOT_EXIST"),
		Headers:   map[string]string{"x-api-key": testLLMProxyRealProviderKey, "anthropic-version": "2023-06-01"},
	}
	provider, err := harnessruntime.MaterializeProviderConfigForLLMProxy(cfg, "claude-wire", "claude-profile", harnessruntime.LLMProxyEndpoint{
		SocketPath:   "/.nib/llm-proxy.sock",
		VirtualToken: testLLMProxyVirtualToken,
		UpstreamHost: "api.anthropic.com",
	})
	require.NoError(t, err)
	assert.Equal(t, "http://api.anthropic.com", provider.BaseURL)
	assert.Equal(t, testLLMProxyVirtualToken, provider.APIKey)
	assert.Equal(t, "claude-wire", provider.WireModel)
	assert.Equal(t, "claude-profile", provider.ModelID)
	assert.Equal(t, "2023-06-01", provider.Headers["anthropic-version"])
	assert.Equal(t, testLLMProxyVirtualToken, provider.Headers["x-api-key"])
	encoded, err := json.Marshal(provider)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), testLLMProxyRealProviderKey)
}

func TestOpenAppliesLLMProxyAndPluginReceivesOnlyVirtualToken(t *testing.T) {
	pluginBin := buildLocalLoopbackPlugin(t)
	opener, err := harnessruntime.NewHostSubprocessOpener(pluginBin, t.TempDir(), []string{"PATH=" + os.Getenv("PATH")}, harnessruntime.OpenerOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	endpoint := testLLMProxyEndpoint()
	session, err := opener.Open(t.Context(), harnessruntime.SessionConfig{
		SessionID: "llm-proxy-session",
		Model:     "gpt-5",
		Provider: &harnessruntime.ProviderConfig{
			Type:    "openai",
			BaseURL: "https://api.openai.com/v1",
			APIKey:  testLLMProxyRealProviderKey,
			Headers: map[string]string{"Authorization": "Bearer " + testLLMProxyRealProviderKey},
		},
		HarnessEnv: map[string]string{"KEEP": "1"},
		LLMProxy:   &endpoint,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close(t.Context()) })

	sessionRes, err := session.ReadMCPResource(t.Context(), "loopback", "loopback://session")
	require.NoError(t, err)
	require.Len(t, sessionRes, 1)
	sessionText := sessionRes[0].Text
	assert.Contains(t, sessionText, "http://api.openai.com/v1")
	assert.Contains(t, sessionText, testLLMProxyVirtualToken)
	assert.Contains(t, sessionText, harnessruntime.EnvLLMProxySocket)
	assert.Contains(t, sessionText, harnessruntime.DefaultContainerLLMProxySocket)
	assert.NotContains(t, sessionText, testLLMProxyRealProviderKey)

	envRes, err := session.ReadMCPResource(t.Context(), "loopback", "loopback://env")
	require.NoError(t, err)
	require.Len(t, envRes, 1)
	assert.NotContains(t, envRes[0].Text, testLLMProxyRealProviderKey)
}

func TestNewLLMProxyHTTPClientDialsUnixSocketAndRefusesRedirects(t *testing.T) {
	socketPath := shortTempSocketPath(t)
	listener, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	var mu sync.Mutex
	var seenHost, seenAuth string
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenHost = r.Host
		seenAuth = r.Header.Get("Authorization")
		mu.Unlock()
		if r.URL.Path == "/redirect" {
			w.Header().Set("Location", "http://evil.example.com/steal")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	client, err := harnessruntime.NewLLMProxyHTTPClient(socketPath)
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://api.openai.com/v1/chat/completions", strings.NewReader(`{}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+testLLMProxyVirtualToken)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(body), `"ok":true`)
	mu.Lock()
	assert.Equal(t, "api.openai.com", seenHost)
	assert.Equal(t, "Bearer "+testLLMProxyVirtualToken, seenAuth)
	mu.Unlock()

	redirectReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.openai.com/redirect", nil)
	require.NoError(t, err)
	redirectResp, err := client.Do(redirectReq)
	require.NoError(t, err)
	defer func() { _ = redirectResp.Body.Close() }()
	assert.Equal(t, http.StatusFound, redirectResp.StatusCode, "client must not follow redirects")
	assert.Equal(t, "http://evil.example.com/steal", redirectResp.Header.Get("Location"))
}

func shortTempSocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "nib-hp-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir + "/s.sock"
}
