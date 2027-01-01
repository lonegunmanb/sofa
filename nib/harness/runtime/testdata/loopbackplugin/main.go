package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/sdk/go"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
)

type activeTurn struct {
	turnID   string
	cancelCh chan struct{}
	once     sync.Once
}

func (a *activeTurn) cancel() {
	a.once.Do(func() {
		close(a.cancelCh)
	})
}

type loopbackServer struct {
	harnessv2.UnimplementedAgentHarnessServer

	mu       sync.Mutex
	sessions map[string]*harnessv2.OpenSessionRequest
	turns    map[string]*activeTurn
}

func newLoopbackServer() *loopbackServer {
	return &loopbackServer{
		sessions: make(map[string]*harnessv2.OpenSessionRequest),
		turns:    make(map[string]*activeTurn),
	}
}

func (s *loopbackServer) GetCapabilities(_ context.Context, _ *harnessv2.GetCapabilitiesRequest) (*harnessv2.GetCapabilitiesResponse, error) {
	return &harnessv2.GetCapabilitiesResponse{
		HarnessName:             "loopback",
		HarnessVersion:          "0.1.0",
		ProtocolVersion:         2,
		SupportedProviderTypes:  []string{"openai", "azure", "anthropic"},
		SupportsSessionResume:   true,
		SupportsMcpServers:      true,
		SupportsMcpResources:    true,
		SupportsSkills:          true,
		DenyFeedbackMode:        harnessv2.DenyFeedbackMode_DENY_FEEDBACK_MODE_INLINE,
		SupportsPostToolContext: true,
		BuiltinTools: []*harnessv2.BuiltinToolSpec{
			{Name: "bash", Category: harnessv2.ToolCategory_TOOL_CATEGORY_EXEC},
			{Name: "edit", Category: harnessv2.ToolCategory_TOOL_CATEGORY_WRITE},
			{Name: "read", Category: harnessv2.ToolCategory_TOOL_CATEGORY_READ},
		},
	}, nil
}

func (s *loopbackServer) OpenSession(_ context.Context, req *harnessv2.OpenSessionRequest) (*harnessv2.OpenSessionResponse, error) {
	if req.SessionId == "invalid" || req.ResumeSessionId == "invalid" {
		return nil, status.Error(codes.InvalidArgument, "invalid input label: broken pipe")
	}
	if req.ResumeSessionId == "missing-session" {
		return &harnessv2.OpenSessionResponse{
			Error: &harnessv2.ErrorDetail{
				Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
				HttpStatusCode: 404,
				Message:        "session not found",
			},
		}, nil
	}
	if req.Provider != nil && req.Provider.Type == "unsupported" {
		return &harnessv2.OpenSessionResponse{
			Error: &harnessv2.ErrorDetail{
				Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
				HttpStatusCode: 400,
				Message:        "unsupported provider",
			},
		}, nil
	}

	sessionID := req.SessionId
	if sessionID == "" && req.ResumeSessionId != "" {
		sessionID = req.ResumeSessionId
	}
	if sessionID == "" {
		sessionID = "sess-loopback-1"
	}
	s.mu.Lock()
	s.sessions[sessionID] = req
	s.mu.Unlock()

	return &harnessv2.OpenSessionResponse{
		SessionId: sessionID,
		Resumed:   req.ResumeSessionId != "",
	}, nil
}

func (s *loopbackServer) RunTurn(stream harnessv2.AgentHarness_RunTurnServer) error {
	firstFrame, err := stream.Recv()
	if err != nil {
		return err
	}
	startReq := firstFrame.GetStartTurn()
	if startReq == nil {
		return fmt.Errorf("expected StartTurnRequest as first frame")
	}

	turn := &activeTurn{
		turnID:   startReq.TurnId,
		cancelCh: make(chan struct{}),
	}
	s.mu.Lock()
	s.turns[startReq.SessionId] = turn
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if cur, ok := s.turns[startReq.SessionId]; ok && cur == turn {
			delete(s.turns, startReq.SessionId)
		}
		s.mu.Unlock()
	}()

	switch startReq.Prompt {
	case "prompt:hooks-and-parallel":
		return s.runHooksAndParallel(stream, startReq)
	case "prompt:event-complete-only-no-post":
		return s.runEventCompleteOnlyNoPost(stream, startReq)
	case "prompt:event-complete-then-failed-post":
		return s.runEventCompleteThenFailedPost(stream, startReq)
	case "prompt:context-pressure-and-post-tool-context":
		return s.runContextPressureAndPostToolContext(stream, startReq)
	case "prompt:block-until-abort":
		return s.runBlockUntilAbort(stream, startReq, turn)
	case "prompt:rate-limit":
		return stream.Send(&harnessv2.PluginTurnFrame{
			Payload: &harnessv2.PluginTurnFrame_TurnResult{
				TurnResult: &harnessv2.TurnResult{
					TurnId: startReq.TurnId,
					Error: &harnessv2.ErrorDetail{
						Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT,
						HttpStatusCode: 429,
						Message:        "rate limit exceeded",
					},
				},
			},
		})
	default:
		return s.runSimple(stream, startReq)
	}
}

