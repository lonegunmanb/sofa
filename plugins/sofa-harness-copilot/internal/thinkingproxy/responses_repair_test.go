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
	"time"

	"github.com/lonegunmanb/sofa-harness-copilot/internal/thinkingproxy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type requestRecorder struct {
	mu     sync.Mutex
	bodies [][]byte
	errs   []string
}

func (r *requestRecorder) addBody(body []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bodies = append(r.bodies, append([]byte(nil), body...))
}

func (r *requestRecorder) addErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs = append(r.errs, err.Error())
}

func (r *requestRecorder) snapshot() ([][]byte, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	bodies := make([][]byte, len(r.bodies))
	copy(bodies, r.bodies)
	errs := append([]string(nil), r.errs...)
	return bodies, errs
}

func validateDeepSeekResponses(body []byte) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return fmt.Errorf("invalid json: %w", err)
	}
	var input []json.RawMessage
	if err := json.Unmarshal(top["input"], &input); err != nil {
		return fmt.Errorf("invalid input: %w", err)
	}
	seenIDs := make(map[string]struct{})
	hasReasoning := false
	hasReasoningText := false
	for _, rawItem := range input {
		var item map[string]json.RawMessage
		if err := json.Unmarshal(rawItem, &item); err != nil {
			return fmt.Errorf("invalid input item: %w", err)
		}
		typ := jsonStringValue(item["type"])
		role := jsonStringValue(item["role"])
		switch {
		case typ == "reasoning":
			id := jsonStringValue(item["id"])
			if id != "" {
				if _, dup := seenIDs[id]; dup {
					return fmt.Errorf("duplicate reasoning id %q", id)
				}
				seenIDs[id] = struct{}{}
			}
			hasReasoning = true
			hasReasoningText = reasoningItemHasText(item)
		case typ == "function_call" || strings.HasSuffix(typ, "_call"):
			if !hasReasoning || !hasReasoningText {
				return fmt.Errorf("The 'reasoning_text' in the thinking mode must be passed back to the API (missing for %q)", jsonStringValue(item["call_id"]))
			}
		case typ == "message" || typ == "":
			if role == "assistant" {
				continue
			}
			hasReasoning = false
			hasReasoningText = false
		default:
			hasReasoning = false
			hasReasoningText = false
		}
	}
	return nil
}

func reasoningItemHasText(item map[string]json.RawMessage) bool {
	var parts []map[string]json.RawMessage
	if err := json.Unmarshal(item["content"], &parts); err != nil {
		return false
	}
	for _, part := range parts {
		if jsonStringValue(part["type"]) == "reasoning_text" && strings.TrimSpace(jsonStringValue(part["text"])) != "" {
			return true
		}
	}
	return false
}

func deepSeekReasoningItem(id, text, encrypted string) map[string]any {
	return map[string]any{
		"type":              "reasoning",
		"id":                id,
		"summary":           []any{},
		"content":           []any{map[string]any{"type": "reasoning_text", "text": text}},
		"encrypted_content": encrypted,
	}
}

func writeDeepSeekToolTurnSSE(t *testing.T, w http.ResponseWriter, reasoningID, reasoningText string, calls []map[string]any) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher, ok := w.(http.Flusher)
	require.True(t, ok)
	reasoning := deepSeekReasoningItem(reasoningID, reasoningText, "enc_"+reasoningID)
	output := []any{reasoning}
	for _, call := range calls {
		output = append(output, call)
	}
	events := []map[string]any{
		{"type": "response.output_item.done", "output_index": 0, "item": reasoning},
		{"type": "response.completed", "response": map[string]any{"id": "resp_1", "model": "deepseek-reasoner", "output": output}},
	}
	for i, call := range calls {
		events = append(events, map[string]any{"type": "response.output_item.done", "output_index": i + 1, "item": call})
	}
	for _, ev := range events {
		_, err := io.WriteString(w, sseDataLine(t, ev))
		require.NoError(t, err)
		flusher.Flush()
	}
	_, err := io.WriteString(w, "data: [DONE]\n\n")
	require.NoError(t, err)
	flusher.Flush()
}

