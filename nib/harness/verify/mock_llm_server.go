package verify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	maxMockLLMRequestBody          = 8 << 20
	mockAnthropicThinkingSignature = "sig_mock_deterministic_thinking_block"
)

// MockToolCall is one deterministic tool invocation emitted by a mock step.
type MockToolCall struct {
	ID            string
	Name          string
	ArgumentsJSON string
}

// MockLLMStep describes one scripted model response turn.
type MockLLMStep struct {
	Reasoning  string
	Text       string
	ToolCalls  []MockToolCall
	StopReason string
}

// MockLLMRequest captures one inbound request received by MockLLMServer.
type MockLLMRequest struct {
	Protocol string
	Path     string
	Method   string
	Headers  http.Header
	Body     []byte
	BodyJSON map[string]any
	Step     int
}

// MockLLMServer is a loopback dual-protocol mock LLM streaming server serving
// OpenAI Responses, OpenAI Chat Completions, and Anthropic Messages SSE.
type MockLLMServer struct {
	httpServer   *http.Server
	listener     net.Listener
	baseURL      string
	mu           sync.Mutex
	steps        []MockLLMStep
	nextStep     map[string]int
	requests     []MockLLMRequest
	responsesSeq int
}

// NewMockLLMServer starts a loopback mock LLM server bound to 127.0.0.1:0.
func NewMockLLMServer(steps []MockLLMStep) (*MockLLMServer, error) {
	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen mock LLM on 127.0.0.1:0: %w", err)
	}
	server := &MockLLMServer{
		listener: lis,
		baseURL:  "http://" + lis.Addr().String(),
		steps:    cloneSteps(steps),
		nextStep: make(map[string]int),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/responses", server.handleOpenAIResponses)
	mux.HandleFunc("/v1/chat/completions", server.handleOpenAIChatCompletions)
	mux.HandleFunc("/v1/messages", server.handleAnthropicMessages)
	server.httpServer = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = server.httpServer.Serve(lis) }()
	return server, nil
}

// BaseURL returns the loopback HTTP base URL of the mock server.
func (s *MockLLMServer) BaseURL() string {
	if s == nil {
		return ""
	}
	return s.baseURL
}

// Close shuts down the mock HTTP server.
func (s *MockLLMServer) Close() error {
	if s == nil || s.httpServer == nil {
		return nil
	}
	err := s.httpServer.Close()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// SetSteps replaces the scripted step list and resets per-protocol step cursors.
func (s *MockLLMServer) SetSteps(steps []MockLLMStep) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.steps = cloneSteps(steps)
	s.nextStep = make(map[string]int)
	s.mu.Unlock()
}

// Reset clears recorded requests and resets per-protocol step cursors.
func (s *MockLLMServer) Reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.nextStep = make(map[string]int)
	s.requests = nil
	s.responsesSeq = 0
	s.mu.Unlock()
}

// RequestCount returns the number of recorded requests.
func (s *MockLLMServer) RequestCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

// Requests returns a defensive copy of all recorded requests.
func (s *MockLLMServer) Requests() []MockLLMRequest {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]MockLLMRequest, len(s.requests))
	for i, req := range s.requests {
		out[i] = cloneMockRequest(req)
	}
	return out
}

func cloneMockRequest(req MockLLMRequest) MockLLMRequest {
	return MockLLMRequest{
		Protocol: req.Protocol,
		Path:     req.Path,
		Method:   req.Method,
		Headers:  req.Headers.Clone(),
		Body:     append([]byte(nil), req.Body...),
		BodyJSON: cloneJSONMap(req.BodyJSON),
		Step:     req.Step,
	}
}

func cloneSteps(steps []MockLLMStep) []MockLLMStep {
	if len(steps) == 0 {
		return nil
	}
	out := make([]MockLLMStep, len(steps))
	for i, step := range steps {
		out[i] = MockLLMStep{
			Reasoning:  step.Reasoning,
			Text:       step.Text,
			ToolCalls:  append([]MockToolCall(nil), step.ToolCalls...),
			StopReason: step.StopReason,
		}
	}
	return out
}

