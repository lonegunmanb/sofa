package llmclient

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/llmproxy"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

const (
	completionResponse = `{"choices":[{"message":{"content":"{\"decisions\":[]}"}}]}`
	responsesResponse  = `{"output":[{"content":[{"type":"output_text","text":"{\"decisions\":[]}"}]}]}`
	anthropicResponse  = `{"content":[{"type":"thinking","text":"ignored"},{"type":"text","text":"{\"decisions\":[]}"}]}`
	expectedDecision   = `{"decisions":[]}`
	validVirtualToken  = "virtual-token-aaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

type capturedHTTPRequest struct {
	host     string
	method   string
	path     string
	rawQuery string
	header   http.Header
	body     []byte
}

func newCaptureServer(t *testing.T, status int, responseBody string) (*httptest.Server, <-chan capturedHTTPRequest) {
	t.Helper()
	requests := make(chan capturedHTTPRequest, 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- capturedHTTPRequest{
			host:     r.Host,
			method:   r.Method,
			path:     r.URL.Path,
			rawQuery: r.URL.RawQuery,
			header:   r.Header.Clone(),
			body:     body,
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, responseBody)
	}))
	t.Cleanup(server.Close)
	return server, requests
}

func nextCaptured(t *testing.T, requests <-chan capturedHTTPRequest) capturedHTTPRequest {
	t.Helper()
	select {
	case request := <-requests:
		return request
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for captured request")
		return capturedHTTPRequest{}
	}
}

func startUDSHTTPServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	socketPath := filepath.Join(t.TempDir(), "proxy.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		_ = server.Serve(listener)
	}()
	t.Cleanup(func() {
		_ = server.Close()
		_ = listener.Close()
	})
	return socketPath
}

func TestLLMClient_WireFormats(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		request     func(endpoint string) Request
		response    string
		wantPath    string
		wantQuery   string
		assertReq   func(t *testing.T, captured capturedHTTPRequest)
		wantContent string
	}{
		{
			name: "openai completions",
			request: func(endpoint string) Request {
				return Request{
					Type:            "openai",
					Endpoint:        endpoint,
					WireAPI:         "completions",
					APIKey:          "sk-openai",
					Headers:         map[string]string{"X-Custom": "custom-value"},
					Model:           "gpt-4o",
					MaxOutputTokens: 128,
					Prompt:          "Decide each issue.",
				}
			},
			response:    completionResponse,
			wantPath:    "/chat/completions",
			wantContent: expectedDecision,
			assertReq: func(t *testing.T, captured capturedHTTPRequest) {
				t.Helper()
				assertHeader(t, captured, "Authorization", "Bearer sk-openai")
				assertHeader(t, captured, "Content-Type", "application/json")
				assertHeader(t, captured, "X-Custom", "custom-value")
				payload := decodePayload(t, captured)
				assertFieldString(t, payload, "model", "gpt-4o")
				assertPromptContainsJSON(t, payload)
				assertResponseFormatJSONObject(t, payload)
				if got := payload["max_tokens"]; got != float64(128) {
					t.Fatalf("max_tokens = %v, want 128", got)
				}
				if _, ok := payload["max_completion_tokens"]; ok {
					t.Fatalf("unexpected max_completion_tokens in payload: %s", captured.body)
				}
			},
		},
		{
			name: "openai responses",
			request: func(endpoint string) Request {
				return Request{
					Type:            "openai",
					Endpoint:        endpoint,
					WireAPI:         "responses",
					BearerToken:     "bearer-openai",
					Model:           "gpt-5",
					ReasoningEffort: "high",
					MaxOutputTokens: 256,
					Prompt:          "Decide each issue.",
				}
			},
			response:    responsesResponse,
			wantPath:    "/responses",
			wantContent: expectedDecision,
			assertReq: func(t *testing.T, captured capturedHTTPRequest) {
				t.Helper()
				assertHeader(t, captured, "Authorization", "Bearer bearer-openai")
				payload := decodePayload(t, captured)
				assertFieldString(t, payload, "model", "gpt-5")
				input, _ := payload["input"].(string)
				if !strings.Contains(input, "JSON") {
					t.Fatalf("input missing JSON literal: %q", input)
				}
				if got := payload["max_output_tokens"]; got != float64(256) {
					t.Fatalf("max_output_tokens = %v, want 256", got)
				}
				reasoning, _ := payload["reasoning"].(map[string]any)
				if reasoning["effort"] != "high" {
					t.Fatalf("reasoning effort = %v, want high", reasoning["effort"])
				}
			},
		},
		{
			name: "azure with api version query",
			request: func(endpoint string) Request {
				return Request{
					Type:            "azure",
					Endpoint:        endpoint + "/openai/deployments/my-deploy?api-version=2024-06-01",
					WireAPI:         "completions",
					APIKey:          "azure-key",
					Model:           "gpt-4o",
					MaxOutputTokens: 64,
					Prompt:          "Decide in JSON.",
				}
			},
			response:    completionResponse,
			wantPath:    "/openai/deployments/my-deploy/chat/completions",
			wantQuery:   "api-version=2024-06-01",
			wantContent: expectedDecision,
			assertReq: func(t *testing.T, captured capturedHTTPRequest) {
				t.Helper()
				assertHeader(t, captured, "api-key", "azure-key")
				payload := decodePayload(t, captured)
				if got := payload["max_tokens"]; got != float64(64) {
					t.Fatalf("max_tokens = %v, want 64", got)
				}
			},
		},
		{
			name: "anthropic messages",
			request: func(endpoint string) Request {
				return Request{
					Type:            "anthropic",
					Endpoint:        endpoint,
					APIKey:          "anthropic-key",
					Model:           "claude-test",
					MaxOutputTokens: 99,
					Prompt:          "Decide in JSON.",
				}
			},
			response:    anthropicResponse,
			wantPath:    "/v1/messages",
			wantContent: expectedDecision,
			assertReq: func(t *testing.T, captured capturedHTTPRequest) {
				t.Helper()
				assertHeader(t, captured, "x-api-key", "anthropic-key")
				assertHeader(t, captured, "anthropic-version", "2023-06-01")
				payload := decodePayload(t, captured)
				assertFieldString(t, payload, "model", "claude-test")
				if got := payload["max_tokens"]; got != float64(99) {
					t.Fatalf("max_tokens = %v, want 99", got)
				}
			},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server, requests := newCaptureServer(t, http.StatusOK, tc.response)
			client := New(Options{LookupEnv: emptyEnv})
			got, err := client.Complete(context.Background(), tc.request(server.URL))
			if err != nil {
				t.Fatalf("Complete() error = %v", err)
			}
			if got != tc.wantContent {
				t.Fatalf("Complete() = %q, want %q", got, tc.wantContent)
			}
			captured := nextCaptured(t, requests)
			if captured.method != http.MethodPost {
				t.Fatalf("method = %q, want POST", captured.method)
			}
			if captured.path != tc.wantPath {
				t.Fatalf("path = %q, want %q", captured.path, tc.wantPath)
			}
			if captured.rawQuery != tc.wantQuery {
				t.Fatalf("raw query = %q, want %q", captured.rawQuery, tc.wantQuery)
			}
			tc.assertReq(t, captured)
		})
	}
}

