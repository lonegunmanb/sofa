package thinkingproxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http/httpproxy"
)

func TestQCRegressionProxyMatcherParity(t *testing.T) {
	rows := []struct {
		name      string
		noProxy   string
		target    string
		wantProxy bool
	}{
		{name: "port-specific bypass", noProxy: "api.example:443", target: "https://api.example/v1"},
		{name: "leading-dot apex uses proxy", noProxy: ".example", target: "https://example/v1", wantProxy: true},
		{name: "wildcard apex uses proxy", noProxy: "*.example", target: "https://example/v1", wantProxy: true},
		{name: "leading-dot subdomain bypass", noProxy: ".example", target: "https://api.example/v1"},
		{name: "wildcard bypass", noProxy: "*", target: "https://api.example/v1"},
		{name: "loopback bypass", noProxy: "", target: "https://127.0.0.1/v1"},
	}
	base := []string{"https_proxy=http://stale-proxy.invalid:8080", "no_proxy=stale.example"}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			env := resolveProxyEnv(base, map[string]string{
				"HTTPS_PROXY": "http://config-proxy.invalid:8080",
				"NO_PROXY":    row.noProxy,
			})
			target, err := url.Parse(row.target)
			require.NoError(t, err)
			got, err := env.proxyFor(&http.Request{URL: target})
			require.NoError(t, err)
			wantCfg := httpproxy.Config{HTTPSProxy: "http://config-proxy.invalid:8080", NoProxy: row.noProxy}
			want, err := wantCfg.ProxyFunc()(target)
			require.NoError(t, err)
			assert.Equal(t, want, got)
			if row.wantProxy {
				require.NotNil(t, got)
				assert.Equal(t, "config-proxy.invalid:8080", got.Host)
				return
			}
			assert.Nil(t, got)
		})
	}
}

func TestQCRegressionEscapedURLFidelity(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.RequestURI)
	}))
	t.Cleanup(upstream.Close)

	shim := NewShim()
	endpoint, err := shim.WrapSession(t.Context(), WrapOptions{
		ProviderType: "openai",
		WireAPI:      "responses",
		BaseURL:      upstream.URL + "/tenant%2fblue/v1/?region=us",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = endpoint.Close() })

	assert.True(t, strings.HasSuffix(endpoint.BaseURL, "/tenant%2fblue/v1"))
	assert.NotContains(t, endpoint.BaseURL, "?")
	resp, err := http.Get(endpoint.BaseURL + "/models%2Factive?limit=1")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "/tenant%2fblue/v1/models%2Factive?region=us&limit=1", string(body))
}

func TestQCRegressionNonPOSTRequestsPassThrough(t *testing.T) {
	received := make(chan string, 8)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		echo := strings.Join(r.TransferEncoding, ",") + "|" + string(body)
		received <- echo
		_, _ = io.WriteString(w, echo)
	}))
	t.Cleanup(upstream.Close)

	shim := NewShim()
	endpoint, err := shim.WrapSession(t.Context(), WrapOptions{
		ProviderType: "openai",
		WireAPI:      "responses",
		BaseURL:      upstream.URL + "/v1",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = endpoint.Close() })

	jsonBody := `{"model":"m","input":[{"type":"function_call","name":"read_bash","call_id":"d"},{"type":"function_call_output","call_id":"d","output":"hi"}]}`
	rows := []struct {
		name        string
		method      string
		path        string
		body        string
		contentType string
		want        string
	}{
		{name: "GET keeps body", method: http.MethodGet, path: "/models", body: "get body", want: "|get body"},
		{name: "PUT responses is untouched", method: http.MethodPut, path: "/responses", body: jsonBody, contentType: "application/json", want: "|" + jsonBody},
		{name: "empty POST responses", method: http.MethodPost, path: "/responses", want: "|"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			var body io.Reader
			if row.body != "" {
				body = strings.NewReader(row.body)
			}
			req, err := http.NewRequest(row.method, endpoint.BaseURL+row.path, body)
			require.NoError(t, err)
			if row.contentType != "" {
				req.Header.Set("Content-Type", row.contentType)
			}
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			gotBody, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			require.NoError(t, readErr)
			assert.Equal(t, row.want, string(gotBody))
			assert.Equal(t, row.want, <-received)
		})
	}
}

