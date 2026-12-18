package thinkingproxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type handlerErrors struct {
	mu   sync.Mutex
	msgs []string
}

func (h *handlerErrors) addf(format string, args ...any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.msgs = append(h.msgs, fmt.Sprintf(format, args...))
}

func (h *handlerErrors) assertEmpty(t *testing.T) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	require.Empty(t, h.msgs)
}

func readJSONRequest(r *http.Request) (map[string]json.RawMessage, []byte, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, nil, err
	}
	obj, ok := decodeRawObject(body)
	if !ok {
		return nil, body, fmt.Errorf("request body is not a JSON object: %s", body)
	}
	return obj, body, nil
}

func postJSON(t *testing.T, url string, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := testHTTPClient().Do(req)
	require.NoError(t, err)
	return resp
}

func TestResponsesTriggerALoopbackRepair(t *testing.T) {
	t.Parallel()
	errs := &handlerErrors{}
	var requestCount int
	var secondInput []json.RawMessage
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			errs.addf("unexpected path %q", r.URL.Path)
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		obj, _, err := readJSONRequest(r)
		if err != nil {
			errs.addf("%v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		requestCount++
		if requestCount == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			events := []string{
				"event: response.reasoning_text.delta\ndata: {\"type\":\"response.reasoning_text.delta\",\"output_index\":0,\"item_id\":\"rs_1\",\"delta\":\"The user wants to list files.\"}\n\n",
				"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"rs_1\",\"type\":\"reasoning\",\"summary\":[]}}\n\n",
				"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"bash\",\"arguments\":\"{}\"}}\n\n",
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"model\":\"deepseek-reasoner\",\"output\":[{\"id\":\"rs_1\",\"type\":\"reasoning\",\"summary\":[]},{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"bash\",\"arguments\":\"{}\"}]}}\n\n",
			}
			for _, event := range events {
				_, _ = w.Write([]byte(event))
				flusher.Flush()
			}
			return
		}
		secondInput = rawArrayFieldTest(obj, "input")
		validateResponsesReasoningBeforeCalls(errs, secondInput)
		reasoningCount := 0
		for _, raw := range secondInput {
			item := classifyResponsesItem(raw)
			if item.kind == rItemReasoning && rawStringField(item.obj, "id") == "rs_1" {
				reasoningCount++
			}
		}
		if reasoningCount != 1 {
			errs.addf("expected exactly one rs_1 reasoning item after dedup, got %d", reasoningCount)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_2","model":"deepseek-reasoner","output":[]}`))
	}))
	t.Cleanup(upstream.Close)

	ep := wrapForTest(t, WrapOptions{
		ProviderType: "openai",
		WireAPI:      "responses",
		BaseURL:      upstream.URL + "/v1",
		SessionID:    "trigger-a",
	})

	turnOne := `{"model":"deepseek-reasoner","reasoning":{"effort":"high"},"stream":true,"input":[{"role":"user","content":"list files"}]}`
	resp := postJSON(t, strings.TrimRight(ep.BaseURL, "/")+"/responses", turnOne)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	turnTwo := `{"model":"deepseek-reasoner","reasoning":{"effort":"high"},"stream":false,"input":[` +
		`{"role":"user","content":"list files"},` +
		`{"role":"assistant","content":""},` +
		`{"type":"function_call","call_id":"call_1","name":"bash","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_text","text":"README.md"}]},` +
		`{"role":"user","content":"continue"}]}`
	resp = postJSON(t, strings.TrimRight(ep.BaseURL, "/")+"/responses", turnTwo)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	errs.assertEmpty(t)
	require.NotEmpty(t, secondInput)
	found := false
	for _, raw := range secondInput {
		item := classifyResponsesItem(raw)
		if item.kind != rItemReasoning {
			continue
		}
		found = true
		assert.Equal(t, "rs_1", rawStringField(item.obj, "id"))
		content, ok := decodeRawArray(item.obj["content"])
		require.True(t, ok, "restored reasoning item must backfill content from deltas")
		require.Len(t, content, 1)
		assert.Equal(t, "reasoning_text", rawStringField(mustObj(t, content[0]), "type"))
		assert.Equal(t, "The user wants to list files.", rawStringField(mustObj(t, content[0]), "text"))
	}
	assert.True(t, found, "Trigger A must restore the cached reasoning item")
}