func TestResponsesTriggerAStrictDeepSeekRepair(t *testing.T) {
	t.Parallel()

	rec := &requestRecorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		rec.addBody(body)
		if err := validateDeepSeekResponses(body); err != nil {
			rec.addErr(err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if strings.Contains(string(body), `"call_2"`) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`)
			return
		}
		writeDeepSeekToolTurnSSE(t, w, "rs_1", "I should run ls", []map[string]any{
			{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "bash", "arguments": `{"command":"ls"}`},
		})
	}))
	defer upstream.Close()

	wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "openai",
		WireAPI:      "responses",
		BaseURL:      upstream.URL + "/v1",
		SessionID:    "sess-trigger-a",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, wrapped.Close()) }()

	turn1 := []byte(`{"model":"deepseek-reasoner","stream":true,"input":[{"role":"user","content":"run ls"}]}`)
	resp, firstBody := postBody(t, wrapped.BaseURL+"/responses", turn1, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(firstBody), "response.completed")

	turn2 := []byte(`{"model":"deepseek-reasoner","stream":true,"input":[{"role":"user","content":"run ls"},{"type":"message","role":"assistant","content":[]},{"type":"function_call","call_id":"call_1","name":"bash","arguments":"{\"command\":\"ls\"}"},{"type":"function_call_output","call_id":"call_1","output":"file1\n"}]}`)
	resp, secondBody := postBody(t, wrapped.BaseURL+"/responses", turn2, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(secondBody))

	bodies, errs := rec.snapshot()
	assert.Empty(t, errs)
	require.Len(t, bodies, 2)
	repaired := bodies[1]
	assert.Contains(t, string(repaired), `"id":"rs_1"`)
	assert.Contains(t, string(repaired), `"text":"I should run ls"`)
	assert.Contains(t, string(repaired), `"encrypted_content":"enc_rs_1"`)
	assert.Equal(t, 1, strings.Count(string(repaired), `"id":"rs_1"`), "reasoning item must not be duplicated")

	input := decodeArray(t, decodeObject(t, repaired)["input"])
	require.Len(t, input, 5)
	assert.Equal(t, "reasoning", jsonStringValue(decodeObject(t, input[1])["type"]))
	assert.Equal(t, "function_call", jsonStringValue(decodeObject(t, input[3])["type"]))
}

func TestResponsesTriggerAParallelAndBuiltinCalls(t *testing.T) {
	t.Parallel()
	rec := &requestRecorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		rec.addBody(body)
		if err := validateDeepSeekResponses(body); err != nil {
			rec.addErr(err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if strings.Contains(string(body), `"call_c"`) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"output":[]}`)
			return
		}
		writeDeepSeekToolTurnSSE(t, w, "rs_par", "parallel reasoning", []map[string]any{
			{"type": "function_call", "id": "fc_a", "call_id": "call_a", "name": "bash", "arguments": `{}`},
			{"type": "function_call", "id": "fc_b", "call_id": "call_b", "name": "read", "arguments": `{}`},
		})
	}))
	defer upstream.Close()

	wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "openai",
		WireAPI:      "responses",
		BaseURL:      upstream.URL + "/v1",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, wrapped.Close()) }()

	_, _ = postBody(t, wrapped.BaseURL+"/responses", []byte(`{"model":"deepseek-reasoner","input":[{"role":"user","content":"go"}]}`), nil)
	replay := []byte(`{"model":"deepseek-reasoner","input":[{"role":"user","content":"go"},{"type":"function_call","call_id":"call_a","name":"bash","arguments":"{}"},{"type":"function_call","call_id":"call_b","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"call_a","output":"a"},{"type":"function_call_output","call_id":"call_b","output":"b"},{"role":"user","content":"next"},{"type":"reasoning","id":"rs_keep","content":[{"type":"reasoning_text","text":"keep"}],"summary":[]},{"type":"web_search_call","id":"ws_1"},{"type":"function_call","call_id":"call_c","name":"bash","arguments":"{}"}]}`)
	resp, body := postBody(t, wrapped.BaseURL+"/responses", replay, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	bodies, errs := rec.snapshot()
	assert.Empty(t, errs)
	require.Len(t, bodies, 2)
	captured := bodies[1]
	assert.Equal(t, 1, strings.Count(string(captured), `"id":"rs_par"`))
	input := decodeArray(t, decodeObject(t, captured)["input"])
	firstCallIdx := -1
	for i, item := range input {
		if jsonStringValue(decodeObject(t, item)["call_id"]) == "call_a" {
			firstCallIdx = i
			break
		}
	}
	require.Greater(t, firstCallIdx, 0)
	assert.Equal(t, "reasoning", jsonStringValue(decodeObject(t, input[firstCallIdx-1])["type"]))
}

