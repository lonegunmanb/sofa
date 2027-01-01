package runtime_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

func utf16LEDiagnostic(s string) string {
	units := utf16.Encode([]rune(s))
	raw := make([]byte, len(units)*2)
	for i, unit := range units {
		binary.LittleEndian.PutUint16(raw[i*2:], unit)
	}
	return string(raw)
}

// utf8RecordingHarness is a real in-memory AgentHarness server: it requests a host tool, then a
// non-host pre-tool-use decision, and keeps the frames the host actually marshaled back.
type utf8RecordingHarness struct {
	harnessv2.UnimplementedAgentHarnessServer

	startTurn       *harnessv2.StartTurnRequest
	toolResponse    *harnessv2.InvokeHostToolResponse
	preToolDecision *harnessv2.PreToolUseDecision
	postToolAck     *harnessv2.PostToolUseAck
}

func (h *utf8RecordingHarness) GetCapabilities(context.Context, *harnessv2.GetCapabilitiesRequest) (*harnessv2.GetCapabilitiesResponse, error) {
	return &harnessv2.GetCapabilitiesResponse{
		HarnessName:     "utf8-recording",
		ProtocolVersion: 2,
		BuiltinTools: []*harnessv2.BuiltinToolSpec{{
			Name:               "bash",
			Category:           harnessv2.ToolCategory_TOOL_CATEGORY_EXEC,
			ExpectsStreamStart: true,
		}},
	}, nil
}

func (h *utf8RecordingHarness) OpenSession(_ context.Context, req *harnessv2.OpenSessionRequest) (*harnessv2.OpenSessionResponse, error) {
	return &harnessv2.OpenSessionResponse{SessionId: req.GetSessionId()}, nil
}

func (h *utf8RecordingHarness) RunTurn(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame]) error {
	frame, err := stream.Recv()
	if err != nil {
		return err
	}
	h.startTurn = frame.GetStartTurn()

	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_InvokeHostTool{
			InvokeHostTool: &harnessv2.InvokeHostToolRequest{
				ToolCallId:    "tc-utf8",
				ToolName:      "echo_host",
				ArgumentsJson: []byte(`{}`),
			},
		},
	}); err != nil {
		return err
	}
	if frame, err = stream.Recv(); err != nil {
		return err
	}
	h.toolResponse = frame.GetInvokeHostToolResponse()

	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_PreToolUse{
			PreToolUse: &harnessv2.PreToolUseRequest{
				HookCallId: "hook-utf8",
				ToolCallId: "tc-write",
				ToolName:   "write_file",
			},
		},
	}); err != nil {
		return err
	}
	if frame, err = stream.Recv(); err != nil {
		return err
	}
	h.preToolDecision = frame.GetPreToolUseDecision()

	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_PostToolUse{
			PostToolUse: &harnessv2.PostToolUseRequest{
				HookCallId:   "post-hook-utf8",
				ToolCallId:   "tc-write",
				ToolName:     "write_file",
				Succeeded:    false,
				ErrorMessage: "tool failed",
			},
		},
	}); err != nil {
		return err
	}
	if frame, err = stream.Recv(); err != nil {
		return err
	}
	h.postToolAck = frame.GetPostToolUseAck()

	return stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_TurnResult{
			TurnResult: &harnessv2.TurnResult{TurnId: "turn-utf8", FinalContent: "done"},
		},
	})
}

func TestProtoMarshalRejectsInvalidUTF8InHostTurnFrame(t *testing.T) {
	t.Parallel()

	_, err := proto.Marshal(&harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_StartTurn{
			StartTurn: &harnessv2.StartTurnRequest{SessionId: "s", TurnId: "t", Prompt: "bad \xff byte"},
		},
	})
	require.Error(t, err, "the raw invalid payload is exactly what used to break RunTurn")
	assert.Contains(t, err.Error(), "invalid UTF-8")
}

type rawFrameHarness struct {
	harnessv2.UnimplementedAgentHarnessServer

	mu      sync.Mutex
	openReq *harnessv2.OpenSessionRequest
	frames  []*harnessv2.HostTurnFrame
}

