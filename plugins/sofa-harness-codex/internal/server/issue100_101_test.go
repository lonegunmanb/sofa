package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa-harness-codex/internal/appserver"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

func TestIssue100ClassifyOutputTruncation(t *testing.T) {
	positive := []string{
		"max_output_tokens limit reached",
		"response truncated: max_output_tokens exceeded",
		"output token limit reached",
		"output tokens limit exceeded",
		"stop_reason: max_tokens",
		"finish_reason: length",
		"reason: max_tokens",
		`{"finish_reason":"length"}`,
		`{"stop_reason": "max_tokens"}`,
		"finish_reason_max_tokens",
		"stop_reason_max_tokens",
		"MAX_OUTPUT_TOKENS TRUNCATED",
	}
	for _, message := range positive {
		detail := classifyMessage(message, 0)
		if detail == nil {
			t.Fatalf("classifyMessage(%q) returned nil", message)
		}
		if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL {
			t.Fatalf("classifyMessage(%q) category = %v, want INTERNAL", message, detail.GetCategory())
		}
		if detail.GetHttpStatusCode() != 0 {
			t.Fatalf("classifyMessage(%q) status = %d, want 0", message, detail.GetHttpStatusCode())
		}
		if !strings.Contains(detail.GetMessage(), message) {
			t.Fatalf("classifyMessage(%q) message = %q, want original preserved", message, detail.GetMessage())
		}
	}

	configErrors := []string{
		"unsupported parameter max_output_tokens",
		"invalid value for max_output_tokens",
		"max_output_tokens must be between 1 and 4096",
		"unknown parameter max_output_tokens",
		"unrecognized field max_output_tokens",
	}
	for _, message := range configErrors {
		if isOutputTruncatedMessage(strings.ToLower(message)) {
			t.Fatalf("isOutputTruncatedMessage(%q) = true, want false", message)
		}
	}
	wantConfig := []struct {
		message string
		cat     harnessv1.ErrorCategory
		status  int32
	}{
		{message: "unsupported parameter max_output_tokens", cat: harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY, status: 400},
		{message: "400 invalid value for max_output_tokens", cat: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status: 400},
		{message: "max_output_tokens must be between 1 and 4096", cat: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status: 400},
		{message: "unknown parameter max_output_tokens", cat: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status: 400},
		{message: "unrecognized field max_output_tokens", cat: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status: 400},
	}
	for _, tc := range wantConfig {
		detail := classifyMessage(tc.message, 0)
		if detail.GetCategory() != tc.cat || detail.GetHttpStatusCode() != tc.status {
			t.Fatalf("classifyMessage(%q) = %v/%d, want %v/%d",
				tc.message, detail.GetCategory(), detail.GetHttpStatusCode(), tc.cat, tc.status)
		}
	}

	context := classifyMessage("context window exceeded", 0)
	if context.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT || context.GetHttpStatusCode() != 400 {
		t.Fatalf("context limit = %v/%d, want CONTEXT_LIMIT/400", context.GetCategory(), context.GetHttpStatusCode())
	}
}

func TestIssue101ClassifyTransientMidStreamDisconnects(t *testing.T) {
	transient := []string{
		"stream disconnected before completion: Upstream request failed",
		"Upstream request failed",
		"connection closed",
		"broken pipe",
		"bad gateway",
		"service unavailable",
	}
	for _, message := range transient {
		detail := classifyMessage(message, 0)
		if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT || detail.GetHttpStatusCode() != 503 {
			t.Fatalf("classifyMessage(%q) = %v/%d, want TRANSIENT/503",
				message, detail.GetCategory(), detail.GetHttpStatusCode())
		}
	}

	permanent := []struct {
		message string
		cat     harnessv1.ErrorCategory
		status  int32
	}{
		{message: "400 invalid value: stream disconnected", cat: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status: 400},
		{message: "401 Unauthorized: stream disconnected", cat: harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION, status: 401},
		{message: "403 Forbidden: Upstream request failed", cat: harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION, status: 403},
		{message: "unsupported parameter: stream disconnected", cat: harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY, status: 400},
		{message: "max_output_tokens truncated: stream disconnected", cat: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status: 0},
	}
	for _, tc := range permanent {
		detail := classifyMessage(tc.message, 0)
		if detail.GetCategory() != tc.cat || detail.GetHttpStatusCode() != tc.status {
			t.Fatalf("classifyMessage(%q) = %v/%d, want %v/%d",
				tc.message, detail.GetCategory(), detail.GetHttpStatusCode(), tc.cat, tc.status)
		}
	}
}

