package thinkingproxy_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa-harness-copilot/internal/thinkingproxy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type anthropicRecorder struct {
	mu      sync.Mutex
	bodies  [][]byte
	headers []http.Header
	paths   []string
}

func (r *anthropicRecorder) add(req *http.Request, body []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bodies = append(r.bodies, append([]byte(nil), body...))
	r.headers = append(r.headers, req.Header.Clone())
	r.paths = append(r.paths, req.URL.Path)
}

func (r *anthropicRecorder) snapshot() ([][]byte, []http.Header, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]byte(nil), r.bodies...), append([]http.Header(nil), r.headers...), append([]string(nil), r.paths...)
}

type anthropicMessageEnvelope struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

func decodeAnthropicMessages(t *testing.T, body []byte) []anthropicMessageEnvelope {
	t.Helper()
	var req struct {
		Messages []anthropicMessageEnvelope `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(body, &req), string(body))
	return req.Messages
}

func decodeAnthropicBlocks(t *testing.T, raw json.RawMessage) []map[string]json.RawMessage {
	t.Helper()
	var blocks []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &blocks), string(raw))
	return blocks
}

func anthropicBlocksContainType(blocks []map[string]json.RawMessage, want string) bool {
	for _, block := range blocks {
		if jsonStringValue(block["type"]) == want {
			return true
		}
	}
	return false
}

func validateAnthropicThinkingPassback(body []byte) error {
	var req struct {
		Messages []anthropicMessageEnvelope `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return fmt.Errorf("decode anthropic request: %w", err)
	}
	for i, msg := range req.Messages {
		if msg.Role != "assistant" {
			continue
		}
		var blocks []map[string]json.RawMessage
		if err := json.Unmarshal(msg.Content, &blocks); err != nil {
			return fmt.Errorf("assistant message %d is not a block array", i)
		}
		if !anthropicBlocksContainType(blocks, "tool_use") {
			continue
		}
		if len(blocks) == 0 {
			return fmt.Errorf("empty assistant message %d", i)
		}
		switch jsonStringValue(blocks[0]["type"]) {
		case "thinking":
			if jsonStringValue(blocks[0]["signature"]) == "" {
				return fmt.Errorf("The 'content[].thinking' in the thinking mode must be passed back to the API")
			}
		case "redacted_thinking":
			if jsonStringValue(blocks[0]["data"]) == "" {
				return fmt.Errorf("redacted_thinking block is missing data")
			}
		default:
			return fmt.Errorf("The 'content[].thinking' in the thinking mode must be passed back to the API")
		}
	}
	return nil
}

func validateAnthropicAlternationAndToolResultOrder(body []byte) error {
	var req struct {
		Messages []anthropicMessageEnvelope `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return fmt.Errorf("decode anthropic request: %w", err)
	}
	prevRole := ""
	for i, msg := range req.Messages {
		if msg.Role == prevRole {
			return fmt.Errorf("messages[%d] repeats role %q", i, msg.Role)
		}
		prevRole = msg.Role
		if msg.Role != "user" || strings.HasPrefix(strings.TrimSpace(string(msg.Content)), "\"") {
			continue
		}
		var blocks []map[string]json.RawMessage
		if err := json.Unmarshal(msg.Content, &blocks); err != nil {
			continue
		}
		seenNonToolResult := false
		for _, block := range blocks {
			if jsonStringValue(block["type"]) == "tool_result" {
				if seenNonToolResult {
					return fmt.Errorf("messages[%d] has tool_result after non-tool_result", i)
				}
			} else {
				seenNonToolResult = true
			}
		}
	}
	return nil
}

func writeAnthropicSSE(t *testing.T, w http.ResponseWriter, events ...map[string]any) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher, ok := w.(http.Flusher)
	require.True(t, ok)
	for _, event := range events {
		_, err := io.WriteString(w, sseDataLine(t, event))
		require.NoError(t, err)
		flusher.Flush()
	}
}

func thinkingSSEEvents(thinking, signature, toolID string, complete bool) []map[string]any {
	events := []map[string]any{
		{"type": "message_start", "message": map[string]any{"model": "claude-thinking"}},
		{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "thinking", "thinking": ""}},
		{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "thinking_delta", "thinking": thinking}},
	}
	if signature != "" {
		events = append(events, map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "signature_delta", "signature": signature},
		})
	}
	if complete {
		events = append(events, map[string]any{"type": "content_block_stop", "index": 0})
	}
	events = append(events, map[string]any{
		"type": "content_block_start", "index": 1,
		"content_block": map[string]any{"type": "tool_use", "id": toolID, "name": "bash", "input": map[string]any{}},
	})
	if complete {
		events = append(events,
			map[string]any{"type": "content_block_stop", "index": 1},
			map[string]any{"type": "message_stop"},
		)
	}
	return events
}

func anthropicMessagesRequest(model, messages string) []byte {
	return []byte(`{"model":"` + model + `","thinking":{"type":"enabled","budget_tokens":1024},"max_tokens":64,"messages":` + messages + `}`)
}

func TestAnthropicTriggerAStrictMockRestoresStreamingThinking(t *testing.T) {
	t.Parallel()

	rec := &anthropicRecorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		rec.add(r, body)
		if !strings.Contains(string(body), `"toolu_1"`) {
			writeAnthropicSSE(t, w, thinkingSSEEvents("I should run ls", "sig_stream_1", "toolu_1", true)...)
			return
		}
		if err := validateAnthropicThinkingPassback(body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"done"}]}`)
	}))
	defer upstream.Close()

	wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "anthropic", BaseURL: upstream.URL + "/v1", SessionID: "anthropic-trigger-a",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, wrapped.Close()) }()

	resp, _ := postBody(t, wrapped.BaseURL+"/messages", []byte(`{"model":"claude-thinking","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"run ls"}]}`), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	turn2 := anthropicMessagesRequest("claude-thinking", `[{"role":"user","content":"run ls"},{"role":"assistant","content":[{"type":"text","text":""},{"type":"tool_use","id":"toolu_1","name":"bash","input":{"command":"ls"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"file1\n"}]}]`)
	resp2, body2 := postBody(t, wrapped.BaseURL+"/messages", turn2, nil)
	require.Equal(t, http.StatusOK, resp2.StatusCode, string(body2))

	bodies, _, _ := rec.snapshot()
	require.Len(t, bodies, 2)
	messages := decodeAnthropicMessages(t, bodies[1])
	require.Len(t, messages, 3)
	assert.Equal(t, "assistant", messages[1].Role)
	blocks := decodeAnthropicBlocks(t, messages[1].Content)
	require.GreaterOrEqual(t, len(blocks), 2)
	assert.Equal(t, "thinking", jsonStringValue(blocks[0]["type"]))
	assert.Equal(t, "I should run ls", jsonStringValue(blocks[0]["thinking"]))
	assert.Equal(t, "sig_stream_1", jsonStringValue(blocks[0]["signature"]))
}