func (h *rawFrameHarness) GetCapabilities(context.Context, *harnessv2.GetCapabilitiesRequest) (*harnessv2.GetCapabilitiesResponse, error) {
	return &harnessv2.GetCapabilitiesResponse{
		HarnessName:     "raw-frame",
		ProtocolVersion: 2,
		BuiltinTools: []*harnessv2.BuiltinToolSpec{{
			Name:               "bash",
			Category:           harnessv2.ToolCategory_TOOL_CATEGORY_EXEC,
			ExpectsStreamStart: true,
		}},
	}, nil
}

func (h *rawFrameHarness) OpenSession(_ context.Context, req *harnessv2.OpenSessionRequest) (*harnessv2.OpenSessionResponse, error) {
	h.mu.Lock()
	h.openReq = req
	h.mu.Unlock()
	return &harnessv2.OpenSessionResponse{SessionId: req.GetSessionId()}, nil
}

func (h *rawFrameHarness) RunTurn(stream grpc.BidiStreamingServer[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame]) error {
	for {
		frame, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		h.mu.Lock()
		h.frames = append(h.frames, frame)
		h.mu.Unlock()
	}
	return stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_TurnResult{
			TurnResult: &harnessv2.TurnResult{TurnId: "turn-raw", FinalContent: "done"},
		},
	})
}

func newHarnessBufconnConn(t *testing.T, listener *bufconn.Listener) *grpc.ClientConn {
	t.Helper()
	cfg := runtime.NewClientConfig(runtime.OpenerOptions{})
	require.NotEmpty(t, cfg.GRPCDialOptions, "harness client config must carry grpcutf8 dial options")

	opts := []grpc.DialOption{
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	}
	opts = append(opts, cfg.GRPCDialOptions...)
	conn, err := grpc.NewClient("passthrough:///bufconn", opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestConfiguredHarnessDialOptionsSanitizeUnaryAndStreamRPCs(t *testing.T) {
	t.Parallel()

	harness := &rawFrameHarness{}
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	harnessv2.RegisterAgentHarnessServer(server, harness)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	conn := newHarnessBufconnConn(t, listener)
	client := harnessv2.NewAgentHarnessClient(conn)

	openReq := &harnessv2.OpenSessionRequest{
		SessionId:    "sess-raw",
		Model:        "gpt-5",
		SystemPrompt: "system \xff",
	}
	openResp, err := client.OpenSession(t.Context(), openReq)
	require.NoError(t, err)
	assert.Equal(t, "sess-raw", openResp.GetSessionId())

	harness.mu.Lock()
	gotOpen := harness.openReq
	harness.mu.Unlock()
	require.NotNil(t, gotOpen)
	assert.True(t, utf8.ValidString(gotOpen.GetSystemPrompt()))
	assert.Equal(t, "system \uFFFD", gotOpen.GetSystemPrompt())
	assert.Equal(t, "system \xff", openReq.GetSystemPrompt(), "unary interceptor must clone, not mutate the caller")

	stream, err := client.RunTurn(t.Context())
	require.NoError(t, err)
	startFrame := &harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_StartTurn{
			StartTurn: &harnessv2.StartTurnRequest{SessionId: "sess-raw", TurnId: "turn-raw", Prompt: "prompt \xff"},
		},
	}
	ackFrame := &harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_PostToolUseAck{
			PostToolUseAck: &harnessv2.PostToolUseAck{HookCallId: "hook-raw", AdditionalContext: "ack \xff"},
		},
	}
	require.NoError(t, stream.Send(startFrame))
	require.NoError(t, stream.Send(ackFrame))
	require.NoError(t, stream.CloseSend())

	reply, err := stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, reply.GetTurnResult())

	harness.mu.Lock()
	frames := append([]*harnessv2.HostTurnFrame(nil), harness.frames...)
	harness.mu.Unlock()
	require.Len(t, frames, 2)
	assert.True(t, utf8.ValidString(frames[0].GetStartTurn().GetPrompt()))
	assert.Equal(t, "prompt \uFFFD", frames[0].GetStartTurn().GetPrompt())
	assert.True(t, utf8.ValidString(frames[1].GetPostToolUseAck().GetAdditionalContext()))
	assert.Equal(t, "ack \uFFFD", frames[1].GetPostToolUseAck().GetAdditionalContext())
	assert.Equal(t, "prompt \xff", startFrame.GetStartTurn().GetPrompt(), "stream interceptor must clone, not mutate the caller")
	assert.Equal(t, "ack \xff", ackFrame.GetPostToolUseAck().GetAdditionalContext(), "stream interceptor must clone, not mutate the caller")
}

