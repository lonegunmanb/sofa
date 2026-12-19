package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

// TestIssue121Round2Adversarial consolidates the Round-2 QC regression matrix:
// close with an active pre-ack or post-ack turn, a canceled pre-ack abort,
// a late interrupt error after the owning turn finished, and stale
// predecessor notifications crossing into a successor turn.
func TestIssue121Round2Adversarial(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T)
	}{
		{"close_preack_active_turn", testIssue121ClosePreackActiveTurn},
		{"close_postack_active_turn", testIssue121ClosePostackActiveTurn},
		{"expired_preack_abort_has_no_effect", testIssue121ExpiredPreackAbort},
		{"late_abort_error_cannot_poison_following_turns", testIssue121LateAbortError},
		{"stale_notification_matrix", testIssue121StaleNotificationMatrix},
		{"close_deadline_with_blocked_stream_send", testIssue121CloseBlockedStreamSend},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) { tc.run(t) })
	}
}

func issue121WaitEventPrefixCount(t *testing.T, path, prefix string, count int) []string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		events := issue82ReadEventLog(t, path)
		if issue121CountEventPrefix(events, prefix) >= count {
			return events
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d events with prefix %q; events:\n%s",
				count, prefix, strings.Join(events, "\n"))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func issue121EventsWithPrefix(events []string, prefix string) []string {
	var matched []string
	for _, event := range events {
		if strings.HasPrefix(event, prefix) {
			matched = append(matched, event)
		}
	}
	return matched
}

func issue121CloseWithDeadline(t *testing.T, srv *Server, sessionID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	closed := make(chan struct{})
	go func() {
		_, _ = srv.CloseSession(ctx, &harnessv1.CloseSessionRequest{SessionId: sessionID})
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("CloseSession blocked on an active turn")
	}
}

func issue121ReadUntil(t *testing.T, stream *fakeStream, match func(*harnessv1.PluginTurnFrame) bool) ([]*harnessv1.PluginTurnFrame, *harnessv1.PluginTurnFrame) {
	t.Helper()
	var frames []*harnessv1.PluginTurnFrame
	deadline := time.After(30 * time.Second)
	for {
		select {
		case frame := <-stream.sent:
			if result := frame.GetTurnResult(); result != nil {
				t.Fatalf("turn settled before expected frame: %v", result.GetError())
			}
			frames = append(frames, frame)
			if match(frame) {
				return frames, frame
			}
		case <-deadline:
			t.Fatalf("timed out waiting for matching frame; got %d frames", len(frames))
		}
	}
}

func issue121EventText(frame *harnessv1.PluginTurnFrame) (harnessv1.SessionEventKind, string) {
	event := frame.GetEvent()
	if event == nil {
		return harnessv1.SessionEventKind_SESSION_EVENT_KIND_UNSPECIFIED, ""
	}
	return event.GetKind(), event.GetText()
}

func issue121IsDelta(frame *harnessv1.PluginTurnFrame, text string) bool {
	kind, got := issue121EventText(frame)
	return kind == harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA && got == text
}

func testIssue121ClosePreackActiveTurn(t *testing.T) {
	t.Setenv(fakeTurnEnv, "ok")
	t.Setenv(fakeStartHoldPromptEnv, "hold-start")
	eventLog := filepath.Join(t.TempDir(), "events.log")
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

	stream := newFakeStream(context.Background())
	stream.in <- issue82StartFrame(sessionID, "host-turn-A", "hold-start active")
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()
	issue121WaitEventPrefix(t, eventLog, "turn/start-held:")

	issue121CloseWithDeadline(t, srv, sessionID)

	_, result := stream.collect(t)
	if err := <-done; err != nil {
		t.Fatalf("RunTurn(host-turn-A) returned %v", err)
	}
	if result.GetError() == nil || result.GetError().GetHttpStatusCode() != 499 {
		t.Fatalf("closed turn error = %v, want 499", result.GetError())
	}
	if oldClient.Alive() {
		t.Fatal("CloseSession left the active pre-ack child alive")
	}
	if sess.currentClient() != nil {
		t.Fatal("closed session retained a client")
	}
}

