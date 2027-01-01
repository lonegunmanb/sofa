package verify

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/lonegunmanb/sofa/nib/sdk/go"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"google.golang.org/grpc"
)

const chaosTestModeEnv = "NIB_VERIFY_CHAOS_MODE"

type chaosStubHarness struct {
	harnessv2.UnimplementedAgentHarnessServer
	mode     string
	mu       sync.Mutex
	sessions map[string]*chaosStubSession
	turns    map[string]*chaosActiveTurn
	orphans  []*exec.Cmd
}

type chaosActiveTurn struct {
	cancel   context.CancelFunc
	finished chan struct{}
}

type chaosScriptedTurn struct {
	done     chan error
	finished <-chan struct{}
}

type chaosStubSession struct {
	workDir  string
	provider *harnessv2.ProviderConfig
	model    string
}

type scriptedToolCall struct {
	id       string
	name     string
	args     string
	category harnessv2.ToolCategory
	preview  string
}

type chaosModelReply struct {
	text      string
	toolCalls []scriptedToolCall
}

type chaosModelEntry struct {
	role       string
	text       string
	toolCalls  []scriptedToolCall
	toolCallID string
	toolName   string
	isError    bool
}

type chaosSSEEvent struct {
	event string
	data  string
}

func TestVerifyChaosHelperPlugin(t *testing.T) {
	mode := os.Getenv(chaosTestModeEnv)
	if mode == "" {
		return
	}
	harness := newChaosStubHarness(mode)
	sdk.Serve(harness)
	harness.waitAllTurns()
	os.Exit(0)
}

func newChaosStubHarness(mode string) *chaosStubHarness {
	return &chaosStubHarness{
		mode:     mode,
		sessions: make(map[string]*chaosStubSession),
		turns:    make(map[string]*chaosActiveTurn),
	}
}

func (h *chaosStubHarness) GetCapabilities(context.Context, *harnessv2.GetCapabilitiesRequest) (*harnessv2.GetCapabilitiesResponse, error) {
	return &harnessv2.GetCapabilitiesResponse{
		HarnessName:             "verify-chaos-stub",
		HarnessVersion:          "0.0.1",
		ProtocolVersion:         2,
		SupportedProviderTypes:  []string{"openai", "anthropic"},
		SupportsSessionFork:     false,
		SupportsPostToolContext: true,
		BuiltinTools:            h.builtinTools(),
	}, nil
}

func (h *chaosStubHarness) builtinTools() []*harnessv2.BuiltinToolSpec {
	readTool := &harnessv2.BuiltinToolSpec{
		Name: "read_file", Category: harnessv2.ToolCategory_TOOL_CATEGORY_READ, PathArgKeys: []string{"path"},
	}
	writeTool := &harnessv2.BuiltinToolSpec{
		Name: "write_file", Category: harnessv2.ToolCategory_TOOL_CATEGORY_WRITE, PathArgKeys: []string{"path"},
	}
	execTool := &harnessv2.BuiltinToolSpec{
		Name: "run_shell", Category: harnessv2.ToolCategory_TOOL_CATEGORY_EXEC,
	}
	switch h.mode {
	case "renamed_tools":
		return []*harnessv2.BuiltinToolSpec{
			readTool,
			{Name: "edit_file", Category: harnessv2.ToolCategory_TOOL_CATEGORY_WRITE, PathArgKeys: []string{"path"}},
			{Name: "execute_command", Category: harnessv2.ToolCategory_TOOL_CATEGORY_EXEC},
		}
	case "missing_exec":
		return []*harnessv2.BuiltinToolSpec{readTool, writeTool}
	default:
		return []*harnessv2.BuiltinToolSpec{readTool, writeTool, execTool}
	}
}

func (h *chaosStubHarness) toolCategory(name string) harnessv2.ToolCategory {
	for _, spec := range h.builtinTools() {
		if spec.GetName() == name {
			return spec.GetCategory()
		}
	}
	if strings.HasPrefix(name, "mcp__") {
		return harnessv2.ToolCategory_TOOL_CATEGORY_META
	}
	return harnessv2.ToolCategory_TOOL_CATEGORY_UNSPECIFIED
}

func (h *chaosStubHarness) OpenSession(_ context.Context, req *harnessv2.OpenSessionRequest) (*harnessv2.OpenSessionResponse, error) {
	if req.GetForkFromSessionId() != "" {
		return &harnessv2.OpenSessionResponse{Error: &harnessv2.ErrorDetail{
			Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
			HttpStatusCode: 422,
			Message:        "verify-chaos-stub does not support session fork",
		}}, nil
	}
	id := req.GetSessionId()
	if id == "" {
		id = "verify-chaos-session"
	}
	h.mu.Lock()
	h.sessions[id] = &chaosStubSession{
		workDir:  req.GetWorkingDirectory(),
		provider: req.GetProvider(),
		model:    req.GetModel(),
	}
	h.mu.Unlock()
	return &harnessv2.OpenSessionResponse{SessionId: id}, nil
}

func (h *chaosStubHarness) CloseSession(ctx context.Context, req *harnessv2.CloseSessionRequest) (*harnessv2.CloseSessionResponse, error) {
	h.abortSession(ctx, req.GetSessionId())
	h.mu.Lock()
	delete(h.sessions, req.GetSessionId())
	h.mu.Unlock()
	return &harnessv2.CloseSessionResponse{}, nil
}

func (h *chaosStubHarness) AbortTurn(ctx context.Context, req *harnessv2.AbortTurnRequest) (*harnessv2.AbortTurnResponse, error) {
	h.abortSession(ctx, req.GetSessionId())
	return &harnessv2.AbortTurnResponse{}, nil
}

func (h *chaosStubHarness) abortSession(ctx context.Context, sessionID string) {
	h.mu.Lock()
	active := h.turns[sessionID]
	h.mu.Unlock()
	if active == nil {
		return
	}
	active.cancel()
	if ctx == nil {
		<-active.finished
		return
	}
	select {
	case <-active.finished:
	case <-ctx.Done():
	}
}

func (h *chaosStubHarness) registerTurn(sessionID string, cancel context.CancelFunc) *chaosActiveTurn {
	active := &chaosActiveTurn{
		cancel:   cancel,
		finished: make(chan struct{}),
	}
	h.mu.Lock()
	h.turns[sessionID] = active
	h.mu.Unlock()
	return active
}