func TestQCRegressionCacheKeepsModelScopedNegative(t *testing.T) {
	t.Run("responses sibling does not erase negative", func(t *testing.T) {
		cache := newSessionCache("", "")
		cache.rememberTurn(protocolResponses, "sub", []string{"same"}, nil, true)
		cache.rememberTurn(protocolResponses, "main", []string{"same"}, []json.RawMessage{
			json.RawMessage(`{"type":"reasoning","id":"rs_1","encrypted_content":"fixture","content":[{"type":"reasoning_text","text":"trace"}]}`),
		}, false)
		body := []byte(`{"model":"sub","reasoning":{"effort":"high"},"input":[{"type":"function_call","name":"work","call_id":"same"}]}`)
		repaired, changed := repairResponsesRequest(body, cache)
		assert.False(t, changed)
		assert.Equal(t, body, repaired)
	})

	t.Run("anthropic sibling does not erase negative", func(t *testing.T) {
		cache := newSessionCache("", "")
		cache.rememberTurn(protocolAnthropic, "sub", []string{"same"}, nil, true)
		cache.rememberTurn(protocolAnthropic, "main", []string{"same"}, []json.RawMessage{
			json.RawMessage(`{"type":"thinking","thinking":"trace","signature":"sig"}`),
		}, false)
		body := []byte(`{"model":"sub","thinking":{"type":"adaptive"},"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"same","name":"work","input":{}}]}]}`)
		repaired, changed := repairAnthropicRequest(body, cache)
		assert.False(t, changed)
		assert.Equal(t, body, repaired)
	})

	t.Run("response alias preserves request model identity", func(t *testing.T) {
		cache := newSessionCache("", "")
		newResponsesCapture(cache, "alias").onJSON([]byte(`{"model":"resolved","status":"completed","output":[{"type":"reasoning","id":"rs_alias","encrypted_content":"fixture","content":[{"type":"reasoning_text","text":"trace"}]},{"type":"function_call","call_id":"c","name":"work","arguments":"{}"}]}`))
		replay := []byte(`{"model":"alias","input":[{"type":"function_call","name":"work","call_id":"c"}]}`)
		repaired, changed := repairResponsesRequest(replay, cache)
		require.True(t, changed)
		assert.Contains(t, string(repaired), `"encrypted_content":"fixture"`)
		other := bytes.Replace(replay, []byte(`"alias"`), []byte(`"other"`), 1)
		unchanged, changed := repairResponsesRequest(other, cache)
		assert.False(t, changed)
		assert.Equal(t, other, unchanged)

		newAnthropicCapture(cache, "alias").onJSON([]byte(`{"model":"resolved","content":[{"type":"thinking","thinking":"trace","signature":"sig"},{"type":"tool_use","id":"ac","name":"work","input":{}}]}`))
		anthropicReplay := []byte(`{"model":"alias","thinking":{"type":"adaptive"},"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"ac","name":"work","input":{}}]}]}`)
		repaired, changed = repairAnthropicRequest(anthropicReplay, cache)
		require.True(t, changed)
		assert.Contains(t, string(repaired), `"signature":"sig"`)
		anthropicOther := bytes.Replace(anthropicReplay, []byte(`"alias"`), []byte(`"other"`), 1)
		unchanged, changed = repairAnthropicRequest(anthropicOther, cache)
		assert.False(t, changed)
		assert.Equal(t, anthropicOther, unchanged)
	})
}

func TestQCRegressionCacheCountsModelNames(t *testing.T) {
	cache := newSessionCache("", "")
	hugeA := strings.Repeat("a", maxCacheBytes+64)
	hugeB := strings.Repeat("b", len(hugeA))
	cache.setModelObserved(protocolAnthropic, hugeA)
	cache.setModelObserved(protocolAnthropic, hugeB)

	cache.mu.RLock()
	retained := 0
	for _, state := range cache.models {
		retained += len(state.Protocol) + len(state.Model)
	}
	for _, turn := range cache.turns {
		retained += len(turn.Protocol) + len(turn.Model)
	}
	total := cache.totalBytesLocked()
	cache.mu.RUnlock()
	assert.LessOrEqual(t, retained, maxCacheBytes)
	assert.LessOrEqual(t, total, int64(maxCacheBytes))

	cache.setModelObserved(protocolAnthropic, "small")
	cache.mu.RLock()
	foundSmall := false
	for _, state := range cache.models {
		if state.Model == "small" {
			foundSmall = true
		}
	}
	total = cache.totalBytesLocked()
	cache.mu.RUnlock()
	assert.True(t, foundSmall)
	assert.LessOrEqual(t, total, int64(maxCacheBytes))
}

