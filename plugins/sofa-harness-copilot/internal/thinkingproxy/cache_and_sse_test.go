package thinkingproxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSSELargeLineBeyond64KiBAndOversizedEventSkip(t *testing.T) {
	t.Parallel()
	bigDelta := strings.Repeat("r", 128<<10)
	cache := newSessionCache("", "")
	capture := newResponsesCapture(cache, "deepseek-reasoner")
	parser := &sseParser{onEvent: capture.onEvent}

	var stream strings.Builder
	stream.WriteString("event: response.reasoning_text.delta\ndata: {\"type\":\"response.reasoning_text.delta\",\"output_index\":0,\"delta\":" + quoteJSONString(bigDelta) + "}\n\n")
	stream.WriteString("event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"rs_big\",\"type\":\"reasoning\",\"summary\":[]}}\n\n")
	stream.WriteString("event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":{\"id\":\"fc_big\",\"type\":\"function_call\",\"call_id\":\"call_big\",\"name\":\"bash\",\"arguments\":\"{}\"}}\n\n")
	stream.WriteString("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_big\",\"model\":\"deepseek-reasoner\",\"output\":[{\"id\":\"rs_big\",\"type\":\"reasoning\",\"summary\":[]},{\"id\":\"fc_big\",\"type\":\"function_call\",\"call_id\":\"call_big\",\"name\":\"bash\",\"arguments\":\"{}\"}]}}\n\n")
	parser.feed([]byte(stream.String()))
	parser.finish()
	capture.finish()

	turn, ok := cache.lookupTurn(protocolResponses, "call_big")
	require.True(t, ok)
	require.Len(t, turn.Blocks, 1, "output_item.done and response.completed must deduplicate")
	obj := mustObj(t, turn.Blocks[0])
	content, ok := decodeRawArray(obj["content"])
	require.True(t, ok)
	require.Len(t, content, 1)
	assert.Equal(t, bigDelta, rawStringField(mustObj(t, content[0]), "text"), ">64 KiB SSE lines must not be truncated")

	// An oversized event is skipped without suppressing the next valid event.
	var got []string
	p := &sseParser{onEvent: func(event string, data []byte) {
		got = append(got, event+":"+string(data))
	}}
	oversized := strings.Repeat("x", maxSSEEventBytes+16)
	p.feed([]byte("event: huge\ndata: " + oversized + "\n\n"))
	p.feed([]byte("event: small\ndata: ok\n\n"))
	p.finish()
	require.Len(t, got, 1)
	assert.Equal(t, "small:ok", got[0])
}

func TestCacheBoundsReplacementAndNegative(t *testing.T) {
	t.Parallel()
	cache := newSessionCache("", "")
	for i := 0; i < 600; i++ {
		callID := "call_" + string(rune('a'+i%26)) + "_" + string(rune('0'+i%10)) + "_" + quoteJSONString(strings.Repeat("id", i%7))
		cache.rememberTurn(protocolResponses, "m", []string{callID}, []json.RawMessage{json.RawMessage(`{"type":"reasoning"}`)}, false)
	}
	snapshot := cache.snapshot()
	assert.LessOrEqual(t, len(snapshot.Turns), maxCacheTurns)
	cache.mu.RLock()
	total := cache.totalBytesLocked()
	cache.mu.RUnlock()
	assert.LessOrEqual(t, total, int64(maxCacheBytes))

	// 32 MiB cap evicts old large entries.
	cache2 := newSessionCache("", "")
	large := json.RawMessage(`{"type":"reasoning","data":"` + strings.Repeat("z", 1<<20) + `"}`)
	for i := 0; i < 40; i++ {
		cache2.rememberTurn(protocolResponses, "m", []string{"large_" + string(rune('A'+i%26)) + string(rune('0'+i/26))}, []json.RawMessage{large}, false)
	}
	cache2.mu.RLock()
	assert.LessOrEqual(t, cache2.totalBytesLocked(), int64(maxCacheBytes))
	cache2.mu.RUnlock()

	// Same call id replaces the previous turn.
	cache3 := newSessionCache("", "")
	first := json.RawMessage(`{"id":"first","type":"reasoning"}`)
	second := json.RawMessage(`{"id":"second","type":"reasoning"}`)
	cache3.rememberTurn(protocolResponses, "m", []string{"same"}, []json.RawMessage{first}, false)
	cache3.rememberTurn(protocolResponses, "m", []string{"same"}, []json.RawMessage{second}, false)
	turn, ok := cache3.lookupTurn(protocolResponses, "same")
	require.True(t, ok)
	require.Len(t, turn.Blocks, 1)
	assert.Contains(t, string(turn.Blocks[0]), "second")

	cache3.rememberTurn(protocolResponses, "m", []string{"neg"}, nil, true)
	neg, ok := cache3.lookupTurn(protocolResponses, "neg")
	require.True(t, ok)
	assert.True(t, neg.Negative)
	assert.Empty(t, neg.Blocks)
}

func TestCacheDiskPersistencePermissionsAndSymlinkSafety(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cache := newSessionCache(dir, "sess-persist")
	block := json.RawMessage(`{"id":"rs_disk","type":"reasoning","content":[{"type":"reasoning_text","text":"persisted"}]}`)
	cache.rememberTurn(protocolResponses, "deepseek-reasoner", []string{"call_disk"}, []json.RawMessage{block}, false)

	cacheDir := filepath.Join(dir, cacheDirName)
	info, err := os.Lstat(cacheDir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	filePath := filepath.Join(cacheDir, cacheFileName("sess-persist"))
	fileInfo, err := os.Lstat(filePath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fileInfo.Mode().Perm())

	reloaded := newSessionCache(dir, "sess-persist")
	turn, ok := reloaded.lookupTurn(protocolResponses, "call_disk")
	require.True(t, ok, "disk cache must reload across process restarts")
	require.Len(t, turn.Blocks, 1)
	assert.Contains(t, string(turn.Blocks[0]), "persisted")

	inMemory := newSessionCache("", "sess-persist")
	_, ok = inMemory.lookupTurn(protocolResponses, "call_disk")
	assert.False(t, ok, "empty session store must stay strictly in-memory")

	// Corrupt files fail open.
	require.NoError(t, os.WriteFile(filePath, []byte("{not-json"), 0o600))
	corrupt := newSessionCache(dir, "sess-persist")
	_, ok = corrupt.lookupTurn(protocolResponses, "call_disk")
	assert.False(t, ok)

	// A symlinked cache directory is refused.
	symlinkParent := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(symlinkParent, cacheDirName)))
	symlinkCache := newSessionCache(symlinkParent, "sess-symlink")
	symlinkCache.rememberTurn(protocolResponses, "m", []string{"call_symlink"}, []json.RawMessage{block}, false)
	_, err = os.Lstat(filepath.Join(outside, cacheFileName("sess-symlink")))
	assert.ErrorIs(t, err, os.ErrNotExist, "symlinked cache dir must never be written through")
}