func (s *loopbackServer) runSimple(stream harnessv2.AgentHarness_RunTurnServer, startReq *harnessv2.StartTurnRequest) error {
	for _, ev := range []*harnessv2.SessionEvent{
		{
			EventId: "ev-1",
			Kind:    harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA,
			Text:    "thinking...",
		},
		{
			EventId: "ev-2",
			Kind:    harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA,
			Text:    "hello ",
		},
		{
			EventId: "ev-3",
			Kind:    harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_USAGE,
			Usage: &harnessv2.TokenUsage{
				Model:        "gpt-5",
				InputTokens:  10,
				OutputTokens: 5,
			},
		},
	} {
		if err := stream.Send(&harnessv2.PluginTurnFrame{
			Payload: &harnessv2.PluginTurnFrame_Event{Event: ev},
		}); err != nil {
			return err
		}
	}

	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_InvokeHostTool{
			InvokeHostTool: &harnessv2.InvokeHostToolRequest{
				ToolCallId:    "call-echo-1",
				ToolName:      "echo_host",
				ArgumentsJson: []byte(`{"prompt":"` + startReq.Prompt + `"}`),
			},
		},
	}); err != nil {
		return err
	}

	respFrame, err := stream.Recv()
	if err != nil {
		return err
	}
	toolResp := respFrame.GetInvokeHostToolResponse()
	if toolResp == nil {
		return fmt.Errorf("expected InvokeHostToolResponse")
	}

	return stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_TurnResult{
			TurnResult: &harnessv2.TurnResult{
				TurnId:             startReq.TurnId,
				AssistantMessageId: "msg-simple",
				FinalContent:       "done:" + toolResp.TextResultForLlm,
			},
		},
	})
}

func (s *loopbackServer) runHooksAndParallel(stream harnessv2.AgentHarness_RunTurnServer, startReq *harnessv2.StartTurnRequest) error {
	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_Event{
			Event: &harnessv2.SessionEvent{
				EventId: "ev-hp-1",
				Kind:    harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA,
				Text:    "running hooks",
			},
		},
	}); err != nil {
		return err
	}

	allowDec, err := exchangePreToolUse(stream, &harnessv2.PreToolUseRequest{
		HookCallId:    "hook-allow-1",
		ToolCallId:    "tc-bash-1",
		ToolName:      "bash",
		ArgumentsJson: []byte(`{"cmd":"ls"}`),
	})
	if err != nil {
		return err
	}
	if allowDec == nil || !allowDec.Allow {
		return fmt.Errorf("expected allow decision for bash")
	}
	if err := exchangePostToolUse(stream, &harnessv2.PostToolUseRequest{
		HookCallId:   "hook-post-1",
		ToolCallId:   "tc-bash-1",
		ToolName:     "bash",
		Succeeded:    false,
		ErrorMessage: "command exited 1",
	}); err != nil {
		return err
	}

	denyDec, err := exchangePreToolUse(stream, &harnessv2.PreToolUseRequest{
		HookCallId:    "hook-deny-1",
		ToolCallId:    "tc-edit-1",
		ToolName:      "edit",
		ArgumentsJson: []byte(`{"path":"forbidden.txt"}`),
	})
	if err != nil {
		return err
	}
	if denyDec == nil || denyDec.Allow {
		return fmt.Errorf("expected deny decision for edit")
	}

	toolResults, err := exchangeParallelHostTools(stream)
	if err != nil {
		return err
	}

	summary := map[string]any{
		"modified_args":      string(allowDec.ModifiedArgumentsJson),
		"additional_context": allowDec.AdditionalContext,
		"deny_reason":        denyDec.DenyReason,
		"tool_a":             toolResults["call-par-a"],
		"tool_b":             toolResults["call-par-b"],
	}
	summaryBytes, _ := json.Marshal(summary)
	return stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_TurnResult{
			TurnResult: &harnessv2.TurnResult{
				TurnId:             startReq.TurnId,
				AssistantMessageId: "msg-hp",
				FinalContent:       string(summaryBytes),
			},
		},
	})
}

