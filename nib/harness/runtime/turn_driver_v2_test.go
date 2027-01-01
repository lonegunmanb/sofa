package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/lonegunmanb/sofa/nib/sdk/go"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type v2TestHarnessServer struct {
	harnessv2.UnimplementedAgentHarnessServer
	capabilities *harnessv2.GetCapabilitiesResponse
	openReqCh    chan *harnessv2.OpenSessionRequest
	runTurn      func(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame]) error
}

func (s *v2TestHarnessServer) GetCapabilities(context.Context, *harnessv2.GetCapabilitiesRequest) (*harnessv2.GetCapabilitiesResponse, error) {
	if s.capabilities != nil {
		return s.capabilities, nil
	}
	return &harnessv2.GetCapabilitiesResponse{
		HarnessName:     "v2-loopback",
		ProtocolVersion: 2,
		BuiltinTools:    []*harnessv2.BuiltinToolSpec{{Name: "bash"}},
	}, nil
}

func (s *v2TestHarnessServer) OpenSession(_ context.Context, req *harnessv2.OpenSessionRequest) (*harnessv2.OpenSessionResponse, error) {
	if s.openReqCh != nil {
		s.openReqCh <- req
	}
	return &harnessv2.OpenSessionResponse{SessionId: req.GetSessionId()}, nil
}

func (s *v2TestHarnessServer) RunTurn(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame]) error {
	if s.runTurn == nil {
		return errors.New("missing v2 RunTurn script")
	}
	return s.runTurn(stream)
}

func (s *v2TestHarnessServer) CloseSession(context.Context, *harnessv2.CloseSessionRequest) (*harnessv2.CloseSessionResponse, error) {
	return &harnessv2.CloseSessionResponse{}, nil
}

func startV2TestOpener(t *testing.T, srv *v2TestHarnessServer) *GRPCClientOpener {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcServer := grpc.NewServer()
	harnessv2.RegisterAgentHarnessServer(grpcServer, srv)
	go func() { _ = grpcServer.Serve(lis) }()
	t.Cleanup(grpcServer.Stop)

	conn, err := grpc.NewClient(
		"passthrough:///"+lis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	opener := NewGRPCClientOpenerV2(harnessv2.NewAgentHarnessClient(conn))
	t.Cleanup(func() { _ = opener.Close() })
	return opener
}

func sendPluginFrame(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame], payload any) error {
	frame := &harnessv2.PluginTurnFrame{}
	switch p := payload.(type) {
	case *harnessv2.InvokeHostToolRequest:
		frame.Payload = &harnessv2.PluginTurnFrame_InvokeHostTool{InvokeHostTool: p}
	case *harnessv2.PreToolUseRequest:
		frame.Payload = &harnessv2.PluginTurnFrame_PreToolUse{PreToolUse: p}
	case *harnessv2.PostToolUseRequest:
		frame.Payload = &harnessv2.PluginTurnFrame_PostToolUse{PostToolUse: p}
	case *harnessv2.FlushAck:
		frame.Payload = &harnessv2.PluginTurnFrame_FlushAck{FlushAck: p}
	case *harnessv2.SessionEvent:
		frame.Payload = &harnessv2.PluginTurnFrame_Event{Event: p}
	case *harnessv2.TurnResult:
		frame.Payload = &harnessv2.PluginTurnFrame_TurnResult{TurnResult: p}
	default:
		return fmt.Errorf("unsupported plugin frame payload %T", payload)
	}
	return stream.Send(frame)
}

func observeToolResponse(resp *harnessv2.InvokeHostToolResponse) string {
	return fmt.Sprintf("tool:%s:%s:%s:%s", resp.GetToolCallId(), resp.GetResultType().String(), resp.GetTextResultForLlm(), resp.GetHandlerError())
}

func recvExpectedStart(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame]) error {
	frame, err := stream.Recv()
	if err != nil {
		return err
	}
	if frame.GetStartTurn() == nil {
		return fmt.Errorf("expected start_turn, got %T", frame.GetPayload())
	}
	return nil
}