func TestCachePreservedAcrossEndpointReplacementAndDiskReload(t *testing.T) {
	t.Parallel()
	errs := &handlerErrors{}
	var requestCount int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		obj, _, err := readJSONRequest(r)
		if err != nil {
			errs.addf("%v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		requestCount++
		items := rawArrayFieldTest(obj, "input")
		switch requestCount {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"resp_1","model":"deepseek-reasoner","output":[` +
				`{"id":"rs_shared","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"cached across"}]},` +
				`{"id":"fc_1","type":"function_call","call_id":"call_shared","name":"bash","arguments":"{}"}]}`))
		default:
			found := false
			for _, raw := range items {
				item := classifyResponsesItem(raw)
				if item.kind == rItemReasoning && rawStringField(item.obj, "id") == "rs_shared" {
					found = true
				}
			}
			if !found {
				errs.addf("request %d missing restored reasoning item", requestCount)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"resp_2","model":"deepseek-reasoner","output":[]}`))
		}
	}))
	t.Cleanup(upstream.Close)

	trigger := `{"model":"deepseek-reasoner","reasoning":{"effort":"high"},"input":[` +
		`{"role":"user","content":"go"},` +
		`{"type":"function_call","call_id":"call_shared","name":"bash","arguments":"{}"}]}`
	prime := `{"model":"deepseek-reasoner","input":[{"role":"user","content":"go"}]}`

	t.Run("in-process same-ID replacement shares cache", func(t *testing.T) {
		requestCount = 0
		shim := NewShim()
		ep1, err := shim.WrapSession(t.Context(), WrapOptions{ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL + "/v1", SessionID: "shared-id"})
		require.NoError(t, err)
		resp := postJSON(t, strings.TrimRight(ep1.BaseURL, "/")+"/responses", prime)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		ep2, err := shim.WrapSession(t.Context(), WrapOptions{ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL + "/v1", SessionID: "shared-id"})
		require.NoError(t, err)
		require.NoError(t, ep1.Close())
		resp = postJSON(t, strings.TrimRight(ep2.BaseURL, "/")+"/responses", trigger)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, ep2.Close())
		errs.assertEmpty(t)
	})

	t.Run("disk reload survives a fresh shim", func(t *testing.T) {
		requestCount = 0
		storeDir := t.TempDir()
		shim1 := NewShim()
		ep1, err := shim1.WrapSession(t.Context(), WrapOptions{
			ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL + "/v1",
			SessionID: "disk-id", SessionStoreDirectory: storeDir,
		})
		require.NoError(t, err)
		resp := postJSON(t, strings.TrimRight(ep1.BaseURL, "/")+"/responses", prime)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, ep1.Close())

		shim2 := NewShim()
		ep2, err := shim2.WrapSession(t.Context(), WrapOptions{
			ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL + "/v1",
			SessionID: "disk-id", SessionStoreDirectory: storeDir,
		})
		require.NoError(t, err)
		resp = postJSON(t, strings.TrimRight(ep2.BaseURL, "/")+"/responses", trigger)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, ep2.Close())
		errs.assertEmpty(t)
	})
}

func TestResponsesCaptureDeduplicatesByOutputIndexAndItemID(t *testing.T) {
	t.Parallel()
	cache := newSessionCache("", "")
	capture := newResponsesCapture(cache, "deepseek-reasoner")
	capture.onEvent("response.output_item.done", []byte(`{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_first","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"first"}]}}`))
	capture.onEvent("response.output_item.done", []byte(`{"type":"response.output_item.done","item":{"id":"rs_no_index","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"by id"}]}}`))
	capture.onEvent("response.completed", []byte(`{"type":"response.completed","response":{"model":"deepseek-reasoner","output":[
		{"id":"rs_second","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"second"}]},
		{"id":"rs_no_index","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"by id"}]},
		{"id":"fc_dedup","type":"function_call","call_id":"call_dedup","name":"bash","arguments":"{}"}]}}`))
	capture.finish()
	turn, ok := cache.lookupTurn(protocolResponses, "call_dedup")
	require.True(t, ok)
	assert.Len(t, turn.Blocks, 2, "output_index and item.id must each deduplicate items")
}