func validateResponsesReasoningBeforeCalls(errs *handlerErrors, input []json.RawMessage) {
	items := parseResponsesItems(input)
	groups := buildResponsesGroups(items, nil)
	for _, group := range groups {
		hasReasoning := false
		for i := group.start; i < group.end; i++ {
			if items[i].kind == rItemReasoning {
				hasReasoning = true
			}
			if items[i].kind == rItemFunctionCall && !hasReasoning {
				errs.addf("function_call %q has no preceding reasoning item", items[i].callID)
			}
		}
	}
}

func TestResponsesTriggerAParallelAndBuiltinCalls(t *testing.T) {
	t.Parallel()

	t.Run("parallel calls restore cached reasoning once", func(t *testing.T) {
		t.Parallel()
		cache := newSessionCache("", "")
		reasoning := []byte(`{"id":"rs_par","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"content":[{"type":"reasoning_text","text":"parallel thinking"}]}`)
		cache.rememberTurn(protocolResponses, "deepseek-reasoner", []string{"c1", "c2"}, []json.RawMessage{reasoning}, false)
		body := []byte(`{"model":"deepseek-reasoner","reasoning":{"effort":"high"},"input":[` +
			`{"role":"user","content":"run both"},` +
			`{"role":"assistant","content":""},` +
			`{"type":"function_call","call_id":"c1","name":"bash","arguments":"{}"},` +
			`{"type":"function_call","call_id":"c2","name":"bash","arguments":"{}"},` +
			`{"type":"function_call_output","call_id":"c1","output":"one"},` +
			`{"type":"function_call_output","call_id":"c2","output":"two"}]}`)
		repaired, changed := repairResponsesRequest(body, cache)
		require.True(t, changed)
		items := parseResponsesItems(rawArrayFieldTest(mustObj(t, repaired), "input"))
		reasoningCount := 0
		reasoningIdx := -1
		for i, item := range items {
			if item.kind == rItemReasoning {
				reasoningCount++
				if reasoningIdx < 0 {
					reasoningIdx = i
				}
				assert.Equal(t, "rs_par", rawStringField(item.obj, "id"))
			}
		}
		assert.Equal(t, 1, reasoningCount, "parallel call group must receive reasoning exactly once")
		require.GreaterOrEqual(t, reasoningIdx, 0)
		for i, item := range items {
			if item.kind == rItemFunctionCall {
				assert.Less(t, reasoningIdx, i, "reasoning must precede all parallel function calls")
			}
		}
	})

	t.Run("web_search_call and function_call share one assistant group", func(t *testing.T) {
		t.Parallel()
		cache := newSessionCache("", "")
		reasoning := []byte(`{"id":"rs_side","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"search then call"}]}`)
		cache.rememberTurn(protocolResponses, "deepseek-reasoner", []string{"call_side"}, []json.RawMessage{reasoning}, false)
		body := []byte(`{"model":"deepseek-reasoner","reasoning":{"effort":"high"},"input":[` +
			`{"role":"user","content":"look up"},` +
			`{"role":"assistant","content":""},` +
			`{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search"}},` +
			`{"type":"function_call","call_id":"call_side","name":"bash","arguments":"{}"}]}`)
		repaired, changed := repairResponsesRequest(body, cache)
		require.True(t, changed)
		items := parseResponsesItems(rawArrayFieldTest(mustObj(t, repaired), "input"))
		reasoningCount := 0
		reasoningIdx := -1
		for i, item := range items {
			if item.kind == rItemReasoning {
				reasoningCount++
				reasoningIdx = i
			}
		}
		assert.Equal(t, 1, reasoningCount)
		require.GreaterOrEqual(t, reasoningIdx, 0)
		for i, item := range items {
			if item.kind == rItemAssistantSide || item.kind == rItemFunctionCall {
				assert.Less(t, reasoningIdx, i, "reasoning must precede built-in and function calls")
			}
		}

		already := []byte(`{"model":"deepseek-reasoner","reasoning":{"effort":"high"},"input":[` +
			`{"role":"user","content":"look up"},` +
			`{"type":"reasoning","id":"rs_existing","summary":[],"content":[{"type":"reasoning_text","text":"already present"}]},` +
			`{"type":"web_search_call","id":"ws_2","status":"completed"},` +
			`{"type":"function_call","call_id":"call_side","name":"bash","arguments":"{}"}]}`)
		_, changed = repairResponsesRequest(already, cache)
		assert.False(t, changed, "built-in call must not split an assistant turn that already carries reasoning")
	})
}

