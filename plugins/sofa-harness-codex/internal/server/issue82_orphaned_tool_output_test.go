package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa-harness-codex/internal/appserver"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

func issue82StartFrame(sessionID, turnID, prompt string) *harnessv1.HostTurnFrame {
	return &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_StartTurn{
		StartTurn: &harnessv1.StartTurnRequest{
			SessionId: sessionID,
			TurnId:    turnID,
			Prompt:    prompt,
		},
	}}
}

func issue82RunTurn(
	t *testing.T,
	srv *Server,
	sessionID, turnID, prompt string,
) ([]*harnessv1.PluginTurnFrame, *harnessv1.TurnResult) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream := newFakeStream(ctx)
	stream.in <- issue82StartFrame(sessionID, turnID, prompt)
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()
	frames, result := stream.collect(t)
	if err := <-done; err != nil {
		t.Fatalf("RunTurn(%s) returned %v", turnID, err)
	}
	return frames, result
}

func issue82InterruptInFlightTurn(t *testing.T, srv *Server, sessionID, turnID, prompt string) *harnessv1.TurnResult {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stream := newFakeStream(ctx)
	stream.in <- issue82StartFrame(sessionID, turnID, prompt)
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()
	stream.waitFrame(t, func(frame *harnessv1.PluginTurnFrame) bool {
		event := frame.GetEvent()
		return event != nil && event.GetKind() == harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START
	})
	cancel()
	_, result := stream.collect(t)
	if err := <-done; err != nil {
		t.Fatalf("RunTurn(%s) returned %v", turnID, err)
	}
	return result
}

func issue82ReadEventLog(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read event log: %v", err)
	}
	var events []string
	for _, line := range strings.Split(string(raw), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			events = append(events, trimmed)
		}
	}
	return events
}

func issue82HasEventPrefix(events []string, prefix string) bool {
	for _, event := range events {
		if strings.HasPrefix(event, prefix) {
			return true
		}
	}
	return false
}

func issue82FreshRequest(base *harnessv1.OpenSessionRequest) *harnessv1.OpenSessionRequest {
	return &harnessv1.OpenSessionRequest{
		Model:                 base.GetModel(),
		SystemPrompt:          base.GetSystemPrompt(),
		WorkingDirectory:      base.GetWorkingDirectory(),
		SessionStoreDirectory: base.GetSessionStoreDirectory(),
		Provider:              base.GetProvider(),
		HostTools:             base.GetHostTools(),
	}
}

func issue82RequireOrphanDetail(t *testing.T, detail *harnessv1.ErrorDetail) {
	t.Helper()
	if detail == nil {
		t.Fatal("expected an orphaned-tool-call error detail")
	}
	if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL {
		t.Fatalf("category = %v, want INTERNAL", detail.GetCategory())
	}
	if detail.GetHttpStatusCode() != 400 {
		t.Fatalf("status = %d, want 400", detail.GetHttpStatusCode())
	}
	if !strings.Contains(detail.GetMessage(), "No tool output found for tool call call_00_sMYpX45p2RgeiLpuxv4t1049.") {
		t.Fatalf("message = %q, want original orphaned-tool-call message", detail.GetMessage())
	}
}

