package server

import (
	"context"
	"encoding/json"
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

	"github.com/lonegunmanb/sofa-harness-codex/internal/appserver"
	"github.com/lonegunmanb/sofa-harness-codex/internal/serverproto"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

// testProviderRequest builds a provider-mode OpenSession request.
func testProviderRequest(t *testing.T) *harnessv1.OpenSessionRequest {
	t.Helper()
	return &harnessv1.OpenSessionRequest{
		Model:                 "fake-model",
		WorkingDirectory:      t.TempDir(),
		SessionStoreDirectory: t.TempDir(),
		Provider: &harnessv1.ProviderConfig{
			Type:    "openai",
			BaseUrl: "https://api.example.test/v1",
			WireApi: "responses",
			Auth:    &harnessv1.ProviderConfig_ApiKey{ApiKey: "sk-test-only-not-a-real-key"},
		},
		HostTools: []*harnessv1.HostToolSpec{{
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
func openTestSession(t *testing.T, srv *Server, req *harnessv1.OpenSessionRequest) *harnessv1.OpenSessionResponse {
	t.Helper()
	resp, err := srv.OpenSession(context.Background(), req)
	if err != nil {
		t.Fatalf("OpenSession transport error: %v", err)
	}
	if id := resp.GetSessionId(); id != "" {
		t.Cleanup(func() {
			_, _ = srv.CloseSession(context.Background(), &harnessv1.CloseSessionRequest{SessionId: id})
		})
	}
	return resp
}

func TestGetCapabilities(t *testing.T) {
	srv := newTestServer(t)
	resp, err := srv.GetCapabilities(context.Background(), &harnessv1.GetCapabilitiesRequest{})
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
	if resp.GetDenyFeedbackMode() != harnessv1.DenyFeedbackMode_DENY_FEEDBACK_MODE_INLINE {
		t.Fatalf("deny feedback mode = %v, want INLINE", resp.GetDenyFeedbackMode())
	}
	if resp.GetSupportsPostToolContext() {
		t.Fatal("codex must keep supports_post_tool_context false to avoid Responses API orphaned tool outputs")
	}
	got := strings.Join(resp.GetSupportedProviderTypes(), ",")
	if got != "openai,azure" {
		t.Fatalf("supported provider types = %q", got)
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
	if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION || detail.GetHttpStatusCode() != 401 {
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
	if detail == nil || detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION {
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
	if detail == nil || detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY {
		t.Fatalf("expected unsupported-capability error, got %+v", detail)
	}
}

func TestOpenSessionResumeUnknownThread(t *testing.T) {
	srv := newTestServer(t)
	req := testProviderRequest(t)
	req.ResumeSessionId = "thread-gone"
	resp := openTestSession(t, srv, req)
	detail := resp.GetError()
	if detail == nil || detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND {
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
	stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_StartTurn{
		StartTurn: &harnessv1.StartTurnRequest{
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
		case harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA:
			sawDelta = sawDelta || event.GetText() == " world"
		case harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE:
			sawMessage = sawMessage || event.GetText() == "Hello world"
		case harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START:
			sawToolStart = sawToolStart || event.GetToolName() == "shell"
		case harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE:
			sawToolComplete = true
		case harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_USAGE:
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
	stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_StartTurn{
		StartTurn: &harnessv1.StartTurnRequest{SessionId: opened.GetSessionId(), TurnId: "turn-1", Prompt: "hi"},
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
	if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION {
		t.Fatalf("category = %v, want AUTHENTICATION", detail.GetCategory())
	}
}

func TestRunTurnUnknownSessionEmitsSessionNotFound(t *testing.T) {
	srv := newTestServer(t)
	stream := newFakeStream(context.Background())
	stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_StartTurn{
		StartTurn: &harnessv1.StartTurnRequest{SessionId: "nope", TurnId: "turn-1"},
	}}
	if err := srv.RunTurn(stream); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	_, result := stream.collect(t)
	if result.GetError().GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND {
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
	stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_StartTurn{
		StartTurn: &harnessv1.StartTurnRequest{SessionId: opened.GetSessionId(), TurnId: "turn-1", Prompt: "finish"},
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

	callFrame := stream.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
		return f.GetInvokeHostTool() != nil
	})
	call := callFrame.GetInvokeHostTool()
	if call.GetToolName() != "sofa_complete_work" {
		t.Fatalf("host tool name = %q", call.GetToolName())
	}
	stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_InvokeHostToolResponse{
		InvokeHostToolResponse: &harnessv1.InvokeHostToolResponse{
			ToolCallId:       call.GetToolCallId(),
			ResultType:       harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_SUCCESS,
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
	if response.ResultType != int32(harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_SUCCESS) {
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
	stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_StartTurn{
		StartTurn: &harnessv1.StartTurnRequest{SessionId: opened.GetSessionId(), TurnId: "turn-1", Prompt: "edit"},
	}}
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()
	waitForTurnRouter(t, sess)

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

	hookFrame := stream.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
		return f.GetPreToolUse() != nil
	})
	if hookFrame.GetPreToolUse().GetToolName() != "Shell" {
		t.Fatalf("gate tool name = %q", hookFrame.GetPreToolUse().GetToolName())
	}
	stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_PreToolUseDecision{
		PreToolUseDecision: &harnessv1.PreToolUseDecision{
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

func TestUnsuccessfulShellReportsPostToolUseFailure(t *testing.T) {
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
			stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_StartTurn{
				StartTurn: &harnessv1.StartTurnRequest{SessionId: opened.GetSessionId(), TurnId: "turn-1", Prompt: "run false"},
			}}
			done := make(chan error, 1)
			go func() { done <- srv.RunTurn(stream) }()

			frame := stream.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
				return f.GetPostToolUse() != nil
			})
			post := frame.GetPostToolUse()
			if post.GetToolCallId() != "item-failed" || post.GetSucceeded() {
				t.Fatalf("post tool use = %+v, want failed item-failed", post)
			}
			stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_PostToolUseAck{
				PostToolUseAck: &harnessv1.PostToolUseAck{HookCallId: post.GetHookCallId()},
			}}
			if err := <-done; err != nil {
				t.Fatalf("RunTurn: %v", err)
			}
		})
	}
}

func TestApprovedToolWithoutPostHookIsClosedAtTurnEnd(t *testing.T) {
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
	stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_StartTurn{
		StartTurn: &harnessv1.StartTurnRequest{SessionId: opened.GetSessionId(), TurnId: "turn-1", Prompt: "run"},
	}}
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()
	waitForTurnRouter(t, sess)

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
	pre := stream.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
		return f.GetPreToolUse() != nil
	})
	stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_PreToolUseDecision{
		PreToolUseDecision: &harnessv1.PreToolUseDecision{
			HookCallId: pre.GetPreToolUse().GetHookCallId(),
			Allow:      true,
		},
	}}
	if resp, err := readControl(conn); err != nil || !resp.Allow {
		t.Fatalf("pre response = %+v, err = %v", resp, err)
	}

	post := stream.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
		return f.GetPostToolUse() != nil
	}).GetPostToolUse()
	if post.GetToolCallId() != "call-unclosed" || post.GetSucceeded() {
		t.Fatalf("post tool use = %+v, want failed call-unclosed", post)
	}
	stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_PostToolUseAck{
		PostToolUseAck: &harnessv1.PostToolUseAck{HookCallId: post.GetHookCallId()},
	}}
	if err := <-done; err != nil {
		t.Fatalf("RunTurn: %v", err)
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
	stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_StartTurn{
		StartTurn: &harnessv1.StartTurnRequest{SessionId: opened.GetSessionId(), TurnId: "turn-1", Prompt: "run"},
	}}
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()
	waitForTurnRouter(t, sess)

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
	pre := stream.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
		return f.GetPreToolUse() != nil
	})
	stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_PreToolUseDecision{
		PreToolUseDecision: &harnessv1.PreToolUseDecision{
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

// TestSuccessfulItemCompletedReportsPostToolUse pins the same-turn success
// fallback: a completed commandExecution item whose hook never fired emits
// PostToolUse(Succeeded=true) from handleItemCompleted.
func TestSuccessfulItemCompletedReportsPostToolUse(t *testing.T) {
	// Directly exercise handleItemCompleted for an approved call whose hook
	// never fired: it must emit PostToolUse(Succeeded=true).
	router := newTurnRouter()
	defer router.close()
	base := newFakeStream(context.Background())
	stream := &immediateAckStream{fakeStream: base, router: router}
	sess := &session{
		stream:        stream,
		router:        router,
		turnCtx:       context.Background(),
		toolNames:     map[string]string{},
		hookPosted:    map[string]bool{},
		hookDeclined:  map[string]bool{},
		hookSeen:      map[string]bool{},
		approvedTools: map[string]string{"item-1": "Shell"},
	}
	sess.server = newTestServer(t)

	sess.handleItemCompleted(appserver.ThreadItem{
		ID:      "item-1",
		Type:    "commandExecution",
		Command: json.RawMessage(`["ls"]`),
		Status:  "completed",
		Output:  json.RawMessage(`{"exitCode":0}`),
	}, "Shell")

	frame := base.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
		p := f.GetPostToolUse()
		return p != nil && p.GetToolCallId() == "item-1"
	}).GetPostToolUse()
	if !frame.GetSucceeded() {
		t.Fatalf("post tool use = %+v, want succeeded for item-1", frame)
	}
	if frame.GetToolName() != "Shell" {
		t.Fatalf("post tool name = %q, want Shell", frame.GetToolName())
	}
	if frame.GetCommandPreview() != "ls" {
		t.Fatalf("post command preview = %q, want ls", frame.GetCommandPreview())
	}
	if !frame.GetHasExitCode() || frame.GetExitCode() != 0 {
		t.Fatalf("post exit code = %d (has=%v), want 0 (has=true)", frame.GetExitCode(), frame.GetHasExitCode())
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
		sess.beginTurn(stream, nil, "turn-pressure")
		defer sess.endTurn()

		payload := `{"threadId":"` + sess.id + `","turnId":"turn-pressure","tokenUsage":{
			"last":{"inputTokens":90000,"outputTokens":2160,"cachedInputTokens":50000,"totalTokens":92160},
			"total":{"totalTokens":1500000},
			"modelContextWindow":272000}}`
		sess.handleNotification(appserver.Notification{Method: "thread/tokenUsage/updated", Params: json.RawMessage(payload)})
		frames := drainPluginFrames(stream)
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
		sess.beginTurn(stream, nil, "turn-pressure")
		defer sess.endTurn()

		payload := `{"threadId":"` + sess.id + `","turnId":"turn-pressure","tokenUsage":{
			"last_token_usage":{"inputTokens":90000,"outputTokens":2160,"cachedInputTokens":50000,"totalTokens":0},
			"total_token_usage":{"totalTokens":1500000},
			"model_context_window":128000}}`
		sess.handleNotification(appserver.Notification{Method: "thread/tokenUsage/updated", Params: json.RawMessage(payload)})
		pressure := findContextPressure(t, drainPluginFrames(stream))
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
		sess.beginTurn(stream, nil, "turn-pressure")
		defer sess.endTurn()

		payload := `{"threadId":"thread-child","turnId":"turn-child","tokenUsage":{
			"last":{"totalTokens":92160},"modelContextWindow":128000}}`
		sess.handleNotification(appserver.Notification{Method: "thread/tokenUsage/updated", Params: json.RawMessage(payload)})
		if frames := drainPluginFrames(stream); len(frames) != 0 {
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
		sess.beginTurn(stream, nil, "turn-pressure")
		defer sess.endTurn()

		payload := `{"threadId":"` + sess.id + `","tokenUsage":{
			"last":{"totalTokens":30000},"modelContextWindow":272000}}`
		sess.handleNotification(appserver.Notification{Method: "thread/tokenUsage/updated", Params: json.RawMessage(payload)})
		pressure := findContextPressure(t, drainPluginFrames(stream))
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
	stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_StartTurn{
		StartTurn: &harnessv1.StartTurnRequest{SessionId: opened.GetSessionId(), TurnId: "turn-compact", Prompt: "compact"},
	}}
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()

	waitForCondition(t, 15*time.Second, sess.isCompacting, "session to enter compacting state")
	select {
	case frame := <-stream.sent:
		if event := frame.GetEvent(); event != nil && event.GetKind() == harnessv1.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED {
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
			if event := frame.GetEvent(); event != nil && event.GetKind() == harnessv1.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED {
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
	sess.beginTurn(stream, nil, "turn-reasoning")
	defer sess.endTurn()

	sess.handleNotification(appserver.Notification{
		Method: "item/reasoning/summaryTextDelta",
		Params: json.RawMessage(`{"threadId":"` + sess.id + `","turnId":"turn-reasoning","itemId":"reason-1","delta":"summary part"}`),
	})
	sess.handleNotification(appserver.Notification{
		Method: "item/completed",
		Params: json.RawMessage(`{"threadId":"` + sess.id + `","turnId":"turn-reasoning","item":{"id":"reason-1","type":"reasoning","text":"full reasoning"}}`),
	})

	var sawSummary, sawReasoning bool
	for _, frame := range drainPluginFrames(stream) {
		event := frame.GetEvent()
		if event == nil {
			continue
		}
		switch event.GetKind() {
		case harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA:
			sawSummary = sawSummary || (event.GetMessageId() == "reason-1" && event.GetText() == "summary part")
		case harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING:
			sawReasoning = sawReasoning || (event.GetMessageId() == "reason-1" && event.GetText() == "full reasoning")
		}
	}
	if !sawSummary || !sawReasoning {
		t.Fatalf("reasoning events missing: summary=%v completed=%v", sawSummary, sawReasoning)
	}
}

func drainPluginFrames(stream *fakeStream) []*harnessv1.PluginTurnFrame {
	var frames []*harnessv1.PluginTurnFrame
	for {
		select {
		case frame := <-stream.sent:
			frames = append(frames, frame)
		default:
			return frames
		}
	}
}

func findContextPressure(t *testing.T, frames []*harnessv1.PluginTurnFrame) *harnessv1.ContextPressure {
	t.Helper()
	for _, frame := range frames {
		event := frame.GetEvent()
		if event != nil && event.GetKind() == harnessv1.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE {
			if event.GetContextPressure() == nil {
				t.Fatalf("CONTEXT_PRESSURE event missing payload: %+v", event)
			}
			return event.GetContextPressure()
		}
	}
	t.Fatalf("missing CONTEXT_PRESSURE event in frames: %+v", frames)
	return nil
}

func assertPressure(t *testing.T, pressure *harnessv1.ContextPressure, known bool, current, reported, limit int64, ratio float64) {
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

func hasUsageEvent(frames []*harnessv1.PluginTurnFrame, input, output, cacheRead int64) bool {
	for _, frame := range frames {
		event := frame.GetEvent()
		usage := event.GetUsage()
		if event != nil && event.GetKind() == harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_USAGE && usage != nil &&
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

func waitForTurnRouter(t *testing.T, sess *session) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if sess.currentRouter() != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("turn router was not installed")
}

func TestAfterToolRegistersAckBeforeSending(t *testing.T) {
	router := newTurnRouter()
	defer router.close()
	base := newFakeStream(context.Background())
	stream := &immediateAckStream{fakeStream: base, router: router}
	sess := &session{
		stream:     stream,
		router:     router,
		hookPosted: map[string]bool{},
	}

	done := make(chan controlResponse, 1)
	go func() {
		done <- sess.afterTool(context.Background(), controlRequest{
			Op: "post_tool_use", Tool: "shell", CallID: "call-fast", HookID: "hook-fast",
		})
	}()
	select {
	case resp := <-done:
		if resp.Error != "" {
			t.Fatalf("afterTool: %s", resp.Error)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("afterTool missed an ACK delivered during Send")
	}
}

func TestHandleItemWarnsWhenPreToolHookWasNotObserved(t *testing.T) {
	stream := newFakeStream(context.Background())
	sess := &session{
		server:            newTestServer(t),
		id:                "thread-warning",
		stream:            stream,
		toolNames:         map[string]string{},
		hookSeen:          map[string]bool{},
		hookMissingWarned: map[string]bool{},
		hookPosted:        map[string]bool{},
		hookDeclined:      map[string]bool{},
	}
	sess.handleItem(true, appserver.ThreadItem{
		ID: "item-no-hook", Type: "commandExecution", Status: "inProgress",
	})
	frame := stream.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
		event := f.GetEvent()
		return event != nil && event.GetKind() == harnessv1.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING
	})
	if text := frame.GetEvent().GetText(); !strings.Contains(text, "without a PreToolUse hook") {
		t.Fatalf("warning = %q", text)
	}
}

// TestPreToolUseSkipsHostTools proves host tools never traverse agent gates.
func TestPreToolUseSkipsHostTools(t *testing.T) {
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
	stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_StartTurn{
		StartTurn: &harnessv1.StartTurnRequest{SessionId: opened.GetSessionId(), TurnId: "turn-1"},
	}}
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()

	for _, name := range []string{"mcp__sofa__sofa_complete_work", "sofa_complete_work"} {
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

type immediateAckStream struct {
	*fakeStream
	router *turnRouter
}

func (s *immediateAckStream) Send(frame *harnessv1.PluginTurnFrame) error {
	if err := s.fakeStream.Send(frame); err != nil {
		return err
	}
	if post := frame.GetPostToolUse(); post != nil {
		s.router.deliver(&harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_PostToolUseAck{
			PostToolUseAck: &harnessv1.PostToolUseAck{HookCallId: post.GetHookCallId()},
		}})
	}
	return nil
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
	stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_StartTurn{
		StartTurn: &harnessv1.StartTurnRequest{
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

	if _, err := srv.CloseSession(context.Background(), &harnessv1.CloseSessionRequest{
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
	stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_StartTurn{
		StartTurn: &harnessv1.StartTurnRequest{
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

// newIssue74Session builds a minimal live-turn session for lifecycle tests.
func newIssue74Session(t *testing.T, stream harnessv1.AgentHarness_RunTurnServer, router *turnRouter) *session {
	t.Helper()
	return &session{
		server:             newTestServer(t),
		id:                 "thread-issue74",
		stream:             stream,
		router:             router,
		turnCtx:            context.Background(),
		toolNames:          map[string]string{},
		toolOutputStreamed: map[string]bool{},
		hookSeen:           map[string]bool{},
		hookMissingWarned:  map[string]bool{},
		hookPosted:         map[string]bool{},
		hookDeclined:       map[string]bool{},
		approvedTools:      map[string]string{},
		itemAlias:          map[string]string{},
	}
}

// TestIssue74MismatchedHookAndItemIDsReleaseReservation pins the primary
// recurrence: codex fired PreToolUse with one id and reported item/started and
// item/completed with another, so the old fallback keyed by item.ID never
// matched approvedTools[tool_use_id]. The same-turn completion must release the
// original pre-tool reservation.
func TestIssue74MismatchedHookAndItemIDsReleaseReservation(t *testing.T) {
	router := newTurnRouter()
	defer router.close()
	base := newFakeStream(context.Background())
	stream := &immediateAckStream{fakeStream: base, router: router}
	sess := newIssue74Session(t, stream, router)
	sess.approvedTools["hook-pre-7"] = "Bash"
	sess.hookSeen["hook-pre-7"] = true

	sess.handleItem(true, appserver.ThreadItem{
		ID:      "item-99",
		Type:    "commandExecution",
		Command: json.RawMessage(`["make","test"]`),
		Status:  "inProgress",
	})
	sess.handleItem(false, appserver.ThreadItem{
		ID:       "item-99",
		Type:     "commandExecution",
		Command:  json.RawMessage(`["make","test"]`),
		Status:   "completed",
		ExitCode: intPtr(0),
	})

	post := base.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
		return f.GetPostToolUse() != nil
	}).GetPostToolUse()
	if post.GetToolCallId() != "hook-pre-7" {
		t.Fatalf("post tool call id = %q, want the pre-tool reservation id", post.GetToolCallId())
	}
	if !post.GetSucceeded() {
		t.Fatalf("post tool use = %+v, want succeeded", post)
	}
	if post.GetToolName() != "Bash" {
		t.Fatalf("post tool name = %q, want Bash", post.GetToolName())
	}
	if sess.toolCallOutstanding("hook-pre-7") {
		t.Fatal("reservation must be released by the mismatched item completion")
	}
}

// TestIssue74UnknownItemTypeReleasesExactReservation covers tool item types
// (custom/dynamic tools, extensions) that itemToolName does not map. An exact
// item id match must still release the reservation even without a PostToolUse
// hook.
func TestIssue74UnknownItemTypeReleasesExactReservation(t *testing.T) {
	router := newTurnRouter()
	defer router.close()
	base := newFakeStream(context.Background())
	stream := &immediateAckStream{fakeStream: base, router: router}
	sess := newIssue74Session(t, stream, router)
	sess.approvedTools["call-custom"] = "custom_bridge"
	sess.hookSeen["call-custom"] = true

	sess.handleItem(false, appserver.ThreadItem{
		ID:     "call-custom",
		Type:   "customToolCall",
		Status: "completed",
	})

	post := base.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
		return f.GetPostToolUse() != nil
	}).GetPostToolUse()
	if post.GetToolCallId() != "call-custom" || !post.GetSucceeded() {
		t.Fatalf("post tool use = %+v, want succeeded call-custom", post)
	}
	if post.GetToolName() != "custom_bridge" {
		t.Fatalf("post tool name = %q, want the reserved tool name", post.GetToolName())
	}
	if sess.toolCallOutstanding("call-custom") {
		t.Fatal("reservation must be released for an unmapped item type")
	}
}

// TestIssue74MismatchedMissingPostHookReleasesApplyPatch covers the apply_patch
// family: no PostToolUse hook fired and the fileChange item used a different id
// than the pre-tool reservation. A unique same-family candidate must be bound
// and released.
func TestIssue74MismatchedMissingPostHookReleasesApplyPatch(t *testing.T) {
	router := newTurnRouter()
	defer router.close()
	base := newFakeStream(context.Background())
	stream := &immediateAckStream{fakeStream: base, router: router}
	sess := newIssue74Session(t, stream, router)
	sess.approvedTools["hook-apply-1"] = "apply_patch"
	sess.hookSeen["hook-apply-1"] = true

	sess.handleItem(true, appserver.ThreadItem{
		ID:      "item-apply-9",
		Type:    "fileChange",
		Status:  "inProgress",
		Changes: json.RawMessage(`[{"path":"a.go","kind":"update"}]`),
	})
	sess.handleItem(false, appserver.ThreadItem{
		ID:      "item-apply-9",
		Type:    "fileChange",
		Status:  "completed",
		Changes: json.RawMessage(`[{"path":"a.go","kind":"update"}]`),
	})

	post := base.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
		return f.GetPostToolUse() != nil
	}).GetPostToolUse()
	if post.GetToolCallId() != "hook-apply-1" || !post.GetSucceeded() {
		t.Fatalf("post tool use = %+v, want succeeded hook-apply-1", post)
	}
	if sess.toolCallOutstanding("hook-apply-1") {
		t.Fatal("apply_patch reservation must be released despite the id mismatch")
	}
}

// TestIssue74CallHostToolWaitsForPendingPostToolUseAck pins the ordering race:
// the host dispatches PostToolUse and InvokeHostTool on independent goroutines,
// so a handoff forwarded before the PostToolUse ack would still observe the
// just-finished tool as in flight. callHostTool must wait for the barrier.
func TestIssue74CallHostToolWaitsForPendingPostToolUseAck(t *testing.T) {
	router := newTurnRouter()
	defer router.close()
	base := newFakeStream(context.Background())
	sess := newIssue74Session(t, base, router)
	sess.hostTools = []*harnessv1.HostToolSpec{{Name: "sofa_complete_work"}}

	sess.afterToolAsync(context.Background(), controlRequest{
		Op: opPostToolUse, Tool: "Bash", CallID: "call-1", HookID: "call-1",
	})
	post := base.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
		return f.GetPostToolUse() != nil
	}).GetPostToolUse()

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

	select {
	case frame := <-base.sent:
		t.Fatalf("host tool was forwarded before the PostToolUse ack: %+v", frame)
	case <-time.After(150 * time.Millisecond):
	}

	router.deliver(&harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_PostToolUseAck{
		PostToolUseAck: &harnessv1.PostToolUseAck{HookCallId: post.GetHookCallId()},
	}})

	invoke := base.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
		return f.GetInvokeHostTool() != nil
	}).GetInvokeHostTool()
	if invoke.GetToolName() != "sofa_complete_work" {
		t.Fatalf("invoked tool = %q", invoke.GetToolName())
	}
	router.deliver(&harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_InvokeHostToolResponse{
		InvokeHostToolResponse: &harnessv1.InvokeHostToolResponse{
			ToolCallId:       invoke.GetToolCallId(),
			ResultType:       harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_SUCCESS,
			TextResultForLlm: `{"accepted":true}`,
		},
	}})
	select {
	case got := <-done:
		if !got.resp.OK || got.resp.Error != "" {
			t.Fatalf("callHostTool = %+v", got.resp)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("callHostTool did not return after the host response")
	}
}

func intPtr(v int) *int { return &v }

// TestIssue74PostedHookDoesNotReleaseConcurrentReservation proves the alias
// recovery stays conservative: a completion for a call whose PostToolUse hook
// already released it must not steal an unrelated live reservation of the same
// tool family.
func TestIssue74PostedHookDoesNotReleaseConcurrentReservation(t *testing.T) {
	router := newTurnRouter()
	defer router.close()
	base := newFakeStream(context.Background())
	stream := &immediateAckStream{fakeStream: base, router: router}
	sess := newIssue74Session(t, stream, router)
	sess.approvedTools["call-live"] = "Bash"
	sess.hookPosted["call-done"] = true

	sess.handleItem(false, appserver.ThreadItem{
		ID:       "call-done",
		Type:     "commandExecution",
		Status:   "completed",
		ExitCode: intPtr(0),
	})

	select {
	case frame := <-base.sent:
		if post := frame.GetPostToolUse(); post != nil {
			t.Fatalf("posted call must not emit another PostToolUse: %+v", post)
		}
	case <-time.After(100 * time.Millisecond):
	}
	if !sess.toolCallOutstanding("call-live") {
		t.Fatal("a genuinely live concurrent reservation must stay reserved")
	}
}

// TestIssue74ParallelMismatchedIDsReleaseEveryReservation keeps the alias
// recovery complete for two genuinely concurrent same-family calls: each start
// binds a distinct reservation, so both completions release in the same turn
// instead of leaking until turn end.
func TestIssue74ParallelMismatchedIDsReleaseEveryReservation(t *testing.T) {
	router := newTurnRouter()
	defer router.close()
	base := newFakeStream(context.Background())
	stream := &immediateAckStream{fakeStream: base, router: router}
	sess := newIssue74Session(t, stream, router)
	sess.approvedTools["hook-a"] = "Bash"
	sess.approvedTools["hook-b"] = "Bash"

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
	for len(got) < 2 {
		post := base.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
			return f.GetPostToolUse() != nil
		}).GetPostToolUse()
		got[post.GetToolCallId()] = true
	}
	for _, want := range []string{"hook-a", "hook-b"} {
		if !got[want] {
			t.Fatalf("missing release for %s: %+v", want, got)
		}
		if sess.toolCallOutstanding(want) {
			t.Fatalf("reservation %s still outstanding", want)
		}
	}
}

