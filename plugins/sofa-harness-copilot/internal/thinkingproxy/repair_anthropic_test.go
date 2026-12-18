package thinkingproxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeAnthropicThinkingStream(w http.ResponseWriter, thinking, signature, toolID string) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	events := []string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"claude-sonnet\",\"content\":[]}}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":" + quoteJSONString(thinking) + "}}\n\n",
	}
	if signature != "" {
		events = append(events, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":"+quoteJSONString(signature)+"}}\n\n")
	}
	events = append(events,
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":"+quoteJSONString(toolID)+",\"name\":\"bash\",\"input\":{}}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	)
	for _, event := range events {
		_, _ = w.Write([]byte(event))
		flusher.Flush()
	}
}

func quoteJSONString(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func TestAnthropicTriggerALoopbackRepair(t *testing.T) {
	t.Parallel()
	errs := &handlerErrors{}
	var requestCount int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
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
			writeAnthropicThinkingStream(w, "I should run ls.", "sig-abc", "toolu_1")
			return
		}
		messages, _ := decodeRawArray(obj["messages"])
		found := false
		for _, raw := range messages {
			msg := parseAnthropicMessage(raw)
			if msg.role != "assistant" || !hasAnthropicToolUse(msg, "toolu_1") {
				continue
			}
			found = true
			if len(msg.blocks) == 0 || msg.blocks[0].kind != "thinking" {
				errs.addf("assistant tool_use message lacks leading thinking block: %s", raw)
				continue
			}
			if strings.TrimSpace(rawStringField(msg.blocks[0].obj, "thinking")) != "I should run ls." {
				errs.addf("restored thinking text mismatch: %s", raw)
			}
			if strings.TrimSpace(rawStringField(msg.blocks[0].obj, "signature")) != "sig-abc" {
				errs.addf("restored thinking signature mismatch: %s", raw)
			}
		}
		if !found {
			errs.addf("assistant tool_use message not found in forwarded request")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_2","type":"message","role":"assistant","model":"claude-sonnet","content":[{"type":"text","text":"done"}]}`))
	}))
	t.Cleanup(upstream.Close)

	ep := wrapForTest(t, WrapOptions{
		ProviderType: "anthropic",
		BaseURL:      upstream.URL + "/v1",
		SessionID:    "anthropic-a",
	})
	first := `{"model":"claude-sonnet","thinking":{"type":"enabled","budget_tokens":1024},"stream":true,"messages":[{"role":"user","content":"list files"}]}`
	resp := postJSON(t, strings.TrimRight(ep.BaseURL, "/")+"/messages", first)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	second := `{"model":"claude-sonnet","thinking":{"type":"enabled","budget_tokens":1024},"messages":[` +
		`{"role":"user","content":"list files"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"README.md"}]}]}`
	resp = postJSON(t, strings.TrimRight(ep.BaseURL, "/")+"/messages", second)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	errs.assertEmpty(t)
}

func hasAnthropicToolUse(msg anthropicMessage, toolID string) bool {
	for _, block := range msg.blocks {
		if block.kind == "tool_use" && block.id == toolID {
			return true
		}
	}
	return false
}

func TestAnthropicRedactedThinkingAndCountTokens(t *testing.T) {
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
		switch r.URL.Path {
		case "/v1/messages":
			requestCount++
			if requestCount == 1 {
				w.Header().Set("Content-Type", "text/event-stream")
				flusher, _ := w.(http.Flusher)
				events := []string{
					"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_r\",\"model\":\"claude-sonnet\"}}\n\n",
					"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"redacted_thinking\",\"data\":\"opaque-data\"}}\n\n",
					"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
					"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_2\",\"name\":\"bash\",\"input\":{}}}\n\n",
					"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
					"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
				}
				for _, event := range events {
					_, _ = w.Write([]byte(event))
					flusher.Flush()
				}
				return
			}
			assertAnthropicLeadingBlock(errs, obj, "toolu_2", "redacted_thinking", "opaque-data")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"msg_3","type":"message","content":[]}`))
		case "/v1/messages/count_tokens":
			assertAnthropicLeadingBlock(errs, obj, "toolu_2", "redacted_thinking", "opaque-data")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"message","input_tokens":12}`))
		default:
			errs.addf("unexpected path %q", r.URL.Path)
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)

	ep := wrapForTest(t, WrapOptions{ProviderType: "anthropic", BaseURL: upstream.URL + "/v1", SessionID: "anthropic-redacted"})
	first := `{"model":"claude-sonnet","thinking":{"type":"enabled"},"stream":true,"messages":[{"role":"user","content":"go"}]}`
	resp := postJSON(t, strings.TrimRight(ep.BaseURL, "/")+"/messages", first)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	second := `{"model":"claude-sonnet","thinking":{"type":"enabled"},"messages":[` +
		`{"role":"user","content":"go"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_2","name":"bash","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","content":"ok"}]}]}`
	resp = postJSON(t, strings.TrimRight(ep.BaseURL, "/")+"/messages", second)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	resp = postJSON(t, strings.TrimRight(ep.BaseURL, "/")+"/messages/count_tokens", second)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.JSONEq(t, `{"type":"message","input_tokens":12}`, string(body))
	errs.assertEmpty(t)
}

