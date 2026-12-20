package runtime

// TODO(slice-251): delete this transitional v1 bridge once all plugins speak nib.harness.v2.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

// GRPCSession implements Session over AgentHarness gRPC.
type GRPCSession struct {
	id                     string
	client                 harnessv1.AgentHarnessClient
	generation             uint64
	preToolUseHook         PreToolUseHook
	preToolUseRewriteHook  PreToolUseRewriteHook
	postToolUseHook        PostToolUseHook
	postToolUseContextHook PostToolUseContextHook
	toolHandlers           map[string]ToolHandler

	turnMu       sync.Mutex
	activeTurnMu sync.Mutex
	activeTurnID string
}

var _ Session = (*GRPCSession)(nil)

type turnRunState struct {
	session *GRPCSession
	ctx     context.Context
	cancel  context.CancelFunc
	stream  harnessv1.AgentHarness_RunTurnClient
	onEvent func(Event)

	sendMu sync.Mutex
	wg     sync.WaitGroup

	toolCompleteMu sync.Mutex
	toolCompleted  map[string]bool

	sendErrMu    sync.Mutex
	firstSendErr error
}

func (s *turnRunState) send(frame *harnessv1.HostTurnFrame) error {
	// The frame is send-only, so normalizing it here is safe and covers every host message of
	// the turn in one place.
	sanitizeHostTurnFrame(frame)
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return s.stream.Send(frame)
}

func (s *turnRunState) closeSend() {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	_ = s.stream.CloseSend()
}

func (s *turnRunState) recordSendErr(err error) {
	if err == nil {
		return
	}
	s.sendErrMu.Lock()
	if s.firstSendErr == nil {
		s.firstSendErr = err
	}
	s.sendErrMu.Unlock()
	s.cancel()
}

func (s *turnRunState) takeSendErr() error {
	s.sendErrMu.Lock()
	defer s.sendErrMu.Unlock()
	return s.firstSendErr
}

func (s *turnRunState) receiveFailure(parentCtx context.Context, recvErr error) error {
	s.cancel()
	s.wg.Wait()
	if sendErr := s.takeSendErr(); sendErr != nil && parentCtx.Err() == nil {
		return sendErr
	}
	return recvErr
}

func (s *turnRunState) handleFrame(frame *harnessv1.PluginTurnFrame) (TurnSummary, bool, error) {
	switch p := frame.GetPayload().(type) {
	case *harnessv1.PluginTurnFrame_Event:
		if p.Event != nil {
			s.reconcileToolCompletionEvent(p.Event)
			if s.onEvent != nil {
				s.onEvent(fromProtoEvent(p.Event))
			}
		}
	case *harnessv1.PluginTurnFrame_PreToolUse:
		s.startPreToolUse(p.PreToolUse)
	case *harnessv1.PluginTurnFrame_PostToolUse:
		s.startPostToolUse(p.PostToolUse)
	case *harnessv1.PluginTurnFrame_InvokeHostTool:
		s.startInvokeHostTool(p.InvokeHostTool)
	case *harnessv1.PluginTurnFrame_TurnResult:
		summary, err := s.finishTurn(p.TurnResult)
		return summary, true, err
	}
	return TurnSummary{}, false, nil
}

// reconcileToolCompletionEvent is a fallback for plugins that emit a
// TOOL_EXECUTION_COMPLETE event but omit the PostToolUseRequest frame. A real
// PostToolUseRequest always takes precedence: it is never shadowed by this
// fallback, so the definitive Succeeded/ErrorMessage outcome still reaches the
// host hook even when the event arrives first (the gate applies any pending
// quota rollback when that definitive failure arrives). The hook runs
// synchronously on the Recv loop so the reservation is released before any
// subsequent frame in the same turn is processed.
func (s *turnRunState) reconcileToolCompletionEvent(event *harnessv1.SessionEvent) {
	if event.GetKind() != harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE {
		return
	}
	callID := strings.TrimSpace(event.GetToolCallId())
	if callID == "" {
		return
	}
	if s.session.findToolHandler(event.GetToolName()) != nil {
		// Host tools never traverse the PreToolUse/PostToolUse hooks.
		return
	}
	if !s.claimEventFallback(callID) {
		return
	}
	_, _ = s.session.invokePostToolHook(s.ctx, &harnessv1.PostToolUseRequest{
		HookCallId:   "event-" + callID,
		ToolCallId:   callID,
		ToolName:     event.GetToolName(),
		Succeeded:    strings.TrimSpace(event.GetErrorMessage()) == "",
		ErrorMessage: event.GetErrorMessage(),
	})
}