// TestIssue74ReservationRecordedBeforeGateDecision ensures the plugin mirrors
// the host reservation at PreToolUse send time. If the decision frame is lost or
// times out after the host recorded the call, a later completion must still be
// able to release it.
func TestIssue74ReservationRecordedBeforeGateDecision(t *testing.T) {
	router := newTurnRouter()
	defer router.close()
	base := newFakeStream(context.Background())
	sess := newIssue74Session(t, base, router)

	resp := make(chan controlResponse, 1)
	go func() {
		resp <- sess.gateTool(context.Background(), controlRequest{
			Op: opPreToolUse, Tool: "Bash", CallID: "call-pending", HookID: "hook-pending",
			Args: json.RawMessage(`{"command":"ls"}`),
		})
	}()
	pre := base.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
		return f.GetPreToolUse() != nil
	}).GetPreToolUse()
	if !sess.toolCallOutstanding("call-pending") {
		t.Fatal("reservation must exist as soon as PreToolUse is sent")
	}

	router.deliver(&harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_PreToolUseDecision{
		PreToolUseDecision: &harnessv1.PreToolUseDecision{
			HookCallId: pre.GetHookCallId(),
			Allow:      true,
		},
	}})
	select {
	case got := <-resp:
		if !got.Allow || !got.OK {
			t.Fatalf("gate response = %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("gateTool did not return")
	}
	if !sess.toolCallOutstanding("call-pending") {
		t.Fatal("allowed reservation must remain outstanding until completion")
	}
}

func TestUnstartedPreToolFailureReleasedOnNextStepReasoningStart(t *testing.T) {
	router := newTurnRouter()
	defer router.close()
	base := newFakeStream(context.Background())
	sess := newIssue74Session(t, &immediateAckStream{fakeStream: base, router: router}, router)
	sess.turnCtx = context.Background()
	sess.noteSeq.Store(1)
	sess.noteGatePending("call-unstarted", "shell")
	sess.recordGateDecision("call-unstarted", "shell", true)

	sess.handleItemNotificationAtSeq(true,
		json.RawMessage(`{"threadId":"`+sess.id+`","item":{"id":"reasoning-1","type":"reasoning"}}`), 2)

	post := base.waitFrame(t, func(frame *harnessv1.PluginTurnFrame) bool {
		return frame.GetPostToolUse() != nil
	}).GetPostToolUse()
	if post.GetToolCallId() != "call-unstarted" || post.GetSucceeded() ||
		post.GetHookCallId() != "unstarted-call-unstarted" ||
		post.GetErrorMessage() != "codex tool did not start execution before next model step" {
		t.Fatalf("PostToolUse = %+v, want deterministic unstarted failure", post)
	}
}

func TestYieldedStartedExecCommandSurvivesNextStepStart(t *testing.T) {
	router := newTurnRouter()
	defer router.close()
	base := newFakeStream(context.Background())
	sess := newIssue74Session(t, &immediateAckStream{fakeStream: base, router: router}, router)
	sess.noteSeq.Store(1)
	sess.noteGatePending("call-running", "shell")
	sess.recordGateDecision("call-running", "shell", true)

	sess.handleItem(true, appserver.ThreadItem{ID: "item-running", Type: "commandExecution", Status: "inProgress"})
	sess.handleItemNotificationAtSeq(true,
		json.RawMessage(`{"threadId":"`+sess.id+`","item":{"id":"reasoning-2","type":"reasoning"}}`), 2)

	if !sess.startedTools["call-running"] {
		t.Fatal("started command reservation was not recorded")
	}
	assertNoMorePostToolUse(t, base)
}

func TestNonItemStartedToolsExcludedFromUnstartedAutoRelease(t *testing.T) {
	router := newTurnRouter()
	defer router.close()
	base := newFakeStream(context.Background())
	sess := newIssue74Session(t, &immediateAckStream{fakeStream: base, router: router}, router)
	sess.noteSeq.Store(1)
	for callID, name := range map[string]string{
		"call-stdin":  "write_stdin",
		"call-custom": "custom_tool",
	} {
		sess.noteGatePending(callID, name)
		sess.recordGateDecision(callID, name, true)
	}

	sess.handleItemNotificationAtSeq(true,
		json.RawMessage(`{"threadId":"`+sess.id+`","item":{"id":"reasoning-3","type":"reasoning"}}`), 2)
	assertNoMorePostToolUse(t, base)
}

func TestGatePendingAndHookTimeoutLifecycle(t *testing.T) {
	router := newTurnRouter()
	defer router.close()
	base := newFakeStream(context.Background())
	sess := newIssue74Session(t, &immediateAckStream{fakeStream: base, router: router}, router)
	sess.noteSeq.Store(1)

	sess.noteGatePending("call-pending", "shell")
	if !sess.gatePending["call-pending"] || sess.approvedTools["call-pending"] != "shell" {
		t.Fatal("pending hook must reserve the call until a decision arrives")
	}
	sess.releaseUnstartedApprovedTools(2)
	assertNoMorePostToolUse(t, base)

	// A timed-out hook has no approval sequence: preserve its reservation for
	// turn-end cleanup without making it eligible for the mid-turn sweep.
	if _, exists := sess.approvedAtSeq["call-pending"]; exists {
		t.Fatal("pending/timed-out hook must not have an approval sequence")
	}
	if !sess.toolCallOutstanding("call-pending") {
		t.Fatal("pending/timed-out hook reservation must remain for turn-end cleanup")
	}

	sess.recordGateDecision("call-pending", "shell", true)
	if sess.gatePending["call-pending"] || sess.approvedAtSeq["call-pending"] == 0 {
		t.Fatal("approved decision must clear pending state and record its sequence")
	}
}

func TestCallHostToolDrainsBufferedItemCompletedWithoutDeadlock(t *testing.T) {
	router := newTurnRouter()
	defer router.close()
	base := newFakeStream(context.Background())
	stream := &immediateAckStream{fakeStream: base, router: router}
	sess := newIssue74Session(t, stream, router)
	sess.notes = make(chan sequencedNote, 1)
	sess.noteSeq.Store(1)
	sess.noteGatePending("call-finished", "shell")
	sess.recordGateDecision("call-finished", "shell", true)
	sess.notes <- sequencedNote{seq: 2, note: appserver.Notification{
		Method: "item/completed",
		Params: json.RawMessage(`{"threadId":"` + sess.id + `","item":{"id":"call-finished","type":"commandExecution","status":"completed","exitCode":0}}`),
	}}
	noteSync := make(chan chan struct{})
	noteLoopDone := make(chan struct{})
	sess.stateMu.Lock()
	sess.noteSync, sess.noteLoopDone = noteSync, noteLoopDone
	sess.stateMu.Unlock()
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		select {
		case done := <-noteSync:
			sess.drainNotes()
			close(done)
		case <-noteLoopDone:
		}
	}()
	defer func() {
		close(noteLoopDone)
		<-loopDone
	}()

	sess.syncNotifications(router)
	post := base.waitFrame(t, func(frame *harnessv1.PluginTurnFrame) bool {
		return frame.GetPostToolUse() != nil
	}).GetPostToolUse()
	if post.GetToolCallId() != "call-finished" || !post.GetSucceeded() {
		t.Fatalf("drained completion PostToolUse = %+v, want successful call-finished", post)
	}
	if len(sess.notes) != 0 {
		t.Fatal("notification drain barrier returned before consuming buffered item/completed")
	}
}