func TestQCRegressionCachePrivateDiskAndConcurrentSave(t *testing.T) {
	t.Run("private directory is enforced", func(t *testing.T) {
		storeDir := t.TempDir()
		cacheDir := filepath.Join(storeDir, cacheDirName)
		require.NoError(t, os.Mkdir(cacheDir, 0o755))
		require.NoError(t, os.Chmod(cacheDir, 0o755))
		cache := newSessionCache(storeDir, "session")
		cache.rememberTurn(protocolResponses, "m", []string{"c"}, []json.RawMessage{
			json.RawMessage(`{"type":"reasoning","id":"rs_1","content":[{"type":"reasoning_text","text":"trace"}]}`),
		}, false)
		dirInfo, err := os.Stat(cacheDir)
		require.NoError(t, err)
		cacheFile := filepath.Join(cacheDir, cacheFileName("session"))
		fileInfo, err := os.Stat(cacheFile)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())
		assert.Equal(t, os.FileMode(0o600), fileInfo.Mode().Perm())
		reopened := newSessionCache(storeDir, "session")
		turn, ok := reopened.lookupTurn(protocolResponses, "c")
		require.True(t, ok)
		assert.False(t, turn.Negative)
		assert.NotEmpty(t, turn.Blocks)
	})

	t.Run("concurrent save cannot roll back newer state", func(t *testing.T) {
		storeDir := t.TempDir()
		cache := newSessionCache(storeDir, "session")
		reached := make(chan struct{})
		release := make(chan struct{})
		var hookMu sync.Mutex
		paused := false
		cache.afterSnapshot = func() {
			hookMu.Lock()
			if paused {
				hookMu.Unlock()
				return
			}
			paused = true
			hookMu.Unlock()
			close(reached)
			<-release
		}
		oldDone := make(chan struct{})
		go func() {
			defer close(oldDone)
			cache.rememberTurn(protocolResponses, "m", []string{"old"}, []json.RawMessage{json.RawMessage(`{"type":"reasoning","id":"rs_old"}`)}, false)
		}()
		select {
		case <-reached:
		case <-time.After(2 * time.Second):
			t.Fatal("first save did not reach snapshot hook")
		}
		newDone := make(chan struct{})
		go func() {
			defer close(newDone)
			cache.rememberTurn(protocolResponses, "m", []string{"new"}, []json.RawMessage{json.RawMessage(`{"type":"reasoning","id":"rs_new"}`)}, false)
		}()
		require.Eventually(t, func() bool {
			_, ok := cache.lookupTurn(protocolResponses, "new")
			return ok
		}, 2*time.Second, 10*time.Millisecond)
		close(release)
		<-oldDone
		<-newDone
		reopened := newSessionCache(storeDir, "session")
		_, hasOld := reopened.lookupTurn(protocolResponses, "old")
		_, hasNew := reopened.lookupTurn(protocolResponses, "new")
		assert.True(t, hasOld)
		assert.True(t, hasNew)
	})
}