// claimEventFallback marks callID as handled by the event fallback. It returns
// false when a real PostToolUseRequest already ran the hook for callID.
func (s *turnRunState) claimEventFallback(callID string) bool {
	s.toolCompleteMu.Lock()
	defer s.toolCompleteMu.Unlock()
	if s.toolCompleted == nil {
		s.toolCompleted = make(map[string]bool)
	}
	if s.toolCompleted[callID] {
		return false
	}
	s.toolCompleted[callID] = true
	return true
}

func (s *turnRunState) startPreToolUse(req *harnessv1.PreToolUseRequest) {
	if req == nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		out := s.session.decidePreToolUse(s.ctx, req)
		err := s.send(&harnessv1.HostTurnFrame{
			Payload: &harnessv1.HostTurnFrame_PreToolUseDecision{
				PreToolUseDecision: &harnessv1.PreToolUseDecision{
					HookCallId:            req.GetHookCallId(),
					Allow:                 out.Allow,
					DenyReason:            out.DenyReason,
					ModifiedArgumentsJson: append([]byte(nil), out.ModifiedArgumentsJSON...),
					AdditionalContext:     out.AdditionalContext,
				},
			},
		})
		s.recordSendErr(err)
	}()
}

func (s *turnRunState) startPostToolUse(req *harnessv1.PostToolUseRequest) {
	if req == nil {
		return
	}
	s.toolCompleteMu.Lock()
	if s.toolCompleted == nil {
		s.toolCompleted = make(map[string]bool)
	}
	s.toolCompleted[strings.TrimSpace(req.GetToolCallId())] = true
	s.toolCompleteMu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		// The explicit PostToolUseRequest carries the definitive outcome and
		// always runs the hook, even if the event fallback fired first.
		additionalContext, _ := s.session.invokePostToolHook(s.ctx, req)
		err := s.send(&harnessv1.HostTurnFrame{
			Payload: &harnessv1.HostTurnFrame_PostToolUseAck{
				PostToolUseAck: &harnessv1.PostToolUseAck{
					HookCallId:        req.GetHookCallId(),
					AdditionalContext: additionalContext,
				},
			},
		})
		s.recordSendErr(err)
	}()
}

func (s *turnRunState) startInvokeHostTool(req *harnessv1.InvokeHostToolRequest) {
	if req == nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		err := s.send(&harnessv1.HostTurnFrame{
			Payload: &harnessv1.HostTurnFrame_InvokeHostToolResponse{
				InvokeHostToolResponse: s.session.invokeHostTool(s.ctx, req),
			},
		})
		s.recordSendErr(err)
	}()
}

func (s *turnRunState) finishTurn(tr *harnessv1.TurnResult) (TurnSummary, error) {
	s.wg.Wait()
	s.closeSend()
	if sendErr := s.takeSendErr(); sendErr != nil {
		return TurnSummary{}, sendErr
	}
	if tr == nil {
		return TurnSummary{}, errors.New("plugin returned empty turn_result")
	}
	if tr.GetError() != nil {
		return TurnSummary{}, fromProtoError(tr.GetError())
	}
	return TurnSummary{
		TurnID:             tr.GetTurnId(),
		AssistantMessageID: tr.GetAssistantMessageId(),
		FinalContent:       tr.GetFinalContent(),
	}, nil
}

func (s *GRPCSession) decidePreToolUse(ctx context.Context, req *harnessv1.PreToolUseRequest) PreToolUseOutput {
	if s.preToolUseHook == nil {
		return PreToolUseOutput{Allow: true}
	}
	input := PreToolUseInput{
		HookCallID:     req.GetHookCallId(),
		ToolCallID:     req.GetToolCallId(),
		ToolName:       req.GetToolName(),
		ArgumentsJSON:  append([]byte(nil), req.GetArgumentsJson()...),
		Category:       fromProtoToolCategory(req.GetToolCategory()),
		CommandPreview: req.GetCommandPreview(),
	}
	out, err := s.preToolUseHook(ctx, input)
	if err != nil {
		return PreToolUseOutput{Allow: false, DenyReason: err.Error()}
	}
	if out.Allow && len(out.ModifiedArgumentsJSON) > 0 && s.preToolUseRewriteHook != nil {
		s.preToolUseRewriteHook(ctx, input, append([]byte(nil), out.ModifiedArgumentsJSON...))
	}
	return out
}