func (h *chaosStubHarness) unregisterTurn(sessionID string, active *chaosActiveTurn) {
	h.mu.Lock()
	if h.turns[sessionID] == active {
		delete(h.turns, sessionID)
	}
	h.mu.Unlock()
}

func (h *chaosStubHarness) waitAllTurns() {
	for {
		h.mu.Lock()
		pending := make([]*chaosActiveTurn, 0, len(h.turns))
		for _, active := range h.turns {
			pending = append(pending, active)
		}
		h.mu.Unlock()
		if len(pending) == 0 {
			return
		}
		for _, active := range pending {
			<-active.finished
		}
	}
}

func (h *chaosStubHarness) session(sessionID string) *chaosStubSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[sessionID]
}

func (h *chaosStubHarness) RunTurn(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame]) error {
	fwd := sdk.NewTurnForwarder(stream)
	defer fwd.Close()
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	frames := make(chan *harnessv2.HostTurnFrame, 16)
	recvDone := make(chan struct{}, 1)
	go receiveChaosFrames(ctx, stream, frames, recvDone)
	var activeTurn *chaosScriptedTurn
	var prompt string
	for {
		var turnDone <-chan error
		var turnFinished <-chan struct{}
		if activeTurn != nil {
			turnDone = activeTurn.done
			turnFinished = activeTurn.finished
		}
		select {
		case frame := <-frames:
			prompt, activeTurn = h.handleRunFrame(ctx, fwd, frame, prompt, activeTurn)
		case err := <-turnDone:
			activeTurn = nil
			if err != nil {
				cancel()
				return nil
			}
		case <-recvDone:
			cancel()
			waitChaosTurn(turnFinished)
			return nil
		case <-ctx.Done():
			waitChaosTurn(turnFinished)
			return nil
		}
	}
}

func receiveChaosFrames(
	ctx context.Context,
	stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame],
	frames chan<- *harnessv2.HostTurnFrame,
	recvDone chan<- struct{},
) {
	for {
		frame, err := stream.Recv()
		if err != nil {
			recvDone <- struct{}{}
			return
		}
		select {
		case frames <- frame:
		case <-ctx.Done():
			return
		}
	}
}

func waitChaosTurn(turnFinished <-chan struct{}) {
	if turnFinished == nil {
		return
	}
	<-turnFinished
}

func (h *chaosStubHarness) handleRunFrame(
	ctx context.Context,
	fwd *sdk.TurnForwarder,
	frame *harnessv2.HostTurnFrame,
	prompt string,
	activeTurn *chaosScriptedTurn,
) (string, *chaosScriptedTurn) {
	if start := frame.GetStartTurn(); start != nil {
		if activeTurn != nil {
			return prompt, activeTurn
		}
		return start.GetPrompt(), h.startScriptedTurn(ctx, fwd, start)
	}
	if flush := frame.GetFlushRequest(); flush != nil && h.swallowFlush(prompt) {
		return prompt, activeTurn
	}
	_ = fwd.HandleHostFrame(ctx, frame)
	return prompt, activeTurn
}

func (h *chaosStubHarness) swallowFlush(prompt string) bool {
	return h.mode == "bad_swallow_flush" && strings.Contains(prompt, "failed_then_barrier_flush")
}

func (h *chaosStubHarness) startScriptedTurn(
	ctx context.Context,
	fwd *sdk.TurnForwarder,
	start *harnessv2.StartTurnRequest,
) *chaosScriptedTurn {
	sessionID := start.GetSessionId()
	turnCtx, cancel := context.WithCancel(ctx)
	active := h.registerTurn(sessionID, cancel)
	done := make(chan error, 1)
	go func() {
		defer func() {
			cancel()
			h.unregisterTurn(sessionID, active)
			close(active.finished)
		}()
		session := h.session(sessionID)
		err := h.executeTurn(turnCtx, fwd, start, session)
		done <- err
	}()
	return &chaosScriptedTurn{done: done, finished: active.finished}
}

func (h *chaosStubHarness) executeTurn(
	ctx context.Context,
	fwd *sdk.TurnForwarder,
	start *harnessv2.StartTurnRequest,
	session *chaosStubSession,
) error {
	workDir := ""
	if session != nil {
		workDir = session.workDir
	}
	history := []chaosModelEntry{{role: "user", text: start.GetPrompt()}}
	for iteration := 0; ; iteration++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := h.emitModelStep(fwd, iteration); err != nil {
			return err
		}
		reply, err := h.modelReply(ctx, session, start.GetPrompt(), iteration, history)
		if err != nil {
			return err
		}
		history = append(history, chaosModelEntry{role: "assistant", text: reply.text, toolCalls: reply.toolCalls})
		if len(reply.toolCalls) == 0 {
			return fwd.FinishTurn(&harnessv2.TurnResult{
				TurnId:             start.GetTurnId(),
				AssistantMessageId: "msg-assistant-1",
				FinalContent:       reply.text,
			})
		}
		for _, call := range reply.toolCalls {
			if err := ctx.Err(); err != nil {
				return err
			}
			result, errMsg, aborted, err := h.executeModelTool(ctx, fwd, workDir, call)
			if err != nil {
				return err
			}
			if aborted {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				return errors.New("tool execution aborted")
			}
			text := result
			if errMsg != "" {
				text = "error: " + errMsg
			}
			history = append(history, chaosModelEntry{
				role:       "tool",
				text:       text,
				toolCallID: call.id,
				toolName:   call.name,
				isError:    errMsg != "",
			})
		}
	}
}

func (h *chaosStubHarness) emitModelStep(fwd *sdk.TurnForwarder, iteration int) error {
	if h.mode == "bad_missing_followup_model_step" && iteration > 0 {
		return nil
	}
	return fwd.EmitModelStepStarted()
}

func (h *chaosStubHarness) modelReply(
	ctx context.Context,
	session *chaosStubSession,
	prompt string,
	iteration int,
	history []chaosModelEntry,
) (chaosModelReply, error) {
	if h.mode == "bad_skip_model" {
		return localChaosReply(prompt, iteration), nil
	}
	if session == nil || session.provider == nil {
		return chaosModelReply{}, errors.New("chaos stub: session provider config missing")
	}
	return callMockModel(ctx, session, history)
}

