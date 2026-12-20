package verify

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

type mockSSEEvent struct {
	Event string
	Data  string
	JSON  map[string]any
	Done  bool
}

func postMockRequest(t *testing.T, url string, body map[string]any) []mockSSEEvent {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST %s status = %d, body = %s", url, resp.StatusCode, raw)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return parseMockSSE(t, raw)
}

func parseMockSSE(t *testing.T, raw []byte) []mockSSEEvent {
	t.Helper()
	var events []mockSSEEvent
	var current mockSSEEvent
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	flush := func() {
		if current.Data == "" && current.Event == "" {
			return
		}
		if current.Data == "[DONE]" {
			current.Done = true
		} else {
			var obj map[string]any
			if err := json.Unmarshal([]byte(current.Data), &obj); err != nil {
				t.Fatalf("SSE data is not JSON: %q: %v", current.Data, err)
			}
			current.JSON = obj
		}
		events = append(events, current)
		current = mockSSEEvent{}
	}
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, "event: "):
			current.Event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			current.Data = strings.TrimPrefix(line, "data: ")
		default:
			t.Fatalf("unexpected SSE line: %q", line)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan SSE: %v", err)
	}
	flush()
	if len(events) == 0 {
		t.Fatal("expected at least one SSE event")
	}
	return events
}

func twoStepMockFixture() []MockLLMStep {
	return []MockLLMStep{
		{
			Reasoning: "checking weather and file",
			Text:      "calling tools",
			ToolCalls: []MockToolCall{
				{ID: "call_weather", Name: "get_weather", ArgumentsJSON: `{"city":"Paris"}`},
				{ID: "call_read", Name: "read_file", ArgumentsJSON: `{"path":"a.txt"}`},
			},
		},
		{Text: "done"},
	}
}