func TestAnthropicTriggerARedactedThinkingAndCountTokens(t *testing.T) {
	t.Parallel()

	rec := &anthropicRecorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		rec.add(r, body)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/messages/count_tokens" {
			if err := validateAnthropicThinkingPassback(body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, `{"input_tokens":42}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-redacted","content":[{"type":"redacted_thinking","data":"opaque-data"},{"type":"tool_use","id":"toolu_redacted","name":"bash","input":{}}]}`)
	}))
	defer upstream.Close()

	wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "anthropic", BaseURL: upstream.URL + "/v1", SessionID: "anthropic-redacted",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, wrapped.Close()) }()

	resp, _ := postBody(t, wrapped.BaseURL+"/messages", []byte(`{"model":"claude-redacted","max_tokens":64,"messages":[{"role":"user","content":"check"}]}`), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	turn2 := anthropicMessagesRequest("claude-redacted", `[{"role":"user","content":"check"},{"role":"assistant","content":[{"type":"text","text":""},{"type":"tool_use","id":"toolu_redacted","name":"bash","input":{}}]}]`)
	resp2, body2 := postBody(t, wrapped.BaseURL+"/messages/count_tokens", turn2, nil)
	require.Equal(t, http.StatusOK, resp2.StatusCode, string(body2))
	assert.Contains(t, string(body2), `"input_tokens":42`)

	bodies, _, paths := rec.snapshot()
	require.Len(t, bodies, 2)
	assert.Equal(t, "/v1/messages/count_tokens", paths[1])
	messages := decodeAnthropicMessages(t, bodies[1])
	blocks := decodeAnthropicBlocks(t, messages[1].Content)
	require.GreaterOrEqual(t, len(blocks), 2)
	assert.Equal(t, "redacted_thinking", jsonStringValue(blocks[0]["type"]))
	assert.Equal(t, "opaque-data", jsonStringValue(blocks[0]["data"]))
}