func TestLLMClient_AnthropicV1DedupAndQueryPreservation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		suffix    string
		wantPath  string
		wantQuery string
	}{
		{name: "root adds v1", suffix: "", wantPath: "/v1/messages"},
		{name: "existing v1 dedup", suffix: "/v1", wantPath: "/v1/messages"},
		{name: "trailing slash v1 dedup", suffix: "/v1/", wantPath: "/v1/messages"},
		{name: "prefix with v1 dedup", suffix: "/proxy/v1", wantPath: "/proxy/v1/messages", wantQuery: "beta=true"},
		{name: "prefix without v1 appends", suffix: "/proxy", wantPath: "/proxy/v1/messages"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server, requests := newCaptureServer(t, http.StatusOK, anthropicResponse)
			endpoint := server.URL + tc.suffix
			if tc.wantQuery != "" {
				endpoint += "?" + tc.wantQuery
			}
			client := New(Options{LookupEnv: emptyEnv})
			if _, err := client.Complete(context.Background(), Request{
				Type:     "anthropic",
				Endpoint: endpoint,
				APIKey:   "anthropic-key",
				Model:    "claude-test",
				Prompt:   "prompt JSON",
			}); err != nil {
				t.Fatalf("Complete() error = %v", err)
			}
			captured := nextCaptured(t, requests)
			if captured.path != tc.wantPath {
				t.Fatalf("path = %q, want %q", captured.path, tc.wantPath)
			}
			if captured.rawQuery != tc.wantQuery {
				t.Fatalf("raw query = %q, want %q", captured.rawQuery, tc.wantQuery)
			}
		})
	}
}