func TestQCRegressionDrainRequiresOneToOne(t *testing.T) {
	t.Run("responses rejects nonmatching output type", func(t *testing.T) {
		body := []byte(`{"model":"m","input":[{"type":"function_call","name":"read_bash","call_id":"d"},{"type":"custom_tool_call_output","call_id":"d","output":"hi"}]}`)
		repaired, changed := repairResponsesRequest(body, newSessionCache("", ""))
		assert.False(t, changed)
		assert.Equal(t, body, repaired)
	})
	t.Run("responses rejects duplicate call ids and preserves unrelated output", func(t *testing.T) {
		body := []byte(`{"model":"m","input":[{"type":"function_call","name":"read_bash","call_id":"d"},{"type":"function_call","name":"read_agent","call_id":"d"},{"type":"function_call_output","call_id":"d","output":"ok"},{"type":"function_call_output","call_id":"other","output":"must retain"}]}`)
		repaired, changed := repairResponsesRequest(body, newSessionCache("", ""))
		assert.False(t, changed)
		assert.Equal(t, body, repaired)
	})
	t.Run("anthropic rejects duplicate matching tool results", func(t *testing.T) {
		body := []byte(`{"model":"m","thinking":{"type":"adaptive"},"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"d","name":"read_bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"d","content":"one"},{"type":"tool_result","tool_use_id":"d","content":"two"}]}]}`)
		repaired, changed := repairAnthropicRequest(body, newSessionCache("", ""))
		assert.False(t, changed)
		assert.Equal(t, body, repaired)
	})
	t.Run("anthropic preserves unrelated sibling result", func(t *testing.T) {
		body := []byte(`{"model":"m","thinking":{"type":"adaptive"},"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"d","name":"read_bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"d","content":"one"},{"type":"tool_result","tool_use_id":"other","content":"keep"},{"type":"text","text":"sibling"}]}]}`)
		repaired, changed := repairAnthropicRequest(body, newSessionCache("", ""))
		require.True(t, changed)
		assert.Contains(t, string(repaired), `"tool_use_id":"other"`)
		assert.Contains(t, string(repaired), `"text":"sibling"`)
		assert.Contains(t, string(repaired), `"text":"one"`)
	})
}

func TestQCRegressionResponsesCaptureExactAndOrdered(t *testing.T) {
	cache := newSessionCache("", "")
	capture := newResponsesCapture(cache, "m")
	capture.onEvent("response.output_item.done", []byte(`{"type":"response.output_item.done","output_index":1,"item":{"id":"rs_2","type":"reasoning","content":[{"type":"reasoning_text","text":"second"}]}}`))
	capture.onEvent("response.output_item.done", []byte(`{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","content":[{"type":"reasoning_text","text":"trace"}]}}`))
	capture.onEvent("response.completed", []byte(`{"type":"response.completed","response":{"model":"m","output":[{"id":"rs_1","type":"reasoning","encrypted_content":"fixture","content":[{"type":"reasoning_text","text":"trace"}]},{"id":"rs_2","type":"reasoning","content":[{"type":"reasoning_text","text":"second"}]},{"type":"function_call","call_id":"c","name":"work","arguments":"{}"}]}}`))
	capture.finish()

	turn, ok := cache.lookupTurnForModel(protocolResponses, "m", "c")
	require.True(t, ok)
	require.Len(t, turn.Blocks, 2)
	first := mustObj(t, turn.Blocks[0])
	second := mustObj(t, turn.Blocks[1])
	assert.Equal(t, "rs_1", rawStringField(first, "id"))
	assert.Equal(t, "fixture", rawStringField(first, "encrypted_content"))
	assert.Equal(t, "rs_2", rawStringField(second, "id"))

	replay := []byte(`{"model":"m","reasoning":{"effort":"high"},"input":[{"type":"function_call","name":"work","call_id":"c"}]}`)
	repaired, changed := repairResponsesRequest(replay, cache)
	require.True(t, changed)
	var root map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(repaired, &root))
	items, ok := decodeRawArray(root["input"])
	require.True(t, ok)
	var ids []string
	var encrypted string
	for _, item := range items {
		obj := mustObj(t, item)
		if rawStringField(obj, "type") == "reasoning" {
			ids = append(ids, rawStringField(obj, "id"))
			if value := rawStringField(obj, "encrypted_content"); value != "" {
				encrypted = value
			}
		}
	}
	assert.Equal(t, []string{"rs_1", "rs_2"}, ids)
	assert.Equal(t, "fixture", encrypted)
}

func TestQCRegressionIncompleteOutputIsNotNegative(t *testing.T) {
	incomplete := newSessionCache("", "")
	newResponsesCapture(incomplete, "m").onJSON([]byte(`{"model":"m","status":"incomplete","output":[{"type":"function_call","call_id":"incomplete-call"}]}`))
	_, ok := incomplete.lookupTurn(protocolResponses, "incomplete-call")
	assert.False(t, ok)

	completed := newSessionCache("", "")
	newResponsesCapture(completed, "m").onJSON([]byte(`{"model":"m","status":"completed","output":[{"type":"function_call","call_id":"incomplete-call"}]}`))
	turn, ok := completed.lookupTurn(protocolResponses, "incomplete-call")
	require.True(t, ok)
	assert.True(t, turn.Negative)
}