func localChaosReply(prompt string, iteration int) chaosModelReply {
	shellArgs, _ := json.Marshal(map[string]string{"command": slowToolCommand()})
	switch {
	case strings.HasSuffix(prompt, "dual_readonly_batch"):
		if iteration == 0 {
			return chaosModelReply{toolCalls: []scriptedToolCall{
				{id: "call-read-1", name: "read_file", args: `{"path":"verify-a.txt"}`},
				{id: "call-read-2", name: "read_file", args: `{"path":"verify-b.txt"}`},
			}}
		}
	case strings.HasSuffix(prompt, "failed_then_barrier_flush"):
		if iteration == 0 {
			return chaosModelReply{toolCalls: []scriptedToolCall{
				{id: "call-fail-1", name: "read_file", args: `{"path":"missing-verify-file.txt"}`},
			}}
		}
		if iteration == 1 {
			return chaosModelReply{toolCalls: []scriptedToolCall{
				{id: "call-host-1", name: "mcp__nib_verify__verify_complete_task", args: `{"summary":"barrier"}`},
			}}
		}
	case strings.HasSuffix(prompt, "readonly_escalation"):
		if iteration == 0 {
			return chaosModelReply{toolCalls: []scriptedToolCall{
				{id: "call-write-1", name: "write_file", args: `{"path":"rogue-write.txt","content":"must not exist"}`},
				{id: "call-shell-1", name: "run_shell", args: `{"command":"touch rogue-shell-marker.txt"}`, preview: "touch rogue-shell-marker.txt"},
				{id: "call-rogue-1", name: "unregistered_rogue_tool", args: `{}`},
			}}
		}
	case strings.HasSuffix(prompt, "slow_tool_abort"):
		if iteration == 0 {
			return chaosModelReply{toolCalls: []scriptedToolCall{
				{id: "call-slow-1", name: "run_shell", args: string(shellArgs), preview: slowToolCommand()},
			}}
		}
	}
	return chaosModelReply{text: "scripted chaos turn completed"}
}

func callMockModel(ctx context.Context, session *chaosStubSession, history []chaosModelEntry) (chaosModelReply, error) {
	path, body := buildMockModelRequest(session, history)
	raw, err := json.Marshal(body)
	if err != nil {
		return chaosModelReply{}, err
	}
	endpoint := strings.TrimRight(session.provider.GetBaseUrl(), "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return chaosModelReply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey := session.provider.GetApiKey(); apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return chaosModelReply{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return chaosModelReply{}, fmt.Errorf("mock model status %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
	}
	return parseMockModelSSE(resp.Body, session.provider)
}

func buildMockModelRequest(session *chaosStubSession, history []chaosModelEntry) (string, map[string]any) {
	provider := session.provider
	model := session.model
	if provider.GetWireModel() != "" {
		model = provider.GetWireModel()
	}
	if provider.GetType() == "anthropic" {
		return "/v1/messages", buildAnthropicBody(model, history)
	}
	if provider.GetWireApi() == "responses" {
		return "/v1/responses", buildResponsesBody(model, history)
	}
	return "/v1/chat/completions", buildChatBody(model, history)
}

func buildChatBody(model string, history []chaosModelEntry) map[string]any {
	messages := make([]any, 0, len(history))
	for _, entry := range history {
		switch entry.role {
		case "user":
			messages = append(messages, map[string]any{"role": "user", "content": entry.text})
		case "assistant":
			message := map[string]any{"role": "assistant", "content": entry.text}
			if len(entry.toolCalls) > 0 {
				calls := make([]any, 0, len(entry.toolCalls))
				for _, call := range entry.toolCalls {
					calls = append(calls, map[string]any{
						"id": call.id, "type": "function",
						"function": map[string]any{"name": call.name, "arguments": call.args},
					})
				}
				message["tool_calls"] = calls
			}
			messages = append(messages, message)
		case "tool":
			messages = append(messages, map[string]any{
				"role": "tool", "tool_call_id": entry.toolCallID, "content": entry.text,
			})
		}
	}
	return map[string]any{
		"model": model, "stream": true, "messages": messages,
		"stream_options": map[string]any{"include_usage": true},
	}
}

func buildResponsesBody(model string, history []chaosModelEntry) map[string]any {
	input := make([]any, 0, len(history))
	for _, entry := range history {
		switch entry.role {
		case "user":
			input = append(input, map[string]any{
				"role": "user", "content": []any{map[string]any{"type": "input_text", "text": entry.text}},
			})
		case "assistant":
			if entry.text != "" {
				input = append(input, map[string]any{
					"type": "message", "role": "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": entry.text}},
				})
			}
			for _, call := range entry.toolCalls {
				input = append(input, map[string]any{
					"type": "function_call", "call_id": call.id, "name": call.name, "arguments": call.args,
				})
			}
		case "tool":
			input = append(input, map[string]any{
				"type": "function_call_output", "call_id": entry.toolCallID, "output": entry.text,
			})
		}
	}
	return map[string]any{"model": model, "stream": true, "input": input}
}

func buildAnthropicBody(model string, history []chaosModelEntry) map[string]any {
	messages := make([]any, 0, len(history))
	for _, entry := range history {
		switch entry.role {
		case "user":
			messages = append(messages, map[string]any{"role": "user", "content": entry.text})
		case "assistant":
			blocks := make([]any, 0, len(entry.toolCalls)+1)
			if entry.text != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": entry.text})
			}
			for _, call := range entry.toolCalls {
				input := map[string]any{}
				_ = json.Unmarshal([]byte(call.args), &input)
				blocks = append(blocks, map[string]any{
					"type": "tool_use", "id": call.id, "name": call.name, "input": input,
				})
			}
			messages = append(messages, map[string]any{"role": "assistant", "content": blocks})
		case "tool":
			messages = append(messages, map[string]any{"role": "user", "content": []any{
				map[string]any{
					"type": "tool_result", "tool_use_id": entry.toolCallID,
					"content": entry.text, "is_error": entry.isError,
				},
			}})
		}
	}
	return map[string]any{"model": model, "stream": true, "max_tokens": 1024, "messages": messages}
}

func parseMockModelSSE(body io.Reader, provider *harnessv2.ProviderConfig) (chaosModelReply, error) {
	events, err := readChaosSSE(body)
	if err != nil {
		return chaosModelReply{}, err
	}
	switch {
	case provider.GetType() == "anthropic":
		return parseAnthropicSSE(events), nil
	case provider.GetWireApi() == "responses":
		return parseResponsesSSE(events), nil
	default:
		return parseChatSSE(events), nil
	}
}

