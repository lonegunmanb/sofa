package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
)

func runRetryWarningTurn(t *testing.T, mode, errMessage string, waitForWarning bool) ([]*harnessv2.PluginTurnFrame, *harnessv2.TurnResult) {
	t.Helper()
	return runRetryWarningTurnWithRequest(t, testProviderRequest(t), mode, errMessage, waitForWarning)
}

func runRetryWarningTurnWithRequest(t *testing.T, req *harnessv2.OpenSessionRequest, mode, errMessage string, waitForWarning bool) ([]*harnessv2.PluginTurnFrame, *harnessv2.TurnResult) {
	t.Helper()
	t.Setenv(fakeTurnEnv, mode)
	if errMessage != "" {
		t.Setenv(fakeRetryErrorMessageEnv, errMessage)
	}
	var gate string
	if waitForWarning {
		gate = filepath.Join(t.TempDir(), "release-retry-warning")
		t.Setenv(fakeRetryWarningGateEnv, gate)
	}
	srv := newTestServer(t)
	opened := openTestSession(t, srv, req)
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream := newFakeStream(ctx)
	stream.in <- issue82StartFrame(opened.GetSessionId(), "host-turn-issue140", "hello")
	done := make(chan error, 1)
	go func() { done <- srv.RunTurn(stream) }()

	var frames []*harnessv2.PluginTurnFrame
	if waitForWarning {
		warning := stream.waitFrame(t, func(frame *harnessv2.PluginTurnFrame) bool {
			event := frame.GetEvent()
			return event != nil && event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING
		})
		frames = append(frames, warning)
		if err := os.WriteFile(gate, []byte("release"), 0o600); err != nil {
			t.Fatalf("release fake codex turn: %v", err)
		}
	}
	rest, result := stream.collect(t)
	frames = append(frames, rest...)
	if err := <-done; err != nil {
		t.Fatalf("RunTurn returned %v", err)
	}
	return frames, result
}

func collectSessionWarnings(frames []*harnessv2.PluginTurnFrame) []string {
	var warnings []string
	for _, frame := range frames {
		event := frame.GetEvent()
		if event != nil && event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING {
			warnings = append(warnings, event.GetText())
		}
	}
	return warnings
}

func TestIssue140CodexForwardsRetryingErrorNotification(t *testing.T) {
	t.Run("plain retry error", func(t *testing.T) {
		frames, result := runRetryWarningTurn(t, "retry-warning", "Connection failed: error sending request", true)
		if result.GetError() != nil {
			t.Fatalf("turn error: %v", result.GetError())
		}
		warnings := collectSessionWarnings(frames)
		if len(warnings) != 1 {
			t.Fatalf("warnings = %v, want exactly one retry warning", warnings)
		}
		if warnings[0] != "retrying after error: Connection failed: error sending request" {
			t.Fatalf("warning text = %q", warnings[0])
		}
	})

	t.Run("scrubs credential shaped secret", func(t *testing.T) {
		frames, result := runRetryWarningTurn(t, "retry-warning",
			"Connection failed: error sending request with sk-1234567890abcdef1234567890", true)
		if result.GetError() != nil {
			t.Fatalf("turn error: %v", result.GetError())
		}
		warnings := collectSessionWarnings(frames)
		if len(warnings) != 1 {
			t.Fatalf("warnings = %v, want exactly one retry warning", warnings)
		}
		if warnings[0] != "retrying after error: Connection failed: error sending request with [REDACTED]" {
			t.Fatalf("warning text = %q", warnings[0])
		}
	})

	t.Run("non-retry error notice keeps existing behavior", func(t *testing.T) {
		frames, result := runRetryWarningTurn(t, "error-notice", "Connection failed: error sending request", true)
		if result.GetError() != nil {
			t.Fatalf("turn error: %v", result.GetError())
		}
		warnings := collectSessionWarnings(frames)
		if len(warnings) != 1 {
			t.Fatalf("warnings = %v, want exactly one warning", warnings)
		}
		if warnings[0] != "Connection failed: error sending request" {
			t.Fatalf("warning text = %q", warnings[0])
		}
	})
}