func TestIssue82ClassifyOrphanedToolOutput(t *testing.T) {
	orphanMessages := []string{
		"No tool output found for tool call call_00_sMYpX45p2RgeiLpuxv4t1049.",
		issue82OrphanMessage,
		"NO TOOL OUTPUT FOUND FOR TOOL CALL call_upper",
		"No tool output found for function call call_fn_1.",
		`{"error":{"message":"No tool output found for tool call call_401_500_999."}}`,
	}
	for _, message := range orphanMessages {
		t.Run("orphan/"+message, func(t *testing.T) {
			for _, code := range []int64{0, -32600, 401} {
				detail := classifyMessage(message, code)
				if detail == nil {
					t.Fatalf("classifyMessage(%q, %d) returned nil", message, code)
				}
				if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL {
					t.Fatalf("code=%d category = %v, want INTERNAL", code, detail.GetCategory())
				}
				if detail.GetHttpStatusCode() != 400 {
					t.Fatalf("code=%d status = %d, want 400", code, detail.GetHttpStatusCode())
				}
				if !strings.Contains(detail.GetMessage(), message) {
					t.Fatalf("code=%d message = %q, want original %q", code, detail.GetMessage(), message)
				}
			}
			rpcDetail := classifyCodexError(&appserver.RPCError{Code: -32600, Message: message})
			if rpcDetail == nil || rpcDetail.GetHttpStatusCode() != 400 ||
				rpcDetail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL {
				t.Fatalf("RPC error classified as %+v, want INTERNAL/400", rpcDetail)
			}
		})
	}

	permanent := []struct {
		name     string
		message  string
		category harnessv1.ErrorCategory
		status   int32
	}{
		{name: "authentication", message: "401 Unauthorized: invalid api key", category: harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION, status: 401},
		{name: "authorization", message: "403 Forbidden", category: harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION, status: 403},
		{name: "rate limit", message: "429 too many requests", category: harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT, status: 429},
		{name: "quota", message: "402 insufficient_quota", category: harnessv1.ErrorCategory_ERROR_CATEGORY_QUOTA, status: 402},
		{name: "context limit", message: "400 context window exceeded", category: harnessv1.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT, status: 400},
		{name: "session not found", message: "thread not found: thread-x", category: harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, status: 404},
		{name: "configuration", message: "invalid model: gpt-unknown", category: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status: 500},
	}
	for _, tc := range permanent {
		t.Run("permanent/"+tc.name, func(t *testing.T) {
			detail := classifyMessage(tc.message, 0)
			if detail == nil {
				t.Fatalf("classifyMessage(%q) returned nil", tc.message)
			}
			if detail.GetCategory() != tc.category || detail.GetHttpStatusCode() != tc.status {
				t.Fatalf("classification = %v/%d, want %v/%d",
					detail.GetCategory(), detail.GetHttpStatusCode(), tc.category, tc.status)
			}
		})
	}
}

func TestIssue82TurnCompletionNotificationFilter(t *testing.T) {
	sess := &session{turnDone: make(chan appserver.TurnCompleted, 8)}
	sess.codexTurnID = "turn-active"

	sess.onNotification("turn/completed", []byte(`{"threadId":"thread-1","turn":{"id":"turn-stale","status":"completed"}}`))
	select {
	case completion := <-sess.turnDone:
		t.Fatalf("stale completion must be ignored, got %+v", completion)
	default:
	}

	sess.onNotification("turn/completed", []byte(`{"threadId":"thread-1","turn":{"id":"turn-active","status":"completed"}}`))
	sess.onNotification("turn/completed", []byte(`{"threadId":"thread-1","turn":{"id":"","status":"completed"}}`))
	for i := 0; i < 2; i++ {
		select {
		case completion := <-sess.turnDone:
			if i == 0 && completion.Turn.ID != "turn-active" {
				t.Fatalf("first accepted completion = %+v, want matching active turn", completion)
			}
		default:
			t.Fatalf("matching and ID-less turn/completed notifications must be accepted (received %d)", i)
		}
	}
}