func cloneJSONMap(src map[string]any) map[string]any {
	if src == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(src))
	for key, value := range src {
		out[key] = cloneJSONValue(value)
	}
	return out
}

func cloneJSONValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return cloneJSONMap(typed)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = cloneJSONValue(item)
		}
		return out
	default:
		return typed
	}
}

func readMockRequestBody(
	w http.ResponseWriter,
	r *http.Request,
) ([]byte, map[string]any, bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil, nil, false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxMockLLMRequestBody+1))
	if err != nil {
		http.Error(w, "read request body failed", http.StatusBadRequest)
		return nil, nil, false
	}
	if len(body) > maxMockLLMRequestBody {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return nil, nil, false
	}
	bodyJSON := make(map[string]any)
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &bodyJSON); err != nil {
			http.Error(w, "invalid JSON request body", http.StatusBadRequest)
			return nil, nil, false
		}
	}
	return body, bodyJSON, true
}

func (s *MockLLMServer) prepareStep(
	w http.ResponseWriter,
	r *http.Request,
	protocol string,
) (MockLLMStep, map[string]any, bool) {
	body, bodyJSON, ok := readMockRequestBody(w, r)
	if !ok {
		return MockLLMStep{}, nil, false
	}
	step := s.recordRequest(protocol, r, body, bodyJSON)
	return step, bodyJSON, true
}

func anthropicAuxiliaryTitleRequest(bodyJSON map[string]any) bool {
	system, ok := bodyJSON["system"].(string)
	if ok && strings.Contains(system, "You are naming a coding session") {
		return true
	}
	if raw, ok := bodyJSON["system"].([]any); ok {
		for _, block := range raw {
			entry, ok := block.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := entry["text"].(string); ok && strings.Contains(text, "You are naming a coding session") {
				return true
			}
		}
	}
	return false
}

func (s *MockLLMServer) recordRequest(
	protocol string,
	r *http.Request,
	body []byte,
	bodyJSON map[string]any,
) MockLLMStep {
	s.mu.Lock()
	defer s.mu.Unlock()
	index := s.nextStep[protocol]
	s.nextStep[protocol] = index + 1
	step := MockLLMStep{}
	if index < len(s.steps) {
		step = cloneSteps(s.steps[index : index+1])[0]
	}
	s.requests = append(s.requests, MockLLMRequest{
		Protocol: protocol,
		Path:     r.URL.Path,
		Method:   r.Method,
		Headers:  r.Header.Clone(),
		Body:     append([]byte(nil), body...),
		BodyJSON: cloneJSONMap(bodyJSON),
		Step:     index,
	})
	return step
}

type sseWriter struct {
	w       http.ResponseWriter
	flusher http.Flusher
	seq     int
	err     error
}

func newSSEWriter(w http.ResponseWriter) *sseWriter {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, _ := w.(http.Flusher)
	return &sseWriter{w: w, flusher: flusher}
}

func (s *sseWriter) write(event string, payload map[string]any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		s.err = err
		return
	}
	s.writeFrame(event, string(raw))
}