func TestLLMClient_OpenAICompletionsTokenFieldMatrix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name            string
		model           string
		reasoningEffort string
		wantCompletion  bool
	}{
		{name: "gpt-4o uses max_tokens", model: "gpt-4o"},
		{name: "reasoning effort forces completion tokens", model: "gpt-4o", reasoningEffort: "medium", wantCompletion: true},
		{name: "o1 uses completion tokens", model: "o1-mini", wantCompletion: true},
		{name: "o3 uses completion tokens", model: "o3-mini", wantCompletion: true},
		{name: "o4 uses completion tokens", model: "o4-mini", wantCompletion: true},
		{name: "gpt-5 uses completion tokens", model: "gpt-5-mini", wantCompletion: true},
		{name: "uppercase gpt-5 uses completion tokens", model: "GPT-5", wantCompletion: true},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server, requests := newCaptureServer(t, http.StatusOK, completionResponse)
			client := New(Options{LookupEnv: emptyEnv})
			if _, err := client.Complete(context.Background(), Request{
				Type:            "openai",
				Endpoint:        server.URL,
				WireAPI:         "completions",
				APIKey:          "sk-test",
				Model:           tc.model,
				ReasoningEffort: tc.reasoningEffort,
				MaxOutputTokens: 77,
				Prompt:          "No json marker here",
			}); err != nil {
				t.Fatalf("Complete() error = %v", err)
			}
			captured := nextCaptured(t, requests)
			payload := decodePayload(t, captured)
			_, hasMaxTokens := payload["max_tokens"]
			_, hasMaxCompletion := payload["max_completion_tokens"]
			if tc.wantCompletion {
				if !hasMaxCompletion || payload["max_completion_tokens"] != float64(77) {
					t.Fatalf("max_completion_tokens missing or wrong: %s", captured.body)
				}
				if hasMaxTokens {
					t.Fatalf("unexpected max_tokens: %s", captured.body)
				}
			} else {
				if !hasMaxTokens || payload["max_tokens"] != float64(77) {
					t.Fatalf("max_tokens missing or wrong: %s", captured.body)
				}
				if hasMaxCompletion {
					t.Fatalf("unexpected max_completion_tokens: %s", captured.body)
				}
			}
			assertPromptContainsJSON(t, payload)
			assertResponseFormatJSONObject(t, payload)
		})
	}
}

func TestLLMClient_UDSRoutingPreservesPathAndQuery(t *testing.T) {
	t.Parallel()
	requests := make(chan capturedHTTPRequest, 16)
	socketPath := startUDSHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- capturedHTTPRequest{
			host:     r.Host,
			method:   r.Method,
			path:     r.URL.Path,
			rawQuery: r.URL.RawQuery,
			header:   r.Header.Clone(),
			body:     body,
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, completionResponse)
	}))
	client := New(Options{
		LookupEnv:         emptyEnv,
		ProxySocketPath:   socketPath,
		ProxyVirtualToken: validVirtualToken,
	})
	cases := []struct {
		endpoint  string
		wantHost  string
		wantPath  string
		wantQuery string
	}{
		{endpoint: "http://api.example.test/v1?tenant=a", wantHost: "api.example.test", wantPath: "/v1/chat/completions", wantQuery: "tenant=a"},
		{endpoint: "http://api2.example.test/base/?tenant=b", wantHost: "api2.example.test", wantPath: "/base/chat/completions", wantQuery: "tenant=b"},
	}
	for _, tc := range cases {
		got, err := client.Complete(context.Background(), Request{
			Type:     "openai",
			Endpoint: tc.endpoint,
			APIKey:   validVirtualToken,
			Model:    "gpt-4o",
			Prompt:   "Decide in JSON.",
		})
		if err != nil {
			t.Fatalf("Complete(%s) error = %v", tc.endpoint, err)
		}
		if got != expectedDecision {
			t.Fatalf("Complete(%s) = %q, want %q", tc.endpoint, got, expectedDecision)
		}
		captured := nextCaptured(t, requests)
		if captured.host != tc.wantHost {
			t.Fatalf("host = %q, want %q", captured.host, tc.wantHost)
		}
		if captured.path != tc.wantPath {
			t.Fatalf("path = %q, want %q", captured.path, tc.wantPath)
		}
		if captured.rawQuery != tc.wantQuery {
			t.Fatalf("raw query = %q, want %q", captured.rawQuery, tc.wantQuery)
		}
		assertHeader(t, captured, "Authorization", "Bearer "+validVirtualToken)
	}
}

func TestLLMClient_CredentialGatedUDSPassthrough(t *testing.T) {
	t.Parallel()
	var udsHits atomic.Int32
	socketPath := startUDSHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		udsHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "uds should not be called")
	}))
	directServer, directRequests := newCaptureServer(t, http.StatusOK, completionResponse)
	client := New(Options{
		LookupEnv:         emptyEnv,
		ProxySocketPath:   socketPath,
		ProxyVirtualToken: validVirtualToken,
	})
	got, err := client.Complete(context.Background(), Request{
		Type:     "openai",
		Endpoint: directServer.URL,
		APIKey:   "different-real-key",
		Model:    "gpt-4o",
		Prompt:   "Decide in JSON.",
	})
	if err != nil {
		t.Fatalf("Complete() error = %v", err)
	}
	if got != expectedDecision {
		t.Fatalf("Complete() = %q, want %q", got, expectedDecision)
	}
	_ = nextCaptured(t, directRequests)
	if hits := udsHits.Load(); hits != 0 {
		t.Fatalf("uds hits = %d, want 0", hits)
	}
}

