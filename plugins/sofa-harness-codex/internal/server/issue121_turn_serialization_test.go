package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

func TestOverlappingCancelledTurnDoesNotClobberNextTurnStream(t *testing.T) {
	t.Setenv(fakeTurnEnv, "interrupted-tool")
	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sessionID := opened.GetSessionId()

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	stream1 := newFakeStream(ctx1)
	stream1.in <- issue82StartFrame(sessionID, "host-turn-1", "run a long tool")
	done1 := make(chan error, 1)
	go func() { done1 <- srv.RunTurn(stream1) }()
	stream1.waitFrame(t, func(frame *harnessv1.PluginTurnFrame) bool {
		event := frame.GetEvent()
		return event != nil &&
			event.GetKind() == harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START
	})

	cancel1()

	// Start Turn 2 immediately while Turn 1 is still settling its interrupted
	// codex turn; Turn 2 must wait and keep its own stream untouched.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel2()
	stream2 := newFakeStream(ctx2)
	stream2.in <- issue82StartFrame(sessionID, "host-turn-2", "continue")
	done2 := make(chan error, 1)
	go func() { done2 <- srv.RunTurn(stream2) }()

	_, result1 := stream1.collect(t)
	if err := <-done1; err != nil {
		t.Fatalf("RunTurn(host-turn-1) returned %v", err)
	}
	if result1.GetError() == nil || result1.GetError().GetHttpStatusCode() != 499 {
		t.Fatalf("interrupted turn error = %v, want 499 cancellation", result1.GetError())
	}

	frames2, result2 := stream2.collect(t)
	if err := <-done2; err != nil {
		t.Fatalf("RunTurn(host-turn-2) returned %v", err)
	}
	if result2.GetError() != nil {
		t.Fatalf("second turn failed: %v", result2.GetError())
	}
	if result2.GetFinalContent() != "Hello world" {
		t.Fatalf("second turn final content = %q, want Hello world", result2.GetFinalContent())
	}
	sawDelta := false
	for _, frame := range frames2 {
		event := frame.GetEvent()
		if event != nil &&
			event.GetKind() == harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA &&
			event.GetText() == "Hello" {
			sawDelta = true
		}
	}
	if !sawDelta {
		t.Fatal("second turn assistant delta was dropped after the first turn tore down")
	}
}

func TestEndTurnForStaleGenerationDoesNotClobberActiveTurn(t *testing.T) {
	sess := &session{}
	stream1 := newFakeStream(context.Background())
	stream2 := newFakeStream(context.Background())
	router1 := newTurnRouter()
	defer router1.close()
	router2 := newTurnRouter()
	defer router2.close()

	gen1 := sess.beginTurn(stream1, router1, "turn-1")
	gen2 := sess.beginTurn(stream2, router2, "turn-2")
	if gen1 == gen2 {
		t.Fatalf("turn generations must be distinct, both were %d", gen1)
	}

	sess.endTurnFor(gen1)
	if sess.stream != stream2 {
		t.Fatal("stale endTurnFor cleared the active turn stream")
	}
	if sess.currentRouter() != router2 {
		t.Fatal("stale endTurnFor cleared the active turn router")
	}
	if sess.turnID != "turn-2" {
		t.Fatalf("stale endTurnFor cleared active turn id, got %q", sess.turnID)
	}

	sess.endTurnFor(gen2)
	if sess.stream != nil {
		t.Fatal("matching endTurnFor did not clear the turn stream")
	}
	if sess.currentRouter() != nil {
		t.Fatal("matching endTurnFor did not clear the turn router")
	}
	if sess.turnID != "" {
		t.Fatalf("matching endTurnFor left turn id %q", sess.turnID)
	}
}

