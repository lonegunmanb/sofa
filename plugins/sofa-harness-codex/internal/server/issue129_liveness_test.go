package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

func TestIssue129AbortTurnTimeoutKillsWedgedAppServerAndReturnsUnavailable(t *testing.T) {
	t.Setenv(fakeTurnEnv, "interrupted-tool")
	t.Setenv(fakeHangInterruptEnv, "1")
	eventLog := filepath.Join(t.TempDir(), "events.log")
	t.Setenv(fakeEventLogEnv, eventLog)

	srv := newTestServer(t)
	WithLivenessTimeout(150 * time.Millisecond)(srv)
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

	turnCtx, cancelTurn := context.WithCancel(context.Background())
	defer cancelTurn()
	stream := newFakeStream(turnCtx)
	stream.in <- issue82StartFrame(sessionID, "host-turn-hung-interrupt", "run a long tool")
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()
	stream.waitFrame(t, func(frame *harnessv1.PluginTurnFrame) bool {
		ev := frame.GetEvent()
		return ev != nil && ev.GetKind() == harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START
	})

	start := time.Now()
	_, err := srv.AbortTurn(context.Background(), &harnessv1.AbortTurnRequest{
		SessionId: sessionID,
		TurnId:    "host-turn-hung-interrupt",
	})
	elapsed := time.Since(start)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("AbortTurn error = %v (code=%v), want codes.Unavailable", err, status.Code(err))
	}
	if elapsed > 3*time.Second {
		t.Fatalf("AbortTurn took %s, expected bounded liveness timeout", elapsed)
	}
	if oldClient.Alive() {
		t.Fatal("wedged codex app-server subprocess must be killed after turn/interrupt timeout")
	}
	if !sess.wedged.Load() {
		t.Fatal("session must be marked wedged after turn/interrupt timeout")
	}

	cancelTurn()
	_, _ = stream.collect(t)
	if runErr := <-done; runErr != nil {
		t.Fatalf("RunTurn returned unexpected error: %v", runErr)
	}
}

func TestIssue129ResumeSessionTimeoutKillsWedgedAppServerAndReturnsUnavailable(t *testing.T) {
	t.Setenv(fakeTurnEnv, "ok")
	t.Setenv(fakeHangResumeEnv, "1")
	eventLog := filepath.Join(t.TempDir(), "events.log")
	t.Setenv(fakeEventLogEnv, eventLog)

	srv := newTestServer(t)
	WithLivenessTimeout(150 * time.Millisecond)(srv)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	sessionID := opened.GetSessionId()
	sess := srv.session(sessionID)
	if sess == nil {
		t.Fatalf("session %q disappeared", sessionID)
	}
	// Mark wedged so ResumeSession restarts the app-server and issues thread/resume.
	sess.wedged.Store(true)

	start := time.Now()
	_, err := srv.ResumeSession(context.Background(), &harnessv1.ResumeSessionRequest{SessionId: sessionID})
	elapsed := time.Since(start)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("ResumeSession error = %v (code=%v), want codes.Unavailable", err, status.Code(err))
	}
	if elapsed > 3*time.Second {
		t.Fatalf("ResumeSession took %s, expected bounded liveness timeout", elapsed)
	}
	if got := sess.currentClient(); got != nil && got.Alive() {
		t.Fatal("hung replacement codex app-server subprocess must be killed and not left published")
	}
	issue121WaitEventPrefix(t, eventLog, "thread/resume-hung:")
}

func TestIssue129TurnStartTimeoutKillsWedgedAppServerAndReturnsUnavailable(t *testing.T) {
	t.Setenv(fakeTurnEnv, "ok")
	t.Setenv(fakeStartHoldPromptEnv, "hold-start")
	eventLog := filepath.Join(t.TempDir(), "events.log")
	t.Setenv(fakeEventLogEnv, eventLog)

	srv := newTestServer(t)
	WithLivenessTimeout(150 * time.Millisecond)(srv)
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
	stream.in <- issue82StartFrame(sessionID, "host-turn-hung-start", "hold-start forever")
	start := time.Now()
	err := srv.RunTurn(stream)
	elapsed := time.Since(start)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("RunTurn error = %v (code=%v), want codes.Unavailable", err, status.Code(err))
	}
	if elapsed > 3*time.Second {
		t.Fatalf("RunTurn took %s, expected bounded liveness timeout", elapsed)
	}
	if oldClient.Alive() {
		t.Fatal("wedged codex app-server subprocess must be killed after turn/start timeout")
	}
	if !sess.wedged.Load() {
		t.Fatal("session must be marked wedged after turn/start timeout")
	}
}