func TestLLMClient_RejectsRedirects(t *testing.T) {
	t.Parallel()
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, completionResponse)
	}))
	t.Cleanup(target.Close)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/chat/completions", http.StatusFound)
	}))
	t.Cleanup(redirector.Close)
	client := New(Options{LookupEnv: emptyEnv})
	_, err := client.Complete(context.Background(), Request{
		Type:     "openai",
		Endpoint: redirector.URL,
		APIKey:   "sk-redirect",
		Model:    "gpt-4o",
		Prompt:   "Decide in JSON.",
	})
	if err == nil {
		t.Fatal("Complete() error = nil, want redirect rejection error")
	}
	if !strings.Contains(err.Error(), "302") {
		t.Fatalf("error = %q, want HTTP 302 mention", err.Error())
	}
	if hits := targetHits.Load(); hits != 0 {
		t.Fatalf("redirect target hits = %d, want 0", hits)
	}
}

func TestLLMClient_RejectsOversizedResponse(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, strings.Repeat("a", MaxResponseBytes+1))
	}))
	t.Cleanup(server.Close)
	client := New(Options{LookupEnv: emptyEnv})
	_, err := client.Complete(context.Background(), Request{
		Type:     "openai",
		Endpoint: server.URL,
		APIKey:   "sk-large",
		Model:    "gpt-4o",
		Prompt:   "Decide in JSON.",
	})
	if err == nil {
		t.Fatal("Complete() error = nil, want body cap error")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("error = %q, want exceeds mention", err.Error())
	}
}

func TestLLMClient_RedactsSecretsInErrors(t *testing.T) {
	t.Parallel()
	const (
		apiKey       = "sk-super-secret-api-key-123456"
		headerSecret = "header-secret-value-9876543210"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "failed with key "+apiKey+" auth "+r.Header.Get("Authorization")+" custom "+r.Header.Get("X-Api-Key"))
	}))
	t.Cleanup(server.Close)
	client := New(Options{LookupEnv: emptyEnv})
	_, err := client.Complete(context.Background(), Request{
		Type:     "openai",
		Endpoint: server.URL,
		Headers:  map[string]string{"X-Api-Key": headerSecret},
		APIKey:   apiKey,
		Model:    "gpt-4o",
		Prompt:   "Decide in JSON.",
	})
	if err == nil {
		t.Fatal("Complete() error = nil, want HTTP error")
	}
	message := err.Error()
	for _, secret := range []string{apiKey, "Bearer " + apiKey, headerSecret} {
		if strings.Contains(message, secret) {
			t.Fatalf("error leaked secret %q: %s", secret, message)
		}
	}
	if !strings.Contains(message, "[redacted]") && !strings.Contains(message, "******") {
		t.Fatalf("error missing redaction marker: %s", message)
	}
}

func TestLLMClient_ProxyPrecedence(t *testing.T) {
	t.Parallel()
	target, err := url.Parse("https://api.example.test/v1")
	if err != nil {
		t.Fatalf("parse target: %v", err)
	}
	cases := []struct {
		name      string
		env       map[string]string
		wantProxy string
	}{
		{
			name:      "standard https proxy wins over sofa proxy",
			env:       map[string]string{"HTTPS_PROXY": "http://proxy1.example:8080", "SOFA_PROXY_URL": "http://sofa.example:9090"},
			wantProxy: "http://proxy1.example:8080",
		},
		{
			name:      "http proxy used for https fallback",
			env:       map[string]string{"HTTP_PROXY": "http://proxy-http.example:8080", "SOFA_PROXY_URL": "http://sofa.example:9090"},
			wantProxy: "http://proxy-http.example:8080",
		},
		{
			name:      "no_proxy bypasses standard proxy",
			env:       map[string]string{"HTTPS_PROXY": "http://proxy1.example:8080", "NO_PROXY": ".example.test", "SOFA_PROXY_URL": "http://sofa.example:9090"},
			wantProxy: "",
		},
		{
			name:      "sofa proxy used when standard absent",
			env:       map[string]string{"SOFA_PROXY_URL": "http://sofa.example:9090"},
			wantProxy: "http://sofa.example:9090",
		},
		{
			name:      "sofa no proxy bypasses sofa proxy",
			env:       map[string]string{"SOFA_PROXY_URL": "http://sofa.example:9090", "SOFA_NO_PROXY": "api.example.test"},
			wantProxy: "",
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			proxyURL, err := resolveProxyURL(mapEnv(tc.env), target)
			if err != nil {
				t.Fatalf("resolveProxyURL() error = %v", err)
			}
			got := ""
			if proxyURL != nil {
				got = proxyURL.String()
			}
			if got != tc.wantProxy {
				t.Fatalf("proxy = %q, want %q", got, tc.wantProxy)
			}
		})
	}
}