func (s *sseWriter) writeFrame(event, data string) {
	if s.err != nil {
		return
	}
	if event != "" {
		if _, err := fmt.Fprintf(s.w, "event: %s\n", event); err != nil {
			s.err = err
			return
		}
	}
	if _, err := fmt.Fprintf(s.w, "data: %s\n\n", data); err != nil {
		s.err = err
		return
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

func (s *sseWriter) writeResponsesEvent(event string, payload map[string]any) {
	if s.err != nil {
		return
	}
	payload["type"] = event
	payload["sequence_number"] = s.seq
	s.seq++
	s.write(event, payload)
}

func requestModel(body map[string]any) string {
	if model, ok := body["model"].(string); ok && strings.TrimSpace(model) != "" {
		return model
	}
	return "mock-model"
}

func (s *MockLLMServer) nextResponsesID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.responsesSeq++
	return fmt.Sprintf("resp_mock_%d", s.responsesSeq)
}

func (s *MockLLMServer) handleOpenAIResponses(w http.ResponseWriter, r *http.Request) {
	step, body, ok := s.prepareStep(w, r, "openai_responses")
	if !ok {
		return
	}
	meta := newResponsesMeta(body, s.nextResponsesID())
	sse := newSSEWriter(w)
	streamResponses(sse, meta, step)
}

func (s *MockLLMServer) handleOpenAIChatCompletions(w http.ResponseWriter, r *http.Request) {
	step, body, ok := s.prepareStep(w, r, "openai_chat")
	if !ok {
		return
	}
	sse := newSSEWriter(w)
	streamChatCompletions(sse, requestModel(body), step, chatStreamIncludeUsage(body))
}

func chatStreamIncludeUsage(body map[string]any) bool {
	options, ok := body["stream_options"].(map[string]any)
	if !ok {
		return false
	}
	include, ok := options["include_usage"].(bool)
	return ok && include
}

func (s *MockLLMServer) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	body, bodyJSON, ok := readMockRequestBody(w, r)
	if !ok {
		return
	}
	if anthropicAuxiliaryTitleRequest(bodyJSON) {
		sse := newSSEWriter(w)
		streamAnthropicMessages(sse, requestModel(bodyJSON), MockLLMStep{Text: `{"title":"Verify chaos session"}`})
		return
	}
	step := s.recordRequest("anthropic_messages", r, body, bodyJSON)
	sse := newSSEWriter(w)
	streamAnthropicMessages(sse, requestModel(bodyJSON), step)
}

type responsesMeta struct {
	model              string
	createdAt          int64
	parallel           bool
	toolChoice         any
	tools              []any
	responseID         string
	previousResponseID any
}

func newResponsesMeta(body map[string]any, responseID string) responsesMeta {
	parallel := true
	if value, ok := body["parallel_tool_calls"].(bool); ok {
		parallel = value
	}
	var toolChoice any = "auto"
	if value, exists := body["tool_choice"]; exists && value != nil {
		toolChoice = value
	}
	tools := []any{}
	if raw, ok := body["tools"].([]any); ok {
		tools = raw
	}
	var previousResponseID any
	if raw, ok := body["previous_response_id"].(string); ok && strings.TrimSpace(raw) != "" {
		previousResponseID = raw
	}
	return responsesMeta{
		model:              requestModel(body),
		createdAt:          time.Now().Unix(),
		parallel:           parallel,
		toolChoice:         toolChoice,
		tools:              tools,
		responseID:         responseID,
		previousResponseID: previousResponseID,
	}
}

func (m responsesMeta) object(status string, output []any, usage any) map[string]any {
	return map[string]any{
		"id":                   m.responseID,
		"object":               "response",
		"created_at":           m.createdAt,
		"status":               status,
		"background":           false,
		"error":                nil,
		"incomplete_details":   nil,
		"instructions":         nil,
		"max_output_tokens":    nil,
		"max_tool_calls":       nil,
		"metadata":             map[string]any{},
		"model":                m.model,
		"output":               output,
		"parallel_tool_calls":  m.parallel,
		"previous_response_id": m.previousResponseID,
		"prompt_cache_key":     nil,
		"reasoning": map[string]any{
			"effort":  nil,
			"summary": nil,
		},
		"safety_identifier": nil,
		"service_tier":      "default",
		"store":             false,
		"temperature":       1,
		"text": map[string]any{
			"format": map[string]any{"type": "text"},
		},
		"tool_choice":            m.toolChoice,
		"tools":                  m.tools,
		"top_logprobs":           0,
		"top_p":                  1,
		"truncation":             "disabled",
		"usage":                  usage,
		"user":                   nil,
		"verbosity":              "medium",
		"prompt_cache_retention": nil,
	}
}