func TestResumeSessionRestartsDeadClient(t *testing.T) {
	t.Setenv(fakeTurnEnv, "ok")
	threadParams := filepath.Join(t.TempDir(), "thread-params.jsonl")
	t.Setenv(fakeThreadParamsEnv, threadParams)

	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sessionID := opened.GetSessionId()
	sess := srv.session(sessionID)
	if sess == nil {
		t.Fatalf("session %q disappeared", sessionID)
	}
	oldClient := sess.currentClient()
	if oldClient == nil || !oldClient.Alive() {
		t.Fatal("initial app-server client must be alive")
	}
	if err := oldClient.Close(); err != nil {
		t.Fatalf("close app-server client: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for oldClient.Alive() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if oldClient.Alive() {
		t.Fatal("closed app-server client is still reported alive")
	}

	resumed, err := srv.ResumeSession(context.Background(), &harnessv1.ResumeSessionRequest{SessionId: sessionID})
	if err != nil {
		t.Fatalf("ResumeSession transport error: %v", err)
	}
	if resumed.GetError() != nil {
		t.Fatalf("ResumeSession: %v", resumed.GetError())
	}
	newClient := sess.currentClient()
	if newClient == nil || newClient == oldClient || !newClient.Alive() {
		t.Fatalf("ResumeSession did not replace the dead client: %#v", newClient)
	}
	params, err := os.ReadFile(threadParams)
	if err != nil {
		t.Fatalf("read thread params log: %v", err)
	}
	if !strings.Contains(string(params), `"method":"thread/resume"`) ||
		!strings.Contains(string(params), sessionID) {
		t.Fatalf("ResumeSession did not re-attach thread %q; params:\n%s", sessionID, params)
	}

	_, result := issue82RunTurn(t, srv, sessionID, "host-turn-after-restart", "hello")
	if result.GetError() != nil {
		t.Fatalf("turn after restart failed: %v", result.GetError())
	}
	if result.GetFinalContent() != "Hello world" {
		t.Fatalf("turn after restart content = %q, want Hello world", result.GetFinalContent())
	}
}

func TestResumeSessionRecoversWedgedClientAfterCancelledTurn(t *testing.T) {
	t.Setenv(fakeTurnEnv, "interrupt-wedge")
	dir := t.TempDir()
	threadParams := filepath.Join(dir, "thread-params.jsonl")
	eventLog := filepath.Join(dir, "events.log")
	t.Setenv(fakeThreadParamsEnv, threadParams)
	t.Setenv(fakeEventLogEnv, eventLog)

	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sessionID := opened.GetSessionId()
	sess := srv.session(sessionID)
	if sess == nil {
		t.Fatalf("session %q disappeared", sessionID)
	}
	oldClient := sess.currentClient()

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	stream1 := newFakeStream(ctx1)
	stream1.in <- issue82StartFrame(sessionID, "host-turn-1", "wedge forever")
	done1 := make(chan error, 1)
	go func() { done1 <- srv.RunTurn(stream1) }()
	stream1.waitFrame(t, func(frame *harnessv1.PluginTurnFrame) bool {
		event := frame.GetEvent()
		return event != nil &&
			event.GetKind() == harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START
	})

	// ResumeSession must wait for the cancelled turn to settle, then detect the
	// failed interrupt and restart the wedged app-server process.
	type resumeOutcome struct {
		resp *harnessv1.ResumeSessionResponse
		err  error
	}
	resumeCh := make(chan resumeOutcome, 1)
	go func() {
		resp, err := srv.ResumeSession(context.Background(), &harnessv1.ResumeSessionRequest{SessionId: sessionID})
		resumeCh <- resumeOutcome{resp: resp, err: err}
	}()
	cancel1()

	_, result1 := stream1.collect(t)
	if err := <-done1; err != nil {
		t.Fatalf("RunTurn(host-turn-1) returned %v", err)
	}
	if result1.GetError() == nil || result1.GetError().GetHttpStatusCode() != 499 {
		t.Fatalf("interrupted turn error = %v, want 499 cancellation", result1.GetError())
	}

	outcome := <-resumeCh
	if outcome.err != nil {
		t.Fatalf("ResumeSession transport error: %v", outcome.err)
	}
	if outcome.resp.GetError() != nil {
		t.Fatalf("ResumeSession: %v", outcome.resp.GetError())
	}
	newClient := sess.currentClient()
	if newClient == nil || newClient == oldClient || !newClient.Alive() {
		t.Fatalf("ResumeSession did not replace the wedged client: %#v", newClient)
	}

	events := issue82ReadEventLog(t, eventLog)
	if !issue82HasEventPrefix(events, "turn/interrupt-failed:") {
		t.Fatalf("fake interrupt failure was not observed; events:\n%s", strings.Join(events, "\n"))
	}
	params, err := os.ReadFile(threadParams)
	if err != nil {
		t.Fatalf("read thread params log: %v", err)
	}
	if !strings.Contains(string(params), `"method":"thread/resume"`) ||
		!strings.Contains(string(params), sessionID) {
		t.Fatalf("ResumeSession did not re-attach thread %q; params:\n%s", sessionID, params)
	}

	_, result2 := issue82RunTurn(t, srv, sessionID, "host-turn-2", "hello")
	if result2.GetError() != nil {
		t.Fatalf("turn after recovery failed: %v", result2.GetError())
	}
	if result2.GetFinalContent() != "Hello world" {
		t.Fatalf("turn after recovery content = %q, want Hello world", result2.GetFinalContent())
	}
}