func TestLLMClient_RejectsInvalidRequests(t *testing.T) {
	t.Parallel()
	valid := Request{
		Type:     "openai",
		Endpoint: "https://api.example.test",
		APIKey:   "sk-test",
		Model:    "gpt-4o",
		Prompt:   "Decide in JSON.",
	}
	cases := []struct {
		name   string
		mutate func(*Request)
	}{
		{name: "unsupported type", mutate: func(r *Request) { r.Type = "unknown" }},
		{name: "unsupported wire api", mutate: func(r *Request) { r.WireAPI = "websocket" }},
		{name: "anthropic wire api", mutate: func(r *Request) { r.Type = "anthropic"; r.WireAPI = "completions" }},
		{name: "missing model", mutate: func(r *Request) { r.Model = " " }},
		{name: "missing prompt", mutate: func(r *Request) { r.Prompt = " " }},
		{name: "negative tokens", mutate: func(r *Request) { r.MaxOutputTokens = -1 }},
		{name: "both credentials", mutate: func(r *Request) { r.BearerToken = "bearer" }},
		{name: "unsupported scheme", mutate: func(r *Request) { r.Endpoint = "ftp://api.example.test" }},
		{name: "missing host", mutate: func(r *Request) { r.Endpoint = "https:///v1" }},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := valid
			tc.mutate(&req)
			client := New(Options{LookupEnv: emptyEnv})
			if _, err := client.Complete(context.Background(), req); err == nil {
				t.Fatal("Complete() error = nil, want validation error")
			}
		})
	}
}

func TestLLMClient_HTTPErrorRedactsCredentialAcrossExcerptBoundary(t *testing.T) {
	t.Parallel()
	const apiKey = "sk-boundary-secret-0123456789abcdef"
	body := strings.Repeat("a", 2020) + apiKey + " trailing diagnostic"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	client := New(Options{LookupEnv: emptyEnv})
	_, err := client.Complete(context.Background(), Request{
		Type:     "openai",
		Endpoint: server.URL,
		APIKey:   apiKey,
		Model:    "gpt-4o",
		Prompt:   "Decide in JSON.",
	})
	if err == nil {
		t.Fatal("Complete() error = nil, want HTTP error")
	}
	message := err.Error()
	if !strings.Contains(message, "401") {
		t.Fatalf("error = %q, want HTTP 401", message)
	}
	for _, leaked := range []string{apiKey, apiKey[:16], apiKey[len(apiKey)-8:]} {
		if strings.Contains(message, leaked) {
			t.Fatalf("error leaked credential fragment %q: %s", leaked, message)
		}
	}
	if !strings.Contains(message, "[redacted]") {
		t.Fatalf("error missing redaction placeholder: %s", message)
	}
}

func TestLLMClient_HTTPErrorExcerptDoesNotSplitRedactionMarker(t *testing.T) {
	t.Parallel()
	const apiKey = "sk-marker-cut-secret-0123456789abcdef"
	body := strings.Repeat("a", 2044) + apiKey + " diagnostic"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	client := New(Options{LookupEnv: emptyEnv})
	_, err := client.Complete(context.Background(), Request{
		Type:     "openai",
		Endpoint: server.URL,
		APIKey:   apiKey,
		Model:    "gpt-4o",
		Prompt:   "Decide in JSON.",
	})
	if err == nil {
		t.Fatal("Complete() error = nil, want HTTP error")
	}
	message := err.Error()
	if strings.Contains(message, apiKey[:16]) {
		t.Fatalf("error leaked credential fragment: %s", message)
	}
	if strings.Contains(message, "[redact") {
		t.Fatalf("error excerpt split redaction marker: %s", message)
	}
	if !strings.HasSuffix(message, "...(truncated)") {
		t.Fatalf("error excerpt = %q, want truncated suffix", message)
	}
}

func TestLLMClient_HTTPErrorRedactsCustomGatewayHeaderValues(t *testing.T) {
	t.Parallel()
	const apimKey = "apim-subscription-key-0123456789abcdef"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "rejected subscription key "+apimKey)
	}))
	t.Cleanup(server.Close)
	client := New(Options{LookupEnv: emptyEnv})
	_, err := client.Complete(context.Background(), Request{
		Type:     "azure",
		Endpoint: server.URL,
		Headers:  map[string]string{"Ocp-Apim-Subscription-Key": apimKey},
		APIKey:   "azure-key-secret-9876543210",
		Model:    "gpt-4o",
		Prompt:   "Decide in JSON.",
	})
	if err == nil {
		t.Fatal("Complete() error = nil, want HTTP error")
	}
	if strings.Contains(err.Error(), apimKey) {
		t.Fatalf("error leaked gateway header value: %s", err.Error())
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("error missing redaction placeholder: %s", err.Error())
	}
}