// findToolHandler returns the host-managed handler for toolName, or nil when
// toolName is a non-host tool. Codex/Claude namespace host tool events with the
// "mcp__sofa__" prefix, so that prefix is stripped before the lookup.
func (s *GRPCSession) findToolHandler(toolName string) ToolHandler {
	name := strings.TrimSpace(toolName)
	name = strings.TrimPrefix(name, "mcp__sofa__")
	return s.toolHandlers[name]
}

func (s *GRPCSession) invokePostToolHook(ctx context.Context, req *harnessv1.PostToolUseRequest) (string, error) {
	input := PostToolUseInput{
		HookCallID:     req.GetHookCallId(),
		ToolCallID:     req.GetToolCallId(),
		ToolName:       req.GetToolName(),
		Succeeded:      req.GetSucceeded(),
		ErrorMessage:   req.GetErrorMessage(),
		CommandPreview: req.GetCommandPreview(),
		ExitCode:       req.GetExitCode(),
		HasExitCode:    req.GetHasExitCode(),
	}
	if s.postToolUseContextHook != nil {
		out, err := s.postToolUseContextHook(ctx, input)
		if err != nil {
			return "", err
		}
		return sandboxruntime.SanitizeProcessOutput(out.AdditionalContext), nil
	}
	if s.postToolUseHook != nil {
		return "", s.postToolUseHook(ctx, input)
	}
	return "", nil
}

// ID returns the effective session identifier.
func (s *GRPCSession) ID() string {
	return s.id
}

// SessionGeneration reports the opener plugin generation that created this session.
func (s *GRPCSession) SessionGeneration() uint64 {
	if s == nil {
		return 0
	}
	return s.generation
}

// RunTurn executes a single turn over the bidirectional RunTurn stream.
// At most one RunTurn stream is active per session at any time.
func (s *GRPCSession) RunTurn(ctx context.Context, prompt string, onEvent func(Event)) (TurnSummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.turnMu.Lock()
	defer s.turnMu.Unlock()

	turnID := "turn-" + uuid.NewString()
	s.setActiveTurnID(turnID)
	defer s.setActiveTurnID("")

	turnCtx, cancelTurn := context.WithCancel(ctx)
	defer cancelTurn()

	stream, err := s.client.RunTurn(turnCtx)
	if err != nil {
		return TurnSummary{}, err
	}

	state := &turnRunState{
		session: s,
		ctx:     turnCtx,
		cancel:  cancelTurn,
		stream:  stream,
		onEvent: onEvent,
	}

	if err := state.send(&harnessv1.HostTurnFrame{
		Payload: &harnessv1.HostTurnFrame_StartTurn{
			StartTurn: &harnessv1.StartTurnRequest{
				SessionId: s.id,
				TurnId:    turnID,
				Prompt:    prompt,
			},
		},
	}); err != nil {
		return TurnSummary{}, err
	}

	for {
		frame, recvErr := stream.Recv()
		if recvErr != nil {
			return TurnSummary{}, state.receiveFailure(ctx, recvErr)
		}
		summary, done, err := state.handleFrame(frame)
		if done {
			return summary, err
		}
	}
}