func TestMockLLMServer_OpenAIResponsesSSE(t *testing.T) {
	server, err := NewMockLLMServer(twoStepMockFixture())
	if err != nil {
		t.Fatalf("NewMockLLMServer: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	if !strings.HasPrefix(server.BaseURL(), "http://127.0.0.1:") {
		t.Fatalf("BaseURL = %q, want loopback http URL", server.BaseURL())
	}
	firstBody := map[string]any{
		"model":               "gpt-mock",
		"parallel_tool_calls": true,
		"tool_choice":         "auto",
		"tools": []any{
			map[string]any{"type": "function", "name": "get_weather"},
			map[string]any{"type": "function", "name": "read_file"},
		},
		"input": "go",
	}
	events := postMockRequest(t, server.BaseURL()+"/v1/responses", firstBody)
	var sawCreated, sawMessagePart, sawTextDelta bool
	var callDones []map[string]any
	var addedToolNames []string
	for i, ev := range events {
		if ev.Event == "" {
			t.Fatalf("event %d has empty event name", i)
		}
		if got := ev.JSON["type"]; got != ev.Event {
			t.Fatalf("event %d type = %v, want %q", i, got, ev.Event)
		}
		seq, ok := ev.JSON["sequence_number"].(float64)
		if !ok || int(seq) != i {
			t.Fatalf("event %d sequence_number = %v, want %d", i, ev.JSON["sequence_number"], i)
		}
		switch ev.Event {
		case "response.created":
			sawCreated = true
			response, ok := ev.JSON["response"].(map[string]any)
			if !ok {
				t.Fatalf("response.created missing response: %v", ev.JSON)
			}
			if createdAt, ok := response["created_at"].(float64); !ok || createdAt <= 0 {
				t.Fatalf("response.created created_at = %v", response["created_at"])
			}
			if response["object"] != "response" || response["model"] != "gpt-mock" {
				t.Fatalf("response.created payload = %v", response)
			}
			if response["parallel_tool_calls"] != true {
				t.Fatalf("parallel_tool_calls = %v, want true", response["parallel_tool_calls"])
			}
			if response["tool_choice"] != "auto" {
				t.Fatalf("tool_choice = %v, want auto", response["tool_choice"])
			}
			tools, ok := response["tools"].([]any)
			if !ok || len(tools) != 2 {
				t.Fatalf("tools = %v, want 2 request tools", response["tools"])
			}
		case "response.output_item.added":
			item, _ := ev.JSON["item"].(map[string]any)
			if item["type"] == "function_call" {
				addedToolNames = append(addedToolNames, item["name"].(string))
			}
		case "response.content_part.added":
			part, _ := ev.JSON["part"].(map[string]any)
			if _, ok := part["logprobs"].([]any); !ok {
				t.Fatalf("content_part.added part.logprobs = %v, want array", part["logprobs"])
			}
			sawMessagePart = true
		case "response.output_text.delta":
			if _, ok := ev.JSON["logprobs"].([]any); !ok {
				t.Fatalf("output_text.delta logprobs = %v, want array", ev.JSON["logprobs"])
			}
			sawTextDelta = true
		case "response.function_call_arguments.done":
			if _, ok := ev.JSON["name"].(string); !ok {
				t.Fatalf("function_call_arguments.done missing name: %v", ev.JSON)
			}
			callDones = append(callDones, ev.JSON)
		}
	}
	if !sawCreated || !sawMessagePart || !sawTextDelta {
		t.Fatalf("missing events: created=%v part=%v textDelta=%v", sawCreated, sawMessagePart, sawTextDelta)
	}
	if len(addedToolNames) != 2 || addedToolNames[0] != "get_weather" || addedToolNames[1] != "read_file" {
		t.Fatalf("added tool names = %v", addedToolNames)
	}
	if len(callDones) != 2 {
		t.Fatalf("function_call_arguments.done count = %d, want 2", len(callDones))
	}
	if callDones[0]["name"] != "get_weather" || callDones[0]["arguments"] != `{"city":"Paris"}` {
		t.Fatalf("first tool done = %v", callDones[0])
	}
	if callDones[1]["name"] != "read_file" || callDones[1]["arguments"] != `{"path":"a.txt"}` {
		t.Fatalf("second tool done = %v", callDones[1])
	}
	last := events[len(events)-1]
	if last.Event != "response.completed" || last.JSON["response"].(map[string]any)["status"] != "completed" {
		t.Fatalf("last event = %v", last)
	}
	output := last.JSON["response"].(map[string]any)["output"].([]any)
	if len(output) != 4 {
		t.Fatalf("completed output items = %d, want 4", len(output))
	}
	usage := last.JSON["response"].(map[string]any)["usage"].(map[string]any)
	if usage["total_tokens"].(float64) <= 0 {
		t.Fatalf("usage = %v", usage)
	}

	secondEvents := postMockRequest(t, server.BaseURL()+"/v1/responses", map[string]any{"model": "gpt-mock", "input": "next"})
	var secondText string
	for _, ev := range secondEvents {
		if ev.Event == "response.output_text.delta" {
			secondText += ev.JSON["delta"].(string)
		}
		if ev.Event == "response.function_call_arguments.done" {
			t.Fatal("second step must not emit tool calls")
		}
	}
	if secondText != "done" {
		t.Fatalf("second step text = %q, want done", secondText)
	}
	requests := server.Requests()
	if len(requests) != 2 {
		t.Fatalf("recorded requests = %d, want 2", len(requests))
	}
	if requests[0].Protocol != "openai_responses" || requests[0].Path != "/v1/responses" || requests[0].Step != 0 {
		t.Fatalf("request[0] = %+v", requests[0])
	}
	if requests[1].Step != 1 || requests[1].BodyJSON["input"] != "next" {
		t.Fatalf("request[1] = %+v", requests[1])
	}
}

func TestMockLLMServer_OpenAIChatCompletionsSSE(t *testing.T) {
	server, err := NewMockLLMServer(twoStepMockFixture())
	if err != nil {
		t.Fatalf("NewMockLLMServer: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	events := postMockRequest(t, server.BaseURL()+"/v1/chat/completions", map[string]any{
		"model":    "chat-mock",
		"messages": []any{map[string]any{"role": "user", "content": "go"}},
	})
	var content, reasoning, finishReason string
	toolCalls := map[int]map[string]any{}
	sawDone := false
	for _, ev := range events {
		if ev.Done {
			sawDone = true
			continue
		}
		if ev.Event != "" {
			t.Fatalf("chat SSE event name = %q, want empty", ev.Event)
		}
		if ev.JSON["object"] != "chat.completion.chunk" {
			t.Fatalf("chat chunk object = %v", ev.JSON["object"])
		}
		choices := ev.JSON["choices"].([]any)
		choice := choices[0].(map[string]any)
		if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
			finishReason = fr
		}
		delta, _ := choice["delta"].(map[string]any)
		if c, ok := delta["content"].(string); ok {
			content += c
		}
		if r, ok := delta["reasoning_content"].(string); ok {
			reasoning += r
		}
		if rawCalls, ok := delta["tool_calls"].([]any); ok {
			for _, rawCall := range rawCalls {
				call := rawCall.(map[string]any)
				idx := int(call["index"].(float64))
				existing := toolCalls[idx]
				if existing == nil {
					existing = map[string]any{"id": "", "name": "", "arguments": ""}
					toolCalls[idx] = existing
				}
				if id, ok := call["id"].(string); ok && id != "" {
					existing["id"] = id
				}
				fn, _ := call["function"].(map[string]any)
				if name, ok := fn["name"].(string); ok && name != "" {
					existing["name"] = name
				}
				if args, ok := fn["arguments"].(string); ok {
					existing["arguments"] = existing["arguments"].(string) + args
				}
			}
		}
	}
	if !sawDone {
		t.Fatal("chat SSE missing [DONE]")
	}
	if reasoning != "checking weather and file" || content != "calling tools" {
		t.Fatalf("reasoning = %q, content = %q", reasoning, content)
	}
	if finishReason != "tool_calls" {
		t.Fatalf("finish_reason = %q, want tool_calls", finishReason)
	}
	if len(toolCalls) != 2 {
		t.Fatalf("tool calls = %d, want 2", len(toolCalls))
	}
	if toolCalls[0]["id"] != "call_weather" || toolCalls[0]["name"] != "get_weather" || toolCalls[0]["arguments"] != `{"city":"Paris"}` {
		t.Fatalf("tool call 0 = %v", toolCalls[0])
	}
	if toolCalls[1]["id"] != "call_read" || toolCalls[1]["name"] != "read_file" || toolCalls[1]["arguments"] != `{"path":"a.txt"}` {
		t.Fatalf("tool call 1 = %v", toolCalls[1])
	}

	second := postMockRequest(t, server.BaseURL()+"/v1/chat/completions", map[string]any{"model": "chat-mock"})
	var secondText, secondFinish string
	for _, ev := range second {
		if ev.Done {
			continue
		}
		choice := ev.JSON["choices"].([]any)[0].(map[string]any)
		if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
			secondFinish = fr
		}
		delta, _ := choice["delta"].(map[string]any)
		if c, ok := delta["content"].(string); ok {
			secondText += c
		}
	}
	if secondText != "done" || secondFinish != "stop" {
		t.Fatalf("second chat text = %q finish = %q", secondText, secondFinish)
	}
	requests := server.Requests()
	if len(requests) != 2 || requests[0].Protocol != "openai_chat" || requests[0].Step != 0 || requests[1].Step != 1 {
		t.Fatalf("chat requests = %+v", requests)
	}
}

