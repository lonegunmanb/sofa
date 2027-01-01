package session

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type slice249V2PluginServer struct {
	harnessv2.UnimplementedAgentHarnessServer
	runTurn func(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame]) error
}

func (s *slice249V2PluginServer) GetCapabilities(context.Context, *harnessv2.GetCapabilitiesRequest) (*harnessv2.GetCapabilitiesResponse, error) {
	return &harnessv2.GetCapabilitiesResponse{
		HarnessName:     "copilot-sim",
		ProtocolVersion: 2,
		BuiltinTools: []*harnessv2.BuiltinToolSpec{{
			Name:               "bash",
			Category:           harnessv2.ToolCategory_TOOL_CATEGORY_EXEC,
			ExpectsStreamStart: true,
		}},
	}, nil
}

func (s *slice249V2PluginServer) OpenSession(_ context.Context, req *harnessv2.OpenSessionRequest) (*harnessv2.OpenSessionResponse, error) {
	return &harnessv2.OpenSessionResponse{SessionId: req.GetSessionId()}, nil
}

func (s *slice249V2PluginServer) RunTurn(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame]) error {
	if s.runTurn == nil {
		return fmt.Errorf("missing v2 RunTurn script")
	}
	return s.runTurn(stream)
}

func (s *slice249V2PluginServer) CloseSession(context.Context, *harnessv2.CloseSessionRequest) (*harnessv2.CloseSessionResponse, error) {
	return &harnessv2.CloseSessionResponse{}, nil
}

func startSlice249V2Opener(t *testing.T, srv *slice249V2PluginServer) *runtime.GRPCClientOpener {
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
	opener := runtime.NewGRPCClientOpenerV2(harnessv2.NewAgentHarnessClient(conn))
	t.Cleanup(func() { _ = opener.Close() })
	return opener
}

func slice249SendPreTool(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame], hookID string, args []byte) error {
	return stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_PreToolUse{
			PreToolUse: &harnessv2.PreToolUseRequest{
				HookCallId:     hookID,
				ToolName:       "bash",
				ArgumentsJson:  append([]byte(nil), args...),
				ToolCategory:   harnessv2.ToolCategory_TOOL_CATEGORY_EXEC,
				CommandPreview: string(args),
				Channel:        harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK,
			},
		},
	})
}

func slice249RecvPreToolDecision(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame], hookID string, expected []byte) error {
	frame, err := stream.Recv()
	if err != nil {
		return err
	}
	decision := frame.GetPreToolUseDecision()
	if decision == nil {
		return fmt.Errorf("expected PreToolUseDecision for %s, got %T", hookID, frame.GetPayload())
	}
	if decision.GetHookCallId() != hookID {
		return fmt.Errorf("decision hook id = %q, want %q", decision.GetHookCallId(), hookID)
	}
	if !decision.GetAllow() {
		return fmt.Errorf("decision denied %s: %s", hookID, decision.GetDenyReason())
	}
	if !bytes.Equal(decision.GetModifiedArgumentsJson(), expected) {
		return fmt.Errorf("modified args for %s = %s, want %s", hookID, decision.GetModifiedArgumentsJson(), expected)
	}
	return nil
}

func slice249RewriteScript(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame]) error {
	startFrame, err := stream.Recv()
	if err != nil {
		return err
	}
	if startFrame.GetStartTurn() == nil {
		return fmt.Errorf("expected start_turn, got %T", startFrame.GetPayload())
	}
	originalA := []byte(`{"command":"cat a.txt"}`)
	rewrittenA := []byte(`{"command":"sed -n '1,5p' a.txt"}`)
	originalB := []byte(`{"command":"write mutated.txt"}`)
	rewrittenB := []byte(`{"command":"printf done > mutated.txt"}`)
	for _, tc := range []struct {
		hookID  string
		orig    []byte
		rewrite []byte
	}{
		{hookID: "hook-pre-read", orig: originalA, rewrite: rewrittenA},
		{hookID: "hook-pre-write", orig: originalB, rewrite: rewrittenB},
	} {
		if err := slice249SendPreTool(stream, tc.hookID, tc.orig); err != nil {
			return err
		}
		if err := slice249RecvPreToolDecision(stream, tc.hookID, tc.rewrite); err != nil {
			return err
		}
	}
	// Native stream starts arrive out of order; both carry rewritten args.
	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_Event{
			Event: &harnessv2.SessionEvent{
				EventId:       "evt-start-write",
				Kind:          harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START,
				ToolCallId:    "call_copilot_write",
				ToolName:      "bash",
				ArgumentsJson: rewrittenB,
			},
		},
	}); err != nil {
		return err
	}
	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_Event{
			Event: &harnessv2.SessionEvent{
				EventId:       "evt-start-read",
				Kind:          harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START,
				ToolCallId:    "call_copilot_read",
				ToolName:      "bash",
				ArgumentsJson: rewrittenA,
			},
		},
	}); err != nil {
		return err
	}
	// Anonymous hook completions (no native tool_call_id) also arrive out of order.
	if err := slice249SendAnonymousPost(stream, "post-write", rewrittenB); err != nil {
		return err
	}
	if err := slice249SendAnonymousPost(stream, "post-read", rewrittenA); err != nil {
		return err
	}
	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_TurnResult{
			TurnResult: &harnessv2.TurnResult{
				TurnId:             "turn-1",
				AssistantMessageId: "msg-1",
				FinalContent:       "done",
			},
		},
	}); err != nil {
		return err
	}
	return nil
}