func TestTurnDriverV2_MixedFramesNoDeadlock(t *testing.T) {
	t.Parallel()
	observed := make(chan string, 16)
	toolsSent := make(chan struct{})
	serverDone := make(chan error, 1)
	openReqCh := make(chan *harnessv2.OpenSessionRequest, 1)
	server := &v2TestHarnessServer{
		capabilities: &harnessv2.GetCapabilitiesResponse{
			HarnessName:     "v2-loopback",
			ProtocolVersion: 2,
			BuiltinTools: []*harnessv2.BuiltinToolSpec{{
				Name:               "ask_question",
				Category:           harnessv2.ToolCategory_TOOL_CATEGORY_META,
				PathArgKeys:        []string{"path"},
				ExpectsStreamStart: true,
			}},
		},
		openReqCh: openReqCh,
		runTurn: func(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame]) error {
			err := runMixedV2Script(stream, observed, toolsSent)
			serverDone <- err
			return err
		},
	}
	opener := startV2TestOpener(t, server)

	caps, err := opener.Capabilities(context.Background())
	require.NoError(t, err)
	assert.Equal(t, uint32(2), caps.ProtocolVersion)
	require.Len(t, caps.BuiltinTools, 1)
	assert.Equal(t, BuiltinToolSpec{
		Name:               "ask_question",
		Category:           ToolCategoryMeta,
		PathArgKeys:        []string{"path"},
		ExpectsStreamStart: true,
	}, caps.BuiltinTools[0])

	var (
		mu       sync.Mutex
		order    []string
		preIn    PreToolUseInput
		postIn   PostToolUseInput
		flusher  Flusher
		flushErr error
	)
	cfg := SessionConfig{
		SessionID:         "sess-v2",
		Model:             "gpt-5",
		HostToolNamespace: DefaultHostToolNamespace,
		PreToolUseHook: func(_ context.Context, input PreToolUseInput) (PreToolUseOutput, error) {
			mu.Lock()
			order = append(order, "pre-hook")
			preIn = input
			mu.Unlock()
			return PreToolUseOutput{
				Allow:                 false,
				DenyReason:            "denied by gate",
				ModifiedArgumentsJSON: []byte(`{"cmd":"echo"}`),
				AdditionalContext:     "pre-context",
			}, nil
		},
		PostToolUseContextHook: func(_ context.Context, input PostToolUseInput) (PostToolUseOutput, error) {
			mu.Lock()
			order = append(order, "post-hook")
			postIn = input
			mu.Unlock()
			return PostToolUseOutput{AdditionalContext: "post-context"}, nil
		},
		ToolHandlers: map[string]ToolHandler{
			"alpha": func(ctx context.Context, call ToolInvocation) (ToolOutput, error) {
				mu.Lock()
				order = append(order, "tool-alpha")
				mu.Unlock()
				<-toolsSent
				flushErr = flusher.Flush(ctx)
				return ToolOutput{ResultType: HostToolResultSuccess, TextResultForLLM: "alpha-ok"}, nil
			},
			"beta": func(context.Context, ToolInvocation) (ToolOutput, error) {
				mu.Lock()
				order = append(order, "tool-beta")
				mu.Unlock()
				return ToolOutput{ResultType: HostToolResultSuccess, TextResultForLLM: "beta-ok"}, nil
			},
		},
	}
	session, err := opener.Open(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, "sess-v2", session.ID())
	openReq := <-openReqCh
	assert.Equal(t, "sess-v2", openReq.GetSessionId())
	assert.Equal(t, DefaultHostToolNamespace, openReq.GetHostToolNamespace())
	require.Equal(t, "gpt-5", openReq.GetModel())

	flusher = session.(Flusher)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var events []Event
	summary, err := session.RunTurn(ctx, "hello", func(event Event) { events = append(events, event) })
	require.NoError(t, err)
	require.NoError(t, <-serverDone)
	assert.Equal(t, "turn-1", summary.TurnID)
	assert.Equal(t, "done", summary.FinalContent)

	assert.NoError(t, flushErr)
	seen := drainObserved(observed, 5)
	assert.True(t, containsObserved(seen, "flush:"))
	assert.True(t, containsObserved(seen, "tool:call-beta:HOST_TOOL_RESULT_TYPE_SUCCESS:beta-ok:"))
	assert.True(t, containsObserved(seen, "tool:call-alpha:HOST_TOOL_RESULT_TYPE_SUCCESS:alpha-ok:"))
	assert.True(t, containsObserved(seen, "pre:hook-pre-1:false:denied by gate:{\"cmd\":\"echo\"}:pre-context"))
	assert.True(t, containsObserved(seen, "post:hook-post-1:post-context"))

	assert.Equal(t, "hook-pre-1", preIn.HookCallID)
	assert.Equal(t, ToolCategoryExec, preIn.Category)
	assert.Equal(t, ObservationChannelHook, preIn.Channel)
	assert.Equal(t, "sub-1", preIn.SubagentID)
	assert.Equal(t, "hook-post-1", postIn.HookCallID)
	assert.True(t, postIn.Succeeded)
	assert.True(t, postIn.HasExitCode)
	assert.Equal(t, int32(7), postIn.ExitCode)
	assert.Equal(t, ObservationChannelStream, postIn.Channel)
	assert.Equal(t, "sub-2", postIn.SubagentID)
	assert.Equal(t, []byte(`{"x":1}`), postIn.ArgumentsJSON)

	mu.Lock()
	assert.Contains(t, order, "pre-hook")
	assert.Contains(t, order, "post-hook")
	assert.Contains(t, order, "tool-alpha")
	assert.Contains(t, order, "tool-beta")
	mu.Unlock()
	require.NotEmpty(t, events)
	assert.Equal(t, EventModelStepStarted, events[len(events)-1].Kind)
}