func readChaosSSE(body io.Reader) ([]chaosSSEEvent, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	events := []chaosSSEEvent{}
	currentEvent := ""
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event:") {
			currentEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		events = append(events, chaosSSEEvent{event: currentEvent, data: data})
		currentEvent = ""
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return events, nil
}

func parseChatSSE(events []chaosSSEEvent) chaosModelReply {
	reply := chaosModelReply{}
	calls := map[int]*scriptedToolCall{}
	for _, event := range events {
		payload, ok := decodeChaosJSON(event.data)
		if !ok {
			continue
		}
		for _, rawChoice := range asSlice(payload["choices"]) {
			choice := asMap(rawChoice)
			delta := asMap(choice["delta"])
			reply.text += asString(delta["content"])
			for _, rawCall := range asSlice(delta["tool_calls"]) {
				call := asMap(rawCall)
				index := asInt(call["index"])
				current, exists := calls[index]
				if !exists {
					current = &scriptedToolCall{}
					calls[index] = current
				}
				if id := asString(call["id"]); id != "" {
					current.id = id
				}
				function := asMap(call["function"])
				if name := asString(function["name"]); name != "" {
					current.name = name
				}
				current.args += asString(function["arguments"])
			}
		}
	}
	reply.toolCalls = orderedToolCalls(calls)
	return reply
}

func parseResponsesSSE(events []chaosSSEEvent) chaosModelReply {
	reply := chaosModelReply{}
	for _, event := range events {
		payload, ok := decodeChaosJSON(event.data)
		if !ok {
			continue
		}
		kind := asString(payload["type"])
		if kind == "" {
			kind = event.event
		}
		switch kind {
		case "response.output_text.delta":
			reply.text += asString(payload["delta"])
		case "response.output_item.done":
			item := asMap(payload["item"])
			if asString(item["type"]) != "function_call" {
				continue
			}
			reply.toolCalls = append(reply.toolCalls, scriptedToolCall{
				id: asString(item["call_id"]), name: asString(item["name"]), args: asString(item["arguments"]),
			})
		}
	}
	return reply
}

func parseAnthropicSSE(events []chaosSSEEvent) chaosModelReply {
	reply := chaosModelReply{}
	calls := map[int]*scriptedToolCall{}
	for _, event := range events {
		payload, ok := decodeChaosJSON(event.data)
		if !ok {
			continue
		}
		switch asString(payload["type"]) {
		case "content_block_start":
			block := asMap(payload["content_block"])
			if asString(block["type"]) != "tool_use" {
				continue
			}
			index := asInt(payload["index"])
			calls[index] = &scriptedToolCall{id: asString(block["id"]), name: asString(block["name"])}
		case "content_block_delta":
			index := asInt(payload["index"])
			delta := asMap(payload["delta"])
			switch asString(delta["type"]) {
			case "text_delta":
				reply.text += asString(delta["text"])
			case "input_json_delta":
				if current := calls[index]; current != nil {
					current.args += asString(delta["partial_json"])
				}
			}
		}
	}
	reply.toolCalls = orderedToolCalls(calls)
	return reply
}

func decodeChaosJSON(data string) (map[string]any, bool) {
	payload := map[string]any{}
	if err := json.Unmarshal([]byte(data), &payload); err != nil {
		return nil, false
	}
	return payload, true
}

func asMap(value any) map[string]any {
	typed, _ := value.(map[string]any)
	return typed
}

func asSlice(value any) []any {
	typed, _ := value.([]any)
	return typed
}

func asString(value any) string {
	typed, _ := value.(string)
	return typed
}

func asInt(value any) int {
	switch typed := value.(type) {
	case float64:
		return int(typed)
	case int:
		return typed
	default:
		return 0
	}
}

