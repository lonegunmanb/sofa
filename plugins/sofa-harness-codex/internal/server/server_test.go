package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	nibsdk "github.com/lonegunmanb/sofa/nib/sdk/go"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa-harness-codex/internal/appserver"
	"github.com/lonegunmanb/sofa-harness-codex/internal/serverproto"
)

// testProviderRequest builds a provider-mode OpenSession request.
func testProviderRequest(t *testing.T) *harnessv2.OpenSessionRequest {
	t.Helper()
	return &harnessv2.OpenSessionRequest{
		Model:                 "fake-model",
		WorkingDirectory:      t.TempDir(),
		SessionStoreDirectory: t.TempDir(),
		Provider: &harnessv2.ProviderConfig{
			Type:    "openai",
			BaseUrl: "https://api.example.test/v1",
			WireApi: "responses",
			Auth:    &harnessv2.ProviderConfig_ApiKey{ApiKey: "sk-test-only-not-a-real-key"},
		},
		HostTools: []*harnessv2.HostToolSpec{{
			Name:                 "sofa_complete_work",
			Description:          "declare the task complete",
			ParametersJsonSchema: []byte(`{"type":"object","properties":{}}`),
		}},
	}
}

// newTestServer wires the harness onto the re-executed test binary, which acts
// as the fake codex app server.
func newTestServer(t *testing.T) *Server {
	t.Helper()
	t.Setenv(fakeExecEnv, "1")
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}
	return New(
		WithContainerDetector(func() bool { return true }),
		WithExecPath(func() (string, error) { return self, nil }),
		WithCodexResolver(func(sessionOptions, func() (string, error), func(string) (string, error)) (string, error) {
			return self, nil
		}),
		WithClock(func() time.Time { return time.Unix(1700000000, 0) }),
	)
}

// openTestSession opens a session against the fake app server and ensures
// the child process is closed before t.TempDir cleanup runs (required on Windows).
func openTestSession(t *testing.T, srv *Server, req *harnessv2.OpenSessionRequest) *harnessv2.OpenSessionResponse {
	t.Helper()
	resp, err := srv.OpenSession(context.Background(), req)
	if err != nil {
		t.Fatalf("OpenSession transport error: %v", err)
	}
	if id := resp.GetSessionId(); id != "" {
		t.Cleanup(func() {
			_, _ = srv.CloseSession(context.Background(), &harnessv2.CloseSessionRequest{SessionId: id})
		})
	}
	return resp
}

func TestGetCapabilities(t *testing.T) {
	srv := newTestServer(t)
	resp, err := srv.GetCapabilities(context.Background(), &harnessv2.GetCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("GetCapabilities: %v", err)
	}
	if resp.GetHarnessName() != "sofa-harness-codex" {
		t.Fatalf("harness name = %q", resp.GetHarnessName())
	}
	if !resp.GetSupportsSessionResume() || !resp.GetSupportsMcpServers() || !resp.GetSupportsSkills() {
		t.Fatalf("unexpected capability matrix: %+v", resp)
	}
	if resp.GetSupportsMcpResources() {
		t.Fatal("codex cannot serve MCP resources; capability must stay false")
	}
	if resp.GetDenyFeedbackMode() != harnessv2.DenyFeedbackMode_DENY_FEEDBACK_MODE_INLINE {
		t.Fatalf("deny feedback mode = %v, want INLINE", resp.GetDenyFeedbackMode())
	}
	if resp.GetSupportsPostToolContext() {
		t.Fatal("codex must keep supports_post_tool_context false to avoid Responses API orphaned tool outputs")
	}
	got := strings.Join(resp.GetSupportedProviderTypes(), ",")
	if got != "openai,azure" {
		t.Fatalf("supported provider types = %q", got)
	}
	if resp.GetProtocolVersion() != 2 {
		t.Fatalf("protocol version = %d, want 2", resp.GetProtocolVersion())
	}
	tools := map[string]*harnessv2.BuiltinToolSpec{}
	for _, tool := range resp.GetBuiltinTools() {
		tools[tool.GetName()] = tool
	}
	for _, name := range []string{
		"shell", "bash", "apply_patch", "read_file", "write_file", "write_stdin", "web_search",
		"mcp__" + nibsdk.DefaultHostToolNamespace + "__",
	} {
		if tools[name] == nil {
			t.Fatalf("builtin tools missing %q: %v", name, tools)
		}
	}
	if !tools["shell"].GetExpectsStreamStart() || !tools["apply_patch"].GetExpectsStreamStart() || !tools["web_search"].GetExpectsStreamStart() {
		t.Fatalf("streaming tools must advertise expects_stream_start: shell=%v apply_patch=%v web_search=%v",
			tools["shell"].GetExpectsStreamStart(), tools["apply_patch"].GetExpectsStreamStart(), tools["web_search"].GetExpectsStreamStart())
	}
	if tools["write_stdin"].GetExpectsStreamStart() {
		t.Fatal("write_stdin must not advertise expects_stream_start")
	}
	mcpEntry := tools["mcp__"+nibsdk.DefaultHostToolNamespace+"__"]
	if mcpEntry.GetExpectsStreamStart() != true {
		t.Fatalf("host MCP tool entry must advertise expects_stream_start: %+v", mcpEntry)
	}
	for name, tool := range tools {
		wantStream := name == "shell" || name == "apply_patch" || name == "web_search" || strings.HasPrefix(name, "mcp__")
		if tool.GetExpectsStreamStart() != wantStream {
			t.Fatalf("tool %q expects_stream_start = %v, want %v", name, tool.GetExpectsStreamStart(), wantStream)
		}
		if tool.GetCategory() == harnessv2.ToolCategory_TOOL_CATEGORY_UNSPECIFIED {
			t.Fatalf("tool %q has unspecified category", name)
		}
	}
	if tools["apply_patch"].GetCategory() != harnessv2.ToolCategory_TOOL_CATEGORY_WRITE {
		t.Fatalf("apply_patch category = %v, want WRITE", tools["apply_patch"].GetCategory())
	}
	if len(tools["apply_patch"].GetPathArgKeys()) == 0 {
		t.Fatal("apply_patch must advertise path_arg_keys")
	}
	if tools["shell"].GetCategory() != harnessv2.ToolCategory_TOOL_CATEGORY_EXEC {
		t.Fatalf("shell category = %v, want EXEC", tools["shell"].GetCategory())
	}
	if tools["read_file"].GetCategory() != harnessv2.ToolCategory_TOOL_CATEGORY_READ {
		t.Fatalf("read_file category = %v, want READ", tools["read_file"].GetCategory())
	}
}

func TestRunTurnAcknowledgesFlushRequestBeforeStartTurn(t *testing.T) {
	srv := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream := newFakeStream(ctx)
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_FlushRequest{
		FlushRequest: &harnessv2.FlushRequest{FlushId: "flush-idle-1"},
	}}
	close(stream.in)
	err := srv.RunTurn(stream)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("RunTurn error = %v, want io.EOF after closed stream", err)
	}
	select {
	case frame := <-stream.sent:
		ack := frame.GetFlushAck()
		if ack == nil || ack.GetFlushId() != "flush-idle-1" {
			t.Fatalf("frame = %+v, want FlushAck flush-idle-1", frame)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for FlushAck")
	}
}