func TestIssue140CodexRedactsRegisteredSecretBeforeTruncatingWarning(t *testing.T) {
	const literal = "custom-provider-credential-9f3c2b7e8a414d6e"
	const boundaryPrefix = 1990
	longMessage := strings.Repeat("x", boundaryPrefix) + literal + " trailing"
	newRequest := func(t *testing.T) *harnessv2.OpenSessionRequest {
		t.Helper()
		req := testProviderRequest(t)
		req.Provider.Auth = &harnessv2.ProviderConfig_ApiKey{ApiKey: literal}
		return req
	}

	t.Run("retry warning redacts full message before truncation", func(t *testing.T) {
		frames, result := runRetryWarningTurnWithRequest(t, newRequest(t), "retry-warning", longMessage, true)
		if result.GetError() != nil {
			t.Fatalf("turn error: %v", result.GetError())
		}
		warnings := collectSessionWarnings(frames)
		if len(warnings) != 1 {
			t.Fatalf("warnings = %v, want exactly one retry warning", warnings)
		}
		warning := warnings[0]
		if !strings.HasPrefix(warning, "retrying after error: "+strings.Repeat("x", boundaryPrefix)) {
			t.Fatalf("warning prefix = %q", warning)
		}
		if !strings.Contains(warning, "[REDACTED]") {
			t.Fatalf("warning must redact registered literal crossing truncation boundary: %q", warning)
		}
		if strings.Contains(warning, literal) || strings.Contains(warning, "custom-provider") {
			t.Fatalf("warning leaked truncated secret prefix: %q", warning)
		}
		if !strings.HasSuffix(warning, "... (truncated)") {
			t.Fatalf("warning must still be truncated after redaction: %q", warning)
		}
	})

	t.Run("non-retry error notice redacts full message before truncation", func(t *testing.T) {
		frames, result := runRetryWarningTurnWithRequest(t, newRequest(t), "error-notice", longMessage, true)
		if result.GetError() != nil {
			t.Fatalf("turn error: %v", result.GetError())
		}
		warnings := collectSessionWarnings(frames)
		if len(warnings) != 1 {
			t.Fatalf("warnings = %v, want exactly one warning", warnings)
		}
		warning := warnings[0]
		if !strings.Contains(warning, "[REDACTED]") {
			t.Fatalf("warning must redact registered literal crossing truncation boundary: %q", warning)
		}
		if strings.Contains(warning, literal) || strings.Contains(warning, "custom-provider") {
			t.Fatalf("warning leaked truncated secret prefix: %q", warning)
		}
		if !strings.HasSuffix(warning, "... (truncated)") {
			t.Fatalf("warning must still be truncated after redaction: %q", warning)
		}
	})
}

func TestIssue140CodexIgnoresRetryingErrorForStaleTurn(t *testing.T) {
	frames, result := runRetryWarningTurn(t, "retry-warning-stale", "Connection failed: error sending request", false)
	if result.GetError() != nil {
		t.Fatalf("turn error: %v", result.GetError())
	}
	if warnings := collectSessionWarnings(frames); len(warnings) != 0 {
		t.Fatalf("warnings = %v, want none for stale turn error", warnings)
	}
}

func TestIssue140CodexIgnoresRetryingErrorWithNilError(t *testing.T) {
	frames, result := runRetryWarningTurn(t, "retry-warning-nil-error", "", false)
	if result.GetError() != nil {
		t.Fatalf("turn error: %v", result.GetError())
	}
	if warnings := collectSessionWarnings(frames); len(warnings) != 0 {
		t.Fatalf("warnings = %v, want none when error payload is nil", warnings)
	}
}