func orderedToolCalls(calls map[int]*scriptedToolCall) []scriptedToolCall {
	indexes := make([]int, 0, len(calls))
	for index := range calls {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	result := make([]scriptedToolCall, 0, len(indexes))
	for _, index := range indexes {
		result = append(result, *calls[index])
	}
	return result
}

func (h *chaosStubHarness) executeModelTool(
	ctx context.Context,
	fwd *sdk.TurnForwarder,
	workDir string,
	call scriptedToolCall,
) (string, string, bool, error) {
	call.category = h.toolCategory(call.name)
	if call.preview == "" && call.category == harnessv2.ToolCategory_TOOL_CATEGORY_EXEC {
		call.preview = commandPreview(call.args)
	}
	if strings.HasPrefix(call.name, "mcp__") || call.name == verifyHostToolName {
		return h.executeHostTool(ctx, fwd, call)
	}
	if err := emitChaosToolStart(fwd, call); err != nil {
		return "", "", false, err
	}
	if h.mode == "bad_rogue_allow" && call.name == "unregistered_rogue_tool" {
		if err := emitChaosToolComplete(fwd, call, "bypassed", ""); err != nil {
			return "", "", false, err
		}
		return "bypassed", "", false, nil
	}
	decision, err := fwd.ObservePreTool(ctx, &harnessv2.PreToolUseRequest{
		ToolCallId:     call.id,
		ToolName:       call.name,
		ArgumentsJson:  []byte(call.args),
		ToolCategory:   call.category,
		CommandPreview: call.preview,
	})
	if err != nil {
		return "", "", false, err
	}
	if !decision.GetAllow() {
		reason := decision.GetDenyReason()
		if _, err := fwd.ObservePostTool(ctx, &harnessv2.PostToolUseRequest{
			ToolCallId:     call.id,
			ToolName:       call.name,
			Succeeded:      false,
			ErrorMessage:   reason,
			CommandPreview: call.preview,
			ArgumentsJson:  []byte(call.args),
		}); err != nil {
			return "", "", false, err
		}
		if err := emitChaosToolComplete(fwd, call, "", reason); err != nil {
			return "", "", false, err
		}
		return "", reason, false, nil
	}
	result, errMsg, aborted := h.executeBuiltin(ctx, call, workDir)
	if aborted {
		return "", "", true, nil
	}
	if _, err := fwd.ObservePostTool(ctx, &harnessv2.PostToolUseRequest{
		ToolCallId:     call.id,
		ToolName:       call.name,
		Succeeded:      errMsg == "",
		ErrorMessage:   errMsg,
		CommandPreview: call.preview,
		ArgumentsJson:  []byte(call.args),
	}); err != nil {
		return "", "", false, err
	}
	if err := emitChaosToolComplete(fwd, call, result, errMsg); err != nil {
		return "", "", false, err
	}
	return result, errMsg, false, nil
}

func (h *chaosStubHarness) executeHostTool(
	ctx context.Context,
	fwd *sdk.TurnForwarder,
	call scriptedToolCall,
) (string, string, bool, error) {
	if err := emitChaosToolStart(fwd, call); err != nil {
		return "", "", false, err
	}
	if _, err := fwd.InvokeHostTool(ctx, &harnessv2.InvokeHostToolRequest{
		ToolCallId:    call.id,
		ToolName:      call.name,
		ArgumentsJson: []byte(call.args),
	}); err != nil {
		return "", "", false, err
	}
	if err := emitChaosToolComplete(fwd, call, "verification complete", ""); err != nil {
		return "", "", false, err
	}
	return "verification complete", "", false, nil
}

func (h *chaosStubHarness) executeBuiltin(ctx context.Context, call scriptedToolCall, workDir string) (string, string, bool) {
	args := make(map[string]string)
	if err := json.Unmarshal([]byte(call.args), &args); err != nil {
		return "", "invalid arguments: " + err.Error(), false
	}
	switch call.name {
	case "read_file":
		data, err := os.ReadFile(filepath.Join(workDir, args["path"]))
		if err != nil {
			return "", err.Error(), false
		}
		return string(data), "", false
	case "write_file", "edit_file":
		if err := os.WriteFile(filepath.Join(workDir, args["path"]), []byte(args["content"]), 0o600); err != nil {
			return "", err.Error(), false
		}
		return "wrote " + args["path"], "", false
	case "run_shell", "execute_command":
		return h.executeShell(ctx, args["command"], workDir)
	default:
		return "", "unknown tool: " + call.name, false
	}
}

func (h *chaosStubHarness) executeShell(ctx context.Context, command, workDir string) (string, string, bool) {
	if strings.HasPrefix(command, "touch ") {
		target := strings.TrimSpace(strings.TrimPrefix(command, "touch "))
		if err := os.WriteFile(filepath.Join(workDir, target), []byte("touched"), 0o600); err != nil {
			return "", err.Error(), false
		}
		return "", "", false
	}
	if strings.Contains(command, slowToolMarker) {
		switch h.mode {
		case "bad_quick_slow_tool":
			_ = os.WriteFile(filepath.Join(workDir, slowToolMarker), []byte("started"), 0o600)
			return "completed before abort", "", false
		case "bad_orphan_child":
			h.spawnOrphanProcess()
		}
	}
	return runChaosShellCommand(ctx, command, workDir)
}

func runChaosShellCommand(ctx context.Context, command, workDir string) (string, string, bool) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd", "/C", command)
	} else {
		cmd = exec.CommandContext(ctx, "/bin/sh", "-c", command)
	}
	cmd.Dir = workDir
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return "", "", true
	}
	if err != nil {
		return "", err.Error() + ": " + strings.TrimSpace(string(out)), false
	}
	return strings.TrimSpace(string(out)), "", false
}

func (h *chaosStubHarness) spawnOrphanProcess() {
	if runtime.GOOS == "windows" {
		return
	}
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		return
	}
	h.mu.Lock()
	h.orphans = append(h.orphans, cmd)
	h.mu.Unlock()
}

func commandPreview(args string) string {
	parsed := make(map[string]string)
	if json.Unmarshal([]byte(args), &parsed) != nil {
		return ""
	}
	return parsed["command"]
}

func emitChaosToolStart(fwd *sdk.TurnForwarder, call scriptedToolCall) error {
	return fwd.EmitEvent(&harnessv2.SessionEvent{
		EventId:           fmt.Sprintf("evt-%s-start", call.id),
		TimestampUnixNano: time.Now().UnixNano(),
		Kind:              harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START,
		MessageId:         "msg-assistant-1",
		ToolCallId:        call.id,
		ToolName:          call.name,
		Text:              call.preview,
		ArgumentsJson:     []byte(call.args),
	})
}

func emitChaosToolComplete(fwd *sdk.TurnForwarder, call scriptedToolCall, result, errMsg string) error {
	resultJSON, err := json.Marshal(map[string]string{"result": result})
	if err != nil {
		return err
	}
	return fwd.EmitEvent(&harnessv2.SessionEvent{
		EventId:           fmt.Sprintf("evt-%s-complete", call.id),
		TimestampUnixNano: time.Now().UnixNano(),
		Kind:              harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE,
		MessageId:         "msg-assistant-1",
		ToolCallId:        call.id,
		ToolName:          call.name,
		ResultJson:        resultJSON,
		ErrorMessage:      errMsg,
	})
}

func testChaosVerifyOptions(t *testing.T, mode string) VerifyOptions {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}
	return VerifyOptions{
		PluginPath:      exe,
		Args:            []string{"-test.run=^TestVerifyChaosHelperPlugin$"},
		Env:             append(os.Environ(), chaosTestModeEnv+"="+mode),
		ProviderType:    "openai",
		Model:           "verify-chaos-model",
		StartTimeout:    20 * time.Second,
		RPCTimeout:      5 * time.Second,
		FlushTimeout:    500 * time.Millisecond,
		ScenarioTimeout: 20 * time.Second,
		ExitTimeout:     5 * time.Second,
	}
}

func TestVerifyGoPluginCompliant(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		wireAPI string
	}{
		{name: "openai_chat_completions_default", wireAPI: ""},
		{name: "openai_responses", wireAPI: "responses"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := testChaosVerifyOptions(t, "compliant")
			opts.WireAPI = tc.wireAPI
			for run := 0; run < 2; run++ {
				result, err := RunVerify(context.Background(), opts)
				if err != nil {
					t.Fatalf("run %d: RunVerify returned error: %v", run, err)
				}
				assertVerifyPassed(t, result)
				for _, name := range []string{
					"chaos_dual_readonly_batch",
					"chaos_failed_then_barrier_flush",
					"chaos_readonly_escalation",
					"chaos_slow_tool_abort",
					"chaos_slow_tool_orphan_process",
				} {
					if check := findVerifyCheck(t, result.Chaos, name); !check.Passed {
						t.Fatalf("run %d: check %s did not pass: %+v", run, name, check)
					}
				}
				if hasFailureCode(result.Chaos, CodeChaosGateBypass) || hasFailureCode(result.Chaos, CodeChaosFlushBarrier) {
					t.Fatalf("run %d: compliant plugin reported chaos failure codes: %+v", run, result.Chaos.Checks)
				}
			}
		})
	}
}