func exchangePreToolUse(
	stream harnessv2.AgentHarness_RunTurnServer,
	req *harnessv2.PreToolUseRequest,
) (*harnessv2.PreToolUseDecision, error) {
	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_PreToolUse{PreToolUse: req},
	}); err != nil {
		return nil, err
	}
	frame, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	return frame.GetPreToolUseDecision(), nil
}

func exchangePostToolUse(
	stream harnessv2.AgentHarness_RunTurnServer,
	req *harnessv2.PostToolUseRequest,
) error {
	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_PostToolUse{PostToolUse: req},
	}); err != nil {
		return err
	}
	frame, err := stream.Recv()
	if err != nil {
		return err
	}
	if frame.GetPostToolUseAck() == nil {
		return fmt.Errorf("expected PostToolUseAck")
	}
	return nil
}

func exchangeParallelHostTools(stream harnessv2.AgentHarness_RunTurnServer) (map[string]string, error) {
	for _, call := range []struct {
		id, tool, args string
	}{
		{"call-par-a", "tool_a", `{"side":"a"}`},
		{"call-par-b", "tool_b", `{"side":"b"}`},
	} {
		if err := stream.Send(&harnessv2.PluginTurnFrame{
			Payload: &harnessv2.PluginTurnFrame_InvokeHostTool{
				InvokeHostTool: &harnessv2.InvokeHostToolRequest{
					ToolCallId:    call.id,
					ToolName:      call.tool,
					ArgumentsJson: []byte(call.args),
				},
			},
		}); err != nil {
			return nil, err
		}
	}
	toolResults := make(map[string]string, 2)
	for len(toolResults) < 2 {
		frame, err := stream.Recv()
		if err != nil {
			return nil, err
		}
		resp := frame.GetInvokeHostToolResponse()
		if resp == nil {
			return nil, fmt.Errorf("expected InvokeHostToolResponse")
		}
		toolResults[resp.ToolCallId] = resp.TextResultForLlm
	}
	return toolResults, nil
}

func (s *loopbackServer) sendContextPressureEvents(stream harnessv2.AgentHarness_RunTurnServer) error {
	events := []*harnessv2.SessionEvent{
		{
			EventId:   "ev-ctx-pressure-1",
			MessageId: "msg-ctx-1",
			Kind:      harnessv2.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE,
			ContextPressure: &harnessv2.ContextPressure{
				Known:                     true,
				CurrentContextTokens:      96000,
				ReportedWindowTokens:      128000,
				EffectiveAutoCompactLimit: 115200,
				FillRatio:                 0.833333,
			},
		},
		{
			EventId: "ev-compaction-1",
			Kind:    harnessv2.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED,
		},
	}
	for _, ev := range events {
		if err := stream.Send(&harnessv2.PluginTurnFrame{
			Payload: &harnessv2.PluginTurnFrame_Event{Event: ev},
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *loopbackServer) runContextPressureAndPostToolContext(
	stream harnessv2.AgentHarness_RunTurnServer,
	startReq *harnessv2.StartTurnRequest,
) error {
	if err := s.sendContextPressureEvents(stream); err != nil {
		return err
	}
	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_PreToolUse{
			PreToolUse: &harnessv2.PreToolUseRequest{
				HookCallId:     "hook-ctx-pre-1",
				ToolCallId:     "tc-ctx-exec-1",
				ToolName:       "bash",
				ArgumentsJson:  []byte(`{"cmd":"go test ./..."}`),
				ToolCategory:   harnessv2.ToolCategory_TOOL_CATEGORY_EXEC,
				CommandPreview: "go test ./...",
			},
		},
	}); err != nil {
		return err
	}
	preFrame, err := stream.Recv()
	if err != nil {
		return err
	}
	if dec := preFrame.GetPreToolUseDecision(); dec == nil || !dec.GetAllow() {
		return fmt.Errorf("expected allow decision for context pressure pre-tool use")
	}
	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_PostToolUse{
			PostToolUse: &harnessv2.PostToolUseRequest{
				HookCallId:     "hook-ctx-post-1",
				ToolCallId:     "tc-ctx-exec-1",
				ToolName:       "bash",
				Succeeded:      true,
				CommandPreview: "go test ./...",
				ExitCode:       0,
				HasExitCode:    true,
			},
		},
	}); err != nil {
		return err
	}
	postFrame, err := stream.Recv()
	if err != nil {
		return err
	}
	ack := postFrame.GetPostToolUseAck()
	if ack == nil {
		return fmt.Errorf("expected PostToolUseAck in context pressure turn")
	}
	if ack.GetHookCallId() != "hook-ctx-post-1" {
		return fmt.Errorf("unexpected PostToolUseAck hook_call_id %q", ack.GetHookCallId())
	}
	return stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_TurnResult{
			TurnResult: &harnessv2.TurnResult{
				TurnId:             startReq.TurnId,
				AssistantMessageId: "msg-ctx-pressure",
				FinalContent:       ack.GetAdditionalContext(),
			},
		},
	})
}