func runMixedV2Script(
	stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame],
	observed chan<- string,
	toolsSent chan<- struct{},
) error {
	if err := recvExpectedStart(stream); err != nil {
		return err
	}
	tools := []*harnessv2.InvokeHostToolRequest{
		{ToolCallId: "call-alpha", ToolName: "alpha", ArgumentsJson: []byte(`{"n":1}`)},
		{ToolCallId: "call-beta", ToolName: "mcp__nib_host__beta", ArgumentsJson: []byte(`{"n":2}`)},
	}
	for _, req := range tools {
		if err := sendPluginFrame(stream, req); err != nil {
			return err
		}
	}
	close(toolsSent)

	state := &mixedScriptState{observed: observed}
	flushID, err := state.awaitFlush(stream)
	if err != nil {
		return err
	}
	if err := sendPluginFrame(stream, &harnessv2.PreToolUseRequest{
		HookCallId: "hook-pre-1", ToolCallId: "nonhost-1", ToolName: "shell",
		ArgumentsJson: []byte(`{"cmd":"ls"}`), ToolCategory: harnessv2.ToolCategory_TOOL_CATEGORY_EXEC,
		CommandPreview: "ls", Channel: harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK, SubagentId: "sub-1",
	}); err != nil {
		return err
	}
	if err := sendPluginFrame(stream, &harnessv2.PostToolUseRequest{
		HookCallId: "hook-post-1", ToolCallId: "nonhost-1", ToolName: "shell", Succeeded: true,
		ExitCode: 7, HasExitCode: true, Channel: harnessv2.ObservationChannel_OBSERVATION_CHANNEL_STREAM,
		SubagentId: "sub-2", ArgumentsJson: []byte(`{"x":1}`),
	}); err != nil {
		return err
	}
	if err := state.awaitHookAndTool(stream); err != nil {
		return err
	}
	if err := sendPluginFrame(stream, &harnessv2.FlushAck{FlushId: flushID}); err != nil {
		return err
	}
	if err := state.awaitReturnedTool(stream, "call-alpha"); err != nil {
		return err
	}
	if err := sendPluginFrame(stream, &harnessv2.SessionEvent{
		EventId: "evt-1", Kind: harnessv2.SessionEventKind_SESSION_EVENT_KIND_MODEL_STEP_STARTED,
	}); err != nil {
		return err
	}
	return sendPluginFrame(stream, &harnessv2.TurnResult{
		TurnId: "turn-1", AssistantMessageId: "msg-1", FinalContent: "done",
	})
}