func TestLLMClient_PreservesEscapedPathOnDirectAndUDS(t *testing.T) {
	t.Parallel()
	const (
		suffix     = "/tenants/team%2Falpha/v1?api-version=2025-01-01&tenant=a%2Fb"
		wantTarget = "/tenants/team%2Falpha/v1/chat/completions?api-version=2025-01-01&tenant=a%2Fb"
	)
	type requestLine struct {
		host string
		uri  string
	}
	directRequests := make(chan requestLine, 1)
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directRequests <- requestLine{host: r.Host, uri: r.RequestURI}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, completionResponse)
	}))
	t.Cleanup(direct.Close)
	directClient := New(Options{LookupEnv: emptyEnv})
	if _, err := directClient.Complete(context.Background(), Request{
		Type: "openai", Endpoint: direct.URL + suffix, APIKey: "sk-direct", Model: "gpt-4o", Prompt: "Decide in JSON.",
	}); err != nil {
		t.Fatalf("direct Complete() error = %v", err)
	}
	directLine := <-directRequests
	if directLine.uri != wantTarget {
		t.Fatalf("direct request URI = %q, want %q", directLine.uri, wantTarget)
	}

	udsRequests := make(chan requestLine, 1)
	socketPath := startUDSHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		udsRequests <- requestLine{host: r.Host, uri: r.RequestURI}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, completionResponse)
	}))
	udsClient := New(Options{LookupEnv: emptyEnv, ProxySocketPath: socketPath, ProxyVirtualToken: validVirtualToken})
	if _, err := udsClient.Complete(context.Background(), Request{
		Type: "openai", Endpoint: "http://api.example.test" + suffix, APIKey: validVirtualToken, Model: "gpt-4o", Prompt: "Decide in JSON.",
	}); err != nil {
		t.Fatalf("uds Complete() error = %v", err)
	}
	udsLine := <-udsRequests
	if udsLine.uri != wantTarget {
		t.Fatalf("uds request URI = %q, want %q", udsLine.uri, wantTarget)
	}
	if udsLine.host != "api.example.test" {
		t.Fatalf("uds host = %q, want api.example.test", udsLine.host)
	}
}

func TestLLMClient_UDSKeepsVirtualBearerAuthoritative(t *testing.T) {
	t.Parallel()
	headers := make(chan http.Header, 1)
	socketPath := startUDSHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, completionResponse)
	}))
	client := New(Options{
		LookupEnv:         emptyEnv,
		ProxySocketPath:   socketPath,
		ProxyVirtualToken: validVirtualToken,
	})
	got, err := client.Complete(context.Background(), Request{
		Type:     "azure",
		Endpoint: "http://api.example.test/openai",
		Headers: map[string]string{
			"Authorization":             "Bearer provider-configured-secret",
			"api-key":                   "azure-provider-key",
			"Ocp-Apim-Subscription-Key": "apim-provider-key",
			"X-Custom":                  "kept",
		},
		APIKey: validVirtualToken,
		Model:  "gpt-4o",
		Prompt: "Decide in JSON.",
	})
	if err != nil {
		t.Fatalf("Complete() error = %v", err)
	}
	if got != expectedDecision {
		t.Fatalf("Complete() = %q, want %q", got, expectedDecision)
	}
	select {
	case captured := <-headers:
		if captured.Get("Authorization") != "Bearer "+validVirtualToken {
			t.Fatalf("Authorization = %q, want virtual bearer", captured.Get("Authorization"))
		}
		if captured.Get("api-key") != "" {
			t.Fatalf("provider auth header api-key leaked on UDS: %q", captured.Get("api-key"))
		}
		if captured.Get("Ocp-Apim-Subscription-Key") != "apim-provider-key" {
			t.Fatalf("Ocp-Apim-Subscription-Key = %q, want forwarded apim-provider-key", captured.Get("Ocp-Apim-Subscription-Key"))
		}
		if captured.Get("X-Custom") != "kept" {
			t.Fatalf("X-Custom = %q, want kept", captured.Get("X-Custom"))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for UDS request headers")
	}
}

func startAPIMProxyAttempt(t *testing.T, upstreamURL, realSecret string) *llmproxy.Attempt {
	t.Helper()
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_LLM_KEY" {
				return realSecret, true
			}
			return "", false
		},
	})
	manager, err := llmproxy.NewManager(llmproxy.Config{
		Resolver: resolver,
		Upstreams: []llmproxy.Upstream{{
			Host:         "llm-stub.test",
			BaseURL:      upstreamURL,
			SecretName:   "llm",
			AuthHeader:   "api-key",
			AllowPrivate: true,
		}},
		SocketRoot: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	attempt, err := manager.StartAttempt(context.Background(), llmproxy.AttemptRequest{
		Owner:      model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-222", SubID: "node-1"},
		SecretRefs: []model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}},
	})
	if err != nil {
		t.Fatalf("StartAttempt() error = %v", err)
	}
	t.Cleanup(func() { _ = attempt.Close() })
	return attempt
}