func streamResponses(sse *sseWriter, meta responsesMeta, step MockLLMStep) {
	sse.writeResponsesEvent("response.created", map[string]any{
		"response": meta.object("in_progress", []any{}, nil),
	})
	output := make([]any, 0, 3+len(step.ToolCalls))
	if step.Reasoning != "" {
		output = append(output, streamResponsesReasoning(sse, len(output), step.Reasoning))
	}
	if step.Text != "" {
		output = append(output, streamResponsesMessage(sse, len(output), step.Text))
	}
	for i, call := range step.ToolCalls {
		output = append(output, streamResponsesToolCall(sse, len(output), i, call))
	}
	usage := responsesUsage(step)
	sse.writeResponsesEvent("response.completed", map[string]any{
		"response": meta.object("completed", output, usage),
	})
}

func streamResponsesReasoning(sse *sseWriter, outputIndex int, reasoning string) map[string]any {
	const itemID = "rs_mock_1"
	sse.writeResponsesEvent("response.output_item.added", map[string]any{
		"output_index": outputIndex,
		"item": map[string]any{
			"id":      itemID,
			"type":    "reasoning",
			"summary": []any{},
			"status":  "in_progress",
		},
	})
	sse.writeResponsesEvent("response.reasoning_summary_part.added", map[string]any{
		"item_id":       itemID,
		"output_index":  outputIndex,
		"summary_index": 0,
		"part": map[string]any{
			"type": "summary_text",
			"text": "",
		},
	})
	sse.writeResponsesEvent("response.reasoning_summary_text.delta", map[string]any{
		"item_id":       itemID,
		"output_index":  outputIndex,
		"summary_index": 0,
		"delta":         reasoning,
	})
	sse.writeResponsesEvent("response.reasoning_summary_text.done", map[string]any{
		"item_id":       itemID,
		"output_index":  outputIndex,
		"summary_index": 0,
		"text":          reasoning,
	})
	sse.writeResponsesEvent("response.reasoning_summary_part.done", map[string]any{
		"item_id":       itemID,
		"output_index":  outputIndex,
		"summary_index": 0,
		"part": map[string]any{
			"type": "summary_text",
			"text": reasoning,
		},
	})
	item := map[string]any{
		"id":   itemID,
		"type": "reasoning",
		"summary": []any{
			map[string]any{"type": "summary_text", "text": reasoning},
		},
		"status": "completed",
	}
	sse.writeResponsesEvent("response.output_item.done", map[string]any{
		"output_index": outputIndex,
		"item":         item,
	})
	return item
}

func streamResponsesMessage(sse *sseWriter, outputIndex int, text string) map[string]any {
	const itemID = "msg_mock_1"
	sse.writeResponsesEvent("response.output_item.added", map[string]any{
		"output_index": outputIndex,
		"item": map[string]any{
			"id":      itemID,
			"type":    "message",
			"role":    "assistant",
			"status":  "in_progress",
			"content": []any{},
		},
	})
	sse.writeResponsesEvent("response.content_part.added", map[string]any{
		"item_id":       itemID,
		"output_index":  outputIndex,
		"content_index": 0,
		"part": map[string]any{
			"type":        "output_text",
			"text":        "",
			"annotations": []any{},
			"logprobs":    []any{},
		},
	})
	sse.writeResponsesEvent("response.output_text.delta", map[string]any{
		"item_id":       itemID,
		"output_index":  outputIndex,
		"content_index": 0,
		"delta":         text,
		"logprobs":      []any{},
	})
	sse.writeResponsesEvent("response.output_text.done", map[string]any{
		"item_id":       itemID,
		"output_index":  outputIndex,
		"content_index": 0,
		"text":          text,
		"logprobs":      []any{},
	})
	part := map[string]any{
		"type":        "output_text",
		"text":        text,
		"annotations": []any{},
		"logprobs":    []any{},
	}
	sse.writeResponsesEvent("response.content_part.done", map[string]any{
		"item_id":       itemID,
		"output_index":  outputIndex,
		"content_index": 0,
		"part":          part,
	})
	item := map[string]any{
		"id":      itemID,
		"type":    "message",
		"role":    "assistant",
		"status":  "completed",
		"content": []any{part},
	}
	sse.writeResponsesEvent("response.output_item.done", map[string]any{
		"output_index": outputIndex,
		"item":         item,
	})
	return item
}

