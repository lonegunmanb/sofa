package thinkingproxy_test

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa-harness-copilot/internal/thinkingproxy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const persistedReasoningResponse = `{"model":"deepseek-reasoner","output":[{"type":"reasoning","id":"rs_persist","summary":[],"content":[{"type":"reasoning_text","text":"persisted thought"}],"encrypted_content":"enc_persist"},{"type":"function_call","id":"fc_p","call_id":"call_persist","name":"bash","arguments":"{}"}]}`

func persistSeedRequest() []byte {
	return []byte(`{"model":"deepseek-reasoner","input":[{"role":"user","content":"go"}]}`)
}

func persistReplayRequest() []byte {
	return []byte(`{"model":"deepseek-reasoner","input":[{"role":"user","content":"go"},{"type":"message","role":"assistant","content":""},{"type":"function_call","call_id":"call_persist","name":"bash","arguments":"{}"},{"type":"function_call_output","call_id":"call_persist","output":"ok"}]}`)
}

func cacheFilePath(storeDir, sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return filepath.Join(storeDir, "thinkingproxy", hex.EncodeToString(sum[:])+".json")
}

func TestDiskCachePersistsAcrossShimInstances(t *testing.T) {
	t.Parallel()

	rec := &requestRecorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		rec.addBody(body)
		w.Header().Set("Content-Type", "application/json")
		if !strings.Contains(string(body), `"call_persist"`) {
			_, _ = io.WriteString(w, persistedReasoningResponse)
			return
		}
		if err := validateDeepSeekResponses(body); err != nil {
			rec.addErr(err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"output":[]}`)
	}))
	defer upstream.Close()

	storeDir := t.TempDir()
	sessionID := "persist-session"
	first, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL + "/v1",
		SessionID: sessionID, SessionStoreDirectory: storeDir,
	})
	require.NoError(t, err)
	resp, _ := postBody(t, first.BaseURL+"/responses", persistSeedRequest(), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, first.Close())

	path := cacheFilePath(storeDir, sessionID)
	fileInfo, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fileInfo.Mode().Perm())
	dirInfo, err := os.Stat(filepath.Dir(path))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())

	second, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL + "/v1",
		SessionID: sessionID, SessionStoreDirectory: storeDir,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, second.Close()) }()
	resp2, body2 := postBody(t, second.BaseURL+"/responses", persistReplayRequest(), nil)
	require.Equal(t, http.StatusOK, resp2.StatusCode, string(body2))

	bodies, errs := rec.snapshot()
	assert.Empty(t, errs)
	require.Len(t, bodies, 2)
	assert.Contains(t, string(bodies[1]), `"id":"rs_persist"`)
	assert.Contains(t, string(bodies[1]), `"encrypted_content":"enc_persist"`)
	assert.Contains(t, string(bodies[1]), `"text":"persisted thought"`)
}

func TestEmptySessionStoreKeepsCacheInMemoryOnly(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var secondBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		if strings.Contains(string(body), `"call_persist"`) {
			mu.Lock()
			secondBody = append([]byte(nil), body...)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"output":[]}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, persistedReasoningResponse)
	}))
	defer upstream.Close()

	first, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL + "/v1", SessionID: "memory-only",
	})
	require.NoError(t, err)
	resp, _ := postBody(t, first.BaseURL+"/responses", persistSeedRequest(), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, first.Close())

	second, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL + "/v1", SessionID: "memory-only",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, second.Close()) }()
	resp2, _ := postBody(t, second.BaseURL+"/responses", persistReplayRequest(), nil)
	require.Equal(t, http.StatusOK, resp2.StatusCode)

	mu.Lock()
	forwarded := append([]byte(nil), secondBody...)
	mu.Unlock()
	require.NotEmpty(t, forwarded)
	assert.NotContains(t, string(forwarded), `"rs_persist"`)
}

func TestConcurrentWrapsShareSessionCache(t *testing.T) {
	t.Parallel()

	rec := &requestRecorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		rec.addBody(body)
		w.Header().Set("Content-Type", "application/json")
		if !strings.Contains(string(body), `"call_persist"`) {
			_, _ = io.WriteString(w, persistedReasoningResponse)
			return
		}
		_, _ = io.WriteString(w, `{"output":[]}`)
	}))
	defer upstream.Close()

	shim := thinkingproxy.NewShim()
	opts := thinkingproxy.WrapOptions{
		ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL + "/v1", SessionID: "shared-in-process",
	}
	first, err := thinkingproxy.WrapForSession(t.Context(), shim, opts)
	require.NoError(t, err)
	second, err := thinkingproxy.WrapForSession(t.Context(), shim, opts)
	require.NoError(t, err)
	defer func() { require.NoError(t, second.Close()) }()

	resp, _ := postBody(t, first.BaseURL+"/responses", persistSeedRequest(), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, first.Close())
	resp2, _ := postBody(t, second.BaseURL+"/responses", persistReplayRequest(), nil)
	require.Equal(t, http.StatusOK, resp2.StatusCode)

	bodies, _ := rec.snapshot()
	require.Len(t, bodies, 2)
	assert.Contains(t, string(bodies[1]), `"id":"rs_persist"`)
}

func TestDiskCacheSymlinkIsFailOpen(t *testing.T) {
	t.Parallel()

	outside := t.TempDir()
	storeDir := t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(storeDir, "thinkingproxy")))
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, persistedReasoningResponse)
	}))
	defer upstream.Close()

	wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL + "/v1",
		SessionID: "symlink-session", SessionStoreDirectory: storeDir,
	})
	require.NoError(t, err)
	resp, _ := postBody(t, wrapped.BaseURL+"/responses", persistSeedRequest(), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, wrapped.Close())

	entries, err := os.ReadDir(outside)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestCorruptDiskCacheIsIgnoredAndReplaced(t *testing.T) {
	t.Parallel()

	storeDir := t.TempDir()
	sessionID := "corrupt-session"
	path := cacheFilePath(storeDir, sessionID)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("{not-json"), 0o600))

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, persistedReasoningResponse)
	}))
	defer upstream.Close()

	wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL + "/v1",
		SessionID: sessionID, SessionStoreDirectory: storeDir,
	})
	require.NoError(t, err)
	resp, _ := postBody(t, wrapped.BaseURL+"/responses", persistSeedRequest(), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, wrapped.Close())

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(data), `{"version":1`))
}