func mustObj(t *testing.T, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	obj, ok := decodeRawObject(raw)
	require.True(t, ok, "expected JSON object: %s", raw)
	return obj
}

func rawArrayFieldTest(obj map[string]json.RawMessage, key string) []json.RawMessage {
	items, _ := decodeRawArray(obj[key])
	return items
}

func TestResponsesTriggerBLoopbackRepair(t *testing.T) {
	t.Parallel()
	errs := &handlerErrors{}
	var gotInput []json.RawMessage
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		obj, _, err := readJSONRequest(r)
		if err != nil {
			errs.addf("%v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		gotInput = rawArrayFieldTest(obj, "input")
		for _, raw := range gotInput {
			item := classifyResponsesItem(raw)
			if item.kind == rItemFunctionCall || item.kind == rItemCallOutput {
				errs.addf("synthetic drain call was not folded: %s", raw)
			}
		}
		foundUserText := false
		for _, raw := range gotInput {
			item := classifyResponsesItem(raw)
			if item.kind != rItemBoundary || item.role != "user" {
				continue
			}
			if strings.Contains(string(raw), "compiled ok") && strings.Contains(string(raw), "ps ok") {
				foundUserText = true
			}
		}
		if !foundUserText {
			errs.addf("folded user message with non-empty drain output not found: %s", marshalRawArray(gotInput))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_drain","model":"deepseek-reasoner","output":[]}`))
	}))
	t.Cleanup(upstream.Close)

	ep := wrapForTest(t, WrapOptions{
		ProviderType: "openai",
		WireAPI:      "responses",
		BaseURL:      upstream.URL + "/v1",
		SessionID:    "trigger-b",
	})
	body := `{"model":"deepseek-reasoner","reasoning":{"effort":"high"},"input":[` +
		`{"role":"user","content":"check background"},` +
		`{"role":"assistant","content":""},` +
		`{"type":"function_call","call_id":"drain_1","name":"read_bash","arguments":"{}"},` +
		`{"type":"function_call","call_id":"drain_2","name":"read_powershell","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"drain_1","output":"compiled ok"},` +
		`{"type":"function_call_output","call_id":"drain_2","output":[{"type":"input_text","text":"ps ok"}]}]}`
	resp := postJSON(t, strings.TrimRight(ep.BaseURL, "/")+"/responses", body)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	errs.assertEmpty(t)
	require.NotEmpty(t, gotInput)
}