func TestRunTurnAcknowledgesFlushRequestDuringActiveTurn(t *testing.T) {
	t.Setenv(fakeTurnEnv, "slow")
	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream := newFakeStream(ctx)
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_StartTurn{
		StartTurn: &harnessv2.StartTurnRequest{SessionId: opened.GetSessionId(), TurnId: "turn-flush"},
	}}
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_FlushRequest{
		FlushRequest: &harnessv2.FlushRequest{FlushId: "flush-active-1"},
	}}
	frame := stream.waitFrame(t, func(f *harnessv2.PluginTurnFrame) bool { return f.GetFlushAck() != nil })
	if frame.GetFlushAck().GetFlushId() != "flush-active-1" {
		t.Fatalf("FlushAck = %+v", frame.GetFlushAck())
	}
	select {
	case turnErr := <-done:
		if turnErr != nil {
			t.Fatalf("RunTurn: %v", turnErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunTurn did not finish after active-turn flush")
	}
}

func TestGateToolEmitsHookObservationChannelAndScrubsArguments(t *testing.T) {
	const secret = "sk-hook-secret-1234567890"
	sess, stream := newObservabilitySession(t, secret)
	forwarder := sess.currentForwarder()
	if forwarder == nil {
		t.Fatal("observability session must install a turn forwarder")
	}
	hookDone := make(chan struct{})
	go func() {
		defer close(hookDone)
		pre := preToolFrame(t, stream)
		if pre.GetChannel() != harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK {
			t.Errorf("channel = %v, want HOOK", pre.GetChannel())
		}
		if pre.GetToolCallId() != "call-hook-1" {
			t.Errorf("tool_call_id = %q, want call-hook-1", pre.GetToolCallId())
		}
		if strings.Contains(string(pre.GetArgumentsJson()), secret) {
			t.Errorf("hook arguments leaked secret: %s", pre.GetArgumentsJson())
		}
		if err := deliverPreDecision(forwarder, pre.GetHookCallId(), true); err != nil {
			t.Errorf("deliverPreDecision: %v", err)
		}
	}()
	resp := sess.gateTool(context.Background(), controlRequest{
		Tool: "shell", CallID: "call-hook-1", HookID: "", Category: "exec",
		Args: json.RawMessage(`{"cmd":"echo ` + secret + `"}`),
	})
	<-hookDone
	if !resp.Allow {
		t.Fatalf("gateTool = %+v, want allow", resp)
	}
}

func TestOpenSessionRejectsHostLoginInsideContainer(t *testing.T) {
	srv := newTestServer(t)
	req := testProviderRequest(t)
	req.Provider = nil
	req.HarnessOptionsJson = []byte(`{"auth_mode":"host"}`)
	resp := openTestSession(t, srv, req)
	detail := resp.GetError()
	if detail == nil {
		t.Fatal("expected host-login reuse inside a container to be rejected")
	}
	if detail.GetCategory() != harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION || detail.GetHttpStatusCode() != 401 {
		t.Fatalf("expected 401 AUTHENTICATION, got %v/%d", detail.GetCategory(), detail.GetHttpStatusCode())
	}
	if !strings.Contains(detail.GetMessage(), `sandbox.runtime = "host"`) {
		t.Fatalf("refusal must explain the host-runtime requirement, got %q", detail.GetMessage())
	}
	if resp.GetSessionId() != "" {
		t.Fatal("rejected session must not return an id")
	}
}

func TestOpenSessionRequiresCredentialsInsideContainer(t *testing.T) {
	srv := newTestServer(t)
	req := testProviderRequest(t)
	req.Provider = nil
	resp := openTestSession(t, srv, req)
	detail := resp.GetError()
	if detail == nil || detail.GetCategory() != harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION {
		t.Fatalf("expected 401 without credentials, got %+v", detail)
	}
}

func TestOpenSessionRejectsSecretBearingOptions(t *testing.T) {
	srv := newTestServer(t)
	req := testProviderRequest(t)
	req.HarnessOptionsJson = []byte(`{"api_key":"sk-should-not-be-accepted"}`)
	resp := openTestSession(t, srv, req)
	detail := resp.GetError()
	if detail == nil || detail.GetHttpStatusCode() != 400 {
		t.Fatalf("expected 400 for a credential in harness options, got %+v", detail)
	}
}

func TestOpenSessionRejectsUnsupportedWireAPI(t *testing.T) {
	srv := newTestServer(t)
	req := testProviderRequest(t)
	req.Provider.WireApi = "completions"
	resp := openTestSession(t, srv, req)
	detail := resp.GetError()
	if detail == nil || detail.GetCategory() != harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY {
		t.Fatalf("expected unsupported-capability error, got %+v", detail)
	}
}

func TestOpenSessionResumeUnknownThread(t *testing.T) {
	srv := newTestServer(t)
	req := testProviderRequest(t)
	req.ResumeSessionId = "thread-gone"
	resp := openTestSession(t, srv, req)
	detail := resp.GetError()
	if detail == nil || detail.GetCategory() != harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND {
		t.Fatalf("expected SESSION_NOT_FOUND for an unknown thread, got %+v", detail)
	}
}

func TestOpenSessionResumeExistingThread(t *testing.T) {
	srv := newTestServer(t)
	req := testProviderRequest(t)
	first := openTestSession(t, srv, req)
	if first.GetError() != nil {
		t.Fatalf("create session: %v", first.GetError())
	}
	srv2 := newTestServer(t)
	resume := testProviderRequest(t)
	resume.SessionStoreDirectory = req.SessionStoreDirectory
	resume.ResumeSessionId = first.GetSessionId()
	second := openTestSession(t, srv2, resume)
	if second.GetError() != nil {
		t.Fatalf("resume session: %v", second.GetError())
	}
	if !second.GetResumed() {
		t.Fatal("expected resumed=true")
	}
	if second.GetSessionId() != first.GetSessionId() {
		t.Fatalf("resumed session id = %q, want %q", second.GetSessionId(), first.GetSessionId())
	}
}

func TestOpenSessionTrustsConfiguredHooksForEveryThreadLifecycle(t *testing.T) {
	t.Setenv(fakeThreadParamsEnv, filepath.Join(t.TempDir(), "thread-params.jsonl"))
	srv := newTestServer(t)
	req := testProviderRequest(t)

	first := openTestSession(t, srv, req)
	if first.GetError() != nil {
		t.Fatalf("create session: %v", first.GetError())
	}

	srv2 := newTestServer(t)
	resume := testProviderRequest(t)
	resume.SessionStoreDirectory = req.SessionStoreDirectory
	resume.ResumeSessionId = first.GetSessionId()
	if resp := openTestSession(t, srv2, resume); resp.GetError() != nil {
		t.Fatalf("resume session: %v", resp.GetError())
	}

	fork := testProviderRequest(t)
	fork.SessionStoreDirectory = req.SessionStoreDirectory
	fork.ForkFromSessionId = first.GetSessionId()
	if resp := openTestSession(t, srv, fork); resp.GetError() != nil {
		t.Fatalf("fork session: %v", resp.GetError())
	}

	payload, err := os.ReadFile(os.Getenv(fakeThreadParamsEnv))
	if err != nil {
		t.Fatalf("read thread params: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(payload)), "\n")
	if len(lines) != 3 {
		t.Fatalf("thread lifecycle frames = %d, want 3: %s", len(lines), payload)
	}
	for _, line := range lines {
		var frame struct {
			Method string `json:"method"`
			Params struct {
				Config map[string]any `json:"config"`
			} `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatalf("decode thread params %q: %v", line, err)
		}
		states, ok := frame.Params.Config["hooks.state"].(map[string]any)
		if !ok || len(states) != 2 {
			t.Fatalf("%s config = %+v, want two trusted hook states", frame.Method, frame.Params.Config)
		}
		for key, raw := range states {
			state, ok := raw.(map[string]any)
			hash, hasHash := state["trusted_hash"].(string)
			if !ok || !hasHash || !strings.HasPrefix(hash, "sha256:") {
				t.Fatalf("%s state %q = %+v, want trusted_hash", frame.Method, key, raw)
			}
		}
		if _, bypassed := frame.Params.Config["bypass_hook_trust"]; bypassed {
			t.Fatalf("%s must trust only sofa hooks, not bypass hook trust globally", frame.Method)
		}
	}
}

// TestOpenSessionOutlivesTheRequestContext guards a regression where the app
// server child was spawned with the gRPC request context, so the runtime killed
// codex the moment OpenSession returned and every later turn/start failed with
// "connection closed" and an empty stderr tail.
func TestOpenSessionOutlivesTheRequestContext(t *testing.T) {
	srv := newTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	resp, err := srv.OpenSession(ctx, testProviderRequest(t))
	if err != nil {
		t.Fatalf("OpenSession transport error: %v", err)
	}
	if resp.GetError() != nil {
		t.Fatalf("open session: %v", resp.GetError())
	}
	cancel()
	time.Sleep(200 * time.Millisecond)
	sess := srv.session(resp.GetSessionId())
	if sess == nil {
		t.Fatalf("session %q disappeared", resp.GetSessionId())
	}
	if !sess.client.Alive() {
		t.Fatalf("app server died with the request context: %v", sess.client.Stderr())
	}
	t.Cleanup(func() { _ = sess.client.Close() })
}

func TestRunTurnStreamsEventsAndResult(t *testing.T) {
	t.Setenv(fakeTurnEnv, "ok")
	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream := newFakeStream(ctx)
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_StartTurn{
		StartTurn: &harnessv2.StartTurnRequest{
			SessionId: opened.GetSessionId(),
			TurnId:    "turn-1",
			Prompt:    "hello",
		},
	}}

	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()

	frames, result := stream.collect(t)
	if err := <-done; err != nil {
		t.Fatalf("RunTurn returned %v", err)
	}
	if result.GetError() != nil {
		t.Fatalf("turn error: %v", result.GetError())
	}
	if result.GetFinalContent() != "Hello world" {
		t.Fatalf("final content = %q", result.GetFinalContent())
	}

	var sawDelta, sawMessage, sawToolStart, sawToolComplete, sawUsage bool
	for _, frame := range frames {
		event := frame.GetEvent()
		if event == nil {
			continue
		}
		switch event.GetKind() {
		case harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA:
			sawDelta = sawDelta || event.GetText() == " world"
		case harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE:
			sawMessage = sawMessage || event.GetText() == "Hello world"
		case harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START:
			sawToolStart = sawToolStart || event.GetToolName() == "shell"
		case harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE:
			sawToolComplete = true
		case harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_USAGE:
			sawUsage = sawUsage || event.GetUsage().GetInputTokens() == 11
		}
	}
	if !sawDelta || !sawMessage || !sawToolStart || !sawToolComplete || !sawUsage {
		t.Fatalf("missing events: delta=%v message=%v toolStart=%v toolComplete=%v usage=%v",
			sawDelta, sawMessage, sawToolStart, sawToolComplete, sawUsage)
	}
}

func TestRunTurnClassifiesProviderAuthError(t *testing.T) {
	t.Setenv(fakeTurnEnv, "error")
	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream := newFakeStream(ctx)
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_StartTurn{
		StartTurn: &harnessv2.StartTurnRequest{SessionId: opened.GetSessionId(), TurnId: "turn-1", Prompt: "hi"},
	}}
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()
	_, result := stream.collect(t)
	if turnErr := <-done; turnErr != nil {
		// The turn's user-visible failure is asserted through the result.
		t.Logf("RunTurn returned: %v", turnErr)
	}
	detail := result.GetError()
	if detail == nil {
		t.Fatal("expected a turn error")
	}
	if detail.GetCategory() != harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION {
		t.Fatalf("category = %v, want AUTHENTICATION", detail.GetCategory())
	}
}

func TestRunTurnUnknownSessionEmitsSessionNotFound(t *testing.T) {
	srv := newTestServer(t)
	stream := newFakeStream(context.Background())
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_StartTurn{
		StartTurn: &harnessv2.StartTurnRequest{SessionId: "nope", TurnId: "turn-1"},
	}}
	if err := srv.RunTurn(stream); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	_, result := stream.collect(t)
	if result.GetError().GetCategory() != harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND {
		t.Fatalf("expected SESSION_NOT_FOUND, got %v", result.GetError())
	}
}

// TestHostToolRoundTrip drives an MCP tool call through the control socket and
// answers it from the host side of the RunTurn stream.
func TestHostToolRoundTrip(t *testing.T) {
	t.Setenv(fakeTurnEnv, "slow")
	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sess := srv.session(opened.GetSessionId())
	if sess == nil {
		t.Fatal("session not registered")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream := newFakeStream(ctx)
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_StartTurn{
		StartTurn: &harnessv2.StartTurnRequest{SessionId: opened.GetSessionId(), TurnId: "turn-1", Prompt: "finish"},
	}}
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()

	socket := sess.broker.Path()
	bridgeConn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatalf("dial control socket: %v", err)
	}
	defer func() { _ = bridgeConn.Close() }()
	request, _ := json.Marshal(map[string]any{
		"op": "call_tool", "tool": "sofa_complete_work", "args": map[string]any{"summary": "done"},
	})
	if _, err := bridgeConn.Write(append(request, '\n')); err != nil {
		t.Fatalf("write control request: %v", err)
	}

	callFrame := stream.waitFrame(t, func(f *harnessv2.PluginTurnFrame) bool {
		return f.GetInvokeHostTool() != nil
	})
	call := callFrame.GetInvokeHostTool()
	if call.GetToolName() != "sofa_complete_work" {
		t.Fatalf("host tool name = %q", call.GetToolName())
	}
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_InvokeHostToolResponse{
		InvokeHostToolResponse: &harnessv2.InvokeHostToolResponse{
			ToolCallId:       call.GetToolCallId(),
			ResultType:       harnessv2.HostToolResultType_HOST_TOOL_RESULT_TYPE_SUCCESS,
			TextResultForLlm: `{"accepted":true}`,
		},
	}}

	response, err := readControl(bridgeConn)
	if err != nil {
		t.Fatalf("read control response: %v", err)
	}
	if response.Error != "" {
		t.Fatalf("control error: %s", response.Error)
	}
	if response.ResultType != int32(harnessv2.HostToolResultType_HOST_TOOL_RESULT_TYPE_SUCCESS) {
		t.Fatalf("result type = %d", response.ResultType)
	}
	if !strings.Contains(response.Text, `accepted`) {
		t.Fatalf("tool text = %q", response.Text)
	}
	if turnErr := <-done; turnErr != nil {
		t.Logf("RunTurn returned: %v", turnErr)
	}
}

// TestPreToolUseGateRoundTrip verifies the host gate denies a tool with a
// human-readable reason that codex feeds back to the model.
func TestPreToolUseGateRoundTrip(t *testing.T) {
	t.Setenv(fakeTurnEnv, "slow")
	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sess := srv.session(opened.GetSessionId())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream := newFakeStream(ctx)
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_StartTurn{
		StartTurn: &harnessv2.StartTurnRequest{SessionId: opened.GetSessionId(), TurnId: "turn-1", Prompt: "edit"},
	}}
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()
	waitForTurnForwarder(t, sess)

	conn, err := net.Dial("unix", sess.broker.Path())
	if err != nil {
		t.Fatalf("dial control socket: %v", err)
	}
	defer func() { _ = conn.Close() }()
	request, _ := json.Marshal(map[string]any{
		"op": "pre_tool_use", "tool": "Shell", "hook_id": "hook-1", "args": map[string]any{"command": "touch x"},
	})
	if _, err := conn.Write(append(request, '\n')); err != nil {
		t.Fatalf("write: %v", err)
	}

	hookFrame := stream.waitFrame(t, func(f *harnessv2.PluginTurnFrame) bool {
		return f.GetPreToolUse() != nil
	})
	if hookFrame.GetPreToolUse().GetToolName() != "Shell" {
		t.Fatalf("gate tool name = %q", hookFrame.GetPreToolUse().GetToolName())
	}
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_PreToolUseDecision{
		PreToolUseDecision: &harnessv2.PreToolUseDecision{
			HookCallId: hookFrame.GetPreToolUse().GetHookCallId(),
			Allow:      false,
			DenyReason: "human confirmation required",
		},
	}}
	response, err := readControl(conn)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if response.Allow {
		t.Fatal("expected the gate to deny the tool")
	}
	if response.Reason != "human confirmation required" {
		t.Fatalf("deny reason = %q", response.Reason)
	}
	if turnErr := <-done; turnErr != nil {
		t.Logf("RunTurn returned: %v", turnErr)
	}
}

func TestUnsuccessfulShellEmitsFailureEventWithoutSyntheticPostToolUse(t *testing.T) {
	for _, status := range []string{"failed", "declined", "cancelled", "canceled"} {
		t.Run(status, func(t *testing.T) {
			t.Setenv(fakeTurnEnv, "failed-shell")
			t.Setenv(fakeTerminalStatusEnv, status)
			srv := newTestServer(t)
			opened := openTestSession(t, srv, testProviderRequest(t))
			if opened.GetError() != nil {
				t.Fatalf("OpenSession: %v", opened.GetError())
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			stream := newFakeStream(ctx)
			stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_StartTurn{
				StartTurn: &harnessv2.StartTurnRequest{SessionId: opened.GetSessionId(), TurnId: "turn-1", Prompt: "run false"},
			}}
			done := make(chan error, 1)
			go func() { done <- srv.RunTurn(stream) }()

			var complete *harnessv2.SessionEvent
			sawPost := false
			for complete == nil {
				frame := stream.waitFrame(t, func(f *harnessv2.PluginTurnFrame) bool {
					return f.GetPostToolUse() != nil || f.GetEvent() != nil
				})
				if frame.GetPostToolUse() != nil {
					sawPost = true
					continue
				}
				event := frame.GetEvent()
				if event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE &&
					event.GetToolCallId() == "item-failed" {
					complete = event
				}
			}
			if complete.GetErrorMessage() == "" && !strings.Contains(string(complete.GetResultJson()), "1") {
				t.Fatalf("failed shell completion event = %+v", complete)
			}
			if sawPost {
				t.Fatal("item completion must not synthesize PostToolUse")
			}
			if err := <-done; err != nil {
				t.Fatalf("RunTurn: %v", err)
			}
		})
	}
}

func TestApprovedToolWithoutPostHookEmitsNoTurnEndFallback(t *testing.T) {
	t.Setenv(fakeTurnEnv, "slow")
	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sess := srv.session(opened.GetSessionId())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream := newFakeStream(ctx)
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_StartTurn{
		StartTurn: &harnessv2.StartTurnRequest{SessionId: opened.GetSessionId(), TurnId: "turn-1", Prompt: "run"},
	}}
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()
	waitForTurnForwarder(t, sess)

	conn, err := net.Dial("unix", sess.broker.Path())
	if err != nil {
		t.Fatalf("dial control socket: %v", err)
	}
	defer func() { _ = conn.Close() }()
	request, _ := json.Marshal(map[string]any{
		"op": "pre_tool_use", "tool": "Shell", "call_id": "call-unclosed", "hook_id": "hook-pre",
		"args": map[string]any{"command": "sleep 1"},
	})
	if _, err := conn.Write(append(request, '\n')); err != nil {
		t.Fatalf("write: %v", err)
	}
	pre := stream.waitFrame(t, func(f *harnessv2.PluginTurnFrame) bool {
		return f.GetPreToolUse() != nil
	})
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_PreToolUseDecision{
		PreToolUseDecision: &harnessv2.PreToolUseDecision{
			HookCallId: pre.GetPreToolUse().GetHookCallId(),
			Allow:      true,
		},
	}}
	if resp, err := readControl(conn); err != nil || !resp.Allow {
		t.Fatalf("pre response = %+v, err = %v", resp, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	for {
		select {
		case frame := <-stream.sent:
			if post := frame.GetPostToolUse(); post != nil {
				t.Fatalf("turn end must not synthesize PostToolUse: %+v", post)
			}
		default:
			return
		}
	}
}

// TestDeniedPreToolUseDoesNotGetTurnEndFallback pins FR-004: a call denied by
// the host gate must not produce a synthesized PostToolUse at turn end.
func TestDeniedPreToolUseDoesNotGetTurnEndFallback(t *testing.T) {
	t.Setenv(fakeTurnEnv, "slow")
	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sess := srv.session(opened.GetSessionId())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream := newFakeStream(ctx)
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_StartTurn{
		StartTurn: &harnessv2.StartTurnRequest{SessionId: opened.GetSessionId(), TurnId: "turn-1", Prompt: "run"},
	}}
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()
	waitForTurnForwarder(t, sess)

	conn, err := net.Dial("unix", sess.broker.Path())
	if err != nil {
		t.Fatalf("dial control socket: %v", err)
	}
	defer func() { _ = conn.Close() }()
	request, _ := json.Marshal(map[string]any{
		"op": "pre_tool_use", "tool": "Shell", "call_id": "call-denied", "hook_id": "hook-deny",
		"args": map[string]any{"command": "rm -rf /"},
	})
	if _, err := conn.Write(append(request, '\n')); err != nil {
		t.Fatalf("write: %v", err)
	}
	pre := stream.waitFrame(t, func(f *harnessv2.PluginTurnFrame) bool {
		return f.GetPreToolUse() != nil
	})
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_PreToolUseDecision{
		PreToolUseDecision: &harnessv2.PreToolUseDecision{
			HookCallId: pre.GetPreToolUse().GetHookCallId(),
			Allow:      false,
			DenyReason: "denied",
		},
	}}
	if resp, err := readControl(conn); err != nil || resp.Allow {
		t.Fatalf("pre response = %+v, err = %v, want denied", resp, err)
	}

	if err := <-done; err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	// Drain sent frames and assert no PostToolUse was ever emitted for the
	// denied call.
	for {
		select {
		case f := <-stream.sent:
			if post := f.GetPostToolUse(); post != nil && post.GetToolCallId() == "call-denied" {
				t.Fatalf("denied call must not emit a terminal PostToolUse, got %+v", post)
			}
		default:
			return
		}
	}
}

// TestSuccessfulItemCompletedEmitsCompleteEventWithoutSyntheticPostToolUse
// pins stateless item completion: the native item.ID is reported on
// TOOL_EXECUTION_COMPLETE and no PostToolUse frame is synthesized.
func TestSuccessfulItemCompletedEmitsCompleteEventWithoutSyntheticPostToolUse(t *testing.T) {
	base := newFakeStream(context.Background())
	sess := newStatelessSession(t, base)
	startTestTurn(t, sess, base, "turn-item-complete")

	sess.handleItemCompleted(appserver.ThreadItem{
		ID:      "item-1",
		Type:    "commandExecution",
		Command: json.RawMessage(`["ls"]`),
		Status:  "completed",
		Output:  json.RawMessage(`{"exitCode":0}`),
	}, "Shell")

	var complete *harnessv2.SessionEvent
	for _, frame := range drainSessionEvents(t, sess, base) {
		if post := frame.GetPostToolUse(); post != nil {
			t.Fatalf("item completion synthesized PostToolUse: %+v", post)
		}
		if event := frame.GetEvent(); event != nil &&
			event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE {
			complete = event
		}
	}
	if complete == nil {
		t.Fatal("missing TOOL_EXECUTION_COMPLETE event")
	}
	if complete.GetToolCallId() != "item-1" || complete.GetToolName() != "Shell" {
		t.Fatalf("complete identity = %q/%q", complete.GetToolCallId(), complete.GetToolName())
	}
	if complete.GetText() != "exit code 0" {
		t.Fatalf("complete text = %q, want exit code 0", complete.GetText())
	}
}

func TestCodexServer_ContextPressureUsesLastNotTotalAndApplies090Factor(t *testing.T) {
	t.Run("camelCase uses last not total and configured window", func(t *testing.T) {
		srv := newTestServer(t)
		req := testProviderRequest(t)
		req.ContextWindowTokens = 128000
		opened := openTestSession(t, srv, req)
		if opened.GetError() != nil {
			t.Fatalf("OpenSession: %v", opened.GetError())
		}
		sess := srv.session(opened.GetSessionId())
		stream := newFakeStream(context.Background())
		startTestTurn(t, sess, stream, "turn-pressure")

		payload := `{"threadId":"` + sess.id + `","turnId":"turn-pressure","tokenUsage":{
			"last":{"inputTokens":90000,"outputTokens":2160,"cachedInputTokens":50000,"totalTokens":92160},
			"total":{"totalTokens":1500000},
			"modelContextWindow":272000}}`
		sess.handleNotification(appserver.Notification{Method: "thread/tokenUsage/updated", Params: json.RawMessage(payload)})
		frames := drainSessionEvents(t, sess, stream)
		pressure := findContextPressure(t, frames)
		assertPressure(t, pressure, true, 92160, 128000, 115200, 0.80)
		if !hasUsageEvent(frames, 90000, 2160, 50000) {
			t.Fatalf("missing ASSISTANT_USAGE with last breakdown: %+v", frames)
		}
	})

	t.Run("snake_case falls back to input plus output without cached double count", func(t *testing.T) {
		srv := newTestServer(t)
		req := testProviderRequest(t)
		opened := openTestSession(t, srv, req)
		if opened.GetError() != nil {
			t.Fatalf("OpenSession: %v", opened.GetError())
		}
		sess := srv.session(opened.GetSessionId())
		stream := newFakeStream(context.Background())
		startTestTurn(t, sess, stream, "turn-pressure")

		payload := `{"threadId":"` + sess.id + `","turnId":"turn-pressure","tokenUsage":{
			"last_token_usage":{"inputTokens":90000,"outputTokens":2160,"cachedInputTokens":50000,"totalTokens":0},
			"total_token_usage":{"totalTokens":1500000},
			"model_context_window":128000}}`
		sess.handleNotification(appserver.Notification{Method: "thread/tokenUsage/updated", Params: json.RawMessage(payload)})
		pressure := findContextPressure(t, drainSessionEvents(t, sess, stream))
		assertPressure(t, pressure, true, 92160, 128000, 115200, 0.80)
	})

	t.Run("non-main thread notifications are ignored", func(t *testing.T) {
		srv := newTestServer(t)
		req := testProviderRequest(t)
		req.ContextWindowTokens = 128000
		opened := openTestSession(t, srv, req)
		if opened.GetError() != nil {
			t.Fatalf("OpenSession: %v", opened.GetError())
		}
		sess := srv.session(opened.GetSessionId())
		stream := newFakeStream(context.Background())
		startTestTurn(t, sess, stream, "turn-pressure")

		payload := `{"threadId":"thread-child","turnId":"turn-child","tokenUsage":{
			"last":{"totalTokens":92160},"modelContextWindow":128000}}`
		sess.handleNotification(appserver.Notification{Method: "thread/tokenUsage/updated", Params: json.RawMessage(payload)})
		if frames := drainSessionEvents(t, sess, stream); len(frames) != 0 {
			t.Fatalf("non-main thread usage must be ignored, got frames: %+v", frames)
		}
	})

	t.Run("third-party fake 272K default is unknown", func(t *testing.T) {
		srv := newTestServer(t)
		opened := openTestSession(t, srv, testProviderRequest(t))
		if opened.GetError() != nil {
			t.Fatalf("OpenSession: %v", opened.GetError())
		}
		sess := srv.session(opened.GetSessionId())
		stream := newFakeStream(context.Background())
		startTestTurn(t, sess, stream, "turn-pressure")

		payload := `{"threadId":"` + sess.id + `","tokenUsage":{
			"last":{"totalTokens":30000},"modelContextWindow":272000}}`
		sess.handleNotification(appserver.Notification{Method: "thread/tokenUsage/updated", Params: json.RawMessage(payload)})
		pressure := findContextPressure(t, drainSessionEvents(t, sess, stream))
		assertPressure(t, pressure, false, 30000, 272000, 0, 0)
	})
}

func TestCodexServer_ContextCompactionFenceStartedVsCompleted(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "compaction.gate")
	t.Setenv(fakeTurnEnv, "compaction")
	t.Setenv(fakeCompactionGateEnv, gate)
	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sess := srv.session(opened.GetSessionId())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream := newFakeStream(ctx)
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_StartTurn{
		StartTurn: &harnessv2.StartTurnRequest{SessionId: opened.GetSessionId(), TurnId: "turn-compact", Prompt: "compact"},
	}}
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()

	waitForCondition(t, 15*time.Second, sess.isCompacting, "session to enter compacting state")
	select {
	case frame := <-stream.sent:
		if event := frame.GetEvent(); event != nil && event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED {
			t.Fatal("COMPACTION_COMPLETED emitted before item/completed(contextCompaction)")
		}
	case <-time.After(150 * time.Millisecond):
	}
	if err := os.WriteFile(gate, []byte("go"), 0o600); err != nil {
		t.Fatalf("release compaction gate: %v", err)
	}

	completions := 0
	completionText := ""
	compactingAtCompletion := true
	resultSeen := false
	deadline := time.After(30 * time.Second)
	for !resultSeen {
		select {
		case frame := <-stream.sent:
			if result := frame.GetTurnResult(); result != nil {
				if result.GetError() != nil {
					t.Fatalf("turn error: %v", result.GetError())
				}
				resultSeen = true
				continue
			}
			if event := frame.GetEvent(); event != nil && event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED {
				completions++
				completionText = event.GetText()
				compactingAtCompletion = sess.isCompacting()
			}
		case <-deadline:
			t.Fatal("timed out waiting for compaction turn result")
		}
	}
	if err := <-done; err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if completions != 1 {
		t.Fatalf("COMPACTION_COMPLETED events = %d, want 1", completions)
	}
	if completionText != "codex context compaction completed" {
		t.Fatalf("compaction event text = %q", completionText)
	}
	if compactingAtCompletion {
		t.Fatal("session still reported compacting when COMPACTION_COMPLETED was emitted")
	}
	if sess.isCompacting() {
		t.Fatal("session remained compacting after compaction completed")
	}
}

func TestCodexServer_InitializeOptsOutRawReasoningDeltas(t *testing.T) {
	cases := []struct {
		name       string
		options    string
		wantOptOut bool
	}{
		{name: "default opts out of raw text deltas", wantOptOut: true},
		{name: "explicit string true keeps raw deltas", options: `{"stream_raw_reasoning_deltas":"true"}`, wantOptOut: false},
		{name: "explicit bool true keeps raw deltas", options: `{"stream_raw_reasoning_deltas":true}`, wantOptOut: false},
		{name: "explicit false still opts out", options: `{"stream_raw_reasoning_deltas":"false"}`, wantOptOut: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			initPath := filepath.Join(t.TempDir(), "initialize.json")
			t.Setenv(fakeInitParamsEnv, initPath)
			srv := newTestServer(t)
			req := testProviderRequest(t)
			if tc.options != "" {
				req.HarnessOptionsJson = []byte(tc.options)
			}
			opened := openTestSession(t, srv, req)
			if opened.GetError() != nil {
				t.Fatalf("OpenSession: %v", opened.GetError())
			}
			payload, err := os.ReadFile(initPath)
			if err != nil {
				t.Fatalf("read initialize params: %v", err)
			}
			var params struct {
				Capabilities struct {
					OptOutNotificationMethods []string `json:"optOutNotificationMethods"`
				} `json:"capabilities"`
			}
			if err := json.Unmarshal(payload, &params); err != nil {
				t.Fatalf("decode initialize params %s: %v", payload, err)
			}
			gotOptOut := false
			for _, method := range params.Capabilities.OptOutNotificationMethods {
				if method == "item/reasoning/textDelta" {
					gotOptOut = true
				}
			}
			if gotOptOut != tc.wantOptOut {
				t.Fatalf("optOutNotificationMethods = %v, want item/reasoning/textDelta present=%v",
					params.Capabilities.OptOutNotificationMethods, tc.wantOptOut)
			}
		})
	}
}

func TestCodexServer_SteerTurnSuppressedWhileCompacting(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "events.log")
	t.Setenv(fakeEventLogEnv, logPath)
	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sess := srv.session(opened.GetSessionId())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sess.mu().Lock()
	sess.compacting = true
	sess.mu().Unlock()
	if err := sess.steerTurn(ctx, "suppressed while compacting"); err != nil {
		t.Fatalf("steerTurn during compaction: %v", err)
	}
	if events := readEventLog(t, logPath); strings.Contains(events, "turn/steer:") {
		t.Fatalf("turn/steer must be suppressed while compacting; events:\n%s", events)
	}

	sess.mu().Lock()
	sess.compacting = false
	sess.mu().Unlock()
	if err := sess.steerTurn(ctx, "allowed after compaction"); err != nil {
		t.Fatalf("steerTurn after compaction: %v", err)
	}
	if events := readEventLog(t, logPath); !strings.Contains(events, "turn/steer:"+sess.id) {
		t.Fatalf("turn/steer was not sent after compaction completed; events:\n%s", events)
	}
}

func readEventLog(t *testing.T, path string) string {
	t.Helper()
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read event log: %v", err)
	}
	return string(payload)
}

func TestCodexServer_ReasoningSummaryAndCompletedItemMapping(t *testing.T) {
	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sess := srv.session(opened.GetSessionId())
	stream := newFakeStream(context.Background())
	startTestTurn(t, sess, stream, "turn-reasoning")

	sess.handleNotification(appserver.Notification{
		Method: "item/reasoning/summaryTextDelta",
		Params: json.RawMessage(`{"threadId":"` + sess.id + `","turnId":"turn-reasoning","itemId":"reason-1","delta":"summary part"}`),
	})
	sess.handleNotification(appserver.Notification{
		Method: "item/completed",
		Params: json.RawMessage(`{"threadId":"` + sess.id + `","turnId":"turn-reasoning","item":{"id":"reason-1","type":"reasoning","text":"full reasoning"}}`),
	})

	var sawSummary, sawReasoning bool
	for _, frame := range drainSessionEvents(t, sess, stream) {
		event := frame.GetEvent()
		if event == nil {
			continue
		}
		switch event.GetKind() {
		case harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA:
			sawSummary = sawSummary || (event.GetMessageId() == "reason-1" && event.GetText() == "summary part")
		case harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING:
			sawReasoning = sawReasoning || (event.GetMessageId() == "reason-1" && event.GetText() == "full reasoning")
		}
	}
	if !sawSummary || !sawReasoning {
		t.Fatalf("reasoning events missing: summary=%v completed=%v", sawSummary, sawReasoning)
	}
}

func drainPluginFrames(stream *fakeStream) []*harnessv2.PluginTurnFrame {
	var frames []*harnessv2.PluginTurnFrame
	for {
		select {
		case frame := <-stream.sent:
			frames = append(frames, frame)
		default:
			return frames
		}
	}
}

func findContextPressure(t *testing.T, frames []*harnessv2.PluginTurnFrame) *harnessv2.ContextPressure {
	t.Helper()
	for _, frame := range frames {
		event := frame.GetEvent()
		if event != nil && event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE {
			if event.GetContextPressure() == nil {
				t.Fatalf("CONTEXT_PRESSURE event missing payload: %+v", event)
			}
			return event.GetContextPressure()
		}
	}
	t.Fatalf("missing CONTEXT_PRESSURE event in frames: %+v", frames)
	return nil
}

func assertPressure(t *testing.T, pressure *harnessv2.ContextPressure, known bool, current, reported, limit int64, ratio float64) {
	t.Helper()
	if pressure.GetKnown() != known {
		t.Fatalf("Known = %v, want %v (%+v)", pressure.GetKnown(), known, pressure)
	}
	if pressure.GetCurrentContextTokens() != current {
		t.Fatalf("CurrentContextTokens = %d, want %d", pressure.GetCurrentContextTokens(), current)
	}
	if pressure.GetReportedWindowTokens() != reported {
		t.Fatalf("ReportedWindowTokens = %d, want %d", pressure.GetReportedWindowTokens(), reported)
	}
	if pressure.GetEffectiveAutoCompactLimit() != limit {
		t.Fatalf("EffectiveAutoCompactLimit = %d, want %d", pressure.GetEffectiveAutoCompactLimit(), limit)
	}
	if math.Abs(pressure.GetFillRatio()-ratio) > 1e-9 {
		t.Fatalf("FillRatio = %v, want %v", pressure.GetFillRatio(), ratio)
	}
}

func hasUsageEvent(frames []*harnessv2.PluginTurnFrame, input, output, cacheRead int64) bool {
	for _, frame := range frames {
		event := frame.GetEvent()
		usage := event.GetUsage()
		if event != nil && event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_USAGE && usage != nil &&
			usage.GetInputTokens() == input && usage.GetOutputTokens() == output && usage.GetCacheReadTokens() == cacheRead {
			return true
		}
	}
	return false
}

func waitForCondition(t *testing.T, timeout time.Duration, fn func() bool, description string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func waitForTurnForwarder(t *testing.T, sess *session) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if sess.currentForwarder() != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("turn forwarder was not installed")
}

func TestHandleItemDoesNotWarnWhenPreToolHookWasNotObserved(t *testing.T) {
	base := newFakeStream(context.Background())
	sess := newStatelessSession(t, base)
	startTestTurn(t, sess, base, "turn-warning")
	sess.handleItem(true, appserver.ThreadItem{
		ID: "item-no-hook", Type: "commandExecution", Status: "inProgress",
	})
	frames := drainSessionEvents(t, sess, base)
	var sawStart bool
	for _, frame := range frames {
		event := frame.GetEvent()
		if event == nil {
			continue
		}
		if event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING {
			t.Fatalf("stateless item handling must not emit warning: %+v", event)
		}
		if event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START &&
			event.GetToolCallId() == "item-no-hook" {
			sawStart = true
		}
	}
	if !sawStart {
		t.Fatal("missing native TOOL_EXECUTION_START event")
	}
}

// TestPreToolUseSkipsHostTools proves host tools never traverse agent gates.
func TestPreToolUseSkipsHostTools(t *testing.T) {
	t.Setenv(fakeTurnEnv, "slow")
	srv := newTestServer(t)
	req := testProviderRequest(t)
	req.HostToolNamespace = "custom_host_ns"
	opened := openTestSession(t, srv, req)
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sess := srv.session(opened.GetSessionId())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream := newFakeStream(ctx)
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_StartTurn{
		StartTurn: &harnessv2.StartTurnRequest{SessionId: opened.GetSessionId(), TurnId: "turn-1"},
	}}
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()

	for _, name := range []string{"mcp__custom_host_ns__sofa_complete_work", "sofa_complete_work"} {
		conn, err := net.Dial("unix", sess.broker.Path())
		if err != nil {
			t.Fatalf("dial control socket: %v", err)
		}
		request, _ := json.Marshal(map[string]any{"op": "pre_tool_use", "tool": name})
		if _, err := conn.Write(append(request, '\n')); err != nil {
			t.Fatalf("write: %v", err)
		}
		response, err := readControl(conn)
		_ = conn.Close()
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if !response.Allow {
			t.Fatalf("%s must bypass agent gates, got allow=false", name)
		}
	}
	if turnErr := <-done; turnErr != nil {
		t.Logf("RunTurn returned: %v", turnErr)
	}
}

// readControl reads one control reply from conn.
func readControl(conn net.Conn) (serverproto.Response, error) {
	var resp serverproto.Response
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 4096)
	for {
		n, err := conn.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if idx := strings.IndexByte(string(buf), '\n'); idx >= 0 {
			return resp, json.Unmarshal(buf[:idx], &resp)
		}
		if err != nil {
			return resp, err
		}
	}
}

var _ = filepath.Join

// buildFakeCodexStub compiles scripts/testdata/fakecodex once per test run so
// the harness is exercised against a real child process instead of the
// in-process re-exec fake.
func buildFakeCodexStub(t *testing.T) string {
	t.Helper()
	name := "codex"
	if runtime.GOOS == "windows" {
		name = "codex.exe"
	}
	binary := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-o", binary, "./scripts/testdata/fakecodex")
	cmd.Dir = "../.."
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fakecodex stub: %v\n%s", err, output)
	}
	return binary
}

// newStubServer wires the harness onto the compiled fakecodex binary.
func newStubServer(t *testing.T, binary string) *Server {
	t.Helper()
	return New(
		WithContainerDetector(func() bool { return true }),
		WithCodexResolver(func(sessionOptions, func() (string, error), func(string) (string, error)) (string, error) {
			return binary, nil
		}),
		WithClock(func() time.Time { return time.Unix(1700000000, 0) }),
	)
}

func TestCompiledFakeCodexStubServesACompleteTurn(t *testing.T) {
	binary := buildFakeCodexStub(t)
	t.Setenv("SOFA_FAKE_TURN", "stream")
	srv := newStubServer(t, binary)

	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	if opened.GetSessionId() == "" {
		t.Fatal("OpenSession must return a session id")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	stream := newFakeStream(ctx)
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_StartTurn{
		StartTurn: &harnessv2.StartTurnRequest{
			SessionId: opened.GetSessionId(),
			TurnId:    "turn-1",
			Prompt:    "hello",
		},
	}}
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()

	_, result := stream.collect(t)
	if err := <-done; err != nil {
		t.Fatalf("RunTurn returned %v", err)
	}
	if result.GetError() != nil {
		t.Fatalf("turn error: %v", result.GetError())
	}
	if result.GetFinalContent() != "Hello world" {
		t.Fatalf("final content = %q", result.GetFinalContent())
	}

	if _, err := srv.CloseSession(context.Background(), &harnessv2.CloseSessionRequest{
		SessionId: opened.GetSessionId(),
	}); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
}

func TestCompiledFakeCodexStubAnswersServerInitiatedRequests(t *testing.T) {
	binary := buildFakeCodexStub(t)
	t.Setenv("SOFA_FAKE_TURN", "server-request")
	srv := newStubServer(t, binary)

	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	stream := newFakeStream(ctx)
	stream.in <- &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_StartTurn{
		StartTurn: &harnessv2.StartTurnRequest{
			SessionId: opened.GetSessionId(),
			TurnId:    "turn-1",
			Prompt:    "hello",
		},
	}}
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()

	_, result := stream.collect(t)
	if err := <-done; err != nil {
		t.Fatalf("RunTurn returned %v", err)
	}
	if result.GetError() != nil {
		t.Fatalf("turn error: %v", result.GetError())
	}
	// The stub blocks until the harness answers; a hang would time out instead
	// of surfacing the decline payload.
	if got := result.GetFinalContent(); !strings.Contains(got, `"action":"decline"`) {
		t.Fatalf("elicitation must be declined, final content = %q", got)
	}
}

// newIssue74Session builds a live-turn session backed by a real forwarder
// and frame pipe, with no local in-flight ledger.
func newIssue74Session(t *testing.T, stream *fakeStream) (*session, *nibsdk.TurnForwarder) {
	t.Helper()
	sess := newStatelessSession(t, stream)
	sess.id = "thread-issue74"
	forwarder, _ := startTestTurn(t, sess, stream, "turn-issue74")
	return sess, forwarder
}

// TestIssue74MismatchedHookAndItemIDsForwardNativeIDsIndependently proves the
// hook call id and codex item id are each forwarded verbatim on their own
// channel: PreToolUse carries the hook's native call id while item lifecycle
// events carry item.ID, with no cross-id reservation or synthetic hook.
func TestIssue74MismatchedHookAndItemIDsForwardNativeIDsIndependently(t *testing.T) {
	base := newFakeStream(context.Background())
	sess, forwarder := newIssue74Session(t, base)

	respCh := make(chan controlResponse, 1)
	go func() {
		respCh <- sess.gateTool(context.Background(), controlRequest{
			Op: opPreToolUse, Tool: "Bash", CallID: "hook-pre-7", HookID: "",
			Args: json.RawMessage(`{"command":"make test"}`),
		})
	}()
	pre := preToolFrame(t, base)
	if pre.GetToolCallId() != "hook-pre-7" {
		t.Fatalf("pre tool_call_id = %q, want hook-pre-7", pre.GetToolCallId())
	}
	if err := deliverPreDecision(forwarder, pre.GetHookCallId(), true); err != nil {
		t.Fatalf("deliverPreDecision: %v", err)
	}
	if got := <-respCh; !got.Allow || !got.OK {
		t.Fatalf("gateTool = %+v", got)
	}

	sess.handleItem(true, appserver.ThreadItem{
		ID: "item-99", Type: "commandExecution", Command: json.RawMessage(`["make","test"]`), Status: "inProgress",
	})
	sess.handleItem(false, appserver.ThreadItem{
		ID: "item-99", Type: "commandExecution", Command: json.RawMessage(`["make","test"]`),
		Status: "completed", ExitCode: intPtr(0),
	})

	var sawStart, sawComplete bool
	for _, frame := range drainSessionEvents(t, sess, base) {
		if post := frame.GetPostToolUse(); post != nil {
			t.Fatalf("item completion synthesized PostToolUse: %+v", post)
		}
		event := frame.GetEvent()
		if event == nil {
			continue
		}
		switch event.GetKind() {
		case harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START:
			sawStart = sawStart || event.GetToolCallId() == "item-99"
		case harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE:
			sawComplete = sawComplete || event.GetToolCallId() == "item-99"
		}
	}
	if !sawStart || !sawComplete {
		t.Fatalf("missing native item-99 events: start=%v complete=%v", sawStart, sawComplete)
	}
}

// TestIssue74UnknownItemTypeEmitsNativeEventWithoutPostToolUse covers tool item
// types the plugin does not name: completion still reports the native item id
// and never synthesizes a PostToolUse hook.
func TestIssue74UnknownItemTypeEmitsNativeEventWithoutPostToolUse(t *testing.T) {
	base := newFakeStream(context.Background())
	sess, _ := newIssue74Session(t, base)
	sess.handleItem(false, appserver.ThreadItem{
		ID: "call-custom", Type: "webSearch", Status: "completed",
	})
	var complete *harnessv2.SessionEvent
	for _, frame := range drainSessionEvents(t, sess, base) {
		if post := frame.GetPostToolUse(); post != nil {
			t.Fatalf("unknown item type synthesized PostToolUse: %+v", post)
		}
		if event := frame.GetEvent(); event != nil &&
			event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE {
			complete = event
		}
	}
	if complete == nil || complete.GetToolCallId() != "call-custom" {
		t.Fatalf("complete event = %+v, want call-custom", complete)
	}
}

// TestIssue74ApplyPatchItemCompletionDoesNotSynthesizePostToolUse covers the
// apply_patch family: fileChange lifecycle events use the native item id and
// emit no PostToolUse hook frame.
func TestIssue74ApplyPatchItemCompletionDoesNotSynthesizePostToolUse(t *testing.T) {
	base := newFakeStream(context.Background())
	sess, _ := newIssue74Session(t, base)
	sess.handleItem(true, appserver.ThreadItem{
		ID: "item-apply-9", Type: "fileChange", Status: "inProgress",
		Changes: json.RawMessage(`[{"path":"a.go","kind":"update"}]`),
	})
	sess.handleItem(false, appserver.ThreadItem{
		ID: "item-apply-9", Type: "fileChange", Status: "completed",
		Changes: json.RawMessage(`[{"path":"a.go","kind":"update"}]`),
	})
	var sawStart, sawComplete bool
	for _, frame := range drainSessionEvents(t, sess, base) {
		if post := frame.GetPostToolUse(); post != nil {
			t.Fatalf("apply_patch completion synthesized PostToolUse: %+v", post)
		}
		event := frame.GetEvent()
		if event == nil {
			continue
		}
		switch event.GetKind() {
		case harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START:
			sawStart = sawStart || event.GetToolCallId() == "item-apply-9"
		case harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE:
			sawComplete = sawComplete || event.GetToolCallId() == "item-apply-9"
		}
	}
	if !sawStart || !sawComplete {
		t.Fatalf("missing apply_patch events: start=%v complete=%v", sawStart, sawComplete)
	}
}

// TestIssue74CallHostToolCorrelatesIndependentOfPendingPostToolUse pins the
// stateless SDK correlation: a host tool call is not blocked by an unrelated
// pending PostToolUse ack, and each response resolves its own native call id.
func TestIssue74CallHostToolCorrelatesIndependentOfPendingPostToolUse(t *testing.T) {
	base := newFakeStream(context.Background())
	sess, forwarder := newIssue74Session(t, base)
	sess.hostTools = []*harnessv2.HostToolSpec{{Name: "sofa_complete_work"}}

	postDone := make(chan controlResponse, 1)
	go func() {
		postDone <- sess.afterTool(context.Background(), controlRequest{
			Op: opPostToolUse, Tool: "Bash", CallID: "call-1", HookID: "",
		})
	}()
	post := postToolFrame(t, base)
	if post.GetToolCallId() != "call-1" {
		t.Fatalf("post tool_call_id = %q, want call-1", post.GetToolCallId())
	}

	type result struct {
		resp controlResponse
	}
	done := make(chan result, 1)
	go func() {
		done <- result{resp: sess.callHostTool(controlRequest{
			Op: opCallTool, Tool: "sofa_complete_work", CallID: "complete-1",
			Args: json.RawMessage(`{"summary":"done"}`),
		})}
	}()

	invoke := base.waitFrame(t, func(f *harnessv2.PluginTurnFrame) bool {
		return f.GetInvokeHostTool() != nil
	}).GetInvokeHostTool()
	if invoke.GetToolName() != "sofa_complete_work" || invoke.GetToolCallId() != "complete-1" {
		t.Fatalf("invoke = %+v, want native complete-1", invoke)
	}
	if err := deliverHostToolResponse(forwarder, "complete-1"); err != nil {
		t.Fatalf("deliverHostToolResponse: %v", err)
	}
	select {
	case got := <-done:
		if !got.resp.OK || got.resp.Error != "" {
			t.Fatalf("callHostTool = %+v", got.resp)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("callHostTool did not return while PostToolUse ack was pending")
	}
	if err := deliverPostAck(forwarder, post.GetHookCallId(), ""); err != nil {
		t.Fatalf("deliverPostAck: %v", err)
	}
	select {
	case resp := <-postDone:
		if !resp.OK {
			t.Fatalf("afterTool = %+v", resp)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("afterTool did not return after ack")
	}
}

func intPtr(v int) *int { return &v }

// TestIssue74ParallelItemCompletionsKeepDistinctNativeIDs proves concurrent
// tool items complete independently with their own native ids and no local
// aliasing or synthesized PostToolUse frames.
func TestIssue74ParallelItemCompletionsKeepDistinctNativeIDs(t *testing.T) {
	base := newFakeStream(context.Background())
	sess, _ := newIssue74Session(t, base)
	for _, id := range []string{"item-a", "item-b"} {
		sess.handleItem(true, appserver.ThreadItem{
			ID: id, Type: "commandExecution", Status: "inProgress",
			Command: json.RawMessage(`["true"]`),
		})
	}
	for _, id := range []string{"item-a", "item-b"} {
		sess.handleItem(false, appserver.ThreadItem{
			ID: id, Type: "commandExecution", Status: "completed",
			Command: json.RawMessage(`["true"]`), ExitCode: intPtr(0),
		})
	}
	got := map[string]bool{}
	for _, frame := range drainSessionEvents(t, sess, base) {
		if post := frame.GetPostToolUse(); post != nil {
			t.Fatalf("parallel completion synthesized PostToolUse: %+v", post)
		}
		event := frame.GetEvent()
		if event != nil && event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE {
			got[event.GetToolCallId()] = true
		}
	}
	for _, want := range []string{"item-a", "item-b"} {
		if !got[want] {
			t.Fatalf("missing completion for %s: %+v", want, got)
		}
	}
}

// TestCallHostToolDrainsBufferedItemCompletionThroughPipeBarrier pins ordering:
// a buffered item completion event is drained from the turn pipe before the
// host tool invocation frame is emitted.
func TestCallHostToolDrainsBufferedItemCompletionThroughPipeBarrier(t *testing.T) {
	base := newFakeStream(context.Background())
	sess, forwarder := newIssue74Session(t, base)
	sess.hostTools = []*harnessv2.HostToolSpec{{Name: "sofa_complete_work"}}

	sess.handleItemCompleted(appserver.ThreadItem{
		ID: "call-finished", Type: "commandExecution", Status: "completed", ExitCode: intPtr(0),
	}, "shell")

	respCh := make(chan controlResponse, 1)
	go func() {
		respCh <- sess.callHostTool(controlRequest{
			Op: opCallTool, Tool: "sofa_complete_work", CallID: "call-finish-1",
			Args: json.RawMessage(`{"summary":"done"}`),
		})
	}()
	first := base.waitFrame(t, func(f *harnessv2.PluginTurnFrame) bool {
		return f.GetEvent() != nil || f.GetInvokeHostTool() != nil
	})
	event := first.GetEvent()
	if event == nil || event.GetToolCallId() != "call-finished" {
		t.Fatalf("first frame = %+v, want item completion event before host tool invocation", first)
	}
	invoke := base.waitFrame(t, func(f *harnessv2.PluginTurnFrame) bool {
		return f.GetInvokeHostTool() != nil
	}).GetInvokeHostTool()
	if invoke.GetToolCallId() != "call-finish-1" {
		t.Fatalf("invoke tool_call_id = %q, want call-finish-1", invoke.GetToolCallId())
	}
	if err := deliverHostToolResponse(forwarder, "call-finish-1"); err != nil {
		t.Fatalf("deliverHostToolResponse: %v", err)
	}
	select {
	case got := <-respCh:
		if !got.OK || got.Error != "" {
			t.Fatalf("callHostTool = %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("callHostTool did not return")
	}
}

func TestCodexServer_ReasoningCompletedWireShape(t *testing.T) {
	cases := []struct {
		name string
		item string
		want string
	}{
		{
			name: "pinned summary array",
			item: `{"id":"r-summary","type":"reasoning","summary":["Reviewing files"],"content":[]}`,
			want: "Reviewing files",
		},
		{
			name: "pinned content array",
			item: `{"id":"r-content","type":"reasoning","summary":[],"content":["Inspecting the handler","Tracing the race"]}`,
			want: "Inspecting the handler\nTracing the race",
		},
		{
			name: "legacy text preserved",
			item: `{"id":"r-text","type":"reasoning","text":"legacy reasoning"}`,
			want: "legacy reasoning",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t)
			opened := openTestSession(t, srv, testProviderRequest(t))
			if opened.GetError() != nil {
				t.Fatalf("OpenSession: %v", opened.GetError())
			}
			sess := srv.session(opened.GetSessionId())
			stream := newFakeStream(context.Background())
			startTestTurn(t, sess, stream, "turn-reasoning-wire")

			params := json.RawMessage(`{"threadId":"` + sess.id + `","turnId":"turn-reasoning-wire","item":` + tc.item + `}`)
			sess.handleNotification(appserver.Notification{Method: "item/completed", Params: params})

			var got string
			for _, frame := range drainSessionEvents(t, sess, stream) {
				event := frame.GetEvent()
				if event != nil && event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING {
					got = event.GetText()
				}
			}
			if got != tc.want {
				t.Fatalf("ASSISTANT_REASONING text = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCodexServer_CompactionIgnoresChildThread(t *testing.T) {
	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sess := srv.session(opened.GetSessionId())
	stream := newFakeStream(context.Background())
	startTestTurn(t, sess, stream, "turn-compaction-thread")

	sess.handleNotification(appserver.Notification{
		Method: "item/started",
		Params: json.RawMessage(`{"threadId":"` + sess.id + `","turnId":"turn-compaction-thread","item":{"id":"main-compact","type":"contextCompaction"}}`),
	})
	if !sess.isCompacting() {
		t.Fatal("main compaction start did not enter compacting state")
	}

	sess.handleNotification(appserver.Notification{
		Method: "item/started",
		Params: json.RawMessage(`{"threadId":"child-thread","turnId":"child-turn","item":{"id":"child-compact","type":"contextCompaction"}}`),
	})
	sess.handleNotification(appserver.Notification{
		Method: "item/completed",
		Params: json.RawMessage(`{"threadId":"child-thread","turnId":"child-turn","item":{"id":"child-compact","type":"contextCompaction"}}`),
	})
	if !sess.isCompacting() {
		t.Fatal("child compaction notifications cleared the main-thread compaction fence")
	}
	for _, frame := range drainSessionEvents(t, sess, stream) {
		if event := frame.GetEvent(); event != nil && event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED {
			t.Fatalf("child compaction emitted COMPACTION_COMPLETED: %+v", event)
		}
	}

	// Absent thread ids remain compatible with the main thread.
	sess.handleNotification(appserver.Notification{
		Method: "item/completed",
		Params: json.RawMessage(`{"item":{"id":"main-compact","type":"contextCompaction"}}`),
	})
	if sess.isCompacting() {
		t.Fatal("main compaction completion did not clear the fence")
	}
	completions := 0
	for _, frame := range drainSessionEvents(t, sess, stream) {
		if event := frame.GetEvent(); event != nil && event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED {
			completions++
		}
	}
	if completions != 1 {
		t.Fatalf("COMPACTION_COMPLETED events = %d, want 1", completions)
	}
}

func TestCodexServer_ItemCompletionAndHookPostStaySeparate(t *testing.T) {
	base := newFakeStream(context.Background())
	sess, forwarder := newIssue74Session(t, base)

	completeShellItem(t, sess, "item-c")
	var complete *harnessv2.SessionEvent
	for _, frame := range drainSessionEvents(t, sess, base) {
		if post := frame.GetPostToolUse(); post != nil {
			t.Fatalf("item completion emitted PostToolUse: %+v", post)
		}
		if event := frame.GetEvent(); event != nil &&
			event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE &&
			event.GetToolCallId() == "item-c" {
			complete = event
		}
	}
	if complete == nil {
		t.Fatal("missing item-c TOOL_EXECUTION_COMPLETE event")
	}

	hookDone := make(chan controlResponse, 1)
	go func() {
		hookDone <- sess.afterTool(context.Background(), controlRequest{
			Op: opPostToolUse, Tool: "Bash", CallID: "call-c", HookID: "",
		})
	}()
	post := postToolFrame(t, base)
	if post.GetToolCallId() != "call-c" {
		t.Fatalf("post tool_call_id = %q, want call-c", post.GetToolCallId())
	}
	if err := deliverPostAck(forwarder, post.GetHookCallId(), "remember"); err != nil {
		t.Fatalf("deliverPostAck: %v", err)
	}
	select {
	case resp := <-hookDone:
		if !resp.OK || resp.Context != "remember" {
			t.Fatalf("afterTool = %+v, want additional context", resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("afterTool did not return")
	}
	assertNoMorePostToolUse(t, base)
}

func completeShellItem(t *testing.T, sess *session, itemID string) {
	t.Helper()
	sess.handleItem(true, appserver.ThreadItem{
		ID:      itemID,
		Type:    "commandExecution",
		Command: json.RawMessage(`["echo","hi"]`),
		Status:  "inProgress",
	})
	sess.handleItem(false, appserver.ThreadItem{
		ID:       itemID,
		Type:     "commandExecution",
		Command:  json.RawMessage(`["echo","hi"]`),
		Status:   "completed",
		ExitCode: intPtr(0),
	})
}

func assertNoMorePostToolUse(t *testing.T, stream *fakeStream) {
	t.Helper()
	deadline := time.After(150 * time.Millisecond)
	for {
		select {
		case frame := <-stream.sent:
			if post := frame.GetPostToolUse(); post != nil {
				t.Fatalf("unexpected duplicate PostToolUse: %+v", post)
			}
		case <-deadline:
			return
		}
	}
}

type blockingSteerClient struct {
	entered chan struct{}
	release chan struct{}
	mu      sync.Mutex
	steers  []string
}

func (c *blockingSteerClient) FlushStdoutFence(context.Context) error { return nil }

func (c *blockingSteerClient) Call(_ context.Context, method string, _ any, _ any) error {
	c.signalEntered()
	<-c.release
	c.record(method)
	return nil
}

func (c *blockingSteerClient) CallLocked(_ context.Context, method string, _ any, _ any, lock sync.Locker, allowed func() bool) error {
	c.signalEntered()
	<-c.release
	if lock == nil || allowed == nil {
		return appserver.ErrCallSuppressed
	}
	lock.Lock()
	defer lock.Unlock()
	if !allowed() {
		return appserver.ErrCallSuppressed
	}
	c.record(method)
	return nil
}

func (c *blockingSteerClient) signalEntered() {
	select {
	case c.entered <- struct{}{}:
	default:
	}
}

func (c *blockingSteerClient) record(method string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.steers = append(c.steers, method)
}

func (c *blockingSteerClient) SteerMethods() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.steers...)
}

func (c *blockingSteerClient) Close() error   { return nil }
func (c *blockingSteerClient) Stderr() string { return "" }
func (c *blockingSteerClient) Alive() bool    { return true }

func TestCodexServer_SteerFenceSerializesQueuedSendWithCompaction(t *testing.T) {
	stream := newFakeStream(context.Background())
	sess, _ := newIssue74Session(t, stream)
	client := &blockingSteerClient{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	sess.client = client

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	steerDone := make(chan error, 1)
	go func() { steerDone <- sess.steerTurn(ctx, "queued steer") }()
	select {
	case <-client.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("steerTurn did not reach the app-server client")
	}

	compactionDone := make(chan struct{})
	go func() {
		sess.handleNotification(appserver.Notification{
			Method: "item/started",
			Params: json.RawMessage(`{"threadId":"` + sess.id + `","item":{"id":"compact","type":"contextCompaction"}}`),
		})
		close(compactionDone)
	}()
	select {
	case <-compactionDone:
	case <-time.After(2 * time.Second):
		t.Fatal("compaction transition blocked behind the pending steer")
	}
	if !sess.isCompacting() {
		t.Fatal("compaction start did not set the fence before the queued steer resumed")
	}

	close(client.release)
	if err := <-steerDone; err != nil {
		t.Fatalf("steerTurn: %v", err)
	}
	if methods := client.SteerMethods(); len(methods) != 0 {
		t.Fatalf("queued turn/steer crossed the compaction fence: %v", methods)
	}
}
