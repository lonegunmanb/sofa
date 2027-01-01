package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	nibsdk "github.com/lonegunmanb/sofa/nib/sdk/go"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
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
	stream1.waitFrame(t, func(frame *harnessv2.PluginTurnFrame) bool {
		event := frame.GetEvent()
		return event != nil &&
			event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START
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
			event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA &&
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
	forwarder1 := nibsdk.NewTurnForwarder(stream1)
	defer forwarder1.Close()
	forwarder2 := nibsdk.NewTurnForwarder(stream2)
	defer forwarder2.Close()
	pipe1 := nibsdk.NewPipeChannel[*harnessv2.PluginTurnFrame]()
	defer func() { _ = pipe1.Close() }()
	pipe2 := nibsdk.NewPipeChannel[*harnessv2.PluginTurnFrame]()
	defer func() { _ = pipe2.Close() }()
	if err := forwarder1.RegisterFramePipe(pipe1); err != nil {
		t.Fatalf("RegisterFramePipe(1): %v", err)
	}
	if err := forwarder2.RegisterFramePipe(pipe2); err != nil {
		t.Fatalf("RegisterFramePipe(2): %v", err)
	}

	gen1 := sess.beginTurn(stream1, forwarder1, pipe1, "turn-1")
	gen2 := sess.beginTurn(stream2, forwarder2, pipe2, "turn-2")
	if gen1 == gen2 {
		t.Fatalf("turn generations must be distinct, both were %d", gen1)
	}

	sess.endTurnFor(gen1)
	if sess.stream != stream2 {
		t.Fatal("stale endTurnFor cleared the active turn stream")
	}
	if sess.currentForwarder() != forwarder2 {
		t.Fatal("stale endTurnFor cleared the active turn forwarder")
	}
	if sess.currentPipe() != pipe2 {
		t.Fatal("stale endTurnFor cleared the active turn pipe")
	}
	if sess.turnID != "turn-2" {
		t.Fatalf("stale endTurnFor cleared active turn id, got %q", sess.turnID)
	}

	sess.endTurnFor(gen2)
	if sess.stream != nil {
		t.Fatal("matching endTurnFor did not clear the turn stream")
	}
	if sess.currentForwarder() != nil {
		t.Fatal("matching endTurnFor did not clear the turn forwarder")
	}
	if sess.currentPipe() != nil {
		t.Fatal("matching endTurnFor did not clear the turn pipe")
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

	resumed, err := srv.ResumeSession(context.Background(), &harnessv2.ResumeSessionRequest{SessionId: sessionID})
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
	stream1.waitFrame(t, func(frame *harnessv2.PluginTurnFrame) bool {
		event := frame.GetEvent()
		return event != nil &&
			event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START
	})

	// ResumeSession must wait for the cancelled turn to settle, then detect the
	// failed interrupt and restart the wedged app-server process.
	type resumeOutcome struct {
		resp *harnessv2.ResumeSessionResponse
		err  error
	}
	resumeCh := make(chan resumeOutcome, 1)
	go func() {
		resp, err := srv.ResumeSession(context.Background(), &harnessv2.ResumeSessionRequest{SessionId: sessionID})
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

func issue121WaitEventPrefix(t *testing.T, path, prefix string) []string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		events := issue82ReadEventLog(t, path)
		for _, event := range events {
			if strings.HasPrefix(event, prefix) {
				return events
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for event prefix %q; events:\n%s", prefix, strings.Join(events, "\n"))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func issue121CountEventPrefix(events []string, prefix string) int {
	count := 0
	for _, event := range events {
		if strings.HasPrefix(event, prefix) {
			count++
		}
	}
	return count
}

func TestIssue121CancelBeforeStartAckThenResume(t *testing.T) {
	t.Setenv(fakeTurnEnv, "ok")
	t.Setenv(fakeStartHoldPromptEnv, "hold-start")
	dir := t.TempDir()
	eventLog := filepath.Join(dir, "events.log")
	threadParams := filepath.Join(dir, "thread-params.jsonl")
	t.Setenv(fakeEventLogEnv, eventLog)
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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := newFakeStream(ctx)
	stream.in <- issue82StartFrame(sessionID, "host-turn-cancel", "hold-start now")
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()
	issue121WaitEventPrefix(t, eventLog, "turn/start-held:")

	cancel()
	_, result := stream.collect(t)
	if err := <-done; err != nil {
		t.Fatalf("RunTurn(host-turn-cancel) returned %v", err)
	}
	if result.GetError() == nil || result.GetError().GetHttpStatusCode() != 499 {
		t.Fatalf("cancel before ack error = %v, want 499 cancellation", result.GetError())
	}
	if !sess.wedged.Load() {
		t.Fatal("cancel after turn/start reached the child must mark the child wedged")
	}

	resumed, err := srv.ResumeSession(context.Background(), &harnessv2.ResumeSessionRequest{SessionId: sessionID})
	if err != nil {
		t.Fatalf("ResumeSession transport error: %v", err)
	}
	if resumed.GetError() != nil {
		t.Fatalf("ResumeSession: %v", resumed.GetError())
	}
	newClient := sess.currentClient()
	if newClient == nil || newClient == oldClient || !newClient.Alive() {
		t.Fatalf("ResumeSession did not replace the ambiguous child: %#v", newClient)
	}
	if oldClient.Alive() {
		t.Fatal("old app-server client stayed alive after resume")
	}
	params, err := os.ReadFile(threadParams)
	if err != nil {
		t.Fatalf("read thread params: %v", err)
	}
	if !strings.Contains(string(params), `"method":"thread/resume"`) || !strings.Contains(string(params), sessionID) {
		t.Fatalf("resume did not re-attach thread %q; params:\n%s", sessionID, params)
	}

	_, after := issue82RunTurn(t, srv, sessionID, "host-turn-after-pre-ack", "after-pre-ack")
	if after.GetError() != nil {
		t.Fatalf("turn after pre-ack cancel failed: %v", after.GetError())
	}
	if after.GetFinalContent() != "Hello world" {
		t.Fatalf("turn after pre-ack content = %q, want Hello world", after.GetFinalContent())
	}
}

func TestIssue121QueuedRunAndResumeHonorDeadlines(t *testing.T) {
	t.Setenv(fakeTurnEnv, "interrupted-tool")
	dir := t.TempDir()
	turnInput := filepath.Join(dir, "turn-input.jsonl")
	t.Setenv(fakeTurnInputEnv, turnInput)

	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sessionID := opened.GetSessionId()

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	streamA := newFakeStream(ctxA)
	streamA.in <- issue82StartFrame(sessionID, "host-turn-held", "held A")
	doneA := make(chan error, 1)
	go func() { doneA <- srv.RunTurn(streamA) }()
	streamA.waitFrame(t, func(frame *harnessv2.PluginTurnFrame) bool {
		event := frame.GetEvent()
		return event != nil &&
			event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START
	})

	ctxB, cancelB := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancelB()
	streamB := newFakeStream(ctxB)
	streamB.in <- issue82StartFrame(sessionID, "host-turn-expired", "expired-queued")
	doneB := make(chan error, 1)
	go func() { doneB <- srv.RunTurn(streamB) }()

	type resumeOutcome struct {
		resp *harnessv2.ResumeSessionResponse
		err  error
	}
	ctxResume, cancelResume := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancelResume()
	doneResume := make(chan resumeOutcome, 1)
	go func() {
		resp, err := srv.ResumeSession(ctxResume, &harnessv2.ResumeSessionRequest{SessionId: sessionID})
		doneResume <- resumeOutcome{resp: resp, err: err}
	}()

	select {
	case err := <-doneB:
		if err != nil {
			t.Fatalf("RunTurn(expired-queued) transport error: %v", err)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("RunTurn(expired-queued) stayed blocked behind the active turn past its deadline")
	}
	_, resultB := streamB.collect(t)
	if resultB.GetError() == nil || resultB.GetError().GetHttpStatusCode() != 504 {
		t.Fatalf("expired queued turn error = %v, want 504 deadline", resultB.GetError())
	}
	select {
	case outcome := <-doneResume:
		if outcome.err != nil {
			t.Fatalf("ResumeSession(expired) transport error: %v", outcome.err)
		}
		if outcome.resp.GetError() == nil || outcome.resp.GetError().GetHttpStatusCode() != 504 {
			t.Fatalf("expired ResumeSession error = %v, want 504 deadline", outcome.resp.GetError())
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("ResumeSession stayed blocked behind the active turn past its deadline")
	}

	cancelA()
	_, resultA := streamA.collect(t)
	if err := <-doneA; err != nil {
		t.Fatalf("RunTurn(held A) returned %v", err)
	}
	if resultA.GetError() == nil || resultA.GetError().GetHttpStatusCode() != 499 {
		t.Fatalf("held turn cancellation error = %v, want 499", resultA.GetError())
	}
	raw, err := os.ReadFile(turnInput)
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read turn input log: %v", err)
	}
	if strings.Contains(string(raw), "expired-queued") {
		t.Fatalf("expired queued prompt reached the child: %s", raw)
	}
}

func TestIssue121CloseWhileReplacementInitializesLeavesNoOrphan(t *testing.T) {
	dir := t.TempDir()
	eventLog := filepath.Join(dir, "events.log")
	threadParams := filepath.Join(dir, "thread-params.jsonl")
	holdFile := filepath.Join(dir, "hold-init")
	releaseFile := filepath.Join(dir, "release-init")
	t.Setenv(fakeEventLogEnv, eventLog)
	t.Setenv(fakeThreadParamsEnv, threadParams)
	t.Setenv(fakeHoldInitFileEnv, holdFile)
	t.Setenv(fakeReleaseInitFileEnv, releaseFile)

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
	if err := sess.currentClient().Close(); err != nil {
		t.Fatalf("close initial client: %v", err)
	}
	if err := os.WriteFile(holdFile, []byte("hold"), 0o600); err != nil {
		t.Fatalf("write hold file: %v", err)
	}

	type resumeOutcome struct {
		resp *harnessv2.ResumeSessionResponse
		err  error
	}
	doneResume := make(chan resumeOutcome, 1)
	go func() {
		resp, err := srv.ResumeSession(context.Background(), &harnessv2.ResumeSessionRequest{SessionId: sessionID})
		doneResume <- resumeOutcome{resp: resp, err: err}
	}()
	issue121WaitEventPrefix(t, eventLog, "initialize-held")

	closed := make(chan struct{})
	go func() {
		_, _ = srv.CloseSession(context.Background(), &harnessv2.CloseSessionRequest{SessionId: sessionID})
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("CloseSession blocked on a replacement whose initialize reply was withheld")
	}
	if err := os.WriteFile(releaseFile, []byte("release"), 0o600); err != nil {
		t.Fatalf("write release file: %v", err)
	}

	var outcome resumeOutcome
	select {
	case outcome = <-doneResume:
	case <-time.After(3 * time.Second):
		t.Fatal("ResumeSession did not return after the session closed")
	}
	if outcome.err != nil {
		t.Fatalf("ResumeSession transport error: %v", outcome.err)
	}
	if outcome.resp.GetError() == nil || outcome.resp.GetError().GetHttpStatusCode() != 404 {
		t.Fatalf("ResumeSession after close error = %v, want 404", outcome.resp.GetError())
	}
	if client := sess.currentClient(); client != nil {
		t.Fatalf("closed session published an orphan replacement client: %#v", client)
	}
	if srv.session(sessionID) != nil {
		t.Fatal("closed session remained registered")
	}
	params, err := os.ReadFile(threadParams)
	if err == nil && strings.Contains(string(params), `"method":"thread/resume"`) {
		t.Fatalf("closed session still attached a replacement thread:\n%s", params)
	}
}

func TestIssue121QueuedSuccessorDoesNotEnterWedgedChild(t *testing.T) {
	t.Setenv(fakeTurnEnv, "interrupt-wedge")
	dir := t.TempDir()
	eventLog := filepath.Join(dir, "events.log")
	turnInput := filepath.Join(dir, "turn-input.jsonl")
	threadParams := filepath.Join(dir, "thread-params.jsonl")
	t.Setenv(fakeEventLogEnv, eventLog)
	t.Setenv(fakeTurnInputEnv, turnInput)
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

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	streamA := newFakeStream(ctxA)
	streamA.in <- issue82StartFrame(sessionID, "host-turn-wedge", "wedge forever")
	doneA := make(chan error, 1)
	go func() { doneA <- srv.RunTurn(streamA) }()
	streamA.waitFrame(t, func(frame *harnessv2.PluginTurnFrame) bool {
		event := frame.GetEvent()
		return event != nil &&
			event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START
	})

	ctxB, cancelB := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelB()
	streamB := newFakeStream(ctxB)
	streamB.in <- issue82StartFrame(sessionID, "host-turn-after-wedge", "after-wedge")
	doneB := make(chan error, 1)
	go func() { doneB <- srv.RunTurn(streamB) }()

	cancelA()
	_, resultA := streamA.collect(t)
	if err := <-doneA; err != nil {
		t.Fatalf("RunTurn(host-turn-wedge) returned %v", err)
	}
	if resultA.GetError() == nil || resultA.GetError().GetHttpStatusCode() != 499 {
		t.Fatalf("wedged cancellation error = %v, want 499", resultA.GetError())
	}

	_, resultB := streamB.collect(t)
	if err := <-doneB; err != nil {
		t.Fatalf("RunTurn(after-wedge) returned %v", err)
	}
	if resultB.GetError() == nil || resultB.GetError().GetHttpStatusCode() != 503 {
		t.Fatalf("queued successor on wedged child error = %v, want 503", resultB.GetError())
	}
	raw, err := os.ReadFile(turnInput)
	if err != nil {
		t.Fatalf("read turn input log: %v", err)
	}
	if strings.Contains(string(raw), "after-wedge") {
		t.Fatalf("queued successor reached the wedged child before recovery: %s", raw)
	}
	events := issue82ReadEventLog(t, eventLog)
	if !issue82HasEventPrefix(events, "turn/interrupt-failed:") {
		t.Fatalf("fake interrupt failure was not observed; events:\n%s", strings.Join(events, "\n"))
	}

	resumed, err := srv.ResumeSession(context.Background(), &harnessv2.ResumeSessionRequest{SessionId: sessionID})
	if err != nil {
		t.Fatalf("ResumeSession transport error: %v", err)
	}
	if resumed.GetError() != nil {
		t.Fatalf("ResumeSession: %v", resumed.GetError())
	}
	newClient := sess.currentClient()
	if newClient == nil || newClient == oldClient || !newClient.Alive() {
		t.Fatalf("ResumeSession did not replace the wedged child: %#v", newClient)
	}
	params, err := os.ReadFile(threadParams)
	if err != nil {
		t.Fatalf("read thread params log: %v", err)
	}
	if !strings.Contains(string(params), `"method":"thread/resume"`) || !strings.Contains(string(params), sessionID) {
		t.Fatalf("resume did not re-attach thread %q; params:\n%s", sessionID, params)
	}
	_, control := issue82RunTurn(t, srv, sessionID, "host-turn-control", "control")
	if control.GetError() != nil {
		t.Fatalf("control turn after recovery failed: %v", control.GetError())
	}
	if control.GetFinalContent() != "Hello world" {
		t.Fatalf("control turn content = %q, want Hello world", control.GetFinalContent())
	}
}

func TestIssue121AbortTurnUsesAcknowledgedCodexTurnID(t *testing.T) {
	t.Setenv(fakeTurnEnv, "interrupted-tool")
	t.Setenv(fakeStrictInterruptEnv, "1")
	t.Setenv(fakeFirstTurnIDEnv, "codex-A")
	eventLog := filepath.Join(t.TempDir(), "events.log")
	t.Setenv(fakeEventLogEnv, eventLog)

	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sessionID := opened.GetSessionId()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := newFakeStream(ctx)
	stream.in <- issue82StartFrame(sessionID, "host-turn-A", "interrupt me")
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()
	stream.waitFrame(t, func(frame *harnessv2.PluginTurnFrame) bool {
		event := frame.GetEvent()
		return event != nil &&
			event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START
	})

	abortResp, err := srv.AbortTurn(context.Background(), &harnessv2.AbortTurnRequest{
		SessionId: sessionID,
		TurnId:    "host-turn-A",
	})
	if err != nil {
		t.Fatalf("AbortTurn transport error: %v", err)
	}
	if abortResp.GetError() != nil {
		t.Fatalf("AbortTurn: %v", abortResp.GetError())
	}
	_, result := stream.collect(t)
	if err := <-done; err != nil {
		t.Fatalf("RunTurn(host-turn-A) returned %v", err)
	}
	if result.GetError() != nil {
		t.Fatalf("interrupted turn result error = %v", result.GetError())
	}
	events := issue82ReadEventLog(t, eventLog)
	want := "turn/interrupt:" + sessionID + ":codex-A"
	if got := issue121CountEventPrefix(events, want); got != 1 {
		t.Fatalf("targeted interrupt events for %q = %d, want 1; events:\n%s", want, got, strings.Join(events, "\n"))
	}
	if got := issue121CountEventPrefix(events, "turn/interrupt-invalid:"); got != 0 {
		t.Fatalf("strict child rejected %d interrupts; events:\n%s", got, strings.Join(events, "\n"))
	}
}

func TestIssue121DelayedAbortDoesNotTargetSuccessor(t *testing.T) {
	t.Setenv(fakeTurnEnv, "interrupted-second")
	t.Setenv(fakeStrictInterruptEnv, "1")
	t.Setenv(fakeFirstTurnIDEnv, "codex-A")
	eventLog := filepath.Join(t.TempDir(), "events.log")
	t.Setenv(fakeEventLogEnv, eventLog)

	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sessionID := opened.GetSessionId()

	_, first := issue82RunTurn(t, srv, sessionID, "host-turn-A", "first")
	if first.GetError() != nil || first.GetFinalContent() != "Hello world" {
		t.Fatalf("first turn = content %q error %v", first.GetFinalContent(), first.GetError())
	}

	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	streamB := newFakeStream(ctxB)
	streamB.in <- issue82StartFrame(sessionID, "host-turn-B", "second held")
	doneB := make(chan error, 1)
	go func() { doneB <- srv.RunTurn(streamB) }()
	streamB.waitFrame(t, func(frame *harnessv2.PluginTurnFrame) bool {
		event := frame.GetEvent()
		return event != nil &&
			event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START
	})

	abortResp, err := srv.AbortTurn(context.Background(), &harnessv2.AbortTurnRequest{
		SessionId: sessionID,
		TurnId:    "host-turn-A",
	})
	if err != nil {
		t.Fatalf("delayed AbortTurn transport error: %v", err)
	}
	if abortResp.GetError() != nil {
		t.Fatalf("delayed AbortTurn: %v", abortResp.GetError())
	}
	time.Sleep(100 * time.Millisecond)
	select {
	case err := <-doneB:
		t.Fatalf("successor turn B was interrupted by delayed abort: %v", err)
	default:
	}
	events := issue82ReadEventLog(t, eventLog)
	if got := issue121CountEventPrefix(events, "turn/interrupt:"); got != 0 {
		t.Fatalf("delayed abort sent %d interrupts to the child; events:\n%s", got, strings.Join(events, "\n"))
	}

	cancelB()
	_, resultB := streamB.collect(t)
	if err := <-doneB; err != nil {
		t.Fatalf("RunTurn(host-turn-B) returned %v", err)
	}
	if resultB.GetError() == nil || resultB.GetError().GetHttpStatusCode() != 499 {
		t.Fatalf("successor cancellation error = %v, want 499", resultB.GetError())
	}
	events = issue82ReadEventLog(t, eventLog)
	if got := issue121CountEventPrefix(events, "turn/interrupt:"+sessionID+":codex-A"); got != 0 {
		t.Fatalf("successor interrupt reused stale codex identity; events:\n%s", strings.Join(events, "\n"))
	}
	if got := issue121CountEventPrefix(events, "turn/interrupt-invalid:"); got != 0 {
		t.Fatalf("strict child rejected %d interrupts; events:\n%s", got, strings.Join(events, "\n"))
	}
	if got := issue121CountEventPrefix(events, "turn/interrupt:"+sessionID+":"); got != 1 {
		t.Fatalf("successor cancellation sent %d targeted interrupts, want 1; events:\n%s", got, strings.Join(events, "\n"))
	}
}

func TestIssue121SuccessorNotificationsSurviveBarrierRace(t *testing.T) {
	t.Setenv(fakeTurnEnv, "barrier-race")
	t.Setenv(fakeLateInterruptNotesEnv, "1")
	dir := t.TempDir()
	eventLog := filepath.Join(dir, "events.log")
	turnInput := filepath.Join(dir, "turn-input.jsonl")
	gateFile := filepath.Join(dir, "barrier-gate")
	t.Setenv(fakeEventLogEnv, eventLog)
	t.Setenv(fakeTurnInputEnv, turnInput)
	t.Setenv(fakeBarrierGateEnv, gateFile)

	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sessionID := opened.GetSessionId()

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	streamA := newFakeStream(ctxA)
	streamA.in <- issue82StartFrame(sessionID, "host-turn-A", "race A")
	doneA := make(chan error, 1)
	go func() { doneA <- srv.RunTurn(streamA) }()
	streamA.waitFrame(t, func(frame *harnessv2.PluginTurnFrame) bool {
		event := frame.GetEvent()
		return event != nil &&
			event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START
	})

	ctxB, cancelB := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancelB()
	streamB := newFakeStream(ctxB)
	streamB.in <- issue82StartFrame(sessionID, "host-turn-B", "expired-race")
	doneB := make(chan error, 1)
	go func() { doneB <- srv.RunTurn(streamB) }()
	select {
	case err := <-doneB:
		if err != nil {
			t.Fatalf("queued B transport error: %v", err)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("queued B ignored its deadline")
	}
	_, resultB := streamB.collect(t)
	if resultB.GetError() == nil || resultB.GetError().GetHttpStatusCode() != 504 {
		t.Fatalf("queued B error = %v, want 504", resultB.GetError())
	}

	cancelA()
	_, resultA := streamA.collect(t)
	if err := <-doneA; err != nil {
		t.Fatalf("RunTurn(host-turn-A) returned %v", err)
	}
	if resultA.GetError() == nil || resultA.GetError().GetHttpStatusCode() != 499 {
		t.Fatalf("turn A cancellation error = %v, want 499", resultA.GetError())
	}

	ctxC, cancelC := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelC()
	streamC := newFakeStream(ctxC)
	streamC.in <- issue82StartFrame(sessionID, "host-turn-C", "barrier")
	doneC := make(chan error, 1)
	go func() { doneC <- srv.RunTurn(streamC) }()
	issue121WaitEventPrefix(t, eventLog, "turn/barrier-started:")
	issue121WaitEventPrefix(t, eventLog, "turn/stale-note:5")
	select {
	case err := <-doneC:
		t.Fatalf("barrier turn completed before its gate opened: %v", err)
	default:
	}
	if err := os.WriteFile(gateFile, []byte("go"), 0o600); err != nil {
		t.Fatalf("write barrier gate: %v", err)
	}
	framesC, resultC := streamC.collect(t)
	if err := <-doneC; err != nil {
		t.Fatalf("RunTurn(host-turn-C) returned %v", err)
	}
	if resultC.GetError() != nil {
		t.Fatalf("barrier successor failed: %v", resultC.GetError())
	}
	if resultC.GetFinalContent() != "Hello world" {
		t.Fatalf("barrier successor content = %q, want Hello world", resultC.GetFinalContent())
	}
	for _, frame := range framesC {
		event := frame.GetEvent()
		if event != nil && event.GetText() == "stale-A" {
			t.Fatal("successor turn received a stale notification from the interrupted predecessor")
		}
	}
	raw, err := os.ReadFile(turnInput)
	if err != nil {
		t.Fatalf("read turn input log: %v", err)
	}
	if strings.Contains(string(raw), "expired-race") {
		t.Fatalf("expired queued prompt reached the child during the barrier race: %s", raw)
	}
}
