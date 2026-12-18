package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa-harness-codex/internal/appserver"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

func TestIssue100ClassifyOutputTruncation(t *testing.T) {
	positive := []string{
		"max_output_tokens exceeded",
		"max_output_tokens limit reached",
		"response truncated due to max_output_tokens",
		"max output tokens limit reached",
		"Output token limit reached",
		"output tokens limit exceeded",
		"reason: max_tokens",
		"stop_reason: max_tokens",
		"finish_reason: length",
		`{"finish_reason": "max_tokens"}`,
		`{"stop_reason":"length"}`,
		"finish_reason_max_tokens",
		"stop_reason_max_tokens",
	}
	for _, message := range positive {
		t.Run("positive/"+message, func(t *testing.T) {
			for _, code := range []int64{0, 500, 401} {
				detail := classifyMessage(message, code)
				if detail == nil {
					t.Fatalf("classifyMessage(%q, %d) returned nil", message, code)
				}
				if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL {
					t.Fatalf("code=%d category = %v, want INTERNAL", code, detail.GetCategory())
				}
				if detail.GetHttpStatusCode() != 0 {
					t.Fatalf("code=%d status = %d, want 0", code, detail.GetHttpStatusCode())
				}
				if !strings.Contains(detail.GetMessage(), message) {
					t.Fatalf("code=%d message = %q, want original %q", code, detail.GetMessage(), message)
				}
			}
		})
	}

	negative := []struct {
		name     string
		message  string
		category harnessv1.ErrorCategory
		status   int32
	}{
		{name: "unsupported parameter", message: "unsupported parameter: max_output_tokens", category: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status: 400},
		{name: "invalid value", message: "invalid value for max_output_tokens: must be <= 4096", category: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status: 400},
		{name: "must be", message: "max_output_tokens must be a positive integer", category: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status: 400},
		{name: "unknown parameter", message: "unknown parameter: max_output_tokens", category: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status: 400},
		{name: "unrecognized field", message: "unrecognized field: max_output_tokens", category: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status: 400},
	}
	for _, tc := range negative {
		t.Run("negative/"+tc.name, func(t *testing.T) {
			detail := classifyMessage(tc.message, 400)
			if detail.GetCategory() != tc.category || detail.GetHttpStatusCode() != tc.status {
				t.Fatalf("classification = %v/%d, want %v/%d",
					detail.GetCategory(), detail.GetHttpStatusCode(), tc.category, tc.status)
			}
			// Config validation must never use the output-truncation INTERNAL/0 result.
			if detail.GetHttpStatusCode() == 0 {
				t.Fatalf("config validation error %q was misclassified as output truncation", tc.message)
			}
		})
	}

	if detail := classifyMessage("invalid model: gpt-unknown", 0); detail.GetHttpStatusCode() != 500 {
		t.Fatalf("generic INTERNAL fallback status = %d, want 500", detail.GetHttpStatusCode())
	}
	if detail := errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 0, "explicit zero"); detail.GetHttpStatusCode() != 0 {
		t.Fatalf("errorDetail status = %d, want explicit 0 preserved", detail.GetHttpStatusCode())
	}
}

func TestIssue101ClassifyTransientMidStreamDisconnect(t *testing.T) {
	positive := []string{
		"stream disconnected before completion: Upstream request failed",
		"stream disconnected while reading response",
		"upstream request failed",
		"connection closed by peer",
		"write: broken pipe",
		"502 Bad Gateway",
		"503 Service Unavailable",
	}
	for _, message := range positive {
		t.Run("transient/"+message, func(t *testing.T) {
			detail := classifyMessage(message, 0)
			if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT {
				t.Fatalf("category = %v, want TRANSIENT", detail.GetCategory())
			}
			if detail.GetHttpStatusCode() != 503 {
				t.Fatalf("status = %d, want 503", detail.GetHttpStatusCode())
			}
			if !strings.Contains(detail.GetMessage(), message) {
				t.Fatalf("message = %q, want original %q", detail.GetMessage(), message)
			}
		})
	}

	negative := []struct {
		name     string
		message  string
		category harnessv1.ErrorCategory
		status   int32
	}{
		{name: "auth wins", message: "stream disconnected before completion: 401 Unauthorized", category: harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION, status: 401},
		{name: "authz wins", message: "stream disconnected before completion: 403 Forbidden", category: harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION, status: 403},
		{name: "context limit wins", message: "stream disconnected: context window exceeded", category: harnessv1.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT, status: 400},
		{name: "truncation wins", message: "stream disconnected: max_output_tokens limit reached", category: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status: 0},
		{name: "bad request config", message: "stream disconnected: 400 Bad Request: invalid value for max_output_tokens", category: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status: 500},
		{name: "unsupported config", message: "stream disconnected: unsupported parameter max_output_tokens", category: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status: 500},
		{name: "unknown parameter config", message: "stream disconnected: unknown parameter: max_output_tokens", category: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status: 500},
	}
	for _, tc := range negative {
		t.Run("negative/"+tc.name, func(t *testing.T) {
			detail := classifyMessage(tc.message, 0)
			if detail.GetCategory() == harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT {
				t.Fatalf("classification = %v/%d, must not be TRANSIENT", detail.GetCategory(), detail.GetHttpStatusCode())
			}
			if detail.GetCategory() != tc.category || detail.GetHttpStatusCode() != tc.status {
				t.Fatalf("classification = %v/%d, want %v/%d",
					detail.GetCategory(), detail.GetHttpStatusCode(), tc.category, tc.status)
			}
		})
	}
}