func TestErrorDetailPreservesExplicitZeroStatus(t *testing.T) {
	explicit := errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 0, "truncated")
	if explicit.GetHttpStatusCode() != 0 {
		t.Fatalf("errorDetail explicit status = %d, want 0", explicit.GetHttpStatusCode())
	}
	defaulted := errorDetailWithDefaultStatus(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 0, "x")
	if defaulted.GetHttpStatusCode() != 500 {
		t.Fatalf("errorDetailWithDefaultStatus status = %d, want 500", defaulted.GetHttpStatusCode())
	}
}

func TestFinishTurnInspectsAdditionalDetailAndCodexErrorInfo(t *testing.T) {
	tests := []struct {
		name         string
		turnError    *appserver.TurnError
		wantCategory harnessv1.ErrorCategory
		wantStatus   int32
		wantContains string
	}{
		{
			name:         "empty message uses additional detail",
			turnError:    &appserver.TurnError{AdditionalDetail: "max_output_tokens limit reached"},
			wantCategory: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus:   0,
			wantContains: "max_output_tokens limit reached",
		},
		{
			name:         "empty message uses bare max_output_tokens detail",
			turnError:    &appserver.TurnError{AdditionalDetail: "max_output_tokens"},
			wantCategory: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus:   0,
			wantContains: "max_output_tokens",
		},
		{
			name:         "message lacking truncation uses additional detail",
			turnError:    &appserver.TurnError{Message: "turn failed", AdditionalDetail: "finish_reason: length"},
			wantCategory: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus:   0,
			wantContains: "finish_reason: length",
		},
		{
			name:         "empty message uses camelCase codexErrorInfo",
			turnError:    &appserver.TurnError{CodexErrorInfo: json.RawMessage(`{"type":"maxOutputTokens","reason":"length"}`)},
			wantCategory: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus:   0,
			wantContains: "max_output_tokens",
		},
		{
			name:         "empty message uses bare max_output_tokens codexErrorInfo",
			turnError:    &appserver.TurnError{CodexErrorInfo: json.RawMessage(`"max_output_tokens"`)},
			wantCategory: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus:   0,
			wantContains: "max_output_tokens",
		},
		{
			name:         "non-truncation message keeps permanent auth classification",
			turnError:    &appserver.TurnError{Message: "401 Unauthorized: invalid api key"},
			wantCategory: harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION,
			wantStatus:   401,
			wantContains: "401 Unauthorized",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sess := &session{}
			result := sess.finishTurn("turn-1", appserver.TurnCompleted{
				Turn: appserver.Turn{ID: "turn-1", Status: "failed", Error: tc.turnError},
			})
			detail := result.GetError()
			if detail == nil {
				t.Fatal("expected turn error")
			}
			if detail.GetCategory() != tc.wantCategory || detail.GetHttpStatusCode() != tc.wantStatus {
				t.Fatalf("finishTurn error = %v/%d, want %v/%d",
					detail.GetCategory(), detail.GetHttpStatusCode(), tc.wantCategory, tc.wantStatus)
			}
			if !strings.Contains(detail.GetMessage(), tc.wantContains) {
				t.Fatalf("finishTurn message = %q, want containing %q", detail.GetMessage(), tc.wantContains)
			}
		})
	}
}

func TestRunTurnOutputTruncationThenSameSessionSuccess(t *testing.T) {
	t.Setenv(fakeTurnEnv, "max-output-tokens-once")
	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}

	runTurn := func(turnID string) *harnessv1.TurnResult {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		stream := newFakeStream(ctx)
		stream.in <- &harnessv1.HostTurnFrame{Payload: &harnessv1.HostTurnFrame_StartTurn{
			StartTurn: &harnessv1.StartTurnRequest{
				SessionId: opened.GetSessionId(),
				TurnId:    turnID,
				Prompt:    "hello",
			},
		}}
		done := make(chan error, 1)
		go func() { done <- srv.RunTurn(stream) }()
		_, result := stream.collect(t)
		if err := <-done; err != nil {
			t.Fatalf("RunTurn(%s) returned %v", turnID, err)
		}
		return result
	}

	first := runTurn("turn-1")
	firstErr := first.GetError()
	if firstErr == nil {
		t.Fatal("first turn must report an output-truncation error")
	}
	if firstErr.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL || firstErr.GetHttpStatusCode() != 0 {
		t.Fatalf("first turn error = %v/%d, want INTERNAL/0", firstErr.GetCategory(), firstErr.GetHttpStatusCode())
	}
	if !strings.Contains(firstErr.GetMessage(), "max_output_tokens") {
		t.Fatalf("first turn message = %q, want max_output_tokens detail", firstErr.GetMessage())
	}

	second := runTurn("turn-2")
	if second.GetError() != nil {
		t.Fatalf("second turn on same session failed: %v", second.GetError())
	}
	if second.GetFinalContent() != "Hello world" {
		t.Fatalf("second turn final content = %q, want Hello world", second.GetFinalContent())
	}
}
