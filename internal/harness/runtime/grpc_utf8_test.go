package runtime_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/internal/harness/runtime"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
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
	harnessv1.UnimplementedAgentHarnessServer

	startTurn       *harnessv1.StartTurnRequest
	toolResponse    *harnessv1.InvokeHostToolResponse
	preToolDecision *harnessv1.PreToolUseDecision
}

func (h *utf8RecordingHarness) OpenSession(_ context.Context, req *harnessv1.OpenSessionRequest) (*harnessv1.OpenSessionResponse, error) {
	return &harnessv1.OpenSessionResponse{SessionId: req.GetSessionId()}, nil
}

func (h *utf8RecordingHarness) RunTurn(stream grpc.BidiStreamingServer[harnessv1.HostTurnFrame, harnessv1.PluginTurnFrame]) error {
	frame, err := stream.Recv()
	if err != nil {
		return err
	}
	h.startTurn = frame.GetStartTurn()

	if err := stream.Send(&harnessv1.PluginTurnFrame{
		Payload: &harnessv1.PluginTurnFrame_InvokeHostTool{
			InvokeHostTool: &harnessv1.InvokeHostToolRequest{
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

	if err := stream.Send(&harnessv1.PluginTurnFrame{
		Payload: &harnessv1.PluginTurnFrame_PreToolUse{
			PreToolUse: &harnessv1.PreToolUseRequest{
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

	return stream.Send(&harnessv1.PluginTurnFrame{
		Payload: &harnessv1.PluginTurnFrame_TurnResult{
			TurnResult: &harnessv1.TurnResult{TurnId: "turn-utf8", FinalContent: "done"},
		},
	})
}

func TestProtoMarshalRejectsInvalidUTF8InHostTurnFrame(t *testing.T) {
	t.Parallel()

	_, err := proto.Marshal(&harnessv1.HostTurnFrame{
		Payload: &harnessv1.HostTurnFrame_StartTurn{
			StartTurn: &harnessv1.StartTurnRequest{SessionId: "s", TurnId: "t", Prompt: "bad \xff byte"},
		},
	})
	require.Error(t, err, "the raw invalid payload is exactly what used to break RunTurn")
	assert.Contains(t, err.Error(), "invalid UTF-8")
}

func TestRunTurnSanitizesInvalidUTF8BeforeMarshaling(t *testing.T) {
	t.Parallel()

	harness := &utf8RecordingHarness{}
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	harnessv1.RegisterAgentHarnessServer(server, harness)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	conn, err := grpc.NewClient(
		"passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	opener := runtime.NewGRPCClientOpener(harnessv1.NewAgentHarnessClient(conn))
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
}