type mixedScriptState struct {
	observed  chan<- string
	gotPre    bool
	gotPost   bool
	gotReturn bool
}

func (s *mixedScriptState) awaitFlush(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame]) (string, error) {
	for {
		frame, err := stream.Recv()
		if err != nil {
			return "", err
		}
		if req := frame.GetFlushRequest(); req != nil {
			s.observed <- "flush:" + req.GetFlushId()
			return req.GetFlushId(), nil
		}
		if resp := frame.GetInvokeHostToolResponse(); resp != nil {
			s.observed <- observeToolResponse(resp)
			if resp.GetToolCallId() == "call-beta" {
				s.gotReturn = true
			}
		}
	}
}

func (s *mixedScriptState) awaitHookAndTool(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame]) error {
	for !s.gotPre || !s.gotPost || !s.gotReturn {
		frame, err := stream.Recv()
		if err != nil {
			return err
		}
		switch payload := frame.GetPayload().(type) {
		case *harnessv2.HostTurnFrame_PreToolUseDecision:
			decision := payload.PreToolUseDecision
			s.observed <- fmt.Sprintf("pre:%s:%t:%s:%s:%s",
				decision.GetHookCallId(), decision.GetAllow(), decision.GetDenyReason(),
				decision.GetModifiedArgumentsJson(), decision.GetAdditionalContext())
			s.gotPre = true
		case *harnessv2.HostTurnFrame_PostToolUseAck:
			ack := payload.PostToolUseAck
			s.observed <- fmt.Sprintf("post:%s:%s", ack.GetHookCallId(), ack.GetAdditionalContext())
			s.gotPost = true
		case *harnessv2.HostTurnFrame_InvokeHostToolResponse:
			s.observed <- observeToolResponse(payload.InvokeHostToolResponse)
			if payload.InvokeHostToolResponse.GetToolCallId() == "call-beta" {
				s.gotReturn = true
			}
		}
	}
	return nil
}

func (s *mixedScriptState) awaitReturnedTool(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame], callID string) error {
	for {
		frame, err := stream.Recv()
		if err != nil {
			return err
		}
		if resp := frame.GetInvokeHostToolResponse(); resp != nil {
			s.observed <- observeToolResponse(resp)
			if resp.GetToolCallId() == callID {
				return nil
			}
		}
	}
}

func drainObserved(observed <-chan string, count int) []string {
	out := make([]string, 0, count)
	for range count {
		out = append(out, <-observed)
	}
	return out
}

func containsObserved(values []string, want string) bool {
	for _, value := range values {
		if strings.Contains(value, want) {
			return true
		}
	}
	return false
}

func TestTurnDriverV2_PostToolUseBeforeHostToolOrdering(t *testing.T) {
	t.Parallel()
	observed := make(chan string, 8)
	serverDone := make(chan error, 1)
	server := &v2TestHarnessServer{runTurn: func(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame]) error {
		err := runOrderedV2Script(stream, observed)
		serverDone <- err
		return err
	}}
	opener := startV2TestOpener(t, server)

	var (
		mu    sync.Mutex
		order []string
	)
	cfg := SessionConfig{
		SessionID: "sess-order",
		Model:     "gpt-5",
		PostToolUseHook: func(context.Context, PostToolUseInput) error {
			mu.Lock()
			order = append(order, "post-hook")
			mu.Unlock()
			return nil
		},
		ToolHandlers: map[string]ToolHandler{
			"echo": func(context.Context, ToolInvocation) (ToolOutput, error) {
				mu.Lock()
				order = append(order, "host-tool")
				mu.Unlock()
				return ToolOutput{ResultType: HostToolResultSuccess, TextResultForLLM: "echo-ok"}, nil
			},
		},
	}
	session, err := opener.Open(context.Background(), cfg)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = session.RunTurn(ctx, "go", nil)
	require.NoError(t, err)
	require.NoError(t, <-serverDone)

	mu.Lock()
	require.Equal(t, []string{"post-hook", "host-tool"}, order)
	mu.Unlock()
	seen := drainObserved(observed, 2)
	assert.True(t, strings.HasPrefix(seen[0], "ack:hook-order-1:"), "got %q", seen[0])
	assert.True(t, strings.HasPrefix(seen[1], "tool:order-call:HOST_TOOL_RESULT_TYPE_SUCCESS:echo-ok:"), "got %q", seen[1])
}