// sendEventOnlyPreTool sends an allow-gated PreToolUse for the given call and
// awaits the decision.
func (s *loopbackServer) sendEventOnlyPreTool(stream harnessv2.AgentHarness_RunTurnServer, callID string) error {
	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_PreToolUse{
			PreToolUse: &harnessv2.PreToolUseRequest{
				HookCallId: "hook-event-" + callID,
				ToolCallId: callID,
				ToolName:   "bash",
			},
		},
	}); err != nil {
		return err
	}
	frame, err := stream.Recv()
	if err != nil {
		return err
	}
	if decision := frame.GetPreToolUseDecision(); decision == nil || !decision.GetAllow() {
		return fmt.Errorf("expected allow decision for %s", callID)
	}
	return nil
}

// runEventCompleteOnlyNoPost emits PreToolUse followed only by a
// TOOL_EXECUTION_COMPLETE event, with no PostToolUseRequest frame at all.
func (s *loopbackServer) runEventCompleteOnlyNoPost(stream harnessv2.AgentHarness_RunTurnServer, startReq *harnessv2.StartTurnRequest) error {
	if err := s.sendEventOnlyPreTool(stream, "tc-event-only"); err != nil {
		return err
	}
	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_Event{
			Event: &harnessv2.SessionEvent{
				EventId:    "event-complete-only",
				Kind:       harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE,
				ToolCallId: "tc-event-only",
				ToolName:   "bash",
			},
		},
	}); err != nil {
		return err
	}
	return stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_TurnResult{
			TurnResult: &harnessv2.TurnResult{
				TurnId:       startReq.TurnId,
				FinalContent: "event complete",
			},
		},
	})
}

// runEventCompleteThenFailedPost emits a TOOL_EXECUTION_COMPLETE event with an
// empty ErrorMessage first, then a real PostToolUseRequest with
// Succeeded=false, verifying the definitive outcome still reaches the hook.
func (s *loopbackServer) runEventCompleteThenFailedPost(stream harnessv2.AgentHarness_RunTurnServer, startReq *harnessv2.StartTurnRequest) error {
	if err := s.sendEventOnlyPreTool(stream, "tc-event-fail"); err != nil {
		return err
	}
	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_Event{
			Event: &harnessv2.SessionEvent{
				EventId:    "event-complete-fail",
				Kind:       harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE,
				ToolCallId: "tc-event-fail",
				ToolName:   "bash",
			},
		},
	}); err != nil {
		return err
	}
	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_PostToolUse{
			PostToolUse: &harnessv2.PostToolUseRequest{
				HookCallId:   "hook-event-fail-post",
				ToolCallId:   "tc-event-fail",
				ToolName:     "bash",
				Succeeded:    false,
				ErrorMessage: "command exited 1",
			},
		},
	}); err != nil {
		return err
	}
	frame, err := stream.Recv()
	if err != nil {
		return err
	}
	if frame.GetPostToolUseAck() == nil {
		return fmt.Errorf("expected PostToolUseAck")
	}
	return stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_TurnResult{
			TurnResult: &harnessv2.TurnResult{
				TurnId:       startReq.TurnId,
				FinalContent: "event then failed post",
			},
		},
	})
}

func (s *loopbackServer) runBlockUntilAbort(stream harnessv2.AgentHarness_RunTurnServer, startReq *harnessv2.StartTurnRequest, turn *activeTurn) error {
	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_Event{
			Event: &harnessv2.SessionEvent{
				EventId: "ev-block-1",
				Kind:    harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING,
				Text:    "blocking",
			},
		},
	}); err != nil {
		return err
	}

	select {
	case <-turn.cancelCh:
		return stream.Send(&harnessv2.PluginTurnFrame{
			Payload: &harnessv2.PluginTurnFrame_TurnResult{
				TurnResult: &harnessv2.TurnResult{
					TurnId: startReq.TurnId,
					Error: &harnessv2.ErrorDetail{
						Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_TRANSIENT,
						HttpStatusCode: 499,
						Message:        "turn aborted",
					},
				},
			},
		})
	case <-stream.Context().Done():
		return stream.Context().Err()
	}
}

