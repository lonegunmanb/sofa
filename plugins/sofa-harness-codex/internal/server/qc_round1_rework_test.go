package server

import (
	"encoding/json"
	"strings"
	"testing"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa-harness-codex/internal/appserver"
)

const qcDisconnectMessage = "stream disconnected before completion: Upstream request failed"

func requireQCDetail(t *testing.T, detail *harnessv2.ErrorDetail, name string, wantCat harnessv2.ErrorCategory, wantStatus int32, wantMessage string) {
	t.Helper()
	if detail == nil {
		t.Fatalf("%s returned nil detail", name)
	}
	if detail.GetCategory() != wantCat || detail.GetHttpStatusCode() != wantStatus {
		t.Fatalf("%s = %v/%d, want %v/%d", name, detail.GetCategory(), detail.GetHttpStatusCode(), wantCat, wantStatus)
	}
	if wantMessage != "" && detail.GetMessage() != wantMessage {
		t.Fatalf("%s message = %q, want %q", name, detail.GetMessage(), wantMessage)
	}
}

func TestQCCodexPermanentDisconnectPrecedence(t *testing.T) {
	for _, status := range []int64{400, 422} {
		detail := classifyCodexError(&appserver.RPCError{Code: status, Message: qcDisconnectMessage})
		requireQCDetail(t, detail, "typed disconnect", harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, int32(status), qcDisconnectMessage)
	}

	text409 := "stream disconnected: HTTP 409"
	requireQCDetail(t, classifyMessage(text409, 0), "labeled 409", harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, text409)

	unrecognizedChunk := qcDisconnectMessage + ": unrecognized chunk type"
	requireQCDetail(t, classifyMessage(unrecognizedChunk, 0), "unrecognized chunk", harnessv2.ErrorCategory_ERROR_CATEGORY_TRANSIENT, 503, unrecognizedChunk)

	unrecognizedParam := "stream disconnected: unrecognized parameter max_output_tokens"
	requireQCDetail(t, classifyMessage(unrecognizedParam, 0), "unrecognized parameter", harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, unrecognizedParam)
}

func TestQCCodexReasonValueIsExact(t *testing.T) {
	message := `context length exceeded: {"finish_reason":"length_limit"}`
	requireQCDetail(t, classifyMessage(message, 0), "length_limit", harnessv2.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT, 400, message)
}

func TestQCCodexFinishTurnStructuredAndAuxiliaryIsolation(t *testing.T) {
	tests := []struct {
		name       string
		err        *appserver.TurnError
		wantCat    harnessv2.ErrorCategory
		wantStatus int32
		exact      string
		contains   []string
	}{
		{
			name:       "tag only vs disconnect",
			err:        &appserver.TurnError{Message: qcDisconnectMessage, CodexErrorInfo: json.RawMessage(`{"maxOutputTokens":{}}`)},
			wantCat:    harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus: 0,
			contains:   []string{qcDisconnectMessage, "maxOutputTokens"},
		},
		{
			name:       "plain detail vs disconnect",
			err:        &appserver.TurnError{Message: qcDisconnectMessage, AdditionalDetail: "max_output_tokens"},
			wantCat:    harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus: 0,
			contains:   []string{qcDisconnectMessage, "max_output_tokens"},
		},
		{
			name:       "empty primary tag only",
			err:        &appserver.TurnError{CodexErrorInfo: json.RawMessage(`{"maxOutputTokens":{}}`)},
			wantCat:    harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus: 0,
			contains:   []string{"maxOutputTokens"},
		},
		{
			name:       "aux field is request setting",
			err:        &appserver.TurnError{Message: "generic provider failure", CodexErrorInfo: json.RawMessage(`{"request":{"max_output_tokens":256}}`)},
			wantCat:    harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus: 500,
			exact:      "generic provider failure",
		},
		{
			name:       "aux id is not auth status",
			err:        &appserver.TurnError{Message: "context window exceeded", AdditionalDetail: "upstream trace=qc-fixture", CodexErrorInfo: json.RawMessage(`{"requestId":"trace-401-opaque"}`)},
			wantCat:    harnessv2.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT,
			wantStatus: 400,
			exact:      "context window exceeded",
		},
		{
			name:       "aux diagnostic not in primary message",
			err:        &appserver.TurnError{Message: "401 Unauthorized", AdditionalDetail: "trace=qc-fixture", CodexErrorInfo: json.RawMessage(`{"requestId":"qc-opaque"}`)},
			wantCat:    harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION,
			wantStatus: 401,
			exact:      "401 Unauthorized",
		},
		{
			name:       "genuine config validation remains non-truncation",
			err:        &appserver.TurnError{Message: "invalid value for max_output_tokens: must be <= 4096"},
			wantCat:    harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantStatus: 500,
			exact:      "invalid value for max_output_tokens: must be <= 4096",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sess := &session{}
			result := sess.finishTurn("host", appserver.TurnCompleted{Turn: appserver.Turn{
				ID: "one", Status: "failed", Error: tc.err,
			}})
			detail := result.GetError()
			requireQCDetail(t, detail, tc.name, tc.wantCat, tc.wantStatus, tc.exact)
			for _, substr := range tc.contains {
				if !strings.Contains(detail.GetMessage(), substr) {
					t.Fatalf("%s message = %q, want substring %q", tc.name, detail.GetMessage(), substr)
				}
			}
		})
	}
}