func (s *GRPCSession) invokeHostTool(ctx context.Context, req *harnessv1.InvokeHostToolRequest) *harnessv1.InvokeHostToolResponse {
	handler := s.toolHandlers[req.GetToolName()]
	if handler == nil {
		return &harnessv1.InvokeHostToolResponse{
			ToolCallId:       req.GetToolCallId(),
			ResultType:       harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_FAILURE,
			TextResultForLlm: fmt.Sprintf("host tool %q is not registered", req.GetToolName()),
			HandlerError:     fmt.Sprintf("unknown host tool %q", req.GetToolName()),
		}
	}

	out, err := handler(ctx, ToolInvocation{
		ToolCallID:    req.GetToolCallId(),
		ToolName:      req.GetToolName(),
		ArgumentsJSON: append([]byte(nil), req.GetArgumentsJson()...),
	})
	if err != nil {
		errMsg := out.HandlerError
		if errMsg == "" {
			errMsg = err.Error()
		}
		text := out.TextResultForLLM
		if text == "" {
			text = errMsg
		}
		return &harnessv1.InvokeHostToolResponse{
			ToolCallId:       req.GetToolCallId(),
			ResultType:       harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_FAILURE,
			TextResultForLlm: text,
			HandlerError:     errMsg,
		}
	}

	resultType := toProtoHostToolResultType(out.ResultType)
	if resultType == harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_UNSPECIFIED {
		resultType = harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_SUCCESS
	}
	return &harnessv1.InvokeHostToolResponse{
		ToolCallId:       req.GetToolCallId(),
		ResultType:       resultType,
		TextResultForLlm: out.TextResultForLLM,
		HandlerError:     out.HandlerError,
	}
}

func (s *GRPCSession) setActiveTurnID(turnID string) {
	s.activeTurnMu.Lock()
	s.activeTurnID = turnID
	s.activeTurnMu.Unlock()
}

func (s *GRPCSession) currentTurnID() string {
	s.activeTurnMu.Lock()
	defer s.activeTurnMu.Unlock()
	return s.activeTurnID
}

// Abort invokes unary AbortTurn without acquiring the RunTurn mutex so StallWatchdog
// or immediate human pause can interrupt a blocked turn immediately.
func (s *GRPCSession) Abort(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	sessionID := s.id
	turnID := s.currentTurnID()
	if err := validateAbortTurn(sessionID, turnID); err != nil {
		return err
	}
	resp, err := s.client.AbortTurn(ctx, &harnessv1.AbortTurnRequest{
		SessionId: sessionID,
		TurnId:    turnID,
	})
	if err != nil {
		return err
	}
	if resp.GetError() != nil {
		return fromProtoError(resp.GetError())
	}
	return nil
}

// Resume invokes unary ResumeSession for the session.
func (s *GRPCSession) Resume(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateSessionID(s.id); err != nil {
		return err
	}
	resp, err := s.client.ResumeSession(ctx, &harnessv1.ResumeSessionRequest{
		SessionId: s.id,
	})
	if err != nil {
		return err
	}
	if resp.GetError() != nil {
		return fromProtoError(resp.GetError())
	}
	return nil
}

// ReadMCPResource invokes unary ReadMCPResource for the session.
func (s *GRPCSession) ReadMCPResource(ctx context.Context, serverName, uri string) ([]MCPResourceContent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateReadMCPResource(s.id, serverName, uri); err != nil {
		return nil, err
	}
	resp, err := s.client.ReadMCPResource(ctx, &harnessv1.ReadMCPResourceRequest{
		SessionId:  s.id,
		ServerName: serverName,
		Uri:        uri,
	})
	if err != nil {
		return nil, err
	}
	if resp.GetError() != nil {
		return nil, fromProtoError(resp.GetError())
	}
	contents := make([]MCPResourceContent, 0, len(resp.GetContents()))
	for _, item := range resp.GetContents() {
		contents = append(contents, MCPResourceContent{
			URI:      item.GetUri(),
			MIMEType: item.GetMimeType(),
			Text:     item.GetText(),
			Blob:     append([]byte(nil), item.GetBlob()...),
			Meta:     maps.Clone(item.GetMeta()),
		})
	}
	return contents, nil
}

// Close destroys the plugin session via CloseSession.
func (s *GRPCSession) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateSessionID(s.id); err != nil {
		return err
	}
	resp, err := s.client.CloseSession(ctx, &harnessv1.CloseSessionRequest{
		SessionId: s.id,
	})
	if err != nil {
		return err
	}
	if resp.GetError() != nil {
		return fromProtoError(resp.GetError())
	}
	return nil
}