func assertAnthropicLeadingBlock(errs *handlerErrors, obj map[string]json.RawMessage, toolID, kind, data string) {
	messages, _ := decodeRawArray(obj["messages"])
	for _, raw := range messages {
		msg := parseAnthropicMessage(raw)
		if msg.role != "assistant" || !hasAnthropicToolUse(msg, toolID) {
			continue
		}
		if len(msg.blocks) == 0 || msg.blocks[0].kind != kind {
			errs.addf("assistant tool_use %q lacks leading %s block: %s", toolID, kind, raw)
			return
		}
		if kind == "redacted_thinking" && rawStringField(msg.blocks[0].obj, "data") != data {
			errs.addf("redacted_thinking data mismatch: %s", raw)
		}
		return
	}
	errs.addf("assistant message with tool_use %q not found", toolID)
}

func TestAnthropicUnsignedAndAbortedStreamsAreNotCached(t *testing.T) {
	t.Parallel()
	errs := &handlerErrors{}
	var requestCount int
	var sawThinking bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		obj, _, err := readJSONRequest(r)
		if err != nil {
			errs.addf("%v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		requestCount++
		if requestCount == 1 {
			// Completed stream, but the thinking block never received a signature.
			writeAnthropicThinkingStream(w, "draft thinking", "", "toolu_unsigned")
			return
		}
		if requestCount == 2 {
			// Aborted stream: signature arrives, but message_stop is never sent.
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			events := []string{
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n",
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"aborted\"}}\n\n",
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig-aborted\"}}\n\n",
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_aborted\",\"name\":\"bash\",\"input\":{}}}\n\n",
			}
			for _, event := range events {
				_, _ = w.Write([]byte(event))
				flusher.Flush()
			}
			return
		}
		messages, _ := decodeRawArray(obj["messages"])
		for _, raw := range messages {
			msg := parseAnthropicMessage(raw)
			if msg.role == "assistant" && anthropicMessageHasAnyThinking(msg) {
				sawThinking = true
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg","type":"message","content":[]}`))
	}))
	t.Cleanup(upstream.Close)

	ep := wrapForTest(t, WrapOptions{ProviderType: "anthropic", BaseURL: upstream.URL + "/v1"})
	baseThinkingReq := `{"model":"claude-sonnet","thinking":{"type":"enabled"},"stream":true,"messages":[{"role":"user","content":"go"}]}`
	resp := postJSON(t, strings.TrimRight(ep.BaseURL, "/")+"/messages", baseThinkingReq)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	unsignedReq := `{"model":"claude-sonnet","thinking":{"type":"enabled"},"messages":[` +
		`{"role":"user","content":"go"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_unsigned","name":"bash","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_unsigned","content":"ok"}]}]}`
	resp = postJSON(t, strings.TrimRight(ep.BaseURL, "/")+"/messages", unsignedReq)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	resp = postJSON(t, strings.TrimRight(ep.BaseURL, "/")+"/messages", baseThinkingReq)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	abortedReq := `{"model":"claude-sonnet","thinking":{"type":"enabled"},"messages":[` +
		`{"role":"user","content":"go"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_aborted","name":"bash","input":{}}]}]}`
	resp = postJSON(t, strings.TrimRight(ep.BaseURL, "/")+"/messages", abortedReq)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	errs.assertEmpty(t)
	assert.False(t, sawThinking, "unsigned or aborted streams must never be cached and replayed")
}

func TestAnthropicTriggerBLoopbackRepair(t *testing.T) {
	t.Parallel()
	errs := &handlerErrors{}
	var gotMessages []json.RawMessage
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		obj, _, err := readJSONRequest(r)
		if err != nil {
			errs.addf("%v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		gotMessages, _ = decodeRawArray(obj["messages"])
		validateAnthropicAlternation(errs, gotMessages)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_ok","type":"message","content":[]}`))
	}))
	t.Cleanup(upstream.Close)

	ep := wrapForTest(t, WrapOptions{ProviderType: "anthropic", BaseURL: upstream.URL + "/v1"})
	body := `{"model":"claude-sonnet","thinking":{"type":"enabled"},"messages":[` +
		`{"role":"user","content":"do work"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_real","name":"bash","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_real","content":"real output"}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_drain","name":"read_bash","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_drain","content":"bg output"},{"type":"text","text":"sibling"}]}]}`
	resp := postJSON(t, strings.TrimRight(ep.BaseURL, "/")+"/messages", body)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	errs.assertEmpty(t)

	require.Len(t, gotMessages, 3)
	assert.Equal(t, "user", parseAnthropicMessage(gotMessages[0]).role)
	assert.Equal(t, "assistant", parseAnthropicMessage(gotMessages[1]).role)
	last := parseAnthropicMessage(gotMessages[2])
	assert.Equal(t, "user", last.role)
	require.NotEmpty(t, last.blocks)
	assert.Equal(t, "tool_result", last.blocks[0].kind, "tool_result blocks must come first")
	joined := string(rawMessagesArray(last.blocks))
	assert.Contains(t, joined, "bg output")
	assert.Contains(t, joined, "sibling")
	assert.NotContains(t, joined, "toolu_drain")

	// Back-to-back drains with empty stdout.
	body2 := `{"model":"claude-sonnet","thinking":{"type":"enabled"},"messages":[` +
		`{"role":"user","content":"do more"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_r","name":"bash","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_r","content":[{"type":"text","text":"real"}]}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"d1","name":"read_bash","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"d1","content":""}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"d2","name":"read_powershell","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"d2","content":"ps done"}]}]}`
	resp = postJSON(t, strings.TrimRight(ep.BaseURL, "/")+"/messages", body2)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	errs.assertEmpty(t)

	require.Len(t, gotMessages, 3)
	last = parseAnthropicMessage(gotMessages[2])
	assert.Equal(t, "tool_result", last.blocks[0].kind)
	joined = string(rawMessagesArray(last.blocks))
	assert.Contains(t, joined, "(empty)")
	assert.Contains(t, joined, "ps done")

	// Drain immediately before a user next prompt must coalesce cleanly.
	body3 := `{"model":"claude-sonnet","thinking":{"type":"enabled"},"messages":[` +
		`{"role":"user","content":"do work"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_r3","name":"bash","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_r3","content":"real3"}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"d3","name":"read_agent","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"d3","content":"agent done"}]},` +
		`{"role":"user","content":"next prompt"}]}`
	resp = postJSON(t, strings.TrimRight(ep.BaseURL, "/")+"/messages", body3)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	errs.assertEmpty(t)

	require.Len(t, gotMessages, 3)
	assert.Equal(t, "user", parseAnthropicMessage(gotMessages[0]).role)
	assert.Equal(t, "assistant", parseAnthropicMessage(gotMessages[1]).role)
	last = parseAnthropicMessage(gotMessages[2])
	assert.Equal(t, "user", last.role)
	require.NotEmpty(t, last.blocks)
	assert.Equal(t, "tool_result", last.blocks[0].kind, "tool_result blocks must come first")
	joined = string(rawMessagesArray(last.blocks))
	assert.Contains(t, joined, "agent done")
	assert.Contains(t, joined, "next prompt")
	assert.NotContains(t, joined, "read_agent")
}