func testIssue121ClosePostackActiveTurn(t *testing.T) {
	t.Setenv(fakeTurnEnv, "hold-completion")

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

	stream := newFakeStream(context.Background())
	stream.in <- issue82StartFrame(sessionID, "host-turn-A", "hold completion")
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()
	stream.waitFrame(t, func(frame *harnessv1.PluginTurnFrame) bool {
		return issue121IsDelta(frame, "ready-delta")
	})

	issue121CloseWithDeadline(t, srv, sessionID)

	_, result := stream.collect(t)
	if err := <-done; err != nil {
		t.Fatalf("RunTurn(host-turn-A) returned %v", err)
	}
	if result.GetError() == nil || result.GetError().GetHttpStatusCode() != 499 {
		t.Fatalf("closed turn error = %v, want 499", result.GetError())
	}
	if oldClient.Alive() {
		t.Fatal("CloseSession left the active post-ack child alive")
	}
	if sess.currentClient() != nil {
		t.Fatal("closed session retained a client")
	}
}

func testIssue121ExpiredPreackAbort(t *testing.T) {
	t.Setenv(fakeTurnEnv, "preack-abort")
	t.Setenv(fakeStrictInterruptEnv, "1")
	t.Setenv(fakeStartHoldPromptEnv, "hold-preack")
	t.Setenv(fakeFirstTurnIDEnv, "codex-hold-preack")
	dir := t.TempDir()
	eventLog := filepath.Join(dir, "events.log")
	releasePath := filepath.Join(dir, "release-start")
	t.Setenv(fakeEventLogEnv, eventLog)
	t.Setenv(fakeReleaseStartFileEnv, releasePath)

	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sessionID := opened.GetSessionId()

	streamA := newFakeStream(context.Background())
	streamA.in <- issue82StartFrame(sessionID, "host-a", "hold-preack first")
	doneA := make(chan error, 1)
	go func() { doneA <- srv.RunTurn(streamA) }()
	issue121WaitEventPrefix(t, eventLog, "turn/start-held:")

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	abortResp, err := srv.AbortTurn(canceled, &harnessv1.AbortTurnRequest{
		SessionId: sessionID,
		TurnId:    "host-a",
	})
	if err != nil {
		t.Fatalf("AbortTurn transport error: %v", err)
	}
	if abortResp.GetError() == nil || abortResp.GetError().GetHttpStatusCode() != 499 {
		t.Fatalf("canceled abort response = %v, want 499 cancellation", abortResp.GetError())
	}
	if err := os.WriteFile(releasePath, []byte("go"), 0o600); err != nil {
		t.Fatalf("write release start: %v", err)
	}
	_, resultA := streamA.collect(t)
	if err := <-doneA; err != nil {
		t.Fatalf("RunTurn(host-a) returned %v", err)
	}
	if resultA.GetError() != nil || resultA.GetFinalContent() != "Hello world" {
		t.Fatalf("first turn = content %q error %v, want Hello world", resultA.GetFinalContent(), resultA.GetError())
	}
	issue121WaitEventPrefix(t, eventLog, "turn/finished:codex-hold-preack")
	events := issue82ReadEventLog(t, eventLog)
	if got := issue121CountEventPrefix(events, "turn/interrupt:"); got != 0 {
		t.Fatalf("canceled abort sent %d interrupts; events:\n%s", got, strings.Join(events, "\n"))
	}

	if err := os.Remove(releasePath); err != nil {
		t.Fatalf("reset release file: %v", err)
	}
	streamB := newFakeStream(context.Background())
	streamB.in <- issue82StartFrame(sessionID, "host-b", "hold-preack live control")
	doneB := make(chan error, 1)
	go func() { doneB <- srv.RunTurn(streamB) }()
	issue121WaitEventPrefixCount(t, eventLog, "turn/start-held:", 2)

	liveResp, err := srv.AbortTurn(context.Background(), &harnessv1.AbortTurnRequest{
		SessionId: sessionID,
		TurnId:    "host-b",
	})
	if err != nil {
		t.Fatalf("live AbortTurn transport error: %v", err)
	}
	if liveResp.GetError() != nil {
		t.Fatalf("live pre-ack AbortTurn failed: %v", liveResp.GetError())
	}
	if err := os.WriteFile(releasePath, []byte("go"), 0o600); err != nil {
		t.Fatalf("release live control start: %v", err)
	}
	_, resultB := streamB.collect(t)
	if err := <-doneB; err != nil {
		t.Fatalf("RunTurn(host-b) returned %v", err)
	}
	if resultB.GetError() != nil {
		t.Fatalf("live control turn error = %v, want none", resultB.GetError())
	}
	events = issue82ReadEventLog(t, eventLog)
	interrupts := issue121EventsWithPrefix(events, "turn/interrupt:")
	if len(interrupts) != 1 {
		t.Fatalf("live pre-ack abort sent %d interrupts, want 1; events:\n%s", len(interrupts), strings.Join(events, "\n"))
	}
	if strings.Contains(interrupts[0], "codex-hold-preack") {
		t.Fatalf("live control interrupted the wrong turn: %s", interrupts[0])
	}
	if got := issue121CountEventPrefix(events, "turn/interrupt-invalid:"); got != 0 {
		t.Fatalf("strict child rejected %d interrupts; events:\n%s", got, strings.Join(events, "\n"))
	}
}