func TestResponsesTriggerBSyntheticDrainStrictDeepSeek(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		calls    []map[string]any
		outputs  []map[string]any
		wantText string
	}{
		{
			name:     "single read_bash string output",
			calls:    []map[string]any{{"type": "function_call", "call_id": "call_bg", "name": "read_bash", "arguments": `{}`}},
			outputs:  []map[string]any{{"type": "function_call_output", "call_id": "call_bg", "output": "bg output\n"}},
			wantText: "bg output",
		},
		{
			name:     "parallel drains array output",
			calls:    []map[string]any{{"type": "function_call", "call_id": "call_bg1", "name": "read_bash", "arguments": `{}`}, {"type": "function_call", "call_id": "call_bg2", "name": "read_powershell", "arguments": `{}`}},
			outputs:  []map[string]any{{"type": "function_call_output", "call_id": "call_bg1", "output": []map[string]any{{"type": "input_text", "text": "line1"}}}, {"type": "function_call_output", "call_id": "call_bg2", "output": "line2"}},
			wantText: "line1\nline2",
		},
		{
			name:     "empty stdout uses placeholder",
			calls:    []map[string]any{{"type": "function_call", "call_id": "call_empty", "name": "read_agent", "arguments": `{}`}},
			outputs:  []map[string]any{{"type": "function_call_output", "call_id": "call_empty", "output": ""}},
			wantText: "(empty)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := &requestRecorder{}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := readBody(t, r)
				rec.addBody(body)
				if err := validateDeepSeekResponses(body); err != nil {
					rec.addErr(err)
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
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

			input := []any{
				map[string]any{"role": "user", "content": "start background"},
				map[string]any{"type": "message", "role": "assistant", "content": "launched"},
				map[string]any{"type": "message", "role": "assistant", "content": ""},
			}
			for _, c := range tc.calls {
				input = append(input, c)
			}
			for _, o := range tc.outputs {
				input = append(input, o)
			}
			reqBody, err := json.Marshal(map[string]any{"model": "deepseek-reasoner", "input": input})
			require.NoError(t, err)
			resp, body := postBody(t, wrapped.BaseURL+"/responses", reqBody, nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

			bodies, errs := rec.snapshot()
			assert.Empty(t, errs)
			require.Len(t, bodies, 1)
			assert.NotContains(t, string(bodies[0]), `"name":"read_bash"`)
			assert.NotContains(t, string(bodies[0]), `"name":"read_powershell"`)
			assert.NotContains(t, string(bodies[0]), `"name":"read_agent"`)
			assert.Contains(t, string(bodies[0]), `"type":"input_text"`)
			capturedInput := decodeArray(t, decodeObject(t, bodies[0])["input"])
			foldedText := ""
			for _, item := range capturedInput {
				obj := decodeObject(t, item)
				content, ok := obj["content"]
				if !ok {
					continue
				}
				var parts []map[string]json.RawMessage
				if json.Unmarshal(content, &parts) != nil {
					continue
				}
				for _, part := range parts {
					if jsonStringValue(part["type"]) == "input_text" {
						foldedText = jsonStringValue(part["text"])
					}
				}
			}
			assert.Equal(t, tc.wantText, foldedText)
		})
	}
}

