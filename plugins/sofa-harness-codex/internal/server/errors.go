package server

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa-harness-codex/internal/appserver"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

// errorDetail builds a classified ErrorDetail.
func errorDetail(cat harnessv1.ErrorCategory, status int32, format string, args ...any) *harnessv1.ErrorDetail {
	if status == 0 {
		status = defaultStatusForCategory(cat)
	}
	message := strings.ToValidUTF8(fmt.Sprintf(format, args...), "\uFFFD")
	return &harnessv1.ErrorDetail{
		Category:       cat,
		HttpStatusCode: status,
		Message:        message,
	}
}

// invalidArgument reports a malformed OpenSession/RunTurn request.
func invalidArgument(format string, args ...any) *harnessv1.ErrorDetail {
	return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 400, format, args...)
}

// authFailure reports a rejected credential or a refused host-login reuse.
func authFailure(status int32, format string, args ...any) *harnessv1.ErrorDetail {
	return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION, status, format, args...)
}

func defaultStatusForCategory(cat harnessv1.ErrorCategory) int32 {
	switch cat {
	case harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT:
		return 503
	case harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT:
		return 429
	case harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION:
		return 401
	case harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION:
		return 403
	case harnessv1.ErrorCategory_ERROR_CATEGORY_QUOTA:
		return 402
	case harnessv1.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT:
		return 400
	case harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND:
		return 404
	case harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY:
		return 400
	default:
		return 500
	}
}

// classifyCodexError maps a codex app-server error to a sofa ErrorDetail so the
// host can apply its RetryPolicy, quota rollback, and fallback decisions.
func classifyCodexError(err error) *harnessv1.ErrorDetail {
	if err == nil {
		return nil
	}
	var rpcErr *appserver.RPCError
	if errors.As(err, &rpcErr) {
		return classifyMessage(rpcErr.Message, rpcErr.Code)
	}
	return classifyMessage(err.Error(), 0)
}

// classifyMessage inspects a provider error message and HTTP status.
func classifyMessage(message string, code int64) *harnessv1.ErrorDetail {
	lower := strings.ToLower(message)
	if isOrphanedToolOutputMessage(lower) {
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 400, "%s", truncate(message, 2000))
	}
	status := int32(0)
	switch {
	case strings.Contains(lower, "401"), strings.Contains(lower, "unauthorized"), strings.Contains(lower, "invalid api key"),
		strings.Contains(lower, "incorrect api key"), strings.Contains(lower, "authentication"):
		return authFailure(401, "%s", truncate(message, 2000))
	case strings.Contains(lower, "403"), strings.Contains(lower, "forbidden"):
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION, 403, "%s", truncate(message, 2000))
	case strings.Contains(lower, "429"), strings.Contains(lower, "rate limit"), strings.Contains(lower, "too many requests"):
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT, 429, "%s", truncate(message, 2000))
	case strings.Contains(lower, "insufficient_quota"), strings.Contains(lower, "quota"), strings.Contains(lower, "credit balance"):
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_QUOTA, 402, "%s", truncate(message, 2000))
	case strings.Contains(lower, "context window"), strings.Contains(lower, "context length"),
		strings.Contains(lower, "too many tokens"), strings.Contains(lower, "max_tokens"):
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT, 400, "%s", truncate(message, 2000))
	case strings.Contains(lower, "thread not found"), strings.Contains(lower, "session not found"),
		strings.Contains(lower, "no such thread"), strings.Contains(lower, "unknown thread"):
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404, "%s", truncate(message, 2000))
	case strings.Contains(lower, "500"), strings.Contains(lower, "502"), strings.Contains(lower, "503"),
		strings.Contains(lower, "504"), strings.Contains(lower, "connection reset"),
		strings.Contains(lower, "connection refused"), strings.Contains(lower, "timeout"),
		strings.Contains(lower, "timed out"), strings.Contains(lower, "eof"), strings.Contains(lower, "unavailable"),
		strings.Contains(lower, "overloaded"):
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT, 503, "%s", truncate(message, 2000))
	}
	if code != 0 {
		status = int32(code)
	}
	return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status, "%s", truncate(message, 2000))
}

// isOrphanedToolOutputMessage recognizes the Responses API rejecting a thread
// whose provider history contains a function call without a matching output.
// A fresh thread can repair this specific corruption, so it must classify as
// HTTP 400 INTERNAL before generic numeric status heuristics can claim digits
// embedded in the tool-call id as auth or transient failures.
func isOrphanedToolOutputMessage(lowerMessage string) bool {
	return strings.Contains(lowerMessage, "no tool output found for tool call") ||
		strings.Contains(lowerMessage, "no tool output found for function call")
}

// truncate bounds an error or tool-observability string so a huge payload
// cannot bloat Actor state, while preserving valid UTF-8 for gRPC proto3 string
// marshaling.
func truncate(value string, limit int) string {
	clean := strings.ToValidUTF8(value, "\uFFFD")
	if limit <= 0 {
		return "... (truncated)"
	}
	if len(clean) <= limit {
		return clean
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(clean[cut]) {
		cut--
	}
	return clean[:cut] + "... (truncated)"
}