func streamResponsesToolCall(sse *sseWriter, outputIndex, callIndex int, call MockToolCall) map[string]any {
	itemID := fmt.Sprintf("fc_mock_%d", callIndex+1)
	sse.writeResponsesEvent("response.output_item.added", map[string]any{
		"output_index": outputIndex,
		"item": map[string]any{
			"id":        itemID,
			"type":      "function_call",
			"status":    "in_progress",
			"call_id":   call.ID,
			"name":      call.Name,
			"arguments": "",
		},
	})
	sse.writeResponsesEvent("response.function_call_arguments.delta", map[string]any{
		"item_id":      itemID,
		"output_index": outputIndex,
		"delta":        call.ArgumentsJSON,
	})
	sse.writeResponsesEvent("response.function_call_arguments.done", map[string]any{
		"item_id":      itemID,
		"output_index": outputIndex,
		"name":         call.Name,
		"arguments":    call.ArgumentsJSON,
	})
	item := map[string]any{
		"id":        itemID,
		"type":      "function_call",
		"status":    "completed",
		"call_id":   call.ID,
		"name":      call.Name,
		"arguments": call.ArgumentsJSON,
	}
	sse.writeResponsesEvent("response.output_item.done", map[string]any{
		"output_index": outputIndex,
		"item":         item,
	})
	return item
}

func responsesUsage(step MockLLMStep) map[string]any {
	inputTokens := 12
	outputTokens := 8 + len(step.ToolCalls)
	if outputTokens < 8 {
		outputTokens = 8
	}
	return map[string]any{
		"input_tokens":  inputTokens,
		"output_tokens": outputTokens,
		"total_tokens":  inputTokens + outputTokens,
		"input_tokens_details": map[string]any{
			"cached_tokens": 0,
		},
		"output_tokens_details": map[string]any{
			"reasoning_tokens": 1,
		},
	}
}

func streamChatCompletions(sse *sseWriter, model string, step MockLLMStep, includeUsage bool) {
	const chunkID = "chatcmpl_mock"
	created := time.Now().Unix()
	writeChunk := func(delta map[string]any, finishReason any) {
		chunk := map[string]any{
			"id":                 chunkID,
			"object":             "chat.completion.chunk",
			"created":            created,
			"model":              model,
			"system_fingerprint": "fp_mock",
			"choices": []any{
				map[string]any{
					"index":         0,
					"delta":         delta,
					"logprobs":      nil,
					"finish_reason": finishReason,
				},
			},
		}
		if includeUsage {
			chunk["usage"] = nil
		}
		sse.write("", chunk)
	}
	writeChunk(map[string]any{"role": "assistant", "content": ""}, nil)
	if step.Reasoning != "" {
		writeChunk(map[string]any{"reasoning_content": step.Reasoning}, nil)
	}
	if step.Text != "" {
		writeChunk(map[string]any{"content": step.Text}, nil)
	}
	for i, call := range step.ToolCalls {
		writeChunk(map[string]any{"tool_calls": []any{
			map[string]any{
				"index": i,
				"id":    call.ID,
				"type":  "function",
				"function": map[string]any{
					"name":      call.Name,
					"arguments": "",
				},
			},
		}}, nil)
	}
	for i, call := range step.ToolCalls {
		writeChunk(map[string]any{"tool_calls": []any{
			map[string]any{
				"index": i,
				"function": map[string]any{
					"arguments": call.ArgumentsJSON,
				},
			},
		}}, nil)
	}
	finishReason := "stop"
	if len(step.ToolCalls) > 0 {
		finishReason = "tool_calls"
	}
	if step.StopReason != "" {
		finishReason = step.StopReason
	}
	writeChunk(map[string]any{}, finishReason)
	if includeUsage {
		writeChatUsageChunk(sse, chunkID, created, model, step)
	}
	sse.writeFrame("", "[DONE]")
}