func TestResponsesStreamingPassThroughAndLargeLineBackfill(t *testing.T) {
	t.Parallel()

	largeReasoning := strings.Repeat("r", 70*1024)
	releaseSecond := make(chan struct{})
	rec := &requestRecorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		rec.addBody(body)
		if err := validateDeepSeekResponses(body); err != nil {
			rec.addErr(err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(rec.snapshotBodies()) > 1 {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"output":[]}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		_, _ = io.WriteString(w, sseDataLine(t, map[string]any{
			"type":         "response.reasoning_text.delta",
			"item_id":      "rs_large",
			"output_index": 0,
			"delta":        largeReasoning,
		}))
		flusher.Flush()
		<-releaseSecond
		_, _ = io.WriteString(w, sseDataLine(t, map[string]any{
			"type":         "response.output_item.done",
			"output_index": 0,
			"item":         map[string]any{"type": "reasoning", "id": "rs_large", "summary": []any{}, "content": []any{}},
		}))
		_, _ = io.WriteString(w, sseDataLine(t, map[string]any{
			"type":         "response.output_item.done",
			"output_index": 1,
			"item":         map[string]any{"type": "function_call", "id": "fc_large", "call_id": "call_large", "name": "bash", "arguments": `{}`},
		}))
		_, _ = io.WriteString(w, sseDataLine(t, map[string]any{
			"type":     "response.completed",
			"response": map[string]any{"id": "resp_large", "model": "deepseek-reasoner", "output": []any{}},
		}))
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "openai",
		WireAPI:      "responses",
		BaseURL:      upstream.URL + "/v1",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, wrapped.Close()) }()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, wrapped.BaseURL+"/responses", strings.NewReader(`{"model":"deepseek-reasoner","stream":true,"input":[{"role":"user","content":"go"}]}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	firstChunk := make(chan string, 1)
	go func() {
		buf := make([]byte, 4096)
		n, readErr := resp.Body.Read(buf)
		if readErr == nil {
			firstChunk <- string(buf[:n])
		}
	}()
	select {
	case chunk := <-firstChunk:
		assert.Contains(t, chunk, `"delta":"rrrr`)
	case <-time.After(3 * time.Second):
		t.Fatal("SSE chunk was buffered instead of streamed")
	}
	close(releaseSecond)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	replay := []byte(`{"model":"deepseek-reasoner","stream":true,"input":[{"role":"user","content":"go"},{"type":"function_call","call_id":"call_large","name":"bash","arguments":"{}"},{"type":"function_call_output","call_id":"call_large","output":"ok"}]}`)
	resp2, body2 := postBody(t, wrapped.BaseURL+"/responses", replay, nil)
	require.Equal(t, http.StatusOK, resp2.StatusCode, string(body2))

	bodies, errs := rec.snapshot()
	assert.Empty(t, errs)
	require.Len(t, bodies, 2)
	assert.Contains(t, string(bodies[1]), `"id":"rs_large"`)
	assert.Contains(t, string(bodies[1]), largeReasoning)
}

func (r *requestRecorder) snapshotBodies() [][]byte {
	bodies, _ := r.snapshot()
	return bodies
}

