package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	harnessv2 "github.com/lonegunmanb/nib/sdk/go/harnessv2"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"google.golang.org/grpc"
)

const (
	v2OrderedQueueSize  = 64
	defaultFlushTimeout = 30 * time.Second
)

// v2GRPCSession implements Session and Flusher over the nib.harness.v2 gRPC stream.
type v2GRPCSession struct {
	id                     string
	client                 harnessv2.AgentHarnessClient
	generation             uint64
	hostToolNamespace      HostToolNamespace
	preToolUseHook         PreToolUseHook
	preToolUseRewriteHook  PreToolUseRewriteHook
	postToolUseHook        PostToolUseHook
	postToolUseContextHook PostToolUseContextHook
	toolHandlers           map[string]ToolHandler

	turnMu       sync.Mutex
	activeTurnMu sync.Mutex
	activeTurnID string
	activeState  *v2TurnState
}

var _ Session = (*v2GRPCSession)(nil)
var _ Flusher = (*v2GRPCSession)(nil)
var _ SessionGenerationReporter = (*v2GRPCSession)(nil)

func newV2GRPCSession(sessionID string, client harnessv2.AgentHarnessClient, gen uint64, cfg SessionConfig) *v2GRPCSession {
	handlers := make(map[string]ToolHandler, len(cfg.ToolHandlers))
	for name, h := range cfg.ToolHandlers {
		handlers[name] = h
	}
	return &v2GRPCSession{
		id:                     sessionID,
		client:                 client,
		generation:             gen,
		hostToolNamespace:      cfg.HostToolNamespace,
		preToolUseHook:         cfg.PreToolUseHook,
		preToolUseRewriteHook:  cfg.PreToolUseRewriteHook,
		postToolUseHook:        cfg.PostToolUseHook,
		postToolUseContextHook: cfg.PostToolUseContextHook,
		toolHandlers:           handlers,
	}
}

func (s *v2GRPCSession) ID() string {
	if s == nil {
		return ""
	}
	return s.id
}

func (s *v2GRPCSession) SessionGeneration() uint64 {
	if s == nil {
		return 0
	}
	return s.generation
}

func (s *v2GRPCSession) setActiveState(state *v2TurnState) {
	s.activeTurnMu.Lock()
	s.activeState = state
	s.activeTurnMu.Unlock()
}

func (s *v2GRPCSession) setActiveTurnID(turnID string) {
	s.activeTurnMu.Lock()
	s.activeTurnID = turnID
	s.activeTurnMu.Unlock()
}

func (s *v2GRPCSession) snapshotActive() (string, *v2TurnState) {
	s.activeTurnMu.Lock()
	defer s.activeTurnMu.Unlock()
	return s.activeTurnID, s.activeState
}

// Flush sends a FlushRequest barrier on the active turn and waits for FlushAck.
func (s *v2GRPCSession) Flush(ctx context.Context) error {
	_, state := s.snapshotActive()
	if state == nil {
		return errors.New("harness session has no active turn")
	}
	return state.flush(ctx)
}

// RunTurn executes one turn with a dedicated Recv goroutine and an ordered dispatcher.
func (s *v2GRPCSession) RunTurn(ctx context.Context, prompt string, onEvent func(Event)) (TurnSummary, error) {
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
	state := newV2TurnState(s, turnCtx, cancelTurn, stream, onEvent)
	s.setActiveState(state)
	defer s.setActiveState(nil)

	if err := state.send(&harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_StartTurn{
			StartTurn: &harnessv2.StartTurnRequest{
				SessionId: s.id,
				TurnId:    turnID,
				Prompt:    prompt,
			},
		},
	}); err != nil {
		return TurnSummary{}, err
	}

	go state.recvLoop()
	go state.dispatchLoop()
	return state.waitTurn(ctx)
}

