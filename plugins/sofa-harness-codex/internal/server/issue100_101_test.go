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

func TestIssue100TruncationReasonBoundariesAndOutputContext(t *testing.T) {
	positive := []string{
		"provider ended early finish_reason: length",
		"model stopped stop_reason = 'max_tokens'",
		"max_output_tokens limit reached; generated 429 tokens",
		"max_output_tokens limit reached; generated 1401 tokens",
	}
	for _, message := range positive {
		if !isOutputTruncatedMessage(strings.ToLower(message)) {
			t.Fatalf("isOutputTruncatedMessage(%q) = false, want true", strings.ToLower(message))
		}
		detail := classifyMessage(message, 503)
		if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL ||
			detail.GetHttpStatusCode() != 0 {
			t.Fatalf("classifyMessage(%q, 503) = %v/%d, want INTERNAL/0",
				message, detail.GetCategory(), detail.GetHttpStatusCode())
		}
		if detail.GetMessage() != message {
			t.Fatalf("classifyMessage(%q, 503) message = %q, want exact original", message, detail.GetMessage())
		}
	}

	negative := []struct {
		message string
		cat     harnessv1.ErrorCategory
		status  int32
	}{
		{
			message: "finish_reason: lengthened; broken pipe",
			cat:     harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT,
			status:  503,
		},
		{
			message: "stop_reason: max_tokens_per_minute; broken pipe",
			cat:     harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT,
			status:  503,
		},
		{
			message: "rate limit exceeded; request max_output_tokens=1024",
			cat:     harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT,
			status:  429,
		},
	}
	for _, tc := range negative {
		if isOutputTruncatedMessage(strings.ToLower(tc.message)) {
			t.Fatalf("isOutputTruncatedMessage(%q) = true, want false", strings.ToLower(tc.message))
		}
		detail := classifyMessage(tc.message, 0)
		if detail.GetCategory() != tc.cat || detail.GetHttpStatusCode() != tc.status {
			t.Fatalf("classifyMessage(%q) = %v/%d, want %v/%d",
				tc.message, detail.GetCategory(), detail.GetHttpStatusCode(), tc.cat, tc.status)
		}
		if detail.GetMessage() != tc.message {
			t.Fatalf("classifyMessage(%q) message = %q, want exact original", tc.message, detail.GetMessage())
		}
	}
}