func TestResponsesRule3FallbackAndZDRGuards(t *testing.T) {
	t.Parallel()

	t.Run("clones plain reasoning_text and strips id encrypted_content status", func(t *testing.T) {
		t.Parallel()
		rec := &requestRecorder{}
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body := readBody(t, r)
			rec.addBody(body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"output":[]}`)
		}))
		defer upstream.Close()
		wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
			ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL + "/v1",
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, wrapped.Close()) }()

		reqBody := []byte(`{"model":"deepseek-reasoner","input":[{"role":"user","content":"a"},{"type":"reasoning","id":"rs_plain","summary":[{"type":"summary_text","text":"sum"}],"content":[{"type":"reasoning_text","text":"plain thinking"}],"encrypted_content":"enc","status":"completed"},{"type":"function_call","call_id":"call_one","name":"bash","arguments":"{}"},{"type":"function_call_output","call_id":"call_one","output":"ok"},{"role":"user","content":"b"},{"type":"function_call","call_id":"call_two","name":"bash","arguments":"{}"}]}`)
		resp, body := postBody(t, wrapped.BaseURL+"/responses", reqBody, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

		bodies, _ := rec.snapshot()
		require.Len(t, bodies, 1)
		input := decodeArray(t, decodeObject(t, bodies[0])["input"])
		var cloned map[string]json.RawMessage
		for _, item := range input {
			obj := decodeObject(t, item)
			if jsonStringValue(obj["type"]) == "reasoning" && jsonStringValue(obj["id"]) == "" {
				cloned = obj
				break
			}
		}
		require.NotNil(t, cloned, "expected Rule 3 cloned reasoning item")
		assert.Equal(t, "plain thinking", reasoningTextOf(t, cloned))
		assert.NotContains(t, cloned, "id")
		assert.NotContains(t, cloned, "encrypted_content")
		assert.NotContains(t, cloned, "status")
		assert.Contains(t, string(cloned["summary"]), "sum")
	})

	t.Run("never clones OpenAI ZDR encrypted-only reasoning", func(t *testing.T) {
		t.Parallel()
		rec := &requestRecorder{}
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec.addBody(readBody(t, r))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"output":[]}`)
		}))
		defer upstream.Close()
		wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
			ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL,
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, wrapped.Close()) }()

		reqBody := []byte(`{"model":"o3","reasoning":{"effort":"high"},"input":[{"role":"user","content":"a"},{"type":"reasoning","id":"rs_zdr","summary":[{"type":"summary_text","text":"sum"}],"encrypted_content":"enc_only"},{"type":"function_call","call_id":"call_one","name":"bash","arguments":"{}"},{"type":"function_call_output","call_id":"call_one","output":"ok"},{"role":"user","content":"b"},{"type":"function_call","call_id":"call_two","name":"bash","arguments":"{}"}]}`)
		resp, body := postBody(t, wrapped.BaseURL+"/responses", reqBody, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

		bodies, _ := rec.snapshot()
		require.Len(t, bodies, 1)
		assert.Equal(t, reqBody, bodies[0], "ZDR item must not be cloned; request must stay byte-identical")
	})

	t.Run("negative cache protects non-reasoning subagent calls", func(t *testing.T) {
		t.Parallel()
		rec := &requestRecorder{}
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body := readBody(t, r)
			rec.addBody(body)
			w.Header().Set("Content-Type", "application/json")
			if len(rec.snapshotBodies()) == 1 {
				_, _ = io.WriteString(w, `{"model":"deepseek-reasoner","output":[{"type":"function_call","id":"fc_neg","call_id":"call_neg","name":"bash","arguments":"{}"}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"output":[]}`)
		}))
		defer upstream.Close()
		wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
			ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL,
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, wrapped.Close()) }()

		_, _ = postBody(t, wrapped.BaseURL+"/responses", []byte(`{"model":"deepseek-reasoner","input":[{"role":"user","content":"a"}]}`), nil)
		replay := []byte(`{"model":"deepseek-reasoner","input":[{"role":"user","content":"a"},{"type":"reasoning","id":"rs_other","summary":[],"content":[{"type":"reasoning_text","text":"other"}]},{"type":"function_call","call_id":"call_other","name":"bash","arguments":"{}"},{"type":"function_call_output","call_id":"call_other","output":"ok"},{"role":"user","content":"b"},{"type":"function_call","call_id":"call_neg","name":"bash","arguments":"{}"},{"type":"function_call_output","call_id":"call_neg","output":"ok"}]}`)
		resp, body := postBody(t, wrapped.BaseURL+"/responses", replay, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

		bodies, _ := rec.snapshot()
		require.Len(t, bodies, 2)
		assert.Equal(t, replay, bodies[1], "negatively cached call_id must never be repaired")
	})

	t.Run("effort none and unobserved models are untouched", func(t *testing.T) {
		t.Parallel()
		rec := &requestRecorder{}
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec.addBody(readBody(t, r))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"output":[]}`)
		}))
		defer upstream.Close()
		wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
			ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL,
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, wrapped.Close()) }()

		effortNone := []byte(`{"model":"deepseek-reasoner","reasoning":{"effort":"none"},"input":[{"role":"user","content":"a"},{"type":"reasoning","id":"rs_1","summary":[],"content":[{"type":"reasoning_text","text":"x"}]},{"type":"function_call","call_id":"c1","name":"bash","arguments":"{}"},{"role":"user","content":"b"},{"type":"function_call","call_id":"c2","name":"bash","arguments":"{}"}]}`)
		resp, body := postBody(t, wrapped.BaseURL+"/responses", effortNone, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

		noThinking := []byte(`{"model":"gpt-4.1-mini","input":[{"role":"user","content":"a"},{"type":"function_call","call_id":"c1","name":"bash","arguments":"{}"}]}`)
		resp, body = postBody(t, wrapped.BaseURL+"/responses", noThinking, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

		bodies, _ := rec.snapshot()
		require.Len(t, bodies, 2)
		assert.Equal(t, effortNone, bodies[0])
		assert.Equal(t, noThinking, bodies[1])
	})
}

func reasoningTextOf(t *testing.T, item map[string]json.RawMessage) string {
	t.Helper()
	var parts []map[string]json.RawMessage
	if err := json.Unmarshal(item["content"], &parts); err != nil {
		return ""
	}
	for _, part := range parts {
		if jsonStringValue(part["type"]) == "reasoning_text" {
			return jsonStringValue(part["text"])
		}
	}
	return ""
}

func TestResponsesKVPromptCachePreservationOnRepair(t *testing.T) {
	t.Parallel()
	rec := &requestRecorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		rec.addBody(body)
		if len(rec.snapshotBodies()) == 1 {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"model":"deepseek-reasoner","output":[{"type":"reasoning","id":"rs_kv","summary":[],"content":[{"type":"reasoning_text","text":"kv"}],"encrypted_content":"e"},{"type":"function_call","call_id":"call_kv","name":"bash","arguments":"{}"}]}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"output":[]}`)
	}))
	defer upstream.Close()

	wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL + "/v1",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, wrapped.Close()) }()

	_, _ = postBody(t, wrapped.BaseURL+"/responses", []byte(`{"model":"deepseek-reasoner","input":[{"role":"user","content":"prime"}]}`), nil)

	toolsRaw := `[ { "type" : "function", "name":"bash" } ]`
	systemRaw := `"you are <strict>"`
	instructionsRaw := `"keep <bytes>"`
	userItemRaw := `{ "role" : "user", "content": "hello" }`
	replay := []byte(`{"zeta":1,"model":"deepseek-reasoner","tools":` + toolsRaw + `,"system":` + systemRaw + `,"instructions":` + instructionsRaw + `,"input":[` + userItemRaw + `,{"type":"function_call","call_id":"call_kv","name":"bash","arguments":"{}"}],"extra":{"b":2,"a":1}}`)

	resp, body := postBody(t, wrapped.BaseURL+"/responses", replay, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	bodies, _ := rec.snapshot()
	require.Len(t, bodies, 2)
	captured := string(bodies[1])
	assert.Contains(t, captured, `"tools":`+toolsRaw)
	assert.Contains(t, captured, `"system":`+systemRaw)
	assert.Contains(t, captured, `"instructions":`+instructionsRaw)
	assert.Contains(t, captured, userItemRaw)
	assert.Contains(t, captured, `"extra":{"b":2,"a":1}`)
	assert.Less(t, strings.Index(captured, `"zeta"`), strings.Index(captured, `"model"`))
}