func toProtoOpenSessionRequest(cfg SessionConfig) *harnessv1.OpenSessionRequest {
	req := &harnessv1.OpenSessionRequest{
		SessionId:             cfg.SessionID,
		ResumeSessionId:       cfg.ResumeSessionID,
		ForkFromSessionId:     cfg.ForkFromSessionID,
		Model:                 cfg.Model,
		Profile:               cfg.Profile,
		ReasoningEffort:       cfg.ReasoningEffort,
		SystemPrompt:          strings.ToValidUTF8(cfg.SystemPrompt, "\uFFFD"),
		WorkingDirectory:      cfg.WorkingDirectory,
		SessionStoreDirectory: cfg.SessionStoreDirectory,
		PermissionMode:        cfg.PermissionMode,
		ContextWindowTokens:   cfg.ContextWindowTokens,
		AutoCompactTokenLimit: cfg.AutoCompactTokenLimit,
		HarnessEnv:            maps.Clone(cfg.HarnessEnv),
		HarnessOptionsJson:    append([]byte(nil), cfg.HarnessOptionsJSON...),
		SkillDirectories:      append([]string(nil), cfg.SkillDirectories...),
		Skills:                append([]string(nil), cfg.Skills...),
		DisabledSkills:        append([]string(nil), cfg.DisabledSkills...),
	}

	if cfg.Provider != nil {
		req.Provider = toProtoProviderConfig(cfg.Provider)
	}

	for _, ht := range cfg.HostTools {
		req.HostTools = append(req.HostTools, toProtoHostToolSpec(ht))
	}

	req.AvailableTools = toProtoToolFilter(cfg.AvailableTools)
	req.ExcludedTools = toProtoToolFilter(cfg.ExcludedTools)

	for _, srv := range cfg.MCPServers {
		req.McpServers = append(req.McpServers, toProtoMCPServerConfig(srv))
	}

	return req
}

func toProtoProviderConfig(cfg *ProviderConfig) *harnessv1.ProviderConfig {
	provider := &harnessv1.ProviderConfig{
		Type:      cfg.Type,
		BaseUrl:   cfg.BaseURL,
		WireApi:   cfg.WireAPI,
		Transport: cfg.Transport,
		Headers:   maps.Clone(cfg.Headers),
		ModelId:   cfg.ModelID,
		WireModel: cfg.WireModel,
	}
	switch {
	case cfg.APIKey != "":
		provider.Auth = &harnessv1.ProviderConfig_ApiKey{ApiKey: cfg.APIKey}
	case cfg.BearerToken != "":
		provider.Auth = &harnessv1.ProviderConfig_BearerToken{BearerToken: cfg.BearerToken}
	}
	return provider
}

func toProtoHostToolSpec(cfg HostToolSpec) *harnessv1.HostToolSpec {
	return &harnessv1.HostToolSpec{
		Name:                 cfg.Name,
		Description:          strings.ToValidUTF8(cfg.Description, "\uFFFD"),
		ParametersJsonSchema: append([]byte(nil), cfg.ParametersJSONSchema...),
	}
}

func toProtoToolFilter(cfg ToolFilter) *harnessv1.ToolFilter {
	if !cfg.Configured {
		return nil
	}
	return &harnessv1.ToolFilter{
		Configured: true,
		Names:      append([]string(nil), cfg.Names...),
	}
}

func toProtoMCPServerConfig(cfg MCPServerConfig) *harnessv1.MCPServerConfig {
	server := &harnessv1.MCPServerConfig{
		Name:      cfg.Name,
		Tools:     append([]string(nil), cfg.Tools...),
		TimeoutMs: int32(cfg.Timeout / time.Millisecond),
	}
	if cfg.HTTP != nil {
		server.Transport = &harnessv1.MCPServerConfig_Http{
			Http: &harnessv1.MCPHTTPTransport{
				Url:     cfg.HTTP.URL,
				Headers: maps.Clone(cfg.HTTP.Headers),
			},
		}
	} else if cfg.Stdio != nil {
		server.Transport = &harnessv1.MCPServerConfig_Stdio{
			Stdio: &harnessv1.MCPStdioTransport{
				Command:          cfg.Stdio.Command,
				Args:             append([]string(nil), cfg.Stdio.Args...),
				Env:              maps.Clone(cfg.Stdio.Env),
				WorkingDirectory: cfg.Stdio.WorkingDirectory,
			},
		}
	}
	return server
}