func TestMockLLMServer_AnthropicMessagesSSE(t *testing.T) {
	server, err := NewMockLLMServer(twoStepMockFixture())
	if err != nil {
		t.Fatalf("NewMockLLMServer: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	events := postMockRequest(t, server.BaseURL()+"/v1/messages", map[string]any{
		"model":      "claude-mock",
		"max_tokens": 1024,
		"messages":   []any{map[string]any{"role": "user", "content": "go"}},
	})
	if events[0].Event != "message_start" || events[len(events)-1].Event != "message_stop" {
		t.Fatalf("anthropic event bounds = %q ... %q", events[0].Event, events[len(events)-1].Event)
	}
	var blockTypes []string
	var thinking, text string
	toolArgs := map[int]string{}
	toolNames := map[int]string{}
	stopReason := ""
	for _, ev := range events {
		if ev.Event != ev.JSON["type"] {
			t.Fatalf("anthropic event %q type = %v", ev.Event, ev.JSON["type"])
		}
		switch ev.Event {
		case "content_block_start":
			block := ev.JSON["content_block"].(map[string]any)
			blockTypes = append(blockTypes, block["type"].(string))
			idx := int(ev.JSON["index"].(float64))
			if block["type"] == "tool_use" {
				toolNames[idx] = block["name"].(string)
			}
		case "content_block_delta":
			idx := int(ev.JSON["index"].(float64))
			delta := ev.JSON["delta"].(map[string]any)
			switch delta["type"] {
			case "thinking_delta":
				thinking += delta["thinking"].(string)
			case "text_delta":
				text += delta["text"].(string)
			case "input_json_delta":
				toolArgs[idx] += delta["partial_json"].(string)
			}
		case "message_delta":
			delta := ev.JSON["delta"].(map[string]any)
			stopReason, _ = delta["stop_reason"].(string)
		}
	}
	if len(blockTypes) != 4 || blockTypes[0] != "thinking" || blockTypes[1] != "text" || blockTypes[2] != "tool_use" || blockTypes[3] != "tool_use" {
		t.Fatalf("block types = %v", blockTypes)
	}
	if thinking != "checking weather and file" || text != "calling tools" {
		t.Fatalf("anthropic thinking = %q text = %q", thinking, text)
	}
	if toolNames[2] != "get_weather" || toolArgs[2] != `{"city":"Paris"}` {
		t.Fatalf("tool block 2 name = %q args = %q", toolNames[2], toolArgs[2])
	}
	if toolNames[3] != "read_file" || toolArgs[3] != `{"path":"a.txt"}` {
		t.Fatalf("tool block 3 name = %q args = %q", toolNames[3], toolArgs[3])
	}
	if stopReason != "tool_use" {
		t.Fatalf("stop reason = %q, want tool_use", stopReason)
	}

	second := postMockRequest(t, server.BaseURL()+"/v1/messages", map[string]any{"model": "claude-mock"})
	var secondText, secondStop string
	for _, ev := range second {
		switch ev.Event {
		case "content_block_delta":
			delta := ev.JSON["delta"].(map[string]any)
			if delta["type"] == "text_delta" {
				secondText += delta["text"].(string)
			}
		case "message_delta":
			secondStop = ev.JSON["delta"].(map[string]any)["stop_reason"].(string)
		}
	}
	if secondText != "done" || secondStop != "end_turn" {
		t.Fatalf("second anthropic text = %q stop = %q", secondText, secondStop)
	}
	requests := server.Requests()
	if len(requests) != 2 || requests[0].Protocol != "anthropic_messages" || requests[0].Path != "/v1/messages" {
		t.Fatalf("anthropic requests = %+v", requests)
	}
}