func TestLLMClient_UDSRealProxyForwardsAPIMSubscriptionHeader(t *testing.T) {
	t.Parallel()
	const (
		realSecret = "sk-real-upstream-secret-222-abcdef0123456789"
		apimKey    = "apim-subscription-key-222-abcdef0123456789"
	)
	headers := make(chan http.Header, 1)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		headers <- r.Header.Clone()
		if r.Header.Get("Ocp-Apim-Subscription-Key") != apimKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"missing APIM subscription credential"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, completionResponse)
	}))
	t.Cleanup(upstream.Close)

	attempt := startAPIMProxyAttempt(t, upstream.URL, realSecret)
	client := New(Options{
		LookupEnv:         emptyEnv,
		ProxySocketPath:   attempt.SocketPath(),
		ProxyVirtualToken: attempt.VirtualToken(),
	})
	got, err := client.Complete(context.Background(), Request{
		Type:     "azure",
		Endpoint: "http://llm-stub.test/openai",
		Headers: map[string]string{
			"Authorization":             "Bearer conflicting-provider-token",
			"api-key":                   "azure-provider-key",
			"Ocp-Apim-Subscription-Key": apimKey,
			"X-Custom":                  "kept",
		},
		APIKey: attempt.VirtualToken(),
		Model:  "gpt-4o",
		Prompt: "Decide in JSON.",
	})
	if err != nil {
		t.Fatalf("Complete() error = %v", err)
	}
	if got != expectedDecision {
		t.Fatalf("Complete() = %q, want %q", got, expectedDecision)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls.Load())
	}
	captured := <-headers
	if captured.Get("api-key") != realSecret {
		t.Fatalf("upstream api-key = %q, want llmproxy-injected Azure key", captured.Get("api-key"))
	}
	if captured.Get("Ocp-Apim-Subscription-Key") != apimKey {
		t.Fatalf("upstream Ocp-Apim-Subscription-Key = %q, want %q", captured.Get("Ocp-Apim-Subscription-Key"), apimKey)
	}
	if captured.Get("Authorization") != "" {
		t.Fatalf("upstream Authorization = %q, want stripped", captured.Get("Authorization"))
	}
	if captured.Get("X-Custom") != "kept" {
		t.Fatalf("upstream X-Custom = %q, want kept", captured.Get("X-Custom"))
	}
}

func TestLLMClient_NoProxyCIDRAndStandardMatching(t *testing.T) {
	t.Parallel()
	const proxy = "http://proxy.example:8080"
	cases := []struct {
		name      string
		env       map[string]string
		target    string
		wantProxy string
	}{
		{
			name:      "http_proxy cidr bypass",
			env:       map[string]string{"HTTP_PROXY": proxy, "NO_PROXY": "10.20.0.0/16"},
			target:    "http://10.20.30.40/v1",
			wantProxy: "",
		},
		{
			name:      "http_proxy cidr miss uses proxy",
			env:       map[string]string{"HTTP_PROXY": proxy, "NO_PROXY": "10.21.0.0/16"},
			target:    "http://10.20.30.40/v1",
			wantProxy: proxy,
		},
		{
			name:      "http_proxy cidr bypass in comma list",
			env:       map[string]string{"HTTP_PROXY": proxy, "NO_PROXY": "localhost, 10.20.0.0/16"},
			target:    "http://10.20.30.40/v1",
			wantProxy: "",
		},
		{
			name:      "sofa proxy cidr bypass",
			env:       map[string]string{"SOFA_PROXY_URL": proxy, "SOFA_NO_PROXY": "10.20.0.0/16"},
			target:    "http://10.20.30.40/v1",
			wantProxy: "",
		},
		{
			name:      "https proxy cidr bypass",
			env:       map[string]string{"HTTPS_PROXY": proxy, "NO_PROXY": "192.168.1.0/24"},
			target:    "https://192.168.1.5/v1",
			wantProxy: "",
		},
		{
			name:      "ipv6 cidr bypass",
			env:       map[string]string{"HTTPS_PROXY": proxy, "NO_PROXY": "fd00::/8"},
			target:    "https://[fd00::1]/v1",
			wantProxy: "",
		},
		{
			name:      "port scoped bypass",
			env:       map[string]string{"HTTP_PROXY": proxy, "NO_PROXY": "10.20.30.40:8080"},
			target:    "http://10.20.30.40:8080/v1",
			wantProxy: "",
		},
		{
			name:      "port mismatch uses proxy",
			env:       map[string]string{"HTTP_PROXY": proxy, "NO_PROXY": "10.20.30.40:8080"},
			target:    "http://10.20.30.40:9090/v1",
			wantProxy: proxy,
		},
		{
			name:      "wildcard subdomain bypass",
			env:       map[string]string{"HTTP_PROXY": proxy, "NO_PROXY": "*.internal.example"},
			target:    "http://api.internal.example/v1",
			wantProxy: "",
		},
		{
			name:      "wildcard does not bypass apex",
			env:       map[string]string{"HTTP_PROXY": proxy, "NO_PROXY": "*.internal.example"},
			target:    "http://internal.example/v1",
			wantProxy: proxy,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			target, err := url.Parse(tc.target)
			if err != nil {
				t.Fatalf("parse target: %v", err)
			}
			proxyURL, err := resolveProxyURL(mapEnv(tc.env), target)
			if err != nil {
				t.Fatalf("resolveProxyURL() error = %v", err)
			}
			got := ""
			if proxyURL != nil {
				got = proxyURL.String()
			}
			if got != tc.wantProxy {
				t.Fatalf("proxy = %q, want %q", got, tc.wantProxy)
			}
		})
	}
}