func toProtoHostToolResultType(t HostToolResultType) harnessv1.HostToolResultType {
	switch t {
	case HostToolResultSuccess:
		return harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_SUCCESS
	case HostToolResultFailure:
		return harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_FAILURE
	default:
		return harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_UNSPECIFIED
	}
}

func fromProtoEvent(ev *harnessv1.SessionEvent) Event {
	out := Event{
		EventID:           ev.GetEventId(),
		TimestampUnixNano: ev.GetTimestampUnixNano(),
		Kind:              fromProtoEventKind(ev.GetKind()),
		MessageID:         ev.GetMessageId(),
		ToolCallID:        ev.GetToolCallId(),
		ToolName:          ev.GetToolName(),
		SubagentName:      ev.GetSubagentName(),
		Text:              ev.GetText(),
		ArgumentsJSON:     append([]byte(nil), ev.GetArgumentsJson()...),
		ResultJSON:        append([]byte(nil), ev.GetResultJson()...),
		ErrorMessage:      ev.GetErrorMessage(),
		RawSDKEventJSON:   append([]byte(nil), ev.GetRawSdkEventJson()...),
		ContextPressure:   fromProtoContextPressure(ev.GetContextPressure()),
	}
	if u := ev.GetUsage(); u != nil {
		out.Usage = &TokenUsage{
			Model:            u.GetModel(),
			APICallID:        u.GetApiCallId(),
			InputTokens:      u.GetInputTokens(),
			OutputTokens:     u.GetOutputTokens(),
			ReasoningTokens:  u.GetReasoningTokens(),
			CacheReadTokens:  u.GetCacheReadTokens(),
			CacheWriteTokens: u.GetCacheWriteTokens(),
		}
	}
	return out
}

func fromProtoDenyFeedbackMode(m harnessv1.DenyFeedbackMode) DenyFeedbackMode {
	switch m {
	case harnessv1.DenyFeedbackMode_DENY_FEEDBACK_MODE_INLINE:
		return DenyFeedbackInline
	case harnessv1.DenyFeedbackMode_DENY_FEEDBACK_MODE_BLIND:
		return DenyFeedbackBlind
	default:
		return DenyFeedbackUnspecified
	}
}

func fromProtoToolCategory(c harnessv1.ToolCategory) ToolCategory {
	switch c {
	case harnessv1.ToolCategory_TOOL_CATEGORY_READ:
		return ToolCategoryRead
	case harnessv1.ToolCategory_TOOL_CATEGORY_WRITE:
		return ToolCategoryWrite
	case harnessv1.ToolCategory_TOOL_CATEGORY_EXEC:
		return ToolCategoryExec
	default:
		return ToolCategoryUnspecified
	}
}

func fromProtoContextPressure(p *harnessv1.ContextPressure) *ContextPressure {
	if p == nil {
		return nil
	}
	return &ContextPressure{
		Known:                     p.GetKnown(),
		CurrentContextTokens:      p.GetCurrentContextTokens(),
		ReportedWindowTokens:      p.GetReportedWindowTokens(),
		EffectiveAutoCompactLimit: p.GetEffectiveAutoCompactLimit(),
		FillRatio:                 p.GetFillRatio(),
	}
}

func fromProtoEventKind(k harnessv1.SessionEventKind) EventKind {
	switch k {
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA:
		return EventAssistantMessageDelta
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE:
		return EventAssistantMessage
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA:
		return EventAssistantReasoningDelta
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING:
		return EventAssistantReasoning
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_USAGE:
		return EventAssistantUsage
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_TOOL_CALL_DELTA:
		return EventAssistantToolCallDelta
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START:
		return EventToolExecutionStart
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_PROGRESS:
		return EventToolExecutionProgress
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT:
		return EventToolShellOutput
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE:
		return EventToolExecutionComplete
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_SUBAGENT_STARTED:
		return EventSubagentStarted
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_SUBAGENT_COMPLETED:
		return EventSubagentCompleted
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_SUBAGENT_FAILED:
		return EventSubagentFailed
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING:
		return EventSessionWarning
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_SESSION_IDLE:
		return EventSessionIdle
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE:
		return EventContextPressure
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED:
		return EventCompactionCompleted
	default:
		return EventUnspecified
	}
}