func TestResponsesTriggerBTrailingDrainAfterIdleAssistant(t *testing.T) {
	t.Parallel()
	errs := &handlerErrors{}
	var gotInput []json.RawMessage
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		obj, _, err := readJSONRequest(r)
		if err != nil {
			errs.addf("%v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		gotInput = rawArrayFieldTest(obj, "input")
		for _, raw := range gotInput {
			if classifyResponsesItem(raw).kind == rItemFunctionCall {
				errs.addf("trailing drain call not folded: %s", raw)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_ok","model":"deepseek-reasoner","output":[]}`))
	}))
	t.Cleanup(upstream.Close)

	ep := wrapForTest(t, WrapOptions{
		ProviderType: "openai",
		WireAPI:      "responses",
		BaseURL:      upstream.URL + "/v1",
	})
	body := `{"model":"deepseek-reasoner","reasoning":{"effort":"high"},"input":[` +
		`{"role":"assistant","content":""},` +
		`{"type":"function_call","call_id":"drain_tail","name":"read_agent","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"drain_tail","output":""}]}`
	resp := postJSON(t, strings.TrimRight(ep.BaseURL, "/")+"/responses", body)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	errs.assertEmpty(t)
	assert.Contains(t, string(marshalRawArray(gotInput)), `(empty)`)
}

func TestResponsesRule3FallbackAndSafety(t *testing.T) {
	t.Parallel()
	reasoningItem := `{"id":"rs_next","type":"reasoning","status":"completed","encrypted_content":"enc-blob","summary":[{"type":"summary_text","text":"plan"}],"content":[{"type":"reasoning_text","text":"deep thoughts"}]}`

	t.Run("clones neighbouring reasoning_text and strips id and encrypted fields", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"model":"deepseek-reasoner","reasoning":{"effort":"high"},"input":[` +
			`{"role":"user","content":"go"},` +
			`{"type":"function_call","call_id":"uncached_call","name":"bash","arguments":"{}"},` +
			`{"type":"function_call_output","call_id":"uncached_call","output":"ok"},` +
			`{"type":"reasoning","id":"rs_next","status":"completed","encrypted_content":"enc-blob","summary":[{"type":"summary_text","text":"plan"}],"content":[{"type":"reasoning_text","text":"deep thoughts"}]}]}`)
		repaired, changed := repairResponsesRequest(body, newSessionCache("", ""))
		require.True(t, changed)
		obj := mustObj(t, repaired)
		items := rawArrayFieldTest(obj, "input")
		require.GreaterOrEqual(t, len(items), 3)
		inserted := classifyResponsesItem(items[1])
		require.Equal(t, rItemReasoning, inserted.kind, "clone must be inserted at group head: %s", items[1])
		assert.Empty(t, rawStringField(inserted.obj, "id"))
		assert.Empty(t, rawStringField(inserted.obj, "encrypted_content"))
		assert.Empty(t, rawStringField(inserted.obj, "status"))
		assert.Equal(t, `"reasoning"`, string(inserted.obj["type"]))
		assert.Contains(t, string(inserted.obj["summary"]), "plan")
		assert.Contains(t, string(inserted.obj["content"]), "deep thoughts")
		_ = reasoningItem
	})

	t.Run("never clones ZDR-only encrypted items", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"model":"gpt-5","reasoning":{"effort":"high"},"input":[` +
			`{"role":"user","content":"go"},` +
			`{"type":"function_call","call_id":"c1","name":"bash","arguments":"{}"},` +
			`{"type":"function_call_output","call_id":"c1","output":"ok"},` +
			`{"type":"reasoning","id":"rs_zdr","encrypted_content":"opaque","summary":[{"type":"summary_text","text":"zdr"}]}]}`)
		_, changed := repairResponsesRequest(body, newSessionCache("", ""))
		assert.False(t, changed, "ZDR-only item without reasoning_text must not be cloned")
	})

	t.Run("negative cache prevents cloning", func(t *testing.T) {
		t.Parallel()
		cache := newSessionCache("", "")
		cache.rememberTurn(protocolResponses, "deepseek-reasoner", []string{"neg_call"}, nil, true)
		body := []byte(`{"model":"deepseek-reasoner","reasoning":{"effort":"high"},"input":[` +
			`{"role":"user","content":"go"},` +
			`{"type":"function_call","call_id":"neg_call","name":"bash","arguments":"{}"},` +
			`{"type":"function_call_output","call_id":"neg_call","output":"ok"},` +
			`{"type":"reasoning","id":"rs_prev","content":[{"type":"reasoning_text","text":"prev"}]}]}`)
		_, changed := repairResponsesRequest(body, cache)
		assert.False(t, changed)
	})

	t.Run("model-scoped cache does not leak across subagent models", func(t *testing.T) {
		t.Parallel()
		cache := newSessionCache("", "")
		cache.rememberModelReasoning(protocolResponses, "main-model", []json.RawMessage{json.RawMessage(reasoningItem)})
		body := []byte(`{"model":"mini-model","reasoning":{"effort":"high"},"input":[` +
			`{"role":"user","content":"go"},` +
			`{"type":"function_call","call_id":"mini_call","name":"bash","arguments":"{}"}]}`)
		_, changed := repairResponsesRequest(body, cache)
		assert.False(t, changed, "main-model reasoning must not be cloned for a different model")
	})

	t.Run("existing reasoning id anywhere in input is never duplicated", func(t *testing.T) {
		t.Parallel()
		cache := newSessionCache("", "")
		block := []byte(`{"id":"rs_dup","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"cached"}]}`)
		cache.rememberTurn(protocolResponses, "deepseek-reasoner", []string{"call_dup"}, []json.RawMessage{block}, false)
		body := []byte(`{"model":"deepseek-reasoner","reasoning":{"effort":"high"},"input":[` +
			`{"role":"user","content":"go"},` +
			`{"type":"reasoning","id":"rs_dup","content":[{"type":"reasoning_text","text":"already here"}]},` +
			`{"role":"user","content":"again"},` +
			`{"type":"function_call","call_id":"call_dup","name":"bash","arguments":"{}"}]}`)
		_, changed := repairResponsesRequest(body, cache)
		assert.False(t, changed, "a reasoning id already present anywhere in input must not be inserted again")
	})
}