func TestIssue82InterruptedToolTurnSettlesBeforeNextTurn(t *testing.T) {
	eventLog := filepath.Join(t.TempDir(), "events.log")
	t.Setenv(fakeTurnEnv, "interrupted-tool")
	t.Setenv(fakeEventLogEnv, eventLog)

	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}

	first := issue82InterruptInFlightTurn(t, srv, opened.GetSessionId(), "host-turn-1", "run a long tool")
	if first.GetError() == nil || first.GetError().GetHttpStatusCode() != 499 {
		t.Fatalf("interrupted turn error = %v, want 499 cancellation", first.GetError())
	}
	settledEvents := issue82ReadEventLog(t, eventLog)
	if !issue82HasEventPrefix(settledEvents, "turn/settled:") {
		t.Fatalf("RunTurn returned before the interrupted Codex turn settled; events:\n%s", strings.Join(settledEvents, "\n"))
	}

	_, second := issue82RunTurn(t, srv, opened.GetSessionId(), "host-turn-2", "continue")
	if second.GetError() != nil {
		t.Fatalf("second turn failed: %v", second.GetError())
	}
	if second.GetFinalContent() != "Hello world" {
		t.Fatalf("second turn final content = %q, want Hello world", second.GetFinalContent())
	}

	events := issue82ReadEventLog(t, eventLog)
	settledIndex, secondStartIndex := -1, -1
	for index, event := range events {
		if strings.HasPrefix(event, "turn/settled:") && settledIndex == -1 {
			settledIndex = index
		}
		if strings.HasPrefix(event, "turn/start:") {
			secondStartIndex = index
		}
	}
	if settledIndex < 0 || secondStartIndex < 0 || settledIndex > secondStartIndex {
		t.Fatalf("interrupted turn must settle before the next turn starts; events:\n%s", strings.Join(events, "\n"))
	}
}

func TestIssue82StaleTurnCompletionCannotFinishActiveTurn(t *testing.T) {
	t.Setenv(fakeTurnEnv, "stale-completion")
	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}

	frames, result := issue82RunTurn(t, srv, opened.GetSessionId(), "host-turn-1", "hello")
	if result.GetError() != nil {
		t.Fatalf("turn failed: %v", result.GetError())
	}
	if result.GetFinalContent() != "Hello world" {
		t.Fatalf("final content = %q, want Hello world (stale completion must not end the turn)", result.GetFinalContent())
	}
	sawDelta := false
	for _, frame := range frames {
		event := frame.GetEvent()
		if event != nil &&
			event.GetKind() == harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA &&
			event.GetText() == " world" {
			sawDelta = true
		}
	}
	if !sawDelta {
		t.Fatal("active turn deltas must still stream after ignoring a stale turn/completed")
	}
}

func TestIssue82InterruptedToolThenOrphanRecoverySucceeds(t *testing.T) {
	dir := t.TempDir()
	eventLog := filepath.Join(dir, "events.log")
	t.Setenv(fakeIssue82Env, "recover-once")
	t.Setenv(fakeIssue82StateEnv, filepath.Join(dir, "initial.state"))
	t.Setenv(fakeEventLogEnv, eventLog)

	srv := newTestServer(t)
	baseReq := testProviderRequest(t)
	initial := openTestSession(t, srv, baseReq)
	if initial.GetError() != nil {
		t.Fatalf("initial OpenSession: %v", initial.GetError())
	}

	interrupted := issue82InterruptInFlightTurn(t, srv, initial.GetSessionId(), "host-turn-1", "run tool")
	if interrupted.GetError() == nil || interrupted.GetError().GetHttpStatusCode() != 499 {
		t.Fatalf("interrupted turn error = %v, want 499", interrupted.GetError())
	}

	_, poisoned := issue82RunTurn(t, srv, initial.GetSessionId(), "host-turn-2", "continue the epoch")
	issue82RequireOrphanDetail(t, poisoned.GetError())

	if _, err := srv.CloseSession(context.Background(), &harnessv1.CloseSessionRequest{SessionId: initial.GetSessionId()}); err != nil {
		t.Fatalf("CloseSession(initial): %v", err)
	}
	fresh := openTestSession(t, srv, issue82FreshRequest(baseReq))
	if fresh.GetError() != nil {
		t.Fatalf("fresh OpenSession: %v", fresh.GetError())
	}
	if fresh.GetSessionId() == "" || fresh.GetSessionId() == initial.GetSessionId() {
		t.Fatalf("fresh thread id = %q, want a distinct thread id (initial %q)", fresh.GetSessionId(), initial.GetSessionId())
	}

	_, recovered := issue82RunTurn(t, srv, fresh.GetSessionId(), "host-turn-2", "continue the epoch")
	if recovered.GetError() != nil {
		t.Fatalf("fresh-session retry failed: %v", recovered.GetError())
	}
	if recovered.GetFinalContent() != "Hello world" {
		t.Fatalf("fresh-session retry content = %q, want Hello world", recovered.GetFinalContent())
	}
	if _, err := srv.CloseSession(context.Background(), &harnessv1.CloseSessionRequest{SessionId: fresh.GetSessionId()}); err != nil {
		t.Fatalf("CloseSession(fresh): %v", err)
	}

	events := issue82ReadEventLog(t, eventLog)
	if !issue82HasEventPrefix(events, "turn/settled:") {
		t.Fatalf("interrupted turn did not settle; events:\n%s", strings.Join(events, "\n"))
	}
	if !issue82HasEventPrefix(events, "turn/orphan:") {
		t.Fatalf("poisoned thread did not return the orphan error; events:\n%s", strings.Join(events, "\n"))
	}
	if !issue82HasEventPrefix(events, "turn/normal:") {
		t.Fatalf("fresh thread did not recover; events:\n%s", strings.Join(events, "\n"))
	}
}