func TestItemStartedBeforePreToolUseRetroactiveBindAndSettledAliasProtection(t *testing.T) {
	router := newTurnRouter()
	defer router.close()
	base := newFakeStream(context.Background())
	sess := newIssue74Session(t, base, router)

	sess.handleItem(true, appserver.ThreadItem{
		ID: "item-before-hook", Type: "commandExecution", Command: json.RawMessage(`["echo","hi"]`),
	})
	sess.noteGatePending("call-retroactive", "command_execution")
	if got := sess.itemAlias["item-before-hook"]; got != "call-retroactive" ||
		!sess.startedTools["call-retroactive"] {
		t.Fatalf("retroactive bind alias=%q started=%v", got, sess.startedTools["call-retroactive"])
	}
	sess.recordGateDecision("call-retroactive", "command_execution", true)

	sess.hookPosted["call-retroactive"] = true
	sess.approvedTools["call-sibling"] = "shell"
	sess.itemAlias["settled-item"] = "call-retroactive"
	if _, _, ok := sess.reservationForItem("settled-item"); ok {
		t.Fatal("settled alias resolved as a live reservation")
	}
	if !sess.hookPosted["settled-item"] {
		t.Fatal("settled alias must be marked settled to prevent fall-through")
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
			sess.beginTurn(stream, nil, "turn-reasoning-wire")
			defer sess.endTurn()

			params := json.RawMessage(`{"threadId":"` + sess.id + `","turnId":"turn-reasoning-wire","item":` + tc.item + `}`)
			sess.handleNotification(appserver.Notification{Method: "item/completed", Params: params})

			var got string
			for _, frame := range drainPluginFrames(stream) {
				event := frame.GetEvent()
				if event != nil && event.GetKind() == harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING {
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
	sess.beginTurn(stream, nil, "turn-compaction-thread")
	defer sess.endTurn()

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
	for _, frame := range drainPluginFrames(stream) {
		if event := frame.GetEvent(); event != nil && event.GetKind() == harnessv1.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED {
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
	for _, frame := range drainPluginFrames(stream) {
		if event := frame.GetEvent(); event != nil && event.GetKind() == harnessv1.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED {
			completions++
		}
	}
	if completions != 1 {
		t.Fatalf("COMPACTION_COMPLETED events = %d, want 1", completions)
	}
}

func TestCodexServer_PostToolContextSharedWithHookAfterItemCompletion(t *testing.T) {
	t.Run("received item-first context is delivered once to the hook", func(t *testing.T) {
		router := newTurnRouter()
		defer router.close()
		base := newFakeStream(context.Background())
		sess := newIssue74Session(t, base, router)
		sess.approvedTools["call-c"] = "Bash"
		sess.hookSeen["call-c"] = true

		completeShellItem(t, sess, "item-c")
		post := base.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
			return f.GetPostToolUse() != nil
		}).GetPostToolUse()
		router.deliver(&harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_PostToolUseAck{
			PostToolUseAck: &harnessv1.PostToolUseAck{HookCallId: post.GetHookCallId(), AdditionalContext: "remember"},
		}})
		waitForCondition(t, 2*time.Second, func() bool {
			sess.postMu.Lock()
			defer sess.postMu.Unlock()
			return sess.postPending == 0
		}, "item-first PostToolUse ack to complete")

		resp := sess.afterTool(context.Background(), controlRequest{
			Op: opPostToolUse, Tool: "Bash", CallID: "call-c", HookID: "call-c",
		})
		if !resp.OK || resp.Context != "remember" {
			t.Fatalf("afterTool = %+v, want shared additional context", resp)
		}
		again := sess.afterTool(context.Background(), controlRequest{
			Op: opPostToolUse, Tool: "Bash", CallID: "call-c", HookID: "call-c",
		})
		if again.Context != "" {
			t.Fatalf("additional context delivered twice: %q", again.Context)
		}
		assertNoMorePostToolUse(t, base)
	})

	t.Run("hook waits for a pending item-first ack", func(t *testing.T) {
		router := newTurnRouter()
		defer router.close()
		base := newFakeStream(context.Background())
		sess := newIssue74Session(t, base, router)
		sess.approvedTools["call-c"] = "Bash"
		sess.hookSeen["call-c"] = true

		completeShellItem(t, sess, "item-c")
		post := base.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
			return f.GetPostToolUse() != nil
		}).GetPostToolUse()

		hookDone := make(chan controlResponse, 1)
		go func() {
			hookDone <- sess.afterTool(context.Background(), controlRequest{
				Op: opPostToolUse, Tool: "Bash", CallID: "call-c", HookID: "call-c",
			})
		}()
		select {
		case resp := <-hookDone:
			t.Fatalf("hook returned before the item-first ack arrived: %+v", resp)
		case <-time.After(100 * time.Millisecond):
		}
		router.deliver(&harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_PostToolUseAck{
			PostToolUseAck: &harnessv1.PostToolUseAck{HookCallId: post.GetHookCallId(), AdditionalContext: "remember"},
		}})
		select {
		case resp := <-hookDone:
			if !resp.OK || resp.Context != "remember" {
				t.Fatalf("afterTool = %+v, want pending additional context", resp)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("hook did not receive the pending PostToolUse context")
		}
		assertNoMorePostToolUse(t, base)
	})

	t.Run("hook-first keeps a single host post", func(t *testing.T) {
		router := newTurnRouter()
		defer router.close()
		base := newFakeStream(context.Background())
		sess := newIssue74Session(t, base, router)
		sess.approvedTools["call-c"] = "Bash"
		sess.hookSeen["call-c"] = true

		hookDone := make(chan controlResponse, 1)
		go func() {
			hookDone <- sess.afterTool(context.Background(), controlRequest{
				Op: opPostToolUse, Tool: "Bash", CallID: "call-c", HookID: "call-c",
			})
		}()
		post := base.waitFrame(t, func(f *harnessv1.PluginTurnFrame) bool {
			return f.GetPostToolUse() != nil
		}).GetPostToolUse()

		completeShellItem(t, sess, "item-c")
		router.deliver(&harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_PostToolUseAck{
			PostToolUseAck: &harnessv1.PostToolUseAck{HookCallId: post.GetHookCallId(), AdditionalContext: "remember"},
		}})
		select {
		case resp := <-hookDone:
			if !resp.OK || resp.Context != "remember" {
				t.Fatalf("hook-first afterTool = %+v, want additional context", resp)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("hook-first afterTool did not return")
		}
		assertNoMorePostToolUse(t, base)
	})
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
	router := newTurnRouter()
	defer router.close()
	stream := newFakeStream(context.Background())
	sess := newIssue74Session(t, stream, router)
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