func TestMockLLMServer_Adversarial(t *testing.T) {
	server, err := NewMockLLMServer(nil)
	if err != nil {
		t.Fatalf("NewMockLLMServer: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })

	for _, path := range []string{"/v1/responses", "/v1/chat/completions", "/v1/messages"} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.BaseURL()+path, nil)
		if err != nil {
			t.Fatalf("new GET: %v", err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("GET %s status = %d, want 405", path, resp.StatusCode)
		}
	}

	server.SetSteps([]MockLLMStep{{Text: "first"}, {Text: "second"}})
	events := postMockRequest(t, server.BaseURL()+"/v1/messages", map[string]any{})
	if events[0].Event != "message_start" {
		t.Fatalf("message_start missing: %v", events[0])
	}

	server.Reset()
	if got := server.RequestCount(); got != 0 {
		t.Fatalf("RequestCount after Reset = %d, want 0", got)
	}
	if got := len(server.Requests()); got != 0 {
		t.Fatalf("Requests after Reset = %d, want 0", got)
	}

	var wg sync.WaitGroup
	paths := []string{"/v1/responses", "/v1/chat/completions", "/v1/messages"}
	for _, path := range paths {
		wg.Add(1)
		go func(p string) {
			defer wg.Done()
			payload := []byte(`{"model":"m","input":"x","messages":[]}`)
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, server.BaseURL()+p, bytes.NewReader(payload))
			if err != nil {
				t.Errorf("new request: %v", err)
				return
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("POST %s: %v", p, err)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("POST %s status = %d", p, resp.StatusCode)
			}
		}(path)
	}
	wg.Wait()
	if got := server.RequestCount(); got != 3 {
		t.Fatalf("concurrent RequestCount = %d, want 3", got)
	}
	for _, req := range server.Requests() {
		if req.Method != http.MethodPost || len(req.Body) == 0 || req.Headers.Get("Content-Type") != "application/json" {
			t.Fatalf("recorded request incomplete: %+v", req)
		}
		if req.BodyJSON["model"] != "m" {
			t.Fatalf("recorded BodyJSON = %v", req.BodyJSON)
		}
	}
}