func (s *v2GRPCSession) decidePreToolUse(ctx context.Context, req *harnessv2.PreToolUseRequest) PreToolUseOutput {
	if s.preToolUseHook == nil {
		return PreToolUseOutput{Allow: true}
	}
	input := PreToolUseInput{
		HookCallID:     req.GetHookCallId(),
		ToolCallID:     req.GetToolCallId(),
		ToolName:       req.GetToolName(),
		ArgumentsJSON:  append([]byte(nil), req.GetArgumentsJson()...),
		Category:       fromV2ProtoToolCategory(req.GetToolCategory()),
		CommandPreview: req.GetCommandPreview(),
		Channel:        fromV2ProtoObservationChannel(req.GetChannel()),
		SubagentID:     req.GetSubagentId(),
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

func (s *v2GRPCSession) findToolHandler(toolName string) ToolHandler {
	name := strings.TrimSpace(toolName)
	if handler := s.toolHandlers[name]; handler != nil {
		return handler
	}
	name = strings.TrimPrefix(name, "mcp__sofa__")
	if handler := s.toolHandlers[name]; handler != nil {
		return handler
	}
	namespace := strings.TrimSpace(string(s.hostToolNamespace))
	if namespace == "" {
		namespace = DefaultHostToolNamespace
	}
	name = strings.TrimPrefix(strings.TrimSpace(toolName), "mcp__"+namespace+"__")
	return s.toolHandlers[name]
}

func (s *v2GRPCSession) invokePostToolHook(ctx context.Context, req *harnessv2.PostToolUseRequest) (string, error) {
	input := PostToolUseInput{
		HookCallID:     req.GetHookCallId(),
		ToolCallID:     req.GetToolCallId(),
		ToolName:       req.GetToolName(),
		Succeeded:      req.GetSucceeded(),
		ErrorMessage:   req.GetErrorMessage(),
		CommandPreview: req.GetCommandPreview(),
		ExitCode:       req.GetExitCode(),
		HasExitCode:    req.GetHasExitCode(),
		Channel:        fromV2ProtoObservationChannel(req.GetChannel()),
		SubagentID:     req.GetSubagentId(),
		ArgumentsJSON:  append([]byte(nil), req.GetArgumentsJson()...),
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

func (s *v2GRPCSession) invokeHostTool(ctx context.Context, req *harnessv2.InvokeHostToolRequest) *harnessv2.InvokeHostToolResponse {
	handler := s.findToolHandler(req.GetToolName())
	if handler == nil {
		return &harnessv2.InvokeHostToolResponse{
			ToolCallId:       req.GetToolCallId(),
			ResultType:       harnessv2.HostToolResultType_HOST_TOOL_RESULT_TYPE_FAILURE,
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
		return &harnessv2.InvokeHostToolResponse{
			ToolCallId:       req.GetToolCallId(),
			ResultType:       harnessv2.HostToolResultType_HOST_TOOL_RESULT_TYPE_FAILURE,
			TextResultForLlm: text,
			HandlerError:     errMsg,
		}
	}
	resultType := toV2ProtoHostToolResultType(out.ResultType)
	if resultType == harnessv2.HostToolResultType_HOST_TOOL_RESULT_TYPE_UNSPECIFIED {
		resultType = harnessv2.HostToolResultType_HOST_TOOL_RESULT_TYPE_SUCCESS
	}
	return &harnessv2.InvokeHostToolResponse{
		ToolCallId:       req.GetToolCallId(),
		ResultType:       resultType,
		TextResultForLlm: out.TextResultForLLM,
		HandlerError:     out.HandlerError,
	}
}

func (s *v2GRPCSession) Abort(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	turnID, _ := s.snapshotActive()
	if err := validateAbortTurn(s.id, turnID); err != nil {
		return err
	}
	resp, err := s.client.AbortTurn(ctx, &harnessv2.AbortTurnRequest{SessionId: s.id, TurnId: turnID})
	if err != nil {
		return err
	}
	if resp.GetError() != nil {
		return fromV2ProtoError(resp.GetError())
	}
	return nil
}

func (s *v2GRPCSession) Resume(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateSessionID(s.id); err != nil {
		return err
	}
	resp, err := s.client.ResumeSession(ctx, &harnessv2.ResumeSessionRequest{SessionId: s.id})
	if err != nil {
		return err
	}
	if resp.GetError() != nil {
		return fromV2ProtoError(resp.GetError())
	}
	return nil
}

func (s *v2GRPCSession) ReadMCPResource(ctx context.Context, serverName, uri string) ([]MCPResourceContent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateReadMCPResource(s.id, serverName, uri); err != nil {
		return nil, err
	}
	resp, err := s.client.ReadMCPResource(ctx, &harnessv2.ReadMCPResourceRequest{
		SessionId: s.id, ServerName: serverName, Uri: uri,
	})
	if err != nil {
		return nil, err
	}
	if resp.GetError() != nil {
		return nil, fromV2ProtoError(resp.GetError())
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

func (s *v2GRPCSession) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateSessionID(s.id); err != nil {
		return err
	}
	resp, err := s.client.CloseSession(ctx, &harnessv2.CloseSessionRequest{SessionId: s.id})
	if err != nil {
		return err
	}
	if resp.GetError() != nil {
		return fromV2ProtoError(resp.GetError())
	}
	return nil
}

type v2TurnOutcome struct {
	summary TurnSummary
	err     error
}

type v2TurnState struct {
	session *v2GRPCSession
	ctx     context.Context
	cancel  context.CancelFunc
	stream  grpc.BidiStreamingClient[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame]
	onEvent func(Event)

	ordered      chan *harnessv2.PluginTurnFrame
	resultCh     chan v2TurnOutcome
	recvErrCh    chan error
	recvDone     chan struct{}
	recvErr      error
	dispatchDone chan struct{}

	sendMu sync.Mutex
	wg     sync.WaitGroup

	toolCompleteMu sync.Mutex
	toolCompleted  map[string]bool

	sendErrMu    sync.Mutex
	firstSendErr error

	flushMu      sync.Mutex
	flushWaiters map[string]chan struct{}
}

func newV2TurnState(
	session *v2GRPCSession,
	ctx context.Context,
	cancel context.CancelFunc,
	stream grpc.BidiStreamingClient[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame],
	onEvent func(Event),
) *v2TurnState {
	return &v2TurnState{
		session:      session,
		ctx:          ctx,
		cancel:       cancel,
		stream:       stream,
		onEvent:      onEvent,
		ordered:      make(chan *harnessv2.PluginTurnFrame, v2OrderedQueueSize),
		resultCh:     make(chan v2TurnOutcome, 1),
		recvErrCh:    make(chan error, 1),
		recvDone:     make(chan struct{}),
		dispatchDone: make(chan struct{}),
	}
}

func (s *v2TurnState) send(frame *harnessv2.HostTurnFrame) error {
	sanitizeV2HostTurnFrame(frame)
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return s.stream.Send(frame)
}

func (s *v2TurnState) closeSend() {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	_ = s.stream.CloseSend()
}

func (s *v2TurnState) recordSendErr(err error) {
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

func (s *v2TurnState) takeSendErr() error {
	s.sendErrMu.Lock()
	defer s.sendErrMu.Unlock()
	return s.firstSendErr
}

func (s *v2TurnState) waitTurn(parentCtx context.Context) (TurnSummary, error) {
	select {
	case out := <-s.resultCh:
		return out.summary, out.err
	case recvErr := <-s.recvErrCh:
		return TurnSummary{}, s.receiveFailure(parentCtx, recvErr)
	case <-s.ctx.Done():
		if parentCtx.Err() == nil {
			select {
			case out := <-s.resultCh:
				return out.summary, out.err
			default:
			}
		}
		return TurnSummary{}, s.receiveFailure(parentCtx, s.ctx.Err())
	}
}

func (s *v2TurnState) receiveFailure(parentCtx context.Context, recvErr error) error {
	s.cancel()
	<-s.dispatchDone
	s.wg.Wait()
	if sendErr := s.takeSendErr(); sendErr != nil && parentCtx.Err() == nil {
		return sendErr
	}
	return recvErr
}

func (s *v2TurnState) recvLoop() {
	for {
		frame, err := s.stream.Recv()
		if err != nil {
			s.recvErr = err
			close(s.recvDone)
			return
		}
		if frame == nil {
			continue
		}
		if ack := frame.GetFlushAck(); ack != nil {
			s.resolveFlush(ack.GetFlushId())
			continue
		}
		select {
		case s.ordered <- frame:
		case <-s.ctx.Done():
			return
		}
	}
}

func (s *v2TurnState) dispatchLoop() {
	defer close(s.dispatchDone)
	for {
		select {
		case <-s.ctx.Done():
			return
		case frame := <-s.ordered:
			if outcome, done := s.handleFrame(frame); done {
				s.publishOutcome(outcome)
				return
			}
		case <-s.recvDone:
			s.drainOrdered()
			return
		}
	}
}

func (s *v2TurnState) publishOutcome(outcome v2TurnOutcome) {
	select {
	case s.resultCh <- outcome:
	case <-s.ctx.Done():
	}
}

func (s *v2TurnState) drainOrdered() {
	for {
		select {
		case frame := <-s.ordered:
			if outcome, done := s.handleFrame(frame); done {
				s.publishOutcome(outcome)
				return
			}
		default:
			s.recvErrCh <- s.recvErr
			return
		}
	}
}

func (s *v2TurnState) handleFrame(frame *harnessv2.PluginTurnFrame) (v2TurnOutcome, bool) {
	switch p := frame.GetPayload().(type) {
	case *harnessv2.PluginTurnFrame_Event:
		if p.Event != nil {
			s.reconcileToolCompletionEvent(p.Event)
			if s.onEvent != nil {
				s.onEvent(fromV2ProtoEvent(p.Event))
			}
		}
	case *harnessv2.PluginTurnFrame_PreToolUse:
		s.handlePreToolUse(p.PreToolUse)
	case *harnessv2.PluginTurnFrame_PostToolUse:
		s.handlePostToolUse(p.PostToolUse)
	case *harnessv2.PluginTurnFrame_InvokeHostTool:
		s.startInvokeHostTool(p.InvokeHostTool)
	case *harnessv2.PluginTurnFrame_TurnResult:
		summary, err := s.finishTurn(p.TurnResult)
		return v2TurnOutcome{summary: summary, err: err}, true
	}
	return v2TurnOutcome{}, false
}

func (s *v2TurnState) handlePreToolUse(req *harnessv2.PreToolUseRequest) {
	if req == nil {
		return
	}
	out := s.session.decidePreToolUse(s.ctx, req)
	err := s.send(&harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_PreToolUseDecision{
			PreToolUseDecision: &harnessv2.PreToolUseDecision{
				HookCallId:            req.GetHookCallId(),
				Allow:                 out.Allow,
				DenyReason:            out.DenyReason,
				ModifiedArgumentsJson: append([]byte(nil), out.ModifiedArgumentsJSON...),
				AdditionalContext:     out.AdditionalContext,
			},
		},
	})
	s.recordSendErr(err)
}

func (s *v2TurnState) handlePostToolUse(req *harnessv2.PostToolUseRequest) {
	if req == nil {
		return
	}
	s.markToolCompleted(strings.TrimSpace(req.GetToolCallId()))
	additionalContext, _ := s.session.invokePostToolHook(s.ctx, req)
	err := s.send(&harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_PostToolUseAck{
			PostToolUseAck: &harnessv2.PostToolUseAck{
				HookCallId:        req.GetHookCallId(),
				AdditionalContext: additionalContext,
			},
		},
	})
	s.recordSendErr(err)
}

func (s *v2TurnState) startInvokeHostTool(req *harnessv2.InvokeHostToolRequest) {
	if req == nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		err := s.send(&harnessv2.HostTurnFrame{
			Payload: &harnessv2.HostTurnFrame_InvokeHostToolResponse{
				InvokeHostToolResponse: s.session.invokeHostTool(s.ctx, req),
			},
		})
		s.recordSendErr(err)
	}()
}

func (s *v2TurnState) markToolCompleted(callID string) {
	s.toolCompleteMu.Lock()
	if s.toolCompleted == nil {
		s.toolCompleted = make(map[string]bool)
	}
	s.toolCompleted[callID] = true
	s.toolCompleteMu.Unlock()
}

func (s *v2TurnState) claimEventFallback(callID string) bool {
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

func (s *v2TurnState) reconcileToolCompletionEvent(event *harnessv2.SessionEvent) {
	if event.GetKind() != harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE {
		return
	}
	callID := strings.TrimSpace(event.GetToolCallId())
	if callID == "" || s.session.findToolHandler(event.GetToolName()) != nil {
		return
	}
	if !s.claimEventFallback(callID) {
		return
	}
	_, _ = s.session.invokePostToolHook(s.ctx, &harnessv2.PostToolUseRequest{
		HookCallId:   "event-" + callID,
		ToolCallId:   callID,
		ToolName:     event.GetToolName(),
		Succeeded:    strings.TrimSpace(event.GetErrorMessage()) == "",
		ErrorMessage: event.GetErrorMessage(),
	})
}

func (s *v2TurnState) finishTurn(tr *harnessv2.TurnResult) (TurnSummary, error) {
	s.wg.Wait()
	s.closeSend()
	if sendErr := s.takeSendErr(); sendErr != nil {
		return TurnSummary{}, sendErr
	}
	if tr == nil {
		return TurnSummary{}, errors.New("plugin returned empty turn_result")
	}
	if tr.GetError() != nil {
		return TurnSummary{}, fromV2ProtoError(tr.GetError())
	}
	return TurnSummary{
		TurnID:             tr.GetTurnId(),
		AssistantMessageID: tr.GetAssistantMessageId(),
		FinalContent:       tr.GetFinalContent(),
	}, nil
}

func (s *v2TurnState) flush(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultFlushTimeout)
		defer cancel()
	}
	flushID := "flush-" + uuid.NewString()
	ch := make(chan struct{})
	s.flushMu.Lock()
	if s.flushWaiters == nil {
		s.flushWaiters = make(map[string]chan struct{})
	}
	s.flushWaiters[flushID] = ch
	s.flushMu.Unlock()
	defer s.removeFlushWaiter(flushID)

	if err := s.send(&harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_FlushRequest{
			FlushRequest: &harnessv2.FlushRequest{FlushId: flushID},
		},
	}); err != nil {
		return err
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		if err := s.takeSendErr(); err != nil {
			return err
		}
		return errors.New("turn ended before flush ack")
	}
}

func (s *v2TurnState) resolveFlush(flushID string) {
	s.flushMu.Lock()
	ch, ok := s.flushWaiters[flushID]
	if ok {
		delete(s.flushWaiters, flushID)
	}
	s.flushMu.Unlock()
	if ok {
		close(ch)
	}
}

func (s *v2TurnState) removeFlushWaiter(flushID string) {
	s.flushMu.Lock()
	delete(s.flushWaiters, flushID)
	s.flushMu.Unlock()
}

func sanitizeV2HostTurnFrame(frame *harnessv2.HostTurnFrame) {
	if frame == nil {
		return
	}
	switch payload := frame.GetPayload().(type) {
	case *harnessv2.HostTurnFrame_StartTurn:
		if req := payload.StartTurn; req != nil {
			req.SessionId = sandboxruntime.SanitizeProcessOutput(req.GetSessionId())
			req.TurnId = sandboxruntime.SanitizeProcessOutput(req.GetTurnId())
			req.Prompt = sandboxruntime.SanitizeProcessOutput(req.GetPrompt())
		}
	case *harnessv2.HostTurnFrame_FlushRequest:
		if req := payload.FlushRequest; req != nil {
			req.FlushId = sandboxruntime.SanitizeProcessOutput(req.GetFlushId())
		}
	case *harnessv2.HostTurnFrame_PreToolUseDecision:
		if decision := payload.PreToolUseDecision; decision != nil {
			decision.HookCallId = sandboxruntime.SanitizeProcessOutput(decision.GetHookCallId())
			decision.DenyReason = sandboxruntime.SanitizeProcessOutput(decision.GetDenyReason())
			decision.AdditionalContext = sandboxruntime.SanitizeProcessOutput(decision.GetAdditionalContext())
		}
	case *harnessv2.HostTurnFrame_PostToolUseAck:
		if ack := payload.PostToolUseAck; ack != nil {
			ack.HookCallId = sandboxruntime.SanitizeProcessOutput(ack.GetHookCallId())
			ack.AdditionalContext = sandboxruntime.SanitizeProcessOutput(ack.GetAdditionalContext())
		}
	case *harnessv2.HostTurnFrame_InvokeHostToolResponse:
		if resp := payload.InvokeHostToolResponse; resp != nil {
			resp.ToolCallId = sandboxruntime.SanitizeProcessOutput(resp.GetToolCallId())
			resp.TextResultForLlm = sandboxruntime.SanitizeProcessOutput(resp.GetTextResultForLlm())
			resp.HandlerError = sandboxruntime.SanitizeProcessOutput(resp.GetHandlerError())
		}
	}
}

func fromV2GetCapabilitiesResponse(resp *harnessv2.GetCapabilitiesResponse) Capabilities {
	if resp == nil {
		return Capabilities{}
	}
	builtins := make([]BuiltinToolSpec, 0, len(resp.GetBuiltinTools()))
	for _, tool := range resp.GetBuiltinTools() {
		if tool == nil {
			continue
		}
		builtins = append(builtins, BuiltinToolSpec{
			Name:               tool.GetName(),
			Category:           fromV2ProtoToolCategory(tool.GetCategory()),
			PathArgKeys:        append([]string(nil), tool.GetPathArgKeys()...),
			ExpectsStreamStart: tool.GetExpectsStreamStart(),
		})
	}
	var builtinTools []BuiltinToolSpec
	if resp.GetBuiltinTools() != nil {
		builtinTools = builtins
	}
	return Capabilities{
		HarnessName:             resp.GetHarnessName(),
		HarnessVersion:          resp.GetHarnessVersion(),
		ProtocolVersion:         resp.GetProtocolVersion(),
		SupportedProviderTypes:  append([]string(nil), resp.GetSupportedProviderTypes()...),
		SupportsSessionResume:   resp.GetSupportsSessionResume(),
		SupportsMCPServers:      resp.GetSupportsMcpServers(),
		SupportsMCPResources:    resp.GetSupportsMcpResources(),
		SupportsSkills:          resp.GetSupportsSkills(),
		SupportsSessionFork:     resp.GetSupportsSessionFork(),
		DenyFeedbackMode:        fromV2ProtoDenyFeedbackMode(resp.GetDenyFeedbackMode()),
		SupportsPostToolContext: resp.GetSupportsPostToolContext(),
		BuiltinTools:            builtinTools,
	}
}

func toV2ProtoOpenSessionRequest(cfg SessionConfig) *harnessv2.OpenSessionRequest {
	req := &harnessv2.OpenSessionRequest{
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
		HostToolNamespace:     string(cfg.HostToolNamespace),
	}
	if cfg.Provider != nil {
		req.Provider = toV2ProtoProviderConfig(cfg.Provider)
	}
	for _, ht := range cfg.HostTools {
		req.HostTools = append(req.HostTools, toV2ProtoHostToolSpec(ht))
	}
	req.AvailableTools = toV2ProtoToolFilter(cfg.AvailableTools)
	req.ExcludedTools = toV2ProtoToolFilter(cfg.ExcludedTools)
	for _, srv := range cfg.MCPServers {
		req.McpServers = append(req.McpServers, toV2ProtoMCPServerConfig(srv))
	}
	return req
}

func toV2ProtoProviderConfig(cfg *ProviderConfig) *harnessv2.ProviderConfig {
	provider := &harnessv2.ProviderConfig{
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
		provider.Auth = &harnessv2.ProviderConfig_ApiKey{ApiKey: cfg.APIKey}
	case cfg.BearerToken != "":
		provider.Auth = &harnessv2.ProviderConfig_BearerToken{BearerToken: cfg.BearerToken}
	}
	return provider
}

func toV2ProtoHostToolSpec(cfg HostToolSpec) *harnessv2.HostToolSpec {
	return &harnessv2.HostToolSpec{
		Name:                 cfg.Name,
		Description:          strings.ToValidUTF8(cfg.Description, "\uFFFD"),
		ParametersJsonSchema: append([]byte(nil), cfg.ParametersJSONSchema...),
		RequiresNonHostDrain: cfg.RequiresNonHostDrain,
	}
}

func toV2ProtoToolFilter(cfg ToolFilter) *harnessv2.ToolFilter {
	if !cfg.Configured {
		return nil
	}
	return &harnessv2.ToolFilter{Configured: true, Names: append([]string(nil), cfg.Names...)}
}

func toV2ProtoMCPServerConfig(cfg MCPServerConfig) *harnessv2.MCPServerConfig {
	server := &harnessv2.MCPServerConfig{
		Name:      cfg.Name,
		Tools:     append([]string(nil), cfg.Tools...),
		TimeoutMs: int32(cfg.Timeout / time.Millisecond),
	}
	if cfg.HTTP != nil {
		server.Transport = &harnessv2.MCPServerConfig_Http{
			Http: &harnessv2.MCPHTTPTransport{Url: cfg.HTTP.URL, Headers: maps.Clone(cfg.HTTP.Headers)},
		}
	} else if cfg.Stdio != nil {
		server.Transport = &harnessv2.MCPServerConfig_Stdio{
			Stdio: &harnessv2.MCPStdioTransport{
				Command:          cfg.Stdio.Command,
				Args:             append([]string(nil), cfg.Stdio.Args...),
				Env:              maps.Clone(cfg.Stdio.Env),
				WorkingDirectory: cfg.Stdio.WorkingDirectory,
			},
		}
	}
	return server
}

func toV2ProtoHostToolResultType(t HostToolResultType) harnessv2.HostToolResultType {
	switch t {
	case HostToolResultSuccess:
		return harnessv2.HostToolResultType_HOST_TOOL_RESULT_TYPE_SUCCESS
	case HostToolResultFailure:
		return harnessv2.HostToolResultType_HOST_TOOL_RESULT_TYPE_FAILURE
	default:
		return harnessv2.HostToolResultType_HOST_TOOL_RESULT_TYPE_UNSPECIFIED
	}
}

func fromV2ProtoEvent(ev *harnessv2.SessionEvent) Event {
	out := Event{
		EventID:           ev.GetEventId(),
		TimestampUnixNano: ev.GetTimestampUnixNano(),
		Kind:              fromV2ProtoEventKind(ev.GetKind()),
		MessageID:         ev.GetMessageId(),
		ToolCallID:        ev.GetToolCallId(),
		ToolName:          ev.GetToolName(),
		SubagentName:      ev.GetSubagentName(),
		Text:              ev.GetText(),
		ArgumentsJSON:     append([]byte(nil), ev.GetArgumentsJson()...),
		ResultJSON:        append([]byte(nil), ev.GetResultJson()...),
		ErrorMessage:      ev.GetErrorMessage(),
		RawSDKEventJSON:   append([]byte(nil), ev.GetRawSdkEventJson()...),
		ContextPressure:   fromV2ProtoContextPressure(ev.GetContextPressure()),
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

func fromV2ProtoDenyFeedbackMode(m harnessv2.DenyFeedbackMode) DenyFeedbackMode {
	switch m {
	case harnessv2.DenyFeedbackMode_DENY_FEEDBACK_MODE_INLINE:
		return DenyFeedbackInline
	case harnessv2.DenyFeedbackMode_DENY_FEEDBACK_MODE_BLIND:
		return DenyFeedbackBlind
	default:
		return DenyFeedbackUnspecified
	}
}

func fromV2ProtoToolCategory(c harnessv2.ToolCategory) ToolCategory {
	switch c {
	case harnessv2.ToolCategory_TOOL_CATEGORY_READ:
		return ToolCategoryRead
	case harnessv2.ToolCategory_TOOL_CATEGORY_WRITE:
		return ToolCategoryWrite
	case harnessv2.ToolCategory_TOOL_CATEGORY_EXEC:
		return ToolCategoryExec
	case harnessv2.ToolCategory_TOOL_CATEGORY_META:
		return ToolCategoryMeta
	default:
		return ToolCategoryUnspecified
	}
}

func fromV2ProtoObservationChannel(c harnessv2.ObservationChannel) ObservationChannel {
	switch c {
	case harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK:
		return ObservationChannelHook
	case harnessv2.ObservationChannel_OBSERVATION_CHANNEL_STREAM:
		return ObservationChannelStream
	case harnessv2.ObservationChannel_OBSERVATION_CHANNEL_PERMISSION:
		return ObservationChannelPermission
	default:
		return ObservationChannelUnspecified
	}
}

func fromV2ProtoContextPressure(p *harnessv2.ContextPressure) *ContextPressure {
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

func fromV2ProtoEventKind(k harnessv2.SessionEventKind) EventKind {
	switch k {
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA:
		return EventAssistantMessageDelta
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE:
		return EventAssistantMessage
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA:
		return EventAssistantReasoningDelta
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING:
		return EventAssistantReasoning
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_USAGE:
		return EventAssistantUsage
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_TOOL_CALL_DELTA:
		return EventAssistantToolCallDelta
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START:
		return EventToolExecutionStart
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_PROGRESS:
		return EventToolExecutionProgress
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT:
		return EventToolShellOutput
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE:
		return EventToolExecutionComplete
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_SUBAGENT_STARTED:
		return EventSubagentStarted
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_SUBAGENT_COMPLETED:
		return EventSubagentCompleted
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_SUBAGENT_FAILED:
		return EventSubagentFailed
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING:
		return EventSessionWarning
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_IDLE:
		return EventSessionIdle
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE:
		return EventContextPressure
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED:
		return EventCompactionCompleted
	case harnessv2.SessionEventKind_SESSION_EVENT_KIND_MODEL_STEP_STARTED:
		return EventModelStepStarted
	default:
		return EventUnspecified
	}
}

func fromV2ProtoError(ed *harnessv2.ErrorDetail) *HarnessError {
	if ed == nil {
		return nil
	}
	return &HarnessError{
		Category:       fromV2ProtoErrorCategory(ed.GetCategory()),
		HTTPStatusCode: ed.GetHttpStatusCode(),
		Message:        ed.GetMessage(),
	}
}

func fromV2ProtoErrorCategory(c harnessv2.ErrorCategory) ErrorCategory {
	switch c {
	case harnessv2.ErrorCategory_ERROR_CATEGORY_TRANSIENT:
		return ErrorCategoryTransient
	case harnessv2.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT:
		return ErrorCategoryRateLimit
	case harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION:
		return ErrorCategoryAuthentication
	case harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION:
		return ErrorCategoryAuthorization
	case harnessv2.ErrorCategory_ERROR_CATEGORY_QUOTA:
		return ErrorCategoryQuota
	case harnessv2.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT:
		return ErrorCategoryContextLimit
	case harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND:
		return ErrorCategorySessionNotFound
	case harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY:
		return ErrorCategoryUnsupportedCapability
	case harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL:
		return ErrorCategoryInternal
	default:
		return ErrorCategoryUnspecified
	}
}
