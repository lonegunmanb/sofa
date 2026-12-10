package server

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

// TestGetCapabilitiesAdvertisesNativeSessionFork pins the slice-168 capability
// bit: the sidecar host only attempts `sofa_node_fork` when the harness reports
// that it can fork a live session natively.
func TestGetCapabilitiesAdvertisesNativeSessionFork(t *testing.T) {
	srv := newTestServer(t)
	caps, err := srv.GetCapabilities(context.Background(), &harnessv1.GetCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("GetCapabilities: %v", err)
	}
	if !caps.GetSupportsSessionFork() {
		t.Fatal("codex must advertise supports_session_fork")
	}
}

// TestOpenSessionRejectsResumeAndForkTogether pins the mutually exclusive
// contract: a request may resume or fork, never both.
func TestOpenSessionRejectsResumeAndForkTogether(t *testing.T) {
	srv := newTestServer(t)
	req := testProviderRequest(t)
	req.ResumeSessionId = "thread-old"
	req.ForkFromSessionId = "thread-old"
	resp := openTestSession(t, srv, req)
	detail := resp.GetError()
	if detail == nil {
		t.Fatal("expected resume+fork to be rejected")
	}
	if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL || detail.GetHttpStatusCode() != 400 {
		t.Fatalf("resume+fork must be 400 INTERNAL, got %+v", detail)
	}
}

// TestOpenSessionForkUnknownThread proves an unresolvable fork source surfaces
// as SESSION_NOT_FOUND so the host can fall back to a full replay.
func TestOpenSessionForkUnknownThread(t *testing.T) {
	srv := newTestServer(t)
	req := testProviderRequest(t)
	req.ForkFromSessionId = "thread-missing"
	resp := openTestSession(t, srv, req)
	detail := resp.GetError()
	if detail == nil || detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND {
		t.Fatalf("expected SESSION_NOT_FOUND, got %+v", detail)
	}
	if detail.GetHttpStatusCode() != 404 {
		t.Fatalf("http status = %d, want 404", detail.GetHttpStatusCode())
	}
}