func TestLLMClient_DirectClientHonorsNoProxyCIDR(t *testing.T) {
	t.Parallel()
	privateIP := localPrivateIPv4()
	if privateIP == nil {
		t.Skip("no non-loopback private IPv4 interface available")
	}
	var targetHits, proxyHits atomic.Int32
	target := startPrivateHTTPServer(t, privateIP, func() { targetHits.Add(1) })
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, completionResponse)
	}))
	t.Cleanup(proxy.Close)
	cidr := privateCIDRFor(privateIP)
	mismatch := "203.0.113.0/24"
	if ipInCIDR(privateIP, mismatch) {
		mismatch = "198.51.100.0/24"
	}
	cases := []struct {
		name                  string
		env                   map[string]string
		wantTarget, wantProxy int32
	}{
		{
			name:       "HTTP_PROXY cidr bypass",
			env:        map[string]string{"HTTP_PROXY": proxy.URL, "NO_PROXY": cidr},
			wantTarget: 1,
			wantProxy:  0,
		},
		{
			name:       "SOFA_PROXY_URL cidr bypass",
			env:        map[string]string{"SOFA_PROXY_URL": proxy.URL, "SOFA_NO_PROXY": cidr},
			wantTarget: 1,
			wantProxy:  0,
		},
		{
			name:       "non matching cidr uses proxy",
			env:        map[string]string{"HTTP_PROXY": proxy.URL, "NO_PROXY": mismatch},
			wantTarget: 0,
			wantProxy:  1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			targetHits.Store(0)
			proxyHits.Store(0)
			client := New(Options{LookupEnv: mapEnv(tc.env)})
			got, err := client.Complete(context.Background(), Request{
				Type:     "openai",
				Endpoint: target.URL + "/v1",
				APIKey:   "sk-direct",
				Model:    "gpt-4o",
				Prompt:   "Decide in JSON.",
			})
			if err != nil {
				t.Fatalf("Complete() error = %v", err)
			}
			if got != expectedDecision {
				t.Fatalf("Complete() = %q, want %q", got, expectedDecision)
			}
			if got := targetHits.Load(); got != tc.wantTarget {
				t.Fatalf("target hits = %d, want %d", got, tc.wantTarget)
			}
			if got := proxyHits.Load(); got != tc.wantProxy {
				t.Fatalf("proxy hits = %d, want %d", got, tc.wantProxy)
			}
		})
	}
}

func localPrivateIPv4() net.IP {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if !ok || ipNet.IP.IsLoopback() {
			continue
		}
		ip4 := ipNet.IP.To4()
		if ip4 != nil && ip4.IsPrivate() {
			return ip4
		}
	}
	return nil
}

func privateCIDRFor(ip net.IP) string {
	ip4 := ip.To4()
	mask := net.CIDRMask(24, 32)
	return (&net.IPNet{IP: ip4.Mask(mask), Mask: mask}).String()
}

func ipInCIDR(ip net.IP, cidr string) bool {
	_, network, err := net.ParseCIDR(cidr)
	return err == nil && network.Contains(ip)
}

func startPrivateHTTPServer(t *testing.T, ip net.IP, onHit func()) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		t.Skipf("cannot listen on private interface %s: %v", ip, err)
		return nil
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		onHit()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, completionResponse)
	}))
	_ = server.Listener.Close()
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	return server
}

func emptyEnv(string) (string, bool) {
	return "", false
}

func mapEnv(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

func decodePayload(t *testing.T, captured capturedHTTPRequest) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(captured.body, &payload); err != nil {
		t.Fatalf("decode request body %q: %v", string(captured.body), err)
	}
	return payload
}

func assertHeader(t *testing.T, captured capturedHTTPRequest, name, want string) {
	t.Helper()
	if got := captured.header.Get(name); got != want {
		t.Fatalf("header %s = %q, want %q", name, got, want)
	}
}

func assertFieldString(t *testing.T, payload map[string]any, field, want string) {
	t.Helper()
	if got, _ := payload[field].(string); got != want {
		t.Fatalf("%s = %v, want %q", field, payload[field], want)
	}
}

func assertPromptContainsJSON(t *testing.T, payload map[string]any) {
	t.Helper()
	messages, _ := payload["messages"].([]any)
	if len(messages) == 0 {
		t.Fatalf("messages missing: %v", payload)
	}
	first, _ := messages[0].(map[string]any)
	content, _ := first["content"].(string)
	if !strings.Contains(content, "JSON") {
		t.Fatalf("message content missing JSON literal: %q", content)
	}
}

func assertResponseFormatJSONObject(t *testing.T, payload map[string]any) {
	t.Helper()
	format, _ := payload["response_format"].(map[string]any)
	if format["type"] != "json_object" {
		t.Fatalf("response_format = %v, want json_object", payload["response_format"])
	}
}