func TestQCRegressionSSETerminalCaptureOrder(t *testing.T) {
	anthropicPrefix := "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"trace\",\"signature\":\"test_sig\"}}\n\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"c\",\"name\":\"work\"}}\n\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":1}\n\n"

	t.Run("unterminated anthropic stop does not commit", func(t *testing.T) {
		cache := newSessionCache("", "")
		capture := newAnthropicCapture(cache, "m")
		parser := &sseParser{onEvent: capture.onEvent}
		parser.feed([]byte(anthropicPrefix + `data: {"type":"message_stop"}`))
		parser.finish()
		capture.finish()
		_, ok := cache.lookupTurn(protocolAnthropic, "c")
		assert.False(t, ok)
	})

	t.Run("terminated anthropic stop commits", func(t *testing.T) {
		cache := newSessionCache("", "")
		capture := newAnthropicCapture(cache, "m")
		parser := &sseParser{onEvent: capture.onEvent}
		parser.feed([]byte(anthropicPrefix + "data: {\"type\":\"message_stop\"}\n\n"))
		parser.finish()
		capture.finish()
		turn, ok := cache.lookupTurn(protocolAnthropic, "c")
		require.True(t, ok)
		assert.Len(t, turn.Blocks, 1)
	})

	t.Run("anthropic terminal flush observes cache", func(t *testing.T) {
		cache := newSessionCache("", "")
		capture := newAnthropicCapture(cache, "m")
		assertTerminalFlushCommits(t, cache, capture, anthropicPrefix, "data: {\"type\":\"message_stop\"}\n\n", protocolAnthropic, "m", "c")
	})

	t.Run("responses terminal flush observes cache", func(t *testing.T) {
		cache := newSessionCache("", "")
		capture := newResponsesCapture(cache, "m")
		prefix := "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"rs_1\",\"type\":\"reasoning\",\"content\":[{\"type\":\"reasoning_text\",\"text\":\"trace\"}]}}\n\n"
		terminal := "data: {\"type\":\"response.completed\",\"response\":{\"model\":\"m\",\"output\":[{\"id\":\"rs_1\",\"type\":\"reasoning\",\"content\":[{\"type\":\"reasoning_text\",\"text\":\"trace\"}]},{\"type\":\"function_call\",\"call_id\":\"c\"}]}}\n\n"
		assertTerminalFlushCommits(t, cache, capture, prefix, terminal, protocolResponses, "m", "c")
	})
}

type flushSnapshotWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	onFlush func(string)
}

func (w *flushSnapshotWriter) Header() http.Header { return http.Header{} }
func (w *flushSnapshotWriter) WriteHeader(int)     {}

func (w *flushSnapshotWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *flushSnapshotWriter) Flush() {
	w.mu.Lock()
	snapshot := w.buf.String()
	callback := w.onFlush
	w.mu.Unlock()
	if callback != nil {
		callback(snapshot)
	}
}

func assertTerminalFlushCommits(t *testing.T, cache *sessionCache, capture responseCapture, prefix, terminal, protocol, model, callID string) {
	t.Helper()
	reader, writer := io.Pipe()
	nonterminalFlush := make(chan struct{}, 1)
	terminalObserved := make(chan bool, 1)
	flusher := &flushSnapshotWriter{onFlush: func(snapshot string) {
		if !strings.Contains(snapshot, "message_stop") && !strings.Contains(snapshot, "response.completed") {
			select {
			case nonterminalFlush <- struct{}{}:
			default:
			}
			return
		}
		_, ok := cache.lookupTurnForModel(protocol, model, callID)
		select {
		case terminalObserved <- ok:
		default:
		}
	}}
	done := make(chan error, 1)
	go func() {
		(&proxyServer{}).streamSSE(flusher, flusher, reader, capture)
		done <- nil
	}()
	_, err := io.WriteString(writer, prefix)
	require.NoError(t, err)
	select {
	case <-nonterminalFlush:
	case <-time.After(2 * time.Second):
		t.Fatal("nonterminal chunk did not stream before terminal event")
	}
	_, err = io.WriteString(writer, terminal)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	require.NoError(t, <-done)
	select {
	case ok := <-terminalObserved:
		require.True(t, ok, "terminal flush must happen after cache commit")
	case <-time.After(2 * time.Second):
		t.Fatal("terminal flush did not observe committed cache")
	}
}