func findMockEvent(events []mockSSEEvent, name string) (int, mockSSEEvent, bool) {
	for i, ev := range events {
		if ev.Event == name {
			return i, ev, true
		}
	}
	return -1, mockSSEEvent{}, false
}

func TestMockLLMServer_AnthropicThinkingBlockSignature(t *testing.T) {
	server, err := NewMockLLMServer([]MockLLMStep{{
		Reasoning: "consider the tool call",
		ToolCalls: []MockToolCall{{ID: "call_1", Name: "read_file", ArgumentsJSON: `{"path":"a.txt"}`}},
	}})
	if err != nil {
		t.Fatalf("NewMockLLMServer: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })

	events := postMockRequest(t, server.BaseURL()+"/v1/messages", map[string]any{
		"model":    "claude-mock",
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	thinkingIdx := -1
	signatureIdx := -1
	stopIdx := -1
	thinkingText := ""
	signature := ""
	for i, ev := range events {
		block, ok := ev.JSON["content_block"].(map[string]any)
		if ev.Event == "content_block_start" && ok && block["type"] == "thinking" {
			thinkingIdx = i
		}
		if ev.Event == "content_block_delta" {
			delta, _ := ev.JSON["delta"].(map[string]any)
			switch delta["type"] {
			case "thinking_delta":
				thinkingText += delta["thinking"].(string)
			case "signature_delta":
				signature, _ = delta["signature"].(string)
				signatureIdx = i
			}
		}
		if ev.Event == "content_block_stop" && ev.JSON["index"] == float64(0) {
			stopIdx = i
		}
	}
	if thinkingIdx < 0 {
		t.Fatalf("thinking block start missing: %+v", events)
	}
	if thinkingText != "consider the tool call" {
		t.Fatalf("thinking text = %q", thinkingText)
	}
	if signature == "" {
		t.Fatalf("signature_delta missing or empty: %+v", events)
	}
	if stopIdx < 0 || signatureIdx < 0 || signatureIdx != stopIdx-1 {
		t.Fatalf("signature_delta index %d must immediately precede content_block_stop index %d", signatureIdx, stopIdx)
	}
	if thinkingIdx >= signatureIdx {
		t.Fatalf("thinking block start %d must precede signature_delta %d", thinkingIdx, signatureIdx)
	}
}

func TestMockLLMServer_ResponsesReasoningSummaryPartLifecycle(t *testing.T) {
	server, err := NewMockLLMServer([]MockLLMStep{{
		Reasoning: "deliberating",
		Text:      "final answer",
	}})
	if err != nil {
		t.Fatalf("NewMockLLMServer: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })

	events := postMockRequest(t, server.BaseURL()+"/v1/responses", map[string]any{
		"model": "gpt-mock",
		"input": "question",
	})
	addedIdx, added, ok := findMockEvent(events, "response.reasoning_summary_part.added")
	if !ok {
		t.Fatalf("reasoning_summary_part.added missing: %+v", events)
	}
	deltaIdx, delta, ok := findMockEvent(events, "response.reasoning_summary_text.delta")
	if !ok {
		t.Fatalf("reasoning_summary_text.delta missing: %+v", events)
	}
	textDoneIdx, textDone, ok := findMockEvent(events, "response.reasoning_summary_text.done")
	if !ok {
		t.Fatalf("reasoning_summary_text.done missing: %+v", events)
	}
	partDoneIdx, partDone, ok := findMockEvent(events, "response.reasoning_summary_part.done")
	if !ok {
		t.Fatalf("reasoning_summary_part.done missing: %+v", events)
	}
	if addedIdx >= deltaIdx || deltaIdx >= textDoneIdx || textDoneIdx >= partDoneIdx {
		t.Fatalf("summary lifecycle out of order: added=%d delta=%d text.done=%d part.done=%d",
			addedIdx, deltaIdx, textDoneIdx, partDoneIdx)
	}
	addedPart, _ := added.JSON["part"].(map[string]any)
	if addedPart["type"] != "summary_text" {
		t.Fatalf("added part = %+v", addedPart)
	}
	partDonePart, _ := partDone.JSON["part"].(map[string]any)
	if partDonePart["type"] != "summary_text" || partDonePart["text"] != "deliberating" {
		t.Fatalf("part.done part = %+v", partDonePart)
	}
	if delta.JSON["delta"] != "deliberating" || textDone.JSON["text"] != "deliberating" {
		t.Fatalf("summary text mismatch: delta=%+v text.done=%+v", delta.JSON, textDone.JSON)
	}
	itemID := added.JSON["item_id"]
	if itemID == "" || itemID == nil {
		t.Fatalf("added item_id missing: %+v", added.JSON)
	}
	for name, ev := range map[string]mockSSEEvent{
		"delta": delta, "text.done": textDone, "part.done": partDone,
	} {
		if ev.JSON["item_id"] != itemID ||
			ev.JSON["output_index"] != float64(0) ||
			ev.JSON["summary_index"] != float64(0) {
			t.Fatalf("%s does not match summary indexes/item id: %+v", name, ev.JSON)
		}
	}
}

func TestMockLLMServer_ChatCompletionsIncludeUsage(t *testing.T) {
	server, err := NewMockLLMServer([]MockLLMStep{{Text: "hello"}})
	if err != nil {
		t.Fatalf("NewMockLLMServer: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })

	events := postMockRequest(t, server.BaseURL()+"/v1/chat/completions", map[string]any{
		"model":          "gpt-mock",
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
		"messages":       []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if len(events) < 3 {
		t.Fatalf("too few events: %+v", events)
	}
	last := events[len(events)-1]
	if !last.Done {
		t.Fatalf("stream did not end with [DONE]: %+v", last)
	}
	usageChunk := events[len(events)-2]
	if usageChunk.Done || usageChunk.JSON == nil {
		t.Fatalf("expected JSON terminal chunk before [DONE], got %+v", usageChunk)
	}
	choices, ok := usageChunk.JSON["choices"].([]any)
	if !ok || len(choices) != 0 {
		t.Fatalf("terminal usage chunk choices = %+v, want empty array", usageChunk.JSON["choices"])
	}
	usage, ok := usageChunk.JSON["usage"].(map[string]any)
	if !ok {
		t.Fatalf("terminal usage chunk usage = %+v", usageChunk.JSON["usage"])
	}
	if usage["prompt_tokens"] != float64(12) {
		t.Fatalf("prompt_tokens = %v", usage["prompt_tokens"])
	}
	completion, _ := usage["completion_tokens"].(float64)
	if completion < 8 {
		t.Fatalf("completion_tokens = %v, want >= 8", usage["completion_tokens"])
	}
	if usage["total_tokens"] != float64(12)+completion {
		t.Fatalf("total_tokens = %v, want %v", usage["total_tokens"], float64(12)+completion)
	}
	finishSeen := false
	for _, ev := range events[:len(events)-2] {
		if ev.JSON == nil {
			continue
		}
		val, present := ev.JSON["usage"]
		if !present || val != nil {
			t.Fatalf("earlier chunk must include usage:null: %+v", ev.JSON)
		}
		evChoices, _ := ev.JSON["choices"].([]any)
		if len(evChoices) > 0 {
			choice, _ := evChoices[0].(map[string]any)
			if choice["finish_reason"] == "stop" {
				finishSeen = true
			}
		}
	}
	if !finishSeen {
		t.Fatalf("finish_reason chunk missing before terminal usage chunk: %+v", events)
	}
}

func TestMockLLMServer_ChatCompletionsWithoutIncludeUsageOmitsUsageChunk(t *testing.T) {
	server, err := NewMockLLMServer([]MockLLMStep{{Text: "hello"}})
	if err != nil {
		t.Fatalf("NewMockLLMServer: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })

	events := postMockRequest(t, server.BaseURL()+"/v1/chat/completions", map[string]any{
		"model":    "gpt-mock",
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if len(events) == 0 || !events[len(events)-1].Done {
		t.Fatalf("stream did not end with [DONE]: %+v", events)
	}
	for _, ev := range events[:len(events)-1] {
		if _, present := ev.JSON["usage"]; present {
			t.Fatalf("usage field appeared without include_usage: %+v", ev.JSON)
		}
		choices, _ := ev.JSON["choices"].([]any)
		if len(choices) == 0 {
			t.Fatalf("unexpected empty-choices chunk without include_usage: %+v", ev.JSON)
		}
	}
}

func TestMockLLMServer_ResponsesDistinctIDsAndPreviousResponseID(t *testing.T) {
	server, err := NewMockLLMServer([]MockLLMStep{{Text: "first"}, {Text: "second"}})
	if err != nil {
		t.Fatalf("NewMockLLMServer: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })

	firstEvents := postMockRequest(t, server.BaseURL()+"/v1/responses", map[string]any{
		"model": "gpt-mock",
		"input": "one",
	})
	_, firstDone, ok := findMockEvent(firstEvents, "response.completed")
	if !ok {
		t.Fatalf("first response.completed missing: %+v", firstEvents)
	}
	firstResp, _ := firstDone.JSON["response"].(map[string]any)
	firstID, _ := firstResp["id"].(string)
	if firstID == "" {
		t.Fatalf("first response id missing: %+v", firstResp)
	}
	if firstResp["previous_response_id"] != nil {
		t.Fatalf("first previous_response_id = %v, want nil", firstResp["previous_response_id"])
	}

	secondEvents := postMockRequest(t, server.BaseURL()+"/v1/responses", map[string]any{
		"model":                "gpt-mock",
		"input":                "two",
		"previous_response_id": firstID,
	})
	_, secondDone, ok := findMockEvent(secondEvents, "response.completed")
	if !ok {
		t.Fatalf("second response.completed missing: %+v", secondEvents)
	}
	secondResp, _ := secondDone.JSON["response"].(map[string]any)
	secondID, _ := secondResp["id"].(string)
	if secondID == "" || secondID == firstID {
		t.Fatalf("second response id = %q, want distinct from %q", secondID, firstID)
	}
	if secondResp["previous_response_id"] != firstID {
		t.Fatalf("second previous_response_id = %v, want %q", secondResp["previous_response_id"], firstID)
	}
	_, secondCreated, ok := findMockEvent(secondEvents, "response.created")
	if !ok {
		t.Fatalf("second response.created missing: %+v", secondEvents)
	}
	createdResp, _ := secondCreated.JSON["response"].(map[string]any)
	if createdResp["id"] != secondID || createdResp["previous_response_id"] != firstID {
		t.Fatalf("created response identity mismatch: %+v", createdResp)
	}
}

func TestMockLLMServer_AnthropicDoesNotSkipOrdinaryStructuredTitleRequest(t *testing.T) {
	server, err := NewMockLLMServer([]MockLLMStep{{Text: "scripted-primary"}, {Text: "scripted-second"}})
	if err != nil {
		t.Fatalf("NewMockLLMServer: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })

	body := map[string]any{
		"model":      "claude-test",
		"max_tokens": 512,
		"messages":   []any{map[string]any{"role": "user", "content": "produce a structured report"}},
		"output_config": map[string]any{
			"format": map[string]any{
				"type": "json_schema",
				"schema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"title":   map[string]any{"type": "string"},
						"summary": map[string]any{"type": "string"},
					},
				},
			},
		},
	}
	events := postMockRequest(t, server.BaseURL()+"/v1/messages", body)
	text := ""
	for _, event := range events {
		if event.Event == "content_block_delta" {
			text += event.Data
		}
	}
	if !strings.Contains(text, "scripted-primary") {
		t.Fatalf("ordinary structured request was skipped; response=%s", text)
	}
	if got := server.RequestCount(); got != 1 {
		t.Fatalf("RequestCount = %d, want 1", got)
	}

	titleBody := map[string]any{
		"model":      "claude-test",
		"max_tokens": 20,
		"system":     []any{map[string]any{"type": "text", "text": "You are naming a coding session"}},
		"messages":   []any{map[string]any{"role": "user", "content": "title this session"}},
	}
	_ = postMockRequest(t, server.BaseURL()+"/v1/messages", titleBody)
	if got := server.RequestCount(); got != 1 {
		t.Fatalf("genuine Claude title request was not ignored; RequestCount=%d", got)
	}
}