func runOrderedV2Script(
	stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame],
	observed chan<- string,
) error {
	if err := recvExpectedStart(stream); err != nil {
		return err
	}
	if err := sendPluginFrame(stream, &harnessv2.PostToolUseRequest{
		HookCallId: "hook-order-1", ToolCallId: "nonhost-order", ToolName: "shell", Succeeded: true,
	}); err != nil {
		return err
	}
	if err := sendPluginFrame(stream, &harnessv2.InvokeHostToolRequest{
		ToolCallId: "order-call", ToolName: "echo",
	}); err != nil {
		return err
	}
	var gotAck, gotTool bool
	for !gotAck || !gotTool {
		frame, err := stream.Recv()
		if err != nil {
			return err
		}
		switch payload := frame.GetPayload().(type) {
		case *harnessv2.HostTurnFrame_PostToolUseAck:
			observed <- "ack:" + payload.PostToolUseAck.GetHookCallId() + ":" + payload.PostToolUseAck.GetAdditionalContext()
			gotAck = true
		case *harnessv2.HostTurnFrame_InvokeHostToolResponse:
			observed <- observeToolResponse(payload.InvokeHostToolResponse)
			gotTool = true
		}
	}
	return sendPluginFrame(stream, &harnessv2.TurnResult{TurnId: "turn-order", FinalContent: "ok"})
}

func TestTurnDriverV2_UnknownHostToolAndCustomNamespace(t *testing.T) {
	t.Parallel()
	observed := make(chan string, 8)
	serverDone := make(chan error, 1)
	server := &v2TestHarnessServer{runTurn: func(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame]) error {
		err := runHostToolErrorScript(stream, observed)
		serverDone <- err
		return err
	}}
	opener := startV2TestOpener(t, server)
	cfg := SessionConfig{
		SessionID:         "sess-errors",
		Model:             "gpt-5",
		HostToolNamespace: "custom_ns",
		ToolHandlers: map[string]ToolHandler{
			"ok": func(context.Context, ToolInvocation) (ToolOutput, error) {
				return ToolOutput{ResultType: HostToolResultSuccess, TextResultForLLM: "custom-ok"}, nil
			},
			"fail": func(context.Context, ToolInvocation) (ToolOutput, error) {
				return ToolOutput{HandlerError: "boom", TextResultForLLM: ""}, errors.New("boom")
			},
		},
	}
	session, err := opener.Open(context.Background(), cfg)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = session.RunTurn(ctx, "go", nil)
	require.NoError(t, err)
	require.NoError(t, <-serverDone)

	seen := drainObserved(observed, 3)
	assert.True(t, containsObserved(seen, "tool:call-unknown:HOST_TOOL_RESULT_TYPE_FAILURE:"), "got %q", seen)
	assert.True(t, containsObserved(seen, "unknown host tool"), "got %q", seen)
	assert.True(t, containsObserved(seen, "tool:call-fail:HOST_TOOL_RESULT_TYPE_FAILURE:boom:boom"), "got %q", seen)
	assert.True(t, containsObserved(seen, "tool:call-ok:HOST_TOOL_RESULT_TYPE_SUCCESS:custom-ok:"), "got %q", seen)
}