func TestResponsesRequestPreservesRawFieldsAndUpdatesLength(t *testing.T) {
	t.Parallel()
	var gotBody []byte
	var gotAcceptEncoding string
	var gotContentLength int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		gotAcceptEncoding = r.Header.Get("Accept-Encoding")
		gotContentLength = r.ContentLength
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp","model":"deepseek-reasoner","output":[]}`))
	}))
	t.Cleanup(upstream.Close)

	cache := newSessionCache("", "")
	block := []byte(`{"id":"rs_keep","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"cached"}]}`)
	cache.rememberTurn(protocolResponses, "deepseek-reasoner", []string{"call_keep"}, []json.RawMessage{block}, false)

	ep := wrapForTest(t, WrapOptions{
		ProviderType: "openai",
		WireAPI:      "responses",
		BaseURL:      upstream.URL + "/v1",
	})
	// Actually prime the proxy's own cache via a captured response is not needed here: use direct unit assertion
	// for byte preservation and separately verify headers through the proxy with an untouched body.
	rawBody := "{\n  \"model\": \"deepseek-reasoner\",\n  \"tools\": [ {\"type\": \"function\", \"name\": \"bash\"} ],\n  \"system\": \"keep  spacing\",\n  \"instructions\": \"  do not touch  \",\n  \"input\": [ {\"role\": \"user\", \"content\": \"hi\"} ]\n}"
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, strings.TrimRight(ep.BaseURL, "/")+"/responses", strings.NewReader(rawBody))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "gzip, br")
	resp, err := testHTTPClient().Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	assert.Equal(t, rawBody, string(gotBody), "requests without repairs must be forwarded byte-for-byte")
	assert.Empty(t, gotAcceptEncoding)
	assert.Equal(t, int64(len(rawBody)), gotContentLength)

	// Now a repaired request must preserve raw formatting of untouched top-level fields and items.
	repairedBody := []byte("{\n  \"model\": \"deepseek-reasoner\",\n  \"reasoning\": {\"effort\": \"high\"},\n  \"tools\": [ {\"type\": \"function\", \"name\": \"bash\"} ],\n  \"system\": \"keep  spacing\",\n  \"instructions\": \"  do not touch  \",\n  \"input\": [ {\"role\": \"user\", \"content\": \"hi\"}, {\"type\": \"function_call\", \"call_id\": \"call_keep\", \"name\": \"bash\", \"arguments\": \"{}\"} ]\n}")
	repaired, changed := repairResponsesRequest(repairedBody, cache)
	require.True(t, changed)
	assert.Contains(t, string(repaired), `"tools":[ {"type": "function", "name": "bash"} ]`)
	assert.Contains(t, string(repaired), `"system":"keep  spacing"`)
	assert.Contains(t, string(repaired), `"instructions":"  do not touch  "`)
	assert.Contains(t, string(repaired), `{"role": "user", "content": "hi"}`)
}

func TestResponsesCompressedResponseBypass(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write([]byte("not-really-gzip-but-opaque"))
	}))
	t.Cleanup(upstream.Close)

	ep := wrapForTest(t, WrapOptions{ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL + "/v1"})
	client := &http.Client{Timeout: testHTTPClient().Timeout, Transport: &http.Transport{DisableCompression: true}}
	resp, err := client.Post(strings.TrimRight(ep.BaseURL, "/")+"/responses", "application/json", strings.NewReader(`{"model":"m","input":[]}`))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, "not-really-gzip-but-opaque", string(body))
	assert.Equal(t, "gzip", resp.Header.Get("Content-Encoding"))
}

var _ = bytes.Compare