func TestIssue100FinishTurnInspectsStructuredErrorDetail(t *testing.T) {
	tests := []struct {
		name       string
		completed  appserver.TurnCompleted
		wantCat    harnessv1.ErrorCategory
		wantStatus int32
		wantSubstr []string
	}{
		{
			name: "additional detail with empty message",
			completed: appserver.TurnCompleted{Turn: appserver.Turn{
				ID: "turn-1", Status: "failed",
				Error: &appserver.TurnError{AdditionalDetail: "max_output_tokens limit reached"},
			}},
			wantCat:    harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus: 0,
			wantSubstr: []string{"max_output_tokens limit reached"},
		},
		{
			name: "codex error info adds truncation detail",
			completed: appserver.TurnCompleted{Turn: appserver.Turn{
				ID: "turn-1", Status: "failed",
				Error: &appserver.TurnError{
					Message:        "turn failed",
					CodexErrorInfo: json.RawMessage(`{"max_output_tokens":"limit reached"}`),
				},
			}},
			wantCat:    harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus: 0,
			wantSubstr: []string{"turn failed", "max_output_tokens"},
		},
		{
			name: "camelCase codex error info adds truncation detail",
			completed: appserver.TurnCompleted{Turn: appserver.Turn{
				ID: "turn-1", Status: "failed",
				Error: &appserver.TurnError{
					Message:        "turn failed",
					CodexErrorInfo: json.RawMessage(`{"maxOutputTokens":{}}`),
				},
			}},
			wantCat:    harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus: 0,
			wantSubstr: []string{"turn failed", "maxOutputTokens"},
		},
		{
			name: "additional detail augments non-truncation message",
			completed: appserver.TurnCompleted{Turn: appserver.Turn{
				ID: "turn-1", Status: "failed",
				Error: &appserver.TurnError{Message: "turn failed", AdditionalDetail: "max_output_tokens exceeded"},
			}},
			wantCat:    harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus: 0,
			wantSubstr: []string{"turn failed", "max_output_tokens exceeded"},
		},
		{
			name: "generic failed turn keeps 500 fallback",
			completed: appserver.TurnCompleted{Turn: appserver.Turn{
				ID: "turn-1", Status: "failed",
			}},
			wantCat:    harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus: 500,
			wantSubstr: []string{"codex turn failed without an error message"},
		},
		{
			name: "auth failure still wins over trace detail",
			completed: appserver.TurnCompleted{Turn: appserver.Turn{
				ID: "turn-1", Status: "failed",
				Error: &appserver.TurnError{Message: "401 Unauthorized", AdditionalDetail: "trace-id=abc"},
			}},
			wantCat:    harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION,
			wantStatus: 401,
			wantSubstr: []string{"401 Unauthorized"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sess := &session{}
			result := sess.finishTurn("host-turn", tc.completed)
			if result.GetError() == nil {
				t.Fatal("expected a classified error")
			}
			if result.GetError().GetCategory() != tc.wantCat || result.GetError().GetHttpStatusCode() != tc.wantStatus {
				t.Fatalf("classification = %v/%d, want %v/%d",
					result.GetError().GetCategory(), result.GetError().GetHttpStatusCode(), tc.wantCat, tc.wantStatus)
			}
			for _, substr := range tc.wantSubstr {
				if !strings.Contains(result.GetError().GetMessage(), substr) {
					t.Fatalf("message = %q, want substring %q", result.GetError().GetMessage(), substr)
				}
			}
		})
	}
}

func TestIssue100RunTurnRecoversNextTurnOnSameSession(t *testing.T) {
	t.Setenv(fakeTurnEnv, "max-output-tokens-once")
	srv := newTestServer(t)
	opened := openTestSession(t, srv, testProviderRequest(t))
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}

	_, first := issue82RunTurn(t, srv, opened.GetSessionId(), "host-turn-1", "first turn")
	detail := first.GetError()
	if detail == nil {
		t.Fatal("first turn must fail with max_output_tokens")
	}
	if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL || detail.GetHttpStatusCode() != 0 {
		t.Fatalf("first turn error = %v/%d, want INTERNAL/0", detail.GetCategory(), detail.GetHttpStatusCode())
	}
	if !strings.Contains(detail.GetMessage(), "max_output_tokens") {
		t.Fatalf("first turn message = %q, want max_output_tokens detail preserved", detail.GetMessage())
	}

	_, second := issue82RunTurn(t, srv, opened.GetSessionId(), "host-turn-2", "second turn")
	if second.GetError() != nil {
		t.Fatalf("second turn on same session failed: %v", second.GetError())
	}
	if second.GetFinalContent() != "Hello world" {
		t.Fatalf("second turn final content = %q, want Hello world", second.GetFinalContent())
	}
}