func TestIssue82PersistentOrphanStopsAtResetBound(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(fakeIssue82Env, "persistent-orphan")
	t.Setenv(fakeIssue82StateEnv, filepath.Join(dir, "initial.state"))
	t.Setenv(fakeEventLogEnv, filepath.Join(dir, "events.log"))

	srv := newTestServer(t)
	baseReq := testProviderRequest(t)
	current := openTestSession(t, srv, baseReq)
	if current.GetError() != nil {
		t.Fatalf("initial OpenSession: %v", current.GetError())
	}
	seen := map[string]bool{current.GetSessionId(): true}

	interrupted := issue82InterruptInFlightTurn(t, srv, current.GetSessionId(), "host-turn-1", "run tool")
	if interrupted.GetError() == nil || interrupted.GetError().GetHttpStatusCode() != 499 {
		t.Fatalf("interrupted turn error = %v, want 499", interrupted.GetError())
	}
	_, poisoned := issue82RunTurn(t, srv, current.GetSessionId(), "host-turn-2", "keep trying")
	issue82RequireOrphanDetail(t, poisoned.GetError())

	const maxResets = 2
	resets := 0
	lastDetail := poisoned.GetError()
	for resets < maxResets {
		if _, err := srv.CloseSession(context.Background(), &harnessv1.CloseSessionRequest{SessionId: current.GetSessionId()}); err != nil {
			t.Fatalf("CloseSession(reset %d): %v", resets+1, err)
		}
		fresh := openTestSession(t, srv, issue82FreshRequest(baseReq))
		if fresh.GetError() != nil {
			t.Fatalf("fresh OpenSession(reset %d): %v", resets+1, fresh.GetError())
		}
		if seen[fresh.GetSessionId()] {
			t.Fatalf("fresh session reused poisoned thread id %q", fresh.GetSessionId())
		}
		seen[fresh.GetSessionId()] = true
		resets++

		_, retry := issue82RunTurn(t, srv, fresh.GetSessionId(), fmt.Sprintf("host-retry-%d", resets), "keep trying")
		lastDetail = retry.GetError()
		if lastDetail == nil {
			t.Fatalf("persistent orphan unexpectedly succeeded on reset %d", resets)
		}
		issue82RequireOrphanDetail(t, lastDetail)
		current = fresh
	}

	if len(seen) != 3 {
		t.Fatalf("session opens = %d, want 3 (initial + two bounded resets)", len(seen))
	}
	if resets != maxResets {
		t.Fatalf("reset count = %d, want %d", resets, maxResets)
	}
	issue82RequireOrphanDetail(t, lastDetail)
	if _, err := srv.CloseSession(context.Background(), &harnessv1.CloseSessionRequest{SessionId: current.GetSessionId()}); err != nil {
		t.Fatalf("CloseSession(final): %v", err)
	}
}