func testIssue121LateAbortError(t *testing.T) {
	t.Setenv(fakeTurnEnv, "late-abort-error")
	t.Setenv(fakeStrictInterruptEnv, "1")
	t.Setenv(fakeFirstTurnIDEnv, "codex-old")
	dir := t.TempDir()
	eventLog := filepath.Join(dir, "events.log")
	threadParams := filepath.Join(dir, "thread-params.jsonl")
	ctrlDir := filepath.Join(dir, "ctrl")
	if err := os.MkdirAll(ctrlDir, 0o700); err != nil {
		t.Fatalf("create control dir: %v", err)
	}
	t.Setenv(fakeEventLogEnv, eventLog)
	t.Setenv(fakeThreadParamsEnv, threadParams)
	t.Setenv(fakeRound2ControlDirEnv, ctrlDir)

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

	streamA := newFakeStream(context.Background())
	streamA.in <- issue82StartFrame(sessionID, "host-old", "old turn")
	doneA := make(chan error, 1)
	go func() { doneA <- srv.RunTurn(streamA) }()
	streamA.waitFrame(t, func(frame *harnessv1.PluginTurnFrame) bool {
		return issue121IsDelta(frame, "old-ready")
	})

	type abortOutcome struct {
		resp *harnessv1.AbortTurnResponse
		err  error
	}
	abortA := make(chan abortOutcome, 1)
	go func() {
		resp, err := srv.AbortTurn(context.Background(), &harnessv1.AbortTurnRequest{
			SessionId: sessionID,
			TurnId:    "host-old",
		})
		abortA <- abortOutcome{resp: resp, err: err}
	}()
	issue121WaitEventPrefix(t, eventLog, "turn/interrupt-observed:"+sessionID+":codex-old")

	if err := os.WriteFile(filepath.Join(ctrlDir, "complete-old"), []byte("go"), 0o600); err != nil {
		t.Fatalf("complete old turn: %v", err)
	}
	_, resultA := streamA.collect(t)
	if err := <-doneA; err != nil {
		t.Fatalf("RunTurn(host-old) returned %v", err)
	}
	if resultA.GetError() != nil || resultA.GetFinalContent() != "old-text" {
		t.Fatalf("old turn = content %q error %v, want old-text", resultA.GetFinalContent(), resultA.GetError())
	}
	issue121WaitEventPrefix(t, eventLog, "turn/finished:codex-old")

	streamB := newFakeStream(context.Background())
	streamB.in <- issue82StartFrame(sessionID, "host-current", "current turn")
	doneB := make(chan error, 1)
	go func() { doneB <- srv.RunTurn(streamB) }()
	streamB.waitFrame(t, func(frame *harnessv1.PluginTurnFrame) bool {
		return issue121IsDelta(frame, "b-ready")
	})

	if err := os.WriteFile(filepath.Join(ctrlDir, "release-interrupt"), []byte("go"), 0o600); err != nil {
		t.Fatalf("release held interrupt: %v", err)
	}
	var outcome abortOutcome
	select {
	case outcome = <-abortA:
	case <-time.After(10 * time.Second):
		t.Fatal("late AbortTurn did not return after its interrupt RPC reply")
	}
	if outcome.err != nil {
		t.Fatalf("late AbortTurn transport error: %v", outcome.err)
	}
	if outcome.resp.GetError() == nil {
		t.Fatal("late interrupt error was not returned to the caller")
	}
	if sess.wedged.Load() {
		t.Fatal("late interrupt error for a completed turn poisoned the healthy child")
	}

	abortB, err := srv.AbortTurn(context.Background(), &harnessv1.AbortTurnRequest{
		SessionId: sessionID,
		TurnId:    "host-current",
	})
	if err != nil {
		t.Fatalf("AbortTurn(host-current) transport error: %v", err)
	}
	if abortB.GetError() != nil {
		t.Fatalf("AbortTurn(host-current) failed: %v", abortB.GetError())
	}
	_, resultB := streamB.collect(t)
	if err := <-doneB; err != nil {
		t.Fatalf("RunTurn(host-current) returned %v", err)
	}
	if resultB.GetError() != nil {
		t.Fatalf("aborted successor error = %v, want none", resultB.GetError())
	}

	_, resultC := issue82RunTurn(t, srv, sessionID, "host-c", "third turn")
	if resultC.GetError() != nil {
		t.Fatalf("following turn failed after late abort error: %v", resultC.GetError())
	}
	if resultC.GetFinalContent() != "Hello world" {
		t.Fatalf("following turn content = %q, want Hello world", resultC.GetFinalContent())
	}
	params, err := os.ReadFile(threadParams)
	if err == nil && strings.Contains(string(params), `"method":"thread/resume"`) {
		t.Fatalf("following turn required a ResumeSession restart:\n%s", params)
	}
	events := issue82ReadEventLog(t, eventLog)
	if got := issue121CountEventPrefix(events, "turn/interrupt:"+sessionID+":"); got != 1 {
		t.Fatalf("targeted interrupts after late abort = %d, want 1; events:\n%s", got, strings.Join(events, "\n"))
	}
	if got := issue121CountEventPrefix(events, "turn/interrupt-invalid:"); got != 0 {
		t.Fatalf("strict child rejected %d interrupts; events:\n%s", got, strings.Join(events, "\n"))
	}
}