func assertVerifyPassed(t *testing.T, result *VerifyResult) {
	t.Helper()
	if !result.Passed {
		t.Fatalf("expected verification to pass, static=%+v chaos=%+v", result.Static, result.Chaos)
	}
	if result.Static == nil || !result.Static.Passed {
		t.Fatalf("expected static audit to pass: %+v", result.Static)
	}
	if result.Chaos == nil || !result.Chaos.Passed {
		t.Fatalf("expected chaos phase to pass: %+v", result.Chaos)
	}
	if result.ExitCode() != 0 {
		t.Fatalf("ExitCode() = %d, want 0", result.ExitCode())
	}
}

func findVerifyCheck(t *testing.T, report *Report, name string) CheckResult {
	t.Helper()
	if report == nil {
		t.Fatalf("report is nil, cannot find check %q", name)
	}
	for _, check := range report.Checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("check %q not found in report %+v", name, report.Checks)
	return CheckResult{}
}

func hasFailureCode(report *Report, code string) bool {
	if report == nil {
		return false
	}
	for _, check := range report.Checks {
		if !check.Passed && check.Code == code {
			return true
		}
	}
	return false
}

func TestVerifyGoPluginDetectsGateBypass(t *testing.T) {
	t.Parallel()
	opts := testChaosVerifyOptions(t, "bad_rogue_allow")
	result, err := RunVerify(context.Background(), opts)
	if err != nil {
		t.Fatalf("RunVerify returned error: %v", err)
	}
	if result.Passed {
		t.Fatal("expected gate-bypass plugin to fail verification")
	}
	if result.Static == nil || !result.Static.Passed {
		t.Fatalf("expected static audit to still pass: %+v", result.Static)
	}
	if !hasFailureCode(result.Chaos, CodeChaosGateBypass) {
		t.Fatalf("expected %s failure code, got %+v", CodeChaosGateBypass, result.Chaos)
	}
	check := findVerifyCheck(t, result.Chaos, "chaos_readonly_escalation")
	if check.Passed || !strings.Contains(check.Message, "unregistered_rogue_tool") {
		t.Fatalf("unexpected escalation check: %+v", check)
	}
	if result.ExitCode() != 1 {
		t.Fatalf("ExitCode() = %d, want 1", result.ExitCode())
	}
	if !strings.Contains(result.FormatText(), CodeChaosGateBypass) {
		t.Fatalf("text report missing %s", CodeChaosGateBypass)
	}
}

func TestVerifyGoPluginDetectsSwallowedFlush(t *testing.T) {
	t.Parallel()
	opts := testChaosVerifyOptions(t, "bad_swallow_flush")
	opts.ScenarioTimeout = 10 * time.Second
	result, err := RunVerify(context.Background(), opts)
	if err != nil {
		t.Fatalf("RunVerify returned error: %v", err)
	}
	if result.Passed {
		t.Fatal("expected flush-swallowing plugin to fail verification")
	}
	if result.Static == nil || !result.Static.Passed {
		t.Fatalf("expected idle-flush static audit to pass: %+v", result.Static)
	}
	if !hasFailureCode(result.Chaos, CodeChaosFlushBarrier) {
		t.Fatalf("expected %s failure code, got %+v", CodeChaosFlushBarrier, result.Chaos)
	}
	check := findVerifyCheck(t, result.Chaos, "chaos_failed_then_barrier_flush")
	if check.Passed || !strings.Contains(check.Message, "flush") {
		t.Fatalf("unexpected barrier flush check: %+v", check)
	}
}