func TestAnthropicUnsignedOrAbortedStreamNeverFabricatesThinking(t *testing.T) {
	t.Parallel()

	for _, complete := range []bool{false, true} {
		name := "aborted"
		if complete {
			name = "completed-unsigned"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rec := &anthropicRecorder{}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := readBody(t, r)
				rec.add(r, body)
				if !strings.Contains(string(body), `"toolu_unsigned"`) {
					writeAnthropicSSE(t, w, thinkingSSEEvents("unsigned reasoning", "", "toolu_unsigned", complete)...)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"content":[]}`)
			}))
			defer upstream.Close()

			wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
				ProviderType: "anthropic", BaseURL: upstream.URL + "/v1", SessionID: "anthropic-unsigned-" + name,
			})
			require.NoError(t, err)
			defer func() { require.NoError(t, wrapped.Close()) }()

			resp, _ := postBody(t, wrapped.BaseURL+"/messages", []byte(`{"model":"claude-thinking","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"run"}]}`), nil)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			turn2 := anthropicMessagesRequest("claude-thinking", `[{"role":"user","content":"run"},{"role":"assistant","content":[{"type":"text","text":""},{"type":"tool_use","id":"toolu_unsigned","name":"bash","input":{}}]}]`)
			resp2, _ := postBody(t, wrapped.BaseURL+"/messages", turn2, nil)
			require.Equal(t, http.StatusOK, resp2.StatusCode)

			bodies, _, _ := rec.snapshot()
			require.Len(t, bodies, 2)
			messages := decodeAnthropicMessages(t, bodies[1])
			blocks := decodeAnthropicBlocks(t, messages[1].Content)
			assert.False(t, anthropicBlocksContainType(blocks, "thinking"))
			assert.False(t, anthropicBlocksContainType(blocks, "redacted_thinking"))
		})
	}
}