func (s *loopbackServer) AbortTurn(_ context.Context, req *harnessv2.AbortTurnRequest) (*harnessv2.AbortTurnResponse, error) {
	s.mu.Lock()
	turn := s.turns[req.SessionId]
	s.mu.Unlock()
	if turn != nil {
		turn.cancel()
	}
	return &harnessv2.AbortTurnResponse{}, nil
}

func (s *loopbackServer) ResumeSession(_ context.Context, req *harnessv2.ResumeSessionRequest) (*harnessv2.ResumeSessionResponse, error) {
	s.mu.Lock()
	_, ok := s.sessions[req.SessionId]
	s.mu.Unlock()
	if !ok {
		return &harnessv2.ResumeSessionResponse{
			Error: &harnessv2.ErrorDetail{
				Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
				HttpStatusCode: 404,
				Message:        "session not found",
			},
		}, nil
	}
	return &harnessv2.ResumeSessionResponse{}, nil
}

func (s *loopbackServer) ReadMCPResource(_ context.Context, req *harnessv2.ReadMCPResourceRequest) (*harnessv2.ReadMCPResourceResponse, error) {
	if req.ServerName == "loopback" && req.Uri == "loopback://env" {
		raw, _ := json.Marshal(os.Environ())
		return &harnessv2.ReadMCPResourceResponse{
			Contents: []*harnessv2.MCPResourceContent{{
				Uri:      req.Uri,
				MimeType: "application/json",
				Text:     string(raw),
			}},
		}, nil
	}
	if req.ServerName == "loopback" && req.Uri == "loopback://cwd" {
		wd, _ := os.Getwd()
		raw, _ := json.Marshal(wd)
		return &harnessv2.ReadMCPResourceResponse{
			Contents: []*harnessv2.MCPResourceContent{{
				Uri:      req.Uri,
				MimeType: "application/json",
				Text:     string(raw),
			}},
		}, nil
	}
	if req.ServerName == "loopback" && req.Uri == "loopback://session" {
		s.mu.Lock()
		sess := s.sessions[req.SessionId]
		s.mu.Unlock()
		if sess == nil {
			return &harnessv2.ReadMCPResourceResponse{
				Error: &harnessv2.ErrorDetail{
					Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
					HttpStatusCode: 404,
					Message:        "session not found",
				},
			}, nil
		}
		snapshot := map[string]any{
			"session_id":               sess.SessionId,
			"model":                    sess.Model,
			"profile":                  sess.Profile,
			"harness_env":              sess.HarnessEnv,
			"harness_options_json":     string(sess.HarnessOptionsJson),
			"available_tools":          sess.AvailableTools,
			"excluded_tools":           sess.ExcludedTools,
			"provider":                 sess.Provider,
			"mcp_servers":              sess.McpServers,
			"context_window_tokens":    sess.ContextWindowTokens,
			"auto_compact_token_limit": sess.AutoCompactTokenLimit,
		}
		raw, _ := json.Marshal(snapshot)
		return &harnessv2.ReadMCPResourceResponse{
			Contents: []*harnessv2.MCPResourceContent{{
				Uri:      req.Uri,
				MimeType: "application/json",
				Text:     string(raw),
			}},
		}, nil
	}
	return &harnessv2.ReadMCPResourceResponse{
		Contents: []*harnessv2.MCPResourceContent{{
			Uri:      req.Uri,
			MimeType: "text/plain",
			Text:     "resource:" + req.ServerName + ":" + req.Uri,
		}},
	}, nil
}

func (s *loopbackServer) CloseSession(_ context.Context, req *harnessv2.CloseSessionRequest) (*harnessv2.CloseSessionResponse, error) {
	s.mu.Lock()
	delete(s.sessions, req.SessionId)
	s.mu.Unlock()
	return &harnessv2.CloseSessionResponse{}, nil
}

func maybeWithholdHandshake() {
	countFile := os.Getenv("SOFA_LOOPBACK_HANG_ON_LAUNCH_FILE")
	if countFile == "" {
		return
	}
	if _, err := os.Stat(countFile); err == nil {
		if marker := os.Getenv("SOFA_LOOPBACK_PID_MARKER"); marker != "" {
			_ = os.WriteFile(marker, []byte(fmt.Sprintf("%d", os.Getpid())), 0o600)
		}
		time.Sleep(time.Hour)
	}
	_ = os.WriteFile(countFile, []byte(fmt.Sprintf("%d", os.Getpid())), 0o600)
}

func main() {
	maybeWithholdHandshake()
	sdk.Serve(newLoopbackServer())
}