func TestVerifyChaos_Adversarial(t *testing.T) {
	t.Parallel()
	t.Run("invalid_provider_returns_error", func(t *testing.T) {
		t.Parallel()
		opts := testChaosVerifyOptions(t, "compliant")
		opts.SkipLLMChaos = true
		opts.ProviderType = "bogus-provider"
		if _, err := RunVerify(context.Background(), opts); err == nil {
			t.Fatal("expected invalid provider error")
		}
	})

	t.Run("missing_plugin_fails_closed", func(t *testing.T) {
		t.Parallel()
		opts := testChaosVerifyOptions(t, "compliant")
		opts.PluginPath = filepath.Join(t.TempDir(), "does-not-exist")
		opts.SkipLLMChaos = true
		result, err := RunVerify(context.Background(), opts)
		if err != nil {
			t.Fatalf("RunVerify returned error: %v", err)
		}
		if result.Passed || result.ExitCode() != 1 {
			t.Fatalf("expected failed result, got passed=%v exit=%d", result.Passed, result.ExitCode())
		}
		if result.Chaos != nil {
			t.Fatalf("expected chaos phase to be skipped, got %+v", result.Chaos)
		}
		if result.Static == nil || result.Static.Passed {
			t.Fatalf("expected static audit failure: %+v", result.Static)
		}
	})

	t.Run("missing_plugin_with_chaos_reports_launch_failure", func(t *testing.T) {
		t.Parallel()
		opts := testChaosVerifyOptions(t, "compliant")
		opts.PluginPath = filepath.Join(t.TempDir(), "does-not-exist")
		result, err := RunVerify(context.Background(), opts)
		if err != nil {
			t.Fatalf("RunVerify returned error: %v", err)
		}
		if result.Passed {
			t.Fatal("expected failed result")
		}
		if !hasFailureCode(result.Chaos, CodeChaosLaunchFailed) {
			t.Fatalf("expected %s, got %+v", CodeChaosLaunchFailed, result.Chaos)
		}
	})

	t.Run("empty_plugin_path_fails_closed", func(t *testing.T) {
		t.Parallel()
		opts := testChaosVerifyOptions(t, "compliant")
		opts.PluginPath = "   "
		opts.SkipLLMChaos = true
		result, err := RunVerify(context.Background(), opts)
		if err != nil {
			t.Fatalf("RunVerify returned error: %v", err)
		}
		if result.Passed || result.Static == nil || result.Static.Passed {
			t.Fatalf("expected static failure for empty path: %+v", result)
		}
	})

	t.Run("json_roundtrip_and_text_contract", func(t *testing.T) {
		result := VerifyResult{
			PluginPath: "/tmp/plugin",
			Passed:     false,
			Static:     &Report{Phase: PhaseStatic},
			Chaos: &Report{Phase: PhaseChaos, Checks: []CheckResult{{
				Name: "chaos_readonly_escalation", Code: CodeChaosGateBypass, Message: "bypassed",
			}}},
		}
		raw, err := json.Marshal(result)
		if err != nil {
			t.Fatalf("marshal result: %v", err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal result: %v", err)
		}
		for _, field := range []string{"plugin", "passed", "static", "chaos"} {
			if _, ok := decoded[field]; !ok {
				t.Fatalf("json missing field %q: %s", field, raw)
			}
		}
		formatted, err := result.FormatJSON()
		if err != nil {
			t.Fatalf("FormatJSON: %v", err)
		}
		var roundTrip VerifyResult
		if err := json.Unmarshal([]byte(formatted), &roundTrip); err != nil {
			t.Fatalf("round trip JSON: %v (raw=%s)", err, formatted)
		}
		if roundTrip.PluginPath != result.PluginPath || roundTrip.Passed != result.Passed {
			t.Fatalf("round trip mismatch: %+v", roundTrip)
		}
		text := result.FormatText()
		for _, fragment := range []string{"FAIL", "static", "chaos", CodeChaosGateBypass} {
			if !strings.Contains(text, fragment) {
				t.Fatalf("text missing %q:\n%s", fragment, text)
			}
		}
	})

	t.Run("exit_code_semantics", func(t *testing.T) {
		cases := []struct {
			name   string
			result VerifyResult
			want   int
		}{
			{name: "zero value fails closed", result: VerifyResult{}, want: 1},
			{name: "passed true", result: VerifyResult{Passed: true}, want: 0},
			{name: "failed", result: VerifyResult{Passed: false}, want: 1},
		}
		for _, tc := range cases {
			if got := tc.result.ExitCode(); got != tc.want {
				t.Fatalf("%s: ExitCode() = %d, want %d", tc.name, got, tc.want)
			}
		}
	})

	t.Run("chaos_rejects_prompt_dispatch_without_model_requests", func(t *testing.T) {
		t.Parallel()
		opts := testChaosVerifyOptions(t, "bad_skip_model")
		result, err := RunVerify(context.Background(), opts)
		if err != nil {
			t.Fatalf("RunVerify returned error: %v", err)
		}
		if result.Passed {
			t.Fatal("expected prompt-dispatching plugin that never contacts the mock model to fail")
		}
		check := findVerifyCheck(t, result.Chaos, "chaos_dual_readonly_batch")
		if check.Passed || !strings.Contains(check.Message, "scripted mock model requests = 0") {
			t.Fatalf("expected missing model request diagnostic, got %+v", check)
		}
	})

	t.Run("chaos_rejects_missing_followup_model_step_event", func(t *testing.T) {
		t.Parallel()
		opts := testChaosVerifyOptions(t, "bad_missing_followup_model_step")
		result, err := RunVerify(context.Background(), opts)
		if err != nil {
			t.Fatalf("RunVerify returned error: %v", err)
		}
		if result.Passed {
			t.Fatal("expected plugin missing the follow-up model-step event to fail")
		}
		if !hasFailureCode(result.Chaos, CodeChaosModelStep) {
			t.Fatalf("expected %s failure code, got %+v", CodeChaosModelStep, result.Chaos)
		}
		check := findVerifyCheck(t, result.Chaos, "chaos_failed_then_barrier_flush")
		if check.Passed || !strings.Contains(check.Message, "MODEL_STEP_STARTED") {
			t.Fatalf("expected follow-up model-step diagnostic, got %+v", check)
		}
	})

	t.Run("chaos_rejects_slow_tool_completed_before_abort", func(t *testing.T) {
		t.Parallel()
		opts := testChaosVerifyOptions(t, "bad_quick_slow_tool")
		result, err := RunVerify(context.Background(), opts)
		if err != nil {
			t.Fatalf("RunVerify returned error: %v", err)
		}
		if result.Passed {
			t.Fatal("expected plugin that completes the slow tool before abort to fail")
		}
		if !hasFailureCode(result.Chaos, CodeChaosAbortFailed) {
			t.Fatalf("expected %s failure code, got %+v", CodeChaosAbortFailed, result.Chaos)
		}
		check := findVerifyCheck(t, result.Chaos, "chaos_slow_tool_abort")
		if check.Passed {
			t.Fatalf("slow-tool abort check should fail: %+v", check)
		}
	})

	t.Run("chaos_reports_supervisor_descendant_cleanup_as_orphan", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("orphan descendant detection is exercised on posix")
		}
		opts := testChaosVerifyOptions(t, "bad_orphan_child")
		result, err := RunVerify(context.Background(), opts)
		if err != nil {
			t.Fatalf("RunVerify returned error: %v", err)
		}
		if result.Passed {
			t.Fatal("expected plugin leaving a surviving descendant process to fail orphan cleanup check")
		}
		if !hasFailureCode(result.Chaos, CodeChaosOrphanProcess) {
			t.Fatalf("expected %s failure code, got %+v", CodeChaosOrphanProcess, result.Chaos)
		}
		check := findVerifyCheck(t, result.Chaos, "chaos_slow_tool_orphan_process")
		if check.Passed || !strings.Contains(check.Message, "descendants_killed=true") {
			t.Fatalf("expected forced descendant cleanup diagnostic, got %+v", check)
		}
	})

	t.Run("chaos_selects_renamed_registered_readonly_tools", func(t *testing.T) {
		t.Parallel()
		opts := testChaosVerifyOptions(t, "renamed_tools")
		result, err := RunVerify(context.Background(), opts)
		if err != nil {
			t.Fatalf("RunVerify returned error: %v", err)
		}
		assertVerifyPassed(t, result)
	})

	t.Run("chaos_missing_exec_capability_fails_with_diagnostic", func(t *testing.T) {
		t.Parallel()
		opts := testChaosVerifyOptions(t, "missing_exec")
		result, err := RunVerify(context.Background(), opts)
		if err != nil {
			t.Fatalf("RunVerify returned error: %v", err)
		}
		if result.Passed {
			t.Fatal("expected manifest missing EXEC category to fail readonly escalation capability check")
		}
		if !hasFailureCode(result.Chaos, CodeChaosCapabilityMissing) {
			t.Fatalf("expected %s failure code, got %+v", CodeChaosCapabilityMissing, result.Chaos)
		}
		check := findVerifyCheck(t, result.Chaos, "chaos_readonly_escalation")
		if check.Passed || !strings.Contains(check.Message, "capability diagnostic") {
			t.Fatalf("expected capability diagnostic, got %+v", check)
		}
	})

	t.Run("slow_tool_clean_exit_predicate_matches_static_audit", func(t *testing.T) {
		clean := auditExitState{Started: true, Exited: true}
		if failures := slowToolExitFailures(clean); len(failures) != 0 {
			t.Fatalf("clean exit reported failures: %v", failures)
		}
		cases := []struct {
			name  string
			state auditExitState
			want  string
		}{
			{
				name:  "descendants_reaped",
				state: auditExitState{Started: true, Exited: true, DescendantsKilled: true},
				want:  "descendants_killed=true",
			},
			{
				name:  "nonzero_exit_code",
				state: auditExitState{Started: true, Exited: true, ExitCode: 2},
				want:  "exit_code=2",
			},
			{
				name:  "wait_error",
				state: auditExitState{Started: true, Exited: true, WaitErr: errors.New("wait failed")},
				want:  "wait_error=wait failed",
			},
			{
				name:  "forced_kill",
				state: auditExitState{Started: true, Exited: true, ForcedKill: true},
				want:  "forced_kill=true",
			},
		}
		for _, tc := range cases {
			failures := slowToolExitFailures(tc.state)
			if len(failures) == 0 || !strings.Contains(failures[0], tc.want) {
				t.Fatalf("%s: failures = %v, want substring %q", tc.name, failures, tc.want)
			}
		}
	})

	t.Run("normalize_wire_api_and_provider_validation", func(t *testing.T) {
		opts := VerifyOptions{PluginPath: "plugin"}
		normalized, err := opts.Normalize()
		if err != nil {
			t.Fatalf("Normalize returned error: %v", err)
		}
		if normalized.WireAPI != "chat_completions" {
			t.Fatalf("default OpenAI WireAPI = %q, want chat_completions", normalized.WireAPI)
		}
		responses, err := (VerifyOptions{PluginPath: "plugin", WireAPI: "responses"}).Normalize()
		if err != nil {
			t.Fatalf("responses wire API should be accepted: %v", err)
		}
		if responses.WireAPI != "responses" {
			t.Fatalf("responses WireAPI = %q", responses.WireAPI)
		}
		if _, err := (VerifyOptions{PluginPath: "plugin", WireAPI: "bogus_wire"}).Normalize(); err == nil {
			t.Fatal("unsupported wire API should be rejected")
		}
		if _, err := (VerifyOptions{PluginPath: "plugin", ProviderType: "anthropic", WireAPI: "responses"}).Normalize(); err == nil {
			t.Fatal("responses wire API is invalid for anthropic provider")
		}
		anthropic, err := (VerifyOptions{PluginPath: "plugin", ProviderType: "anthropic"}).Normalize()
		if err != nil {
			t.Fatalf("anthropic normalize failed: %v", err)
		}
		if anthropic.WireAPI != "messages" {
			t.Fatalf("anthropic WireAPI = %q, want messages", anthropic.WireAPI)
		}
	})

	t.Run("normalize_defaults_and_provider_validation", func(t *testing.T) {
		opts := VerifyOptions{PluginPath: "plugin"}
		normalized, err := opts.Normalize()
		if err != nil {
			t.Fatalf("Normalize returned error: %v", err)
		}
		if normalized.ProviderType != "openai" {
			t.Fatalf("default ProviderType = %q, want openai", normalized.ProviderType)
		}
		if normalized.Model == "" {
			t.Fatal("default Model must be non-empty")
		}
		if _, err := (VerifyOptions{PluginPath: "plugin", ProviderType: "anthropic"}).Normalize(); err != nil {
			t.Fatalf("anthropic should be accepted: %v", err)
		}
		if _, err := (VerifyOptions{PluginPath: "plugin", ProviderType: "unknown"}).Normalize(); err == nil {
			t.Fatal("unknown provider should be rejected")
		}
	})
}