func TestResponsesUpstreamErrorNotCached(t *testing.T) {
	t.Parallel()
	rec := &requestRecorder{}
	var once sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.addBody(readBody(t, r))
		once.Do(func() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"output":[{"type":"function_call","call_id":"call_err","name":"bash"}]}`)
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"output":[]}`)
	}))
	defer upstream.Close()
	wrapped, err := thinkingproxy.WrapForSession(t.Context(), thinkingproxy.NewShim(), thinkingproxy.WrapOptions{
		ProviderType: "openai", WireAPI: "responses", BaseURL: upstream.URL,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, wrapped.Close()) }()

	_, _ = postBody(t, wrapped.BaseURL+"/responses", []byte(`{"model":"m","input":[{"role":"user","content":"a"}]}`), nil)
	replay := []byte(`{"model":"m","reasoning":{"effort":"high"},"input":[{"role":"user","content":"a"},{"type":"reasoning","id":"rs_x","summary":[],"content":[{"type":"reasoning_text","text":"r"}]},{"type":"function_call","call_id":"call_other","name":"bash"},{"type":"function_call_output","call_id":"call_other","output":"ok"},{"role":"user","content":"b"},{"type":"function_call","call_id":"call_err","name":"bash","arguments":"{}"}]}`)
	_, _ = postBody(t, wrapped.BaseURL+"/responses", replay, nil)

	bodies, _ := rec.snapshot()
	require.Len(t, bodies, 2)
	assert.NotEqual(t, replay, bodies[1], "non-2xx upstream response must not create a negative cache entry")
	assert.Contains(t, string(bodies[1]), `{"type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"r"}]}`)
}