func rawMessagesArray(blocks []anthropicBlock) []byte {
	out := make([]json.RawMessage, 0, len(blocks))
	for _, block := range blocks {
		out = append(out, block.raw)
	}
	return marshalRawArray(out)
}

func validateAnthropicAlternation(errs *handlerErrors, messages []json.RawMessage) {
	expected := "user"
	for i, raw := range messages {
		msg := parseAnthropicMessage(raw)
		if msg.role != expected {
			errs.addf("message %d role=%q, want %q", i, msg.role, expected)
		}
		if expected == "user" {
			expected = "assistant"
		} else {
			expected = "user"
		}
		seenNonToolResult := false
		for _, block := range msg.blocks {
			if block.kind == "tool_result" {
				if seenNonToolResult {
					errs.addf("user message %d has tool_result after non-tool_result block", i)
				}
			} else {
				seenNonToolResult = true
			}
		}
	}
}

func TestAnthropicDisabledThinkingIsNoop(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"claude-sonnet","thinking":{"type":"disabled"},"messages":[` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"d1","name":"read_bash","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"d1","content":"out"}]}]}`)
	_, changed := repairAnthropicRequest(body, newSessionCache("", ""))
	assert.False(t, changed)

	noThinkingBody := []byte(`{"model":"claude-sonnet","messages":[` +
		`{"role":"user","content":"go"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_n","name":"bash","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_n","content":"ok"}]}]}`)
	_, changed = repairAnthropicRequest(noThinkingBody, newSessionCache("", ""))
	assert.False(t, changed, "absent thinking with no observed thinking must be a no-op")

	cache := newSessionCache("", "")
	cache.setModelObserved(protocolAnthropic, "claude-sonnet")
	cache.rememberTurn(protocolAnthropic, "claude-sonnet", []string{"toolu_neg"}, nil, true)
	negBody := []byte(`{"model":"claude-sonnet","thinking":{"type":"enabled"},"messages":[` +
		`{"role":"user","content":"go"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_neg","name":"bash","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_neg","content":"ok"}]}]}`)
	_, changed = repairAnthropicRequest(negBody, cache)
	assert.False(t, changed, "negatively cached tool_use must not receive fabricated thinking")

	subagentBody := []byte(`{"model":"claude-haiku","messages":[` +
		`{"role":"user","content":"go"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_sub","name":"bash","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_sub","content":"ok"}]}]}`)
	_, changed = repairAnthropicRequest(subagentBody, cache)
	assert.False(t, changed, "observed thinking on another model must not activate repair for a subagent model")
}