// TestOpenSessionForkCreatesIndependentSessionState proves a fork:
//   - returns a brand new session id (never the source thread id),
//   - lives in its own sessions/<token> directory,
//   - leaves the source CODEX_HOME/config.toml byte-identical,
//   - and never deletes the source directory when the fork is closed.
func TestOpenSessionForkCreatesIndependentSessionState(t *testing.T) {
	srv := newTestServer(t)
	source := testProviderRequest(t)
	opened := openTestSession(t, srv, source)
	if opened.GetError() != nil {
		t.Fatalf("create source session: %v", opened.GetError())
	}
	t.Cleanup(func() {
		_, _ = srv.CloseSession(context.Background(), &harnessv1.CloseSessionRequest{SessionId: opened.GetSessionId()})
	})

	sessionsDir := filepath.Join(sessionStoreRoot(source.GetSessionStoreDirectory()), "sessions")
	sourceDir, ok := findThreadDir(sessionsDir, opened.GetSessionId())
	if !ok {
		t.Fatalf("source session dir for %q not found", opened.GetSessionId())
	}
	sourceConfig := filepath.Join(sourceDir, "codex-home", "config.toml")
	before, err := os.ReadFile(sourceConfig)
	if err != nil {
		t.Fatalf("read source config: %v", err)
	}

	forkReq := testProviderRequest(t)
	forkReq.SessionStoreDirectory = source.GetSessionStoreDirectory()
	forkReq.ForkFromSessionId = opened.GetSessionId()
	forkReq.SystemPrompt = "read-only QC; never edit files"
	forked := openTestSession(t, srv, forkReq)
	if forked.GetError() != nil {
		t.Fatalf("fork session: %v", forked.GetError())
	}
	if forked.GetSessionId() == "" || forked.GetSessionId() == opened.GetSessionId() {
		t.Fatalf("forked session id = %q, want a new id distinct from %q",
			forked.GetSessionId(), opened.GetSessionId())
	}
	if forked.GetResumed() {
		t.Fatal("a fork is a new session, not a resume")
	}

	after, err := os.ReadFile(sourceConfig)
	if err != nil {
		t.Fatalf("re-read source config: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("fork rewrote the source CODEX_HOME config.toml:\n%s", after)
	}

	forkDir, ok := findThreadDir(sessionsDir, forked.GetSessionId())
	if !ok {
		t.Fatalf("fork session dir for %q not found", forked.GetSessionId())
	}
	if forkDir == sourceDir {
		t.Fatalf("fork reused the source session dir %q", sourceDir)
	}

	if _, err := srv.CloseSession(context.Background(), &harnessv1.CloseSessionRequest{SessionId: forked.GetSessionId()}); err != nil {
		t.Fatalf("close fork: %v", err)
	}
	if _, err := os.Stat(sourceDir); err != nil {
		t.Fatalf("closing a fork removed the source session dir: %v", err)
	}
	if _, err := os.Stat(forkDir); !os.IsNotExist(err) {
		t.Fatalf("closing a fork left its own session dir behind: %v", err)
	}
}

// TestOpenSessionForkPrefixesSystemInstructionsOnFirstTurn covers codex builds
// whose thread/fork drops developerInstructions: the read-only system prompt is
// injected into the first turn only.
func TestOpenSessionForkPrefixesSystemInstructionsOnFirstTurn(t *testing.T) {
	t.Setenv(fakeTurnEnv, "ok")
	dump := filepath.Join(t.TempDir(), "turn-input.jsonl")
	t.Setenv(fakeTurnInputEnv, dump)

	srv := newTestServer(t)
	source := testProviderRequest(t)
	opened := openTestSession(t, srv, source)
	if opened.GetError() != nil {
		t.Fatalf("create source session: %v", opened.GetError())
	}
	t.Cleanup(func() {
		_, _ = srv.CloseSession(context.Background(), &harnessv1.CloseSessionRequest{SessionId: opened.GetSessionId()})
	})

	forkReq := testProviderRequest(t)
	forkReq.SessionStoreDirectory = source.GetSessionStoreDirectory()
	forkReq.ForkFromSessionId = opened.GetSessionId()
	forkReq.SystemPrompt = "read-only QC: never edit files"
	forked := openTestSession(t, srv, forkReq)
	if forked.GetError() != nil {
		t.Fatalf("fork session: %v", forked.GetError())
	}
	t.Cleanup(func() {
		_, _ = srv.CloseSession(context.Background(), &harnessv1.CloseSessionRequest{SessionId: forked.GetSessionId()})
	})

	runTurn := func(turnID, prompt string) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		stream := newFakeStream(ctx)
		stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_StartTurn{
			StartTurn: &harnessv1.StartTurnRequest{
				SessionId: forked.GetSessionId(),
				TurnId:    turnID,
				Prompt:    prompt,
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
	}
	runTurn("turn-1", "summarize the diff")
	runTurn("turn-2", "and again")

	payload, err := os.ReadFile(dump)
	if err != nil {
		t.Fatalf("read turn input dump: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(payload)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected two turn/start payloads, got %d:\n%s", len(lines), payload)
	}
	turnText := func(line string) string {
		var payload struct {
			Input []struct {
				Text string `json:"text"`
			} `json:"input"`
		}
		if err := json.Unmarshal([]byte(line), &payload); err != nil {
			t.Fatalf("decode turn/start payload: %v", err)
		}
		if len(payload.Input) == 0 {
			t.Fatalf("turn/start carried no input:%s", line)
		}
		return payload.Input[0].Text
	}
	first, second := turnText(lines[0]), turnText(lines[1])
	if !strings.Contains(first, "<system_instructions>") || !strings.Contains(first, "read-only QC") {
		t.Fatalf("first turn lost the injected system instructions:\n%s", first)
	}
	if !strings.Contains(first, "summarize the diff") {
		t.Fatalf("first turn lost the user prompt:\n%s", first)
	}
	if strings.Contains(second, "<system_instructions>") {
		t.Fatalf("system instructions leaked into the second turn:\n%s", second)
	}
	if !strings.HasPrefix(second, "and again") {
		t.Fatalf("second turn was not the raw prompt:\n%s", second)
	}
}

// TestOpenSessionForkMapsAppServerFailureToSessionNotFound proves a codex-side
// fork rejection becomes SESSION_NOT_FOUND rather than a generic 500.
func TestOpenSessionForkMapsAppServerFailureToSessionNotFound(t *testing.T) {
	t.Setenv(fakeForkEnv, "thread not found: cannot fork")

	srv := newTestServer(t)
	source := testProviderRequest(t)
	opened := openTestSession(t, srv, source)
	if opened.GetError() != nil {
		t.Fatalf("create source session: %v", opened.GetError())
	}
	t.Cleanup(func() {
		_, _ = srv.CloseSession(context.Background(), &harnessv1.CloseSessionRequest{SessionId: opened.GetSessionId()})
	})

	forkReq := testProviderRequest(t)
	forkReq.SessionStoreDirectory = source.GetSessionStoreDirectory()
	forkReq.ForkFromSessionId = opened.GetSessionId()
	forked := openTestSession(t, srv, forkReq)
	detail := forked.GetError()
	if detail == nil || detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND {
		t.Fatalf("expected SESSION_NOT_FOUND for a rejected fork, got %+v", detail)
	}
	if detail.GetHttpStatusCode() != 404 {
		t.Fatalf("http status = %d, want 404", detail.GetHttpStatusCode())
	}
}