func TestRunTurnSanitizesInvalidUTF8BeforeMarshaling(t *testing.T) {
	t.Parallel()

	harness := &utf8RecordingHarness{}
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	harnessv2.RegisterAgentHarnessServer(server, harness)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	conn := newHarnessBufconnConn(t, listener)

	opener := runtime.NewGRPCClientOpener(harnessv2.NewAgentHarnessClient(conn))
	sess, err := opener.Open(t.Context(), runtime.SessionConfig{
		SessionID: "sess-utf8",
		Model:     "gpt-5",
		ToolHandlers: map[string]runtime.ToolHandler{
			"echo_host": func(_ context.Context, _ runtime.ToolInvocation) (runtime.ToolOutput, error) {
				return runtime.ToolOutput{
					ResultType:       runtime.HostToolResultSuccess,
					TextResultForLLM: "tool said: \xff\xfe\n",
				}, errors.New("handler exploded: \x80")
			},
		},
		PreToolUseHook: func(_ context.Context, _ runtime.PreToolUseInput) (runtime.PreToolUseOutput, error) {
			return runtime.PreToolUseOutput{
				Allow:             false,
				DenyReason:        "denied: \xff\xfe",
				AdditionalContext: "context: \x80",
			}, nil
		},
		PostToolUseContextHook: func(_ context.Context, _ runtime.PostToolUseInput) (runtime.PostToolUseOutput, error) {
			return runtime.PostToolUseOutput{AdditionalContext: "post context: \xff\xfe"}, nil
		},
	})
	require.NoError(t, err)

	prompt := utf16LEDiagnostic("Gatekeeper lint failed: wsl: boom\n")
	summary, err := sess.RunTurn(t.Context(), prompt, nil)
	require.NoError(t, err, "RunTurn must never fail with a protobuf UTF-8 marshal error")
	assert.Equal(t, "done", summary.FinalContent)

	require.NotNil(t, harness.startTurn)
	assert.True(t, utf8.ValidString(harness.startTurn.GetPrompt()))
	assert.Equal(t, "Gatekeeper lint failed: wsl: boom\n", harness.startTurn.GetPrompt(),
		"UTF-16LE WSL diagnostics must reach the plugin as readable UTF-8")

	require.NotNil(t, harness.toolResponse)
	assert.True(t, utf8.ValidString(harness.toolResponse.GetTextResultForLlm()))
	assert.Equal(t, "tool said: \uFFFD\n", harness.toolResponse.GetTextResultForLlm())
	assert.True(t, utf8.ValidString(harness.toolResponse.GetHandlerError()))
	assert.Equal(t, fmt.Sprintf("handler exploded: %s", "\uFFFD"), harness.toolResponse.GetHandlerError())

	require.NotNil(t, harness.preToolDecision)
	assert.True(t, utf8.ValidString(harness.preToolDecision.GetDenyReason()))
	assert.Equal(t, "denied: \uFFFD", harness.preToolDecision.GetDenyReason())
	assert.True(t, utf8.ValidString(harness.preToolDecision.GetAdditionalContext()))
	assert.Equal(t, "context: \uFFFD", harness.preToolDecision.GetAdditionalContext())

	require.NotNil(t, harness.postToolAck)
	assert.True(t, utf8.ValidString(harness.postToolAck.GetAdditionalContext()))
	assert.Equal(t, "post context: \uFFFD", harness.postToolAck.GetAdditionalContext())
}