func testIssue121StaleNotificationMatrix(t *testing.T) {
	t.Setenv(fakeTurnEnv, "round2-stale")
	t.Setenv(fakeStrictInterruptEnv, "1")
	t.Setenv(fakeFirstTurnIDEnv, "codex-old")
	t.Setenv(fakeStartHoldPromptEnv, "stale-successor")
	dir := t.TempDir()
	eventLog := filepath.Join(dir, "events.log")
	releasePath := filepath.Join(dir, "release-start")
	ctrlDir := filepath.Join(dir, "ctrl")
	if err := os.MkdirAll(ctrlDir, 0o700); err != nil {
		t.Fatalf("create control dir: %v", err)
	}
	t.Setenv(fakeEventLogEnv, eventLog)
	t.Setenv(fakeReleaseStartFileEnv, releasePath)
	t.Setenv(fakeRound2ControlDirEnv, ctrlDir)

	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sessionID := opened.GetSessionId()

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	streamA := newFakeStream(ctxA)
	streamA.in <- issue82StartFrame(sessionID, "host-old", "old stale turn")
	doneA := make(chan error, 1)
	go func() { doneA <- srv.RunTurn(streamA) }()
	streamA.waitFrame(t, func(frame *harnessv1.PluginTurnFrame) bool {
		event := frame.GetEvent()
		return event != nil &&
			event.GetKind() == harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START
	})
	cancelA()
	_, resultA := streamA.collect(t)
	if err := <-doneA; err != nil {
		t.Fatalf("RunTurn(host-old) returned %v", err)
	}
	if resultA.GetError() == nil || resultA.GetError().GetHttpStatusCode() != 499 {
		t.Fatalf("canceled old turn error = %v, want 499", resultA.GetError())
	}
	issue121WaitEventPrefix(t, eventLog, "turn/interrupt:"+sessionID+":codex-old")
	issue121WaitEventPrefix(t, eventLog, "turn/finished:codex-old")

	streamB := newFakeStream(context.Background())
	streamB.in <- issue82StartFrame(sessionID, "host-successor", "stale-successor turn")
	doneB := make(chan error, 1)
	go func() { doneB <- srv.RunTurn(streamB) }()
	issue121WaitEventPrefix(t, eventLog, "turn/start-held:")

	if err := os.WriteFile(filepath.Join(ctrlDir, "stale-before"), []byte("go"), 0o600); err != nil {
		t.Fatalf("trigger stale before ack: %v", err)
	}
	issue121WaitEventPrefix(t, eventLog, "turn/stale-before-sent")

	if err := os.WriteFile(releasePath, []byte("go"), 0o600); err != nil {
		t.Fatalf("release successor start: %v", err)
	}
	framesB, _ := issue121ReadUntil(t, streamB, func(frame *harnessv1.PluginTurnFrame) bool {
		return issue121IsDelta(frame, "successor-ready")
	})

	if err := os.WriteFile(filepath.Join(ctrlDir, "stale-after"), []byte("go"), 0o600); err != nil {
		t.Fatalf("trigger stale after ack: %v", err)
	}
	issue121WaitEventPrefix(t, eventLog, "turn/stale-after-sent")
	if err := os.WriteFile(filepath.Join(ctrlDir, "successor-current"), []byte("go"), 0o600); err != nil {
		t.Fatalf("trigger current warning and text: %v", err)
	}

	sawWarning, sawText := false, false
	deadline := time.After(30 * time.Second)
	for !sawWarning || !sawText {
		select {
		case frame := <-streamB.sent:
			if result := frame.GetTurnResult(); result != nil {
				t.Fatalf("successor settled before its completion gate: %v", result.GetError())
			}
			framesB = append(framesB, frame)
			kind, text := issue121EventText(frame)
			if kind == harnessv1.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING && text == "current-warning" {
				sawWarning = true
			}
			if issue121IsDelta(frame, "successor-text") {
				sawText = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for current warning and successor text; saw warning=%v text=%v", sawWarning, sawText)
		}
	}
	select {
	case err := <-doneB:
		t.Fatalf("successor settled before completion: %v", err)
	default:
	}
	if err := os.WriteFile(filepath.Join(ctrlDir, "successor-complete"), []byte("go"), 0o600); err != nil {
		t.Fatalf("release successor completion: %v", err)
	}
	restFrames, resultB := streamB.collect(t)
	framesB = append(framesB, restFrames...)
	if err := <-doneB; err != nil {
		t.Fatalf("RunTurn(host-successor) returned %v", err)
	}
	if resultB.GetError() != nil {
		t.Fatalf("successor turn error = %v, want none", resultB.GetError())
	}
	if resultB.GetFinalContent() != "successor-text" {
		t.Fatalf("successor final content = %q, want successor-text", resultB.GetFinalContent())
	}
	var warnings []string
	for _, frame := range framesB {
		kind, text := issue121EventText(frame)
		if strings.Contains(text, "stale-") {
			t.Fatalf("successor stream emitted stale predecessor artifact %q (kind %v)", text, kind)
		}
		if kind == harnessv1.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING {
			warnings = append(warnings, text)
		}
	}
	if len(warnings) != 1 || warnings[0] != "current-warning" {
		t.Fatalf("successor warnings = %v, want [current-warning]", warnings)
	}
}

// blockingFirstEventStream blocks the first SessionEvent Send until release
// is closed while keeping Context live, reproducing a host stream whose Send
// wedges an active RunTurn past the CloseSession deadline.
type blockingFirstEventStream struct {
	*fakeStream
	blocked chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingFirstEventStream(ctx context.Context) *blockingFirstEventStream {
	return &blockingFirstEventStream{
		fakeStream: newFakeStream(ctx),
		blocked:    make(chan struct{}),
		release:    make(chan struct{}),
	}
}

func (b *blockingFirstEventStream) Send(frame *harnessv1.PluginTurnFrame) error {
	if frame.GetEvent() != nil {
		b.once.Do(func() {
			close(b.blocked)
			<-b.release
		})
	}
	return b.fakeStream.Send(frame)
}

func testIssue121CloseBlockedStreamSend(t *testing.T) {
	t.Setenv(fakeTurnEnv, "ok")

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
	sessDir := sess.dir

	stream := newBlockingFirstEventStream(context.Background())
	stream.in <- issue82StartFrame(sessionID, "host-turn-blocked", "block first event")
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()

	select {
	case <-stream.blocked:
	case <-time.After(10 * time.Second):
		t.Fatal("RunTurn never blocked on first event Send")
	}

	var releaseOnce sync.Once
	releaseSend := func() { releaseOnce.Do(func() { close(stream.release) }) }
	defer releaseSend()

	closeCtx, cancelClose := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelClose()
	closed := make(chan struct{})
	started := time.Now()
	go func() {
		_, _ = srv.CloseSession(closeCtx, &harnessv1.CloseSessionRequest{SessionId: sessionID})
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(500 * time.Millisecond):
		releaseSend()
		t.Fatal("CloseSession exceeded its deadline while Send was blocked")
	}
	if elapsed := time.Since(started); elapsed >= 500*time.Millisecond {
		releaseSend()
		t.Fatalf("CloseSession took %v while Send was blocked, want <500ms", elapsed)
	}

	if srv.session(sessionID) != nil {
		t.Fatal("closed session is still addressable")
	}
	if oldClient.Alive() {
		t.Fatal("CloseSession left the child alive while Send was blocked")
	}
	if sess.currentClient() != nil {
		t.Fatal("closed session retained a client")
	}
	if sess.broker != nil {
		t.Fatal("closed session retained its bridge broker")
	}
	if _, err := os.Stat(sessDir); !os.IsNotExist(err) {
		t.Fatalf("closed session scratch dir still exists: %v", err)
	}
	select {
	case err := <-done:
		t.Fatalf("RunTurn unwound before Send was released: %v", err)
	default:
	}

	releaseSend()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunTurn returned %v after release", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunTurn did not unwind within 3s after Send release")
	}
	close(stream.sent)
	for frame := range stream.sent {
		if frame.GetTurnResult() != nil {
			t.Fatal("forced-closed turn emitted a late TurnResult")
		}
	}
}