func writeChatUsageChunk(sse *sseWriter, chunkID string, created int64, model string, step MockLLMStep) {
	outputTokens := 8 + len(step.ToolCalls)
	if outputTokens < 8 {
		outputTokens = 8
	}
	sse.write("", map[string]any{
		"id":                 chunkID,
		"object":             "chat.completion.chunk",
		"created":            created,
		"model":              model,
		"system_fingerprint": "fp_mock",
		"choices":            []any{},
		"usage": map[string]any{
			"prompt_tokens":     12,
			"completion_tokens": outputTokens,
			"total_tokens":      12 + outputTokens,
		},
	})
}

func (s *sseWriter) writeAnthropicEvent(event string, payload map[string]any) {
	if s.err != nil {
		return
	}
	payload["type"] = event
	s.write(event, payload)
}

func streamAnthropicMessages(sse *sseWriter, model string, step MockLLMStep) {
	sse.writeAnthropicEvent("message_start", map[string]any{
		"message": map[string]any{
			"id":            "msg_mock",
			"type":          "message",
			"role":          "assistant",
			"model":         model,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage": map[string]any{
				"input_tokens":  10,
				"output_tokens": 0,
			},
		},
	})
	blockIndex := 0
	if step.Reasoning != "" {
		sse.writeAnthropicThinkingBlock(blockIndex, step.Reasoning)
		blockIndex++
	}
	if step.Text != "" {
		sse.writeAnthropicTextBlock(blockIndex, step.Text)
		blockIndex++
	}
	for _, call := range step.ToolCalls {
		sse.writeAnthropicToolBlock(blockIndex, call)
		blockIndex++
	}
	stopReason := "end_turn"
	if len(step.ToolCalls) > 0 {
		stopReason = "tool_use"
	}
	if step.StopReason != "" {
		stopReason = step.StopReason
	}
	sse.writeAnthropicEvent("message_delta", map[string]any{
		"delta": map[string]any{
			"stop_reason":   stopReason,
			"stop_sequence": nil,
		},
		"usage": map[string]any{"output_tokens": 20},
	})
	sse.writeAnthropicEvent("message_stop", map[string]any{})
}

func (s *sseWriter) writeAnthropicThinkingBlock(index int, reasoning string) {
	s.writeAnthropicEvent("content_block_start", map[string]any{
		"index": index,
		"content_block": map[string]any{
			"type":      "thinking",
			"thinking":  "",
			"signature": "",
		},
	})
	s.writeAnthropicEvent("content_block_delta", map[string]any{
		"index": index,
		"delta": map[string]any{
			"type":     "thinking_delta",
			"thinking": reasoning,
		},
	})
	s.writeAnthropicEvent("content_block_delta", map[string]any{
		"index": index,
		"delta": map[string]any{
			"type":      "signature_delta",
			"signature": mockAnthropicThinkingSignature,
		},
	})
	s.writeAnthropicEvent("content_block_stop", map[string]any{"index": index})
}

func (s *sseWriter) writeAnthropicTextBlock(index int, text string) {
	s.writeAnthropicEvent("content_block_start", map[string]any{
		"index": index,
		"content_block": map[string]any{
			"type": "text",
			"text": "",
		},
	})
	s.writeAnthropicEvent("content_block_delta", map[string]any{
		"index": index,
		"delta": map[string]any{
			"type": "text_delta",
			"text": text,
		},
	})
	s.writeAnthropicEvent("content_block_stop", map[string]any{"index": index})
}

func (s *sseWriter) writeAnthropicToolBlock(index int, call MockToolCall) {
	s.writeAnthropicEvent("content_block_start", map[string]any{
		"index": index,
		"content_block": map[string]any{
			"type":  "tool_use",
			"id":    call.ID,
			"name":  call.Name,
			"input": map[string]any{},
		},
	})
	s.writeAnthropicEvent("content_block_delta", map[string]any{
		"index": index,
		"delta": map[string]any{
			"type":         "input_json_delta",
			"partial_json": call.ArgumentsJSON,
		},
	})
	s.writeAnthropicEvent("content_block_stop", map[string]any{"index": index})
}