func TestIssue100NumericPrecedenceUsesExplicitStatusSignals(t *testing.T) {
	for _, message := range []string{
		"max_output_tokens limit reached; generated 429 tokens",
		"max_output_tokens limit reached; generated 1401 tokens",
	} {
		details := []*harnessv1.ErrorDetail{
			classifyMessage(message, 0),
			classifyCodexError(&appserver.RPCError{Code: 0, Message: message}),
		}
		for i, detail := range details {
			if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL ||
				detail.GetHttpStatusCode() != 0 {
				t.Fatalf("entry %d classify(%q) = %v/%d, want INTERNAL/0",
					i, message, detail.GetCategory(), detail.GetHttpStatusCode())
			}
			if detail.GetMessage() != message {
				t.Fatalf("entry %d classify(%q) message = %q, want exact original", i, message, detail.GetMessage())
			}
		}
	}

	controls := []struct {
		message string
		cat     harnessv1.ErrorCategory
		status  int32
	}{
		{message: "401 Unauthorized: invalid api key", cat: harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION, status: 401},
		{message: "HTTP 429 rate limit exceeded", cat: harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT, status: 429},
		{message: "rate limit exceeded", cat: harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT, status: 429},
	}
	for _, tc := range controls {
		detail := classifyMessage(tc.message, 0)
		if detail.GetCategory() != tc.cat || detail.GetHttpStatusCode() != tc.status {
			t.Fatalf("control classifyMessage(%q) = %v/%d, want %v/%d",
				tc.message, detail.GetCategory(), detail.GetHttpStatusCode(), tc.cat, tc.status)
		}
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

func TestIssue101PermanentStatusGuardsDisconnectRetry(t *testing.T) {
	cases := []struct {
		name    string
		message string
		code    int64
		cat     harnessv1.ErrorCategory
		status  int32
	}{
		{
			name:    "text 422",
			message: "HTTP 422 Unprocessable Entity: upstream request failed",
			cat:     harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			status:  422,
		},
		{
			name:    "text 400",
			message: "HTTP 400: bad gateway",
			cat:     harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			status:  400,
		},
		{
			name:    "rpc 422",
			message: "upstream request failed",
			code:    422,
			cat:     harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			status:  422,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			details := []*harnessv1.ErrorDetail{
				classifyMessage(tc.message, tc.code),
				classifyCodexError(&appserver.RPCError{Code: tc.code, Message: tc.message}),
			}
			for i, detail := range details {
				if detail.GetCategory() != tc.cat || detail.GetHttpStatusCode() != tc.status {
					t.Fatalf("entry %d classify(%q) = %v/%d, want %v/%d",
						i, tc.message, detail.GetCategory(), detail.GetHttpStatusCode(), tc.cat, tc.status)
				}
				if detail.GetMessage() != tc.message {
					t.Fatalf("entry %d classify(%q) message = %q, want exact original",
						i, tc.message, detail.GetMessage())
				}
			}
		})
	}
}

func TestIssue100StructuredAuthBeatsConfigHeuristic(t *testing.T) {
	const message = "invalid value for max_output_tokens; upstream request failed"
	details := []*harnessv1.ErrorDetail{
		classifyMessage(message, 401),
		classifyCodexError(&appserver.RPCError{Code: 401, Message: message}),
	}
	for i, detail := range details {
		if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION ||
			detail.GetHttpStatusCode() != 401 {
			t.Fatalf("entry %d classify(%q) = %v/%d, want AUTHENTICATION/401",
				i, message, detail.GetCategory(), detail.GetHttpStatusCode())
		}
		if detail.GetMessage() != message {
			t.Fatalf("entry %d classify(%q) message = %q, want exact original", i, message, detail.GetMessage())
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
			wantContains: "maxOutputTokens",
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

func TestFinishTurnAuxiliaryTruncationGating(t *testing.T) {
	tests := []struct {
		name         string
		turnError    *appserver.TurnError
		wantCategory harnessv1.ErrorCategory
		wantStatus   int32
		wantExact    string
		wantContains string
	}{
		{
			name: "permanent validation message is not overridden by aux truncation",
			turnError: &appserver.TurnError{
				Message:          "unknown parameter max_output_tokens",
				AdditionalDetail: "max_output_tokens limit reached",
			},
			wantCategory: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus:   400,
			wantExact:    "unknown parameter max_output_tokens",
		},
		{
			name: "auth message is not overridden by structured truncation reason",
			turnError: &appserver.TurnError{
				Message:        "401 Unauthorized: invalid api key",
				CodexErrorInfo: json.RawMessage(`{"reason":"length"}`),
			},
			wantCategory: harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION,
			wantStatus:   401,
			wantExact:    "401 Unauthorized: invalid api key",
		},
		{
			name: "context limit message ignores mere parameter mention",
			turnError: &appserver.TurnError{
				Message:          "context window exceeded",
				AdditionalDetail: "request included max_output_tokens=1024",
			},
			wantCategory: harnessv1.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT,
			wantStatus:   400,
			wantExact:    "context window exceeded",
		},
		{
			name: "primary whitespace is preserved",
			turnError: &appserver.TurnError{
				Message: "  max_output_tokens limit reached  ",
			},
			wantCategory: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus:   0,
			wantExact:    "  max_output_tokens limit reached  ",
		},
		{
			name: "camelCase finishReason refines generic primary",
			turnError: &appserver.TurnError{
				Message:        "turn failed",
				CodexErrorInfo: json.RawMessage(`{"finishReason":"length"}`),
			},
			wantCategory: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus:   0,
			wantContains: "turn failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sess := &session{}
			result := sess.finishTurn("t1", appserver.TurnCompleted{
				Turn: appserver.Turn{ID: "t1", Status: "failed", Error: tc.turnError},
			})
			detail := result.GetError()
			if detail == nil {
				t.Fatal("expected turn error")
			}
			if detail.GetCategory() != tc.wantCategory || detail.GetHttpStatusCode() != tc.wantStatus {
				t.Fatalf("finishTurn error = %v/%d, want %v/%d",
					detail.GetCategory(), detail.GetHttpStatusCode(), tc.wantCategory, tc.wantStatus)
			}
			if tc.wantExact != "" && detail.GetMessage() != tc.wantExact {
				t.Fatalf("finishTurn message = %q, want exact %q", detail.GetMessage(), tc.wantExact)
			}
			if tc.wantContains != "" && !strings.Contains(detail.GetMessage(), tc.wantContains) {
				t.Fatalf("finishTurn message = %q, want containing %q", detail.GetMessage(), tc.wantContains)
			}
		})
	}
}

func TestFinishTurnAuxiliaryDiagnosticsAreScrubbed(t *testing.T) {
	const secret = "qcSyntheticProbeValue99"
	transformed := "qc_synthetic_probe_value99"
	tests := []struct {
		name      string
		turnError *appserver.TurnError
	}{
		{
			name: "additional detail",
			turnError: &appserver.TurnError{
				Message:          "turn failed",
				AdditionalDetail: "max_output_tokens limit reached; credential=" + secret,
			},
		},
		{
			name: "structured codex error info",
			turnError: &appserver.TurnError{
				Message:        "turn failed",
				CodexErrorInfo: json.RawMessage(`{"reason":"length","credential":"` + secret + `"}`),
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sess := &session{scrubber: newSecretScrubber([]string{secret})}
			result := sess.finishTurn("t1", appserver.TurnCompleted{
				Turn: appserver.Turn{ID: "t1", Status: "failed", Error: tc.turnError},
			})
			detail := result.GetError()
			if detail == nil {
				t.Fatal("expected turn error")
			}
			if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL ||
				detail.GetHttpStatusCode() != 0 {
				t.Fatalf("finishTurn error = %v/%d, want INTERNAL/0",
					detail.GetCategory(), detail.GetHttpStatusCode())
			}
			message := detail.GetMessage()
			if !strings.Contains(message, "turn failed") {
				t.Fatalf("finishTurn message = %q, want primary diagnostic retained", message)
			}
			if !strings.Contains(message, "[REDACTED]") {
				t.Fatalf("finishTurn message = %q, want [REDACTED]", message)
			}
			if strings.Contains(message, secret) || strings.Contains(message, transformed) {
				t.Fatalf("finishTurn message = %q leaks synthetic secret", message)
			}
		})
	}
}

func TestIssue100Round2TruncationBoundariesAndNumericPrecedence(t *testing.T) {
	negative := []struct {
		message string
		cat     harnessv1.ErrorCategory
		status  int32
	}{
		{
			message: `{"stop_reason":"max_tokens-per-minute"}; broken pipe`,
			cat:     harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT,
			status:  503,
		},
		{
			message: "rate limit exceeded for request with max_output_tokens",
			cat:     harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT,
			status:  429,
		},
		{
			message: "rate limits exceeded for request with max_output_tokens",
			cat:     harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT,
			status:  429,
		},
		{
			message: "rate limit reached for request with max_output_tokens",
			cat:     harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT,
			status:  429,
		},
		{
			message: "max_output_tokens lengthened; broken pipe",
			cat:     harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT,
			status:  503,
		},
	}
	for _, tc := range negative {
		if isOutputTruncatedMessage(strings.ToLower(tc.message)) {
			t.Fatalf("isOutputTruncatedMessage(%q) = true, want false", tc.message)
		}
		for i, detail := range []*harnessv1.ErrorDetail{
			classifyMessage(tc.message, 0),
			classifyCodexError(&appserver.RPCError{Message: tc.message}),
		} {
			if detail.GetCategory() != tc.cat || detail.GetHttpStatusCode() != tc.status {
				t.Fatalf("entry %d classify(%q) = %v/%d, want %v/%d",
					i, tc.message, detail.GetCategory(), detail.GetHttpStatusCode(), tc.cat, tc.status)
			}
			if detail.GetMessage() != tc.message {
				t.Fatalf("entry %d classify(%q) message = %q, want exact original",
					i, tc.message, detail.GetMessage())
			}
		}
	}

	const leadingTokens = "429 tokens generated; max_output_tokens limit reached"
	if !isOutputTruncatedMessage(strings.ToLower(leadingTokens)) {
		t.Fatalf("isOutputTruncatedMessage(%q) = false, want true", leadingTokens)
	}
	for i, detail := range []*harnessv1.ErrorDetail{
		classifyMessage(leadingTokens, 0),
		classifyCodexError(&appserver.RPCError{Message: leadingTokens}),
	} {
		if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL ||
			detail.GetHttpStatusCode() != 0 {
			t.Fatalf("entry %d classify(%q) = %v/%d, want INTERNAL/0",
				i, leadingTokens, detail.GetCategory(), detail.GetHttpStatusCode())
		}
		if detail.GetMessage() != leadingTokens {
			t.Fatalf("entry %d classify(%q) message = %q, want exact original",
				i, leadingTokens, detail.GetMessage())
		}
	}

	const wrapper422 = "HTTP 422 Unprocessable Entity: upstream request failed"
	if detail := classifyMessage(wrapper422, 503); detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL ||
		detail.GetHttpStatusCode() != 422 {
		t.Fatalf("classifyMessage(%q, 503) = %v/%d, want INTERNAL/422",
			wrapper422, detail.GetCategory(), detail.GetHttpStatusCode())
	}
}

func TestFinishTurnRound2AuxiliaryGatingAndRedaction(t *testing.T) {
	const secret = "qcSyntheticProbeValue99"

	t.Run("escaped JSON synthetic redaction", func(t *testing.T) {
		sess := &session{scrubber: newSecretScrubber([]string{secret})}
		result := sess.finishTurn("t1", appserver.TurnCompleted{
			Turn: appserver.Turn{
				ID:     "t1",
				Status: "failed",
				Error: &appserver.TurnError{
					Message:        "turn failed",
					CodexErrorInfo: json.RawMessage(`{"reason":"length","credential":"qcSyntheticProbeValue\u0039\u0039"}`),
				},
			},
		})
		detail := result.GetError()
		if detail == nil {
			t.Fatal("expected turn error")
		}
		if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL ||
			detail.GetHttpStatusCode() != 0 {
			t.Fatalf("finishTurn error = %v/%d, want INTERNAL/0",
				detail.GetCategory(), detail.GetHttpStatusCode())
		}
		message := detail.GetMessage()
		if strings.Contains(message, secret) || strings.Contains(message, "qc_synthetic_probe_value99") {
			t.Fatalf("finishTurn message = %q leaks synthetic secret", message)
		}
		const prefix = "turn failed | "
		if !strings.HasPrefix(message, prefix) {
			t.Fatalf("finishTurn message = %q, want primary retained with suffix", message)
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(message, prefix)), &decoded); err != nil {
			t.Fatalf("decode diagnostic suffix %q: %v", message, err)
		}
		if decoded["credential"] != "[REDACTED]" {
			t.Fatalf("decoded credential = %v, want [REDACTED]", decoded["credential"])
		}
		if decoded["reason"] != "length" {
			t.Fatalf("decoded reason = %v, want length", decoded["reason"])
		}
	})

	t.Run("additional detail permanent error beats auxiliary truncation", func(t *testing.T) {
		sess := &session{}
		result := sess.finishTurn("t1", appserver.TurnCompleted{
			Turn: appserver.Turn{
				ID:     "t1",
				Status: "failed",
				Error: &appserver.TurnError{
					AdditionalDetail: "HTTP 401 Unauthorized: invalid api key",
					CodexErrorInfo:   json.RawMessage(`{"reason":"length"}`),
				},
			},
		})
		detail := result.GetError()
		if detail == nil {
			t.Fatal("expected turn error")
		}
		if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION ||
			detail.GetHttpStatusCode() != 401 {
			t.Fatalf("finishTurn error = %v/%d, want AUTHENTICATION/401",
				detail.GetCategory(), detail.GetHttpStatusCode())
		}
		if !strings.Contains(detail.GetMessage(), "HTTP 401 Unauthorized: invalid api key") {
			t.Fatalf("finishTurn message = %q, want AdditionalDetail retained", detail.GetMessage())
		}
	})

	t.Run("generic transient primary refined by definitive finishReason", func(t *testing.T) {
		sess := &session{}
		result := sess.finishTurn("t1", appserver.TurnCompleted{
			Turn: appserver.Turn{
				ID:     "t1",
				Status: "failed",
				Error: &appserver.TurnError{
					Message:        "HTTP 503 Service Unavailable",
					CodexErrorInfo: json.RawMessage(`{"finishReason":"length"}`),
				},
			},
		})
		detail := result.GetError()
		if detail == nil {
			t.Fatal("expected turn error")
		}
		if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL ||
			detail.GetHttpStatusCode() != 0 {
			t.Fatalf("finishTurn error = %v/%d, want INTERNAL/0",
				detail.GetCategory(), detail.GetHttpStatusCode())
		}
		const want = `HTTP 503 Service Unavailable | {"finishReason":"length"}`
		if detail.GetMessage() != want {
			t.Fatalf("finishTurn message = %q, want %q", detail.GetMessage(), want)
		}
	})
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