func slice249SendAnonymousPost(
	stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame],
	hookID string,
	rewritten []byte,
) error {
	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_PostToolUse{
			PostToolUse: &harnessv2.PostToolUseRequest{
				HookCallId:    hookID,
				ToolName:      "bash",
				Succeeded:     true,
				Channel:       harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK,
				ArgumentsJson: append([]byte(nil), rewritten...),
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
		return fmt.Errorf("expected PostToolUseAck for %s, got %T", hookID, frame.GetPayload())
	}
	return nil
}

func TestSlice249Copilot_V2HookRewriteBindsTurnGateSlot(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		ProtocolVersion: 2,
		BuiltinTools:    slice249CopilotManifest(),
		ReadOnlyCallCap: 4,
		FlushHook:       func(context.Context) error { return nil },
	})
	t.Cleanup(func() {
		if gates.turnGate != nil && gates.turnGate.actor != nil {
			gates.turnGate.actor.Close()
		}
	})
	originalA := []byte(`{"command":"cat a.txt"}`)
	rewrittenA := []byte(`{"command":"sed -n '1,5p' a.txt"}`)
	originalB := []byte(`{"command":"write mutated.txt"}`)
	rewrittenB := []byte(`{"command":"printf done > mutated.txt"}`)

	opener := startSlice249V2Opener(t, &slice249V2PluginServer{runTurn: slice249RewriteScript})
	cfg := assembleLockedPhaseSessionConfig(runtime.SessionConfig{
		SessionID:         "sess-s249-rewrite",
		Model:             "gpt-5",
		HostToolNamespace: runtime.DefaultHostToolNamespace,
	}, gates, nil, nil)
	gatePreHook := cfg.PreToolUseHook
	cfg.PreToolUseHook = func(ctx context.Context, input runtime.PreToolUseInput) (runtime.PreToolUseOutput, error) {
		out, err := gatePreHook(ctx, input)
		if err != nil || !out.Allow {
			return out, err
		}
		switch {
		case bytes.Equal(input.ArgumentsJSON, originalA):
			out.ModifiedArgumentsJSON = append([]byte(nil), rewrittenA...)
		case bytes.Equal(input.ArgumentsJSON, originalB):
			out.ModifiedArgumentsJSON = append([]byte(nil), rewrittenB...)
		}
		return out, nil
	}
	gatePostHook := cfg.PostToolUseContextHook
	var activeAfterPost []int
	cfg.PostToolUseContextHook = func(ctx context.Context, input runtime.PostToolUseInput) (runtime.PostToolUseOutput, error) {
		out, err := gatePostHook(ctx, input)
		activeAfterPost = append(activeAfterPost, gates.ActiveToolCalls())
		return out, err
	}

	session, err := opener.Open(ctx, cfg)
	require.NoError(t, err)
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	summary, err := session.RunTurn(runCtx, "run rewritten bash", func(ev runtime.Event) {
		gates.ObserveSessionEvent(gates.SessionGeneration(), ev)
	})
	require.NoError(t, err)
	assert.Equal(t, "done", summary.FinalContent)
	assert.Equal(t, []int{1, 0}, activeAfterPost, "anonymous rewritten completions must release exactly one slot each in order")
	assert.Equal(t, 0, gates.ActiveToolCalls(), "no TurnGate slot may leak after A->A' rewritten calls complete")
}