func TestAnthropicTriggerBSyntheticDrainCoalescing(t *testing.T) {
	t.Parallel()

	rec := &anthropicRecorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		rec.add(r, body)
		if err := validateAnthropicThinkingPassback(body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := validateAnthropicAlternationAndToolResultOrder(body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"ok"}]}`)
	}))
	defer upstream.Close()

	wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "anthropic", BaseURL: upstream.URL + "/v1", SessionID: "anthropic-trigger-b",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, wrapped.Close()) }()

	messages := `[{"role":"user","content":"start"},{"role":"assistant","content":[{"type":"thinking","thinking":"prev","signature":"sig_prev"},{"type":"tool_use","id":"toolu_keep","name":"bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_keep","content":"ok"}]},{"role":"assistant","content":[{"type":"text","text":""},{"type":"tool_use","id":"toolu_bg1","name":"read_bash","input":{}}]},{"role":"user","content":[{"type":"text","text":"sibling note"},{"type":"tool_result","tool_use_id":"toolu_bg1","content":"bg output\n"}]},{"role":"assistant","content":[{"type":"text","text":""},{"type":"tool_use","id":"toolu_bg2","name":"read_powershell","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_bg2","content":[{"type":"text","text":"second output"}]}]},{"role":"user","content":"next prompt"}]`
	reqBody := []byte(`{"model":"claude-thinking","max_tokens":64,"messages":` + messages + `}`)
	resp, body := postBody(t, wrapped.BaseURL+"/messages", reqBody, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	bodies, _, _ := rec.snapshot()
	require.Len(t, bodies, 1)
	assert.NotContains(t, string(bodies[0]), "toolu_bg1")
	assert.NotContains(t, string(bodies[0]), "toolu_bg2")
	assert.NotContains(t, string(bodies[0]), "read_bash")
	assert.NotContains(t, string(bodies[0]), "read_powershell")
	assert.Equal(t, 1, strings.Count(string(bodies[0]), `"signature":`))

	out := decodeAnthropicMessages(t, bodies[0])
	require.Len(t, out, 3)
	assert.Equal(t, "user", out[0].Role)
	assert.Equal(t, "assistant", out[1].Role)
	assert.Equal(t, "user", out[2].Role)
	blocks := decodeAnthropicBlocks(t, out[2].Content)
	require.Len(t, blocks, 5)
	assert.Equal(t, "tool_result", jsonStringValue(blocks[0]["type"]))
	assert.Equal(t, "sibling note", jsonStringValue(blocks[1]["text"]))
	assert.Equal(t, "bg output", jsonStringValue(blocks[2]["text"]))
	assert.Equal(t, "second output", jsonStringValue(blocks[3]["text"]))
	assert.Equal(t, "next prompt", jsonStringValue(blocks[4]["text"]))
}

func TestAnthropicNegativeCacheAndModelScoping(t *testing.T) {
	t.Parallel()

	rec := &anthropicRecorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		rec.add(r, body)
		w.Header().Set("Content-Type", "application/json")
		if !strings.Contains(string(body), `"toolu_neg"`) && !strings.Contains(string(body), `"toolu_other"`) {
			_, _ = io.WriteString(w, `{"model":"claude-thinking","content":[{"type":"tool_use","id":"toolu_neg","name":"bash","input":{}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"content":[]}`)
	}))
	defer upstream.Close()

	wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "anthropic", BaseURL: upstream.URL + "/v1", SessionID: "anthropic-negative",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, wrapped.Close()) }()

	resp, _ := postBody(t, wrapped.BaseURL+"/messages", []byte(`{"model":"claude-thinking","max_tokens":64,"messages":[{"role":"user","content":"probe"}]}`), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	neg := anthropicMessagesRequest("claude-thinking", `[{"role":"user","content":"probe"},{"role":"assistant","content":[{"type":"text","text":""},{"type":"tool_use","id":"toolu_neg","name":"bash","input":{}}]}]`)
	resp2, _ := postBody(t, wrapped.BaseURL+"/messages", neg, nil)
	require.Equal(t, http.StatusOK, resp2.StatusCode)
	other := anthropicMessagesRequest("claude-other", `[{"role":"user","content":"probe"},{"role":"assistant","content":[{"type":"text","text":""},{"type":"tool_use","id":"toolu_other","name":"bash","input":{}}]}]`)
	resp3, _ := postBody(t, wrapped.BaseURL+"/messages", other, nil)
	require.Equal(t, http.StatusOK, resp3.StatusCode)

	bodies, _, _ := rec.snapshot()
	require.Len(t, bodies, 3)
	for _, idx := range []int{1, 2} {
		messages := decodeAnthropicMessages(t, bodies[idx])
		blocks := decodeAnthropicBlocks(t, messages[1].Content)
		assert.False(t, anthropicBlocksContainType(blocks, "thinking"), "request %d unexpectedly injected thinking", idx)
	}
}

func TestAnthropicByteIdentityHeadersAndRepairedKVFields(t *testing.T) {
	t.Parallel()

	rec := &anthropicRecorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		rec.add(r, body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(body), `"seed"`) {
			_, _ = io.WriteString(w, `{"model":"claude-kv","content":[{"type":"thinking","thinking":"seed thought","signature":"sig_kv"},{"type":"tool_use","id":"toolu_kv","name":"bash","input":{}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"content":[]}`)
	}))
	defer upstream.Close()

	wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "anthropic", BaseURL: upstream.URL + "/v1", SessionID: "anthropic-kv",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, wrapped.Close()) }()

	untouched := []byte("{\n  \"zeta\": 1,\n  \"model\": \"claude-kv\",\n  \"system\": { \"type\": \"text\", \"text\": \"keep   spaces\" },\n  \"tools\": [ {\"name\":\"b\",\"description\":\"x\"} , {\"name\":\"a\"} ],\n  \"messages\": [ {\"role\":\"user\",\"content\":\"hi   there\"} ]\n}")
	resp, _ := postBody(t, wrapped.BaseURL+"/messages", untouched, map[string]string{
		"Authorization": "Bearer auth-secret", "x-api-key": "sk-ant", "anthropic-version": "2023-06-01", "Accept-Encoding": "gzip, br",
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)

	seed := []byte(`{"model":"claude-kv","max_tokens":64,"messages":[{"role":"user","content":"seed"}]}`)
	respSeed, _ := postBody(t, wrapped.BaseURL+"/messages", seed, nil)
	require.Equal(t, http.StatusOK, respSeed.StatusCode)

	systemRaw := json.RawMessage(`{ "type": "text", "text": "keep   spaces" }`)
	toolsRaw := json.RawMessage(`[ {"name":"b","description":"x"} , {"name":"a"} ]`)
	userRaw := json.RawMessage(`{"role":"user","content":"hi   there"}`)
	repairedBody := []byte(`{"zeta":1,"system":` + string(systemRaw) + `,"model":"claude-kv","tools":` + string(toolsRaw) + `,"messages":[` + string(userRaw) + `,{"role":"assistant","content":[{"type":"text","text":""},{"type":"tool_use","id":"toolu_kv","name":"bash","input":{}}]}]}`)
	resp2, _ := postBody(t, wrapped.BaseURL+"/messages", repairedBody, nil)
	require.Equal(t, http.StatusOK, resp2.StatusCode)

	bodies, headers, _ := rec.snapshot()
	require.Len(t, bodies, 3)
	assert.Equal(t, untouched, bodies[0])
	assert.Equal(t, "identity", headers[0].Get("Accept-Encoding"))
	assert.Equal(t, "Bearer auth-secret", headers[0].Get("Authorization"))
	assert.Equal(t, "sk-ant", headers[0].Get("x-api-key"))
	assert.Equal(t, "2023-06-01", headers[0].Get("anthropic-version"))

	forwarded := decodeObject(t, bodies[2])
	assert.Equal(t, string(systemRaw), string(forwarded["system"]))
	assert.Equal(t, string(toolsRaw), string(forwarded["tools"]))
	rawMessages := decodeArray(t, forwarded["messages"])
	require.Len(t, rawMessages, 2)
	assert.Equal(t, string(userRaw), string(rawMessages[0]))
	messages := decodeAnthropicMessages(t, bodies[2])
	blocks := decodeAnthropicBlocks(t, messages[1].Content)
	assert.Equal(t, "thinking", jsonStringValue(blocks[0]["type"]))
	assert.Equal(t, "sig_kv", jsonStringValue(blocks[0]["signature"]))
}