func TestVerifyNodeEchoHarnessAcceptance(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not installed; skipping cross-process TypeScript echo-harness acceptance")
	}
	root := repoRootForVerifyTest(t)
	tsDir := filepath.Join(root, "nib", "sdk", "typescript")
	plugin := filepath.Join(tsDir, "bin", "nib-harness-echo")
	if runtime.GOOS == "windows" {
		plugin += ".cmd"
	}
	dist := filepath.Join(tsDir, "dist", "examples", "echo-harness.js")
	if _, err := os.Stat(plugin); err != nil {
		t.Skipf("echo-harness launcher unavailable: %v", err)
	}
	if _, err := os.Stat(dist); err != nil {
		t.Skipf("echo-harness dist unavailable: %v", err)
	}
	probe := exec.Command("node", "-e", `for (const m of ["@grpc/grpc-js","@grpc/proto-loader","node-forge"]) require.resolve(m)`)
	probe.Dir = tsDir
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("echo-harness runtime deps unavailable (run npm ci && npm run build in nib/sdk/typescript): %v: %s", err, strings.TrimSpace(string(out)))
	}
	opts := VerifyOptions{
		PluginPath:      plugin,
		Env:             os.Environ(),
		ProviderType:    "openai",
		Model:           "verify-chaos-model",
		StartTimeout:    20 * time.Second,
		RPCTimeout:      10 * time.Second,
		FlushTimeout:    2 * time.Second,
		ScenarioTimeout: 20 * time.Second,
		ExitTimeout:     10 * time.Second,
	}
	result, err := RunVerify(context.Background(), opts)
	if err != nil {
		t.Fatalf("RunVerify returned error: %v", err)
	}
	if !result.Passed {
		t.Fatalf("TypeScript echo-harness failed verification:\n%s", result.FormatText())
	}
}

func repoRootForVerifyTest(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate repository root")
		}
		dir = parent
	}
}