func runHostToolErrorScript(
	stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame],
	observed chan<- string,
) error {
	if err := recvExpectedStart(stream); err != nil {
		return err
	}
	for _, req := range []*harnessv2.InvokeHostToolRequest{
		{ToolCallId: "call-unknown", ToolName: "mcp__custom_ns__missing"},
		{ToolCallId: "call-fail", ToolName: "fail"},
		{ToolCallId: "call-ok", ToolName: "mcp__custom_ns__ok"},
	} {
		if err := sendPluginFrame(stream, req); err != nil {
			return err
		}
	}
	for range 3 {
		frame, err := stream.Recv()
		if err != nil {
			return err
		}
		if resp := frame.GetInvokeHostToolResponse(); resp != nil {
			observed <- observeToolResponse(resp)
		}
	}
	return sendPluginFrame(stream, &harnessv2.TurnResult{TurnId: "turn-errors", FinalContent: "done"})
}

func TestTurnDriverV2_FlushWithoutActiveTurnAndTimeoutLateAck(t *testing.T) {
	t.Parallel()
	observed := make(chan string, 8)
	serverDone := make(chan error, 1)
	server := &v2TestHarnessServer{runTurn: func(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame]) error {
		err := runFlushTimeoutScript(stream, observed)
		serverDone <- err
		return err
	}}
	opener := startV2TestOpener(t, server)

	noActiveSession, err := opener.Open(context.Background(), SessionConfig{SessionID: "sess-idle", Model: "gpt-5"})
	require.NoError(t, err)
	err = noActiveSession.(Flusher).Flush(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no active turn")
	require.NoError(t, noActiveSession.Close(context.Background()))

	var (
		mu        sync.Mutex
		firstErr  error
		secondErr error
		flusher   Flusher
	)
	cfg := SessionConfig{
		SessionID: "sess-flush",
		Model:     "gpt-5",
		ToolHandlers: map[string]ToolHandler{
			"trigger": func(ctx context.Context, _ ToolInvocation) (ToolOutput, error) {
				shortCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
				err1 := flusher.Flush(shortCtx)
				cancel()
				err2 := flusher.Flush(ctx)
				mu.Lock()
				firstErr = err1
				secondErr = err2
				mu.Unlock()
				return ToolOutput{ResultType: HostToolResultSuccess, TextResultForLLM: "triggered"}, nil
			},
		},
	}
	session, err := opener.Open(context.Background(), cfg)
	require.NoError(t, err)
	flusher = session.(Flusher)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = session.RunTurn(ctx, "go", nil)
	require.NoError(t, err)
	require.NoError(t, <-serverDone)
	mu.Lock()
	assert.ErrorIs(t, firstErr, context.DeadlineExceeded)
	assert.NoError(t, secondErr)
	mu.Unlock()
	seen := drainObserved(observed, 3)
	assert.True(t, containsObserved(seen, "flush:"), "got %q", seen)
	assert.True(t, containsObserved(seen, "tool:flush-call:HOST_TOOL_RESULT_TYPE_SUCCESS:triggered:"), "got %q", seen)
}

func runFlushTimeoutScript(
	stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame],
	observed chan<- string,
) error {
	if err := recvExpectedStart(stream); err != nil {
		return err
	}
	if err := sendPluginFrame(stream, &harnessv2.InvokeHostToolRequest{
		ToolCallId: "flush-call", ToolName: "trigger",
	}); err != nil {
		return err
	}
	var flushIDs []string
	for len(flushIDs) < 2 {
		frame, err := stream.Recv()
		if err != nil {
			return err
		}
		if req := frame.GetFlushRequest(); req != nil {
			flushIDs = append(flushIDs, req.GetFlushId())
			observed <- "flush:" + req.GetFlushId()
		}
	}
	// Late ack for the timed-out first flush, then duplicate acks for the second.
	for _, id := range []string{flushIDs[0], flushIDs[1], flushIDs[1]} {
		if err := sendPluginFrame(stream, &harnessv2.FlushAck{FlushId: id}); err != nil {
			return err
		}
	}
	for {
		frame, err := stream.Recv()
		if err != nil {
			return err
		}
		if resp := frame.GetInvokeHostToolResponse(); resp != nil {
			observed <- observeToolResponse(resp)
			break
		}
	}
	return sendPluginFrame(stream, &harnessv2.TurnResult{TurnId: "turn-flush", FinalContent: "done"})
}

type v2HelperProcessServer struct {
	harnessv2.UnimplementedAgentHarnessServer
}

func (s *v2HelperProcessServer) GetCapabilities(context.Context, *harnessv2.GetCapabilitiesRequest) (*harnessv2.GetCapabilitiesResponse, error) {
	return &harnessv2.GetCapabilitiesResponse{
		HarnessName:     "v2-subprocess",
		ProtocolVersion: 2,
		BuiltinTools:    []*harnessv2.BuiltinToolSpec{{Name: "helper_tool"}},
	}, nil
}

func (s *v2HelperProcessServer) OpenSession(_ context.Context, req *harnessv2.OpenSessionRequest) (*harnessv2.OpenSessionResponse, error) {
	return &harnessv2.OpenSessionResponse{SessionId: req.GetSessionId()}, nil
}

func (s *v2HelperProcessServer) RunTurn(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame]) error {
	frame, err := stream.Recv()
	if err != nil {
		return err
	}
	start := frame.GetStartTurn()
	if start == nil {
		return fmt.Errorf("expected start_turn, got %T", frame.GetPayload())
	}
	if err := sendPluginFrame(stream, &harnessv2.SessionEvent{
		EventId: "evt-proc", Kind: harnessv2.SessionEventKind_SESSION_EVENT_KIND_MODEL_STEP_STARTED,
	}); err != nil {
		return err
	}
	return sendPluginFrame(stream, &harnessv2.TurnResult{
		TurnId: start.GetTurnId(), FinalContent: "v2-subprocess:" + start.GetPrompt(),
	})
}

func (s *v2HelperProcessServer) CloseSession(context.Context, *harnessv2.CloseSessionRequest) (*harnessv2.CloseSessionResponse, error) {
	return &harnessv2.CloseSessionResponse{}, nil
}

func TestV2PluginHelperProcess(t *testing.T) {
	if os.Getenv("SOFA_V2_PLUGIN_HELPER") != "1" {
		return
	}
	sdk.Serve(&v2HelperProcessServer{})
}

func TestGRPCClientOpenerAutoRoutesV2SubprocessHandshake(t *testing.T) {
	t.Parallel()
	cfg := baseClientConfig(OpenerOptions{})
	cmd := exec.Command(os.Args[0], "-test.run=^TestV2PluginHelperProcess$")
	cmd.Env = []string{"SOFA_V2_PLUGIN_HELPER=1"} //nolint:tmgocheck // helper process uses the test binary and only needs the plugin mode flag
	cfg.Cmd = cmd
	opener, err := NewOpenerFromClientConfig(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	caps, err := opener.Capabilities(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "v2-subprocess", caps.HarnessName)
	assert.Equal(t, uint32(2), caps.ProtocolVersion)
	require.Len(t, caps.BuiltinTools, 1)
	assert.Equal(t, "helper_tool", caps.BuiltinTools[0].Name)

	session, err := opener.Open(context.Background(), SessionConfig{SessionID: "sess-proc", Model: "gpt-5"})
	require.NoError(t, err)
	var events []Event
	result, err := session.RunTurn(context.Background(), "hello", func(event Event) {
		events = append(events, event)
	})
	require.NoError(t, err)
	assert.Equal(t, "v2-subprocess:hello", result.FinalContent)
	require.Len(t, events, 1)
	assert.Equal(t, EventModelStepStarted, events[0].Kind)
	require.NoError(t, session.Close(context.Background()))
}
