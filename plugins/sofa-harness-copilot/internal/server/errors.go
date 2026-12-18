package server

import (
	"errors"
	"strings"

	sdk "github.com/github/copilot-sdk/go"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

func sanitizeUTF8(value string) string {
	return strings.ToValidUTF8(value, "\uFFFD")
}

func sanitizeErrorDetail(detail *harnessv1.ErrorDetail) *harnessv1.ErrorDetail {
	if detail == nil {
		return nil
	}
	detail.Message = sanitizeUTF8(detail.Message)
	return detail
}

func classifyError(err error) *harnessv1.ErrorDetail {
	if err == nil {
		return nil
	}

	var statusCode int32
	var statusProvider interface{ HTTPStatusCode() int }
	if errors.As(err, &statusProvider) {
		if code := statusProvider.HTTPStatusCode(); code > 0 {
			statusCode = int32(code)
		}
	}

	rawMsg := err.Error()
	lower := strings.ToLower(rawMsg)
	msg := sanitizeUTF8(rawMsg)

	if isOutputTruncatedMessage(lower) {
		return &harnessv1.ErrorDetail{
			Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			HttpStatusCode: 0,
			Message:        msg,
		}
	}
	if isOutputTokenConfigMessage(lower) && !strings.Contains(lower, "unsupported") {
		return &harnessv1.ErrorDetail{
			Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			HttpStatusCode: 400,
			Message:        msg,
		}
	}

	if strings.Contains(lower, "session not found") {
		if statusCode == 0 {
			statusCode = 404
		}
		return &harnessv1.ErrorDetail{
			Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
			HttpStatusCode: statusCode,
			Message:        msg,
		}
	}

	var modelErr *modelCallError
	if errors.As(err, &modelErr) {
		cat := categoryFromSessionErrorType(modelErr.data.ErrorType, statusCode, lower)
		if statusCode == 0 {
			statusCode = defaultStatusForCategory(cat)
		}
		return &harnessv1.ErrorDetail{
			Category:       cat,
			HttpStatusCode: statusCode,
			Message:        msg,
		}
	}

	var rpcErr *sdk.RPCError
	if errors.As(err, &rpcErr) && strings.Contains(strings.ToLower(rpcErr.Message), "session not found") {
		return &harnessv1.ErrorDetail{
			Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
			HttpStatusCode: 404,
			Message:        msg,
		}
	}

	cat := categoryFromStatusAndMessage(statusCode, lower)
	if statusCode == 0 {
		statusCode = defaultStatusForCategory(cat)
	}
	return &harnessv1.ErrorDetail{
		Category:       cat,
		HttpStatusCode: statusCode,
		Message:        msg,
	}
}

func classifySessionErrorData(data *sdk.SessionErrorData) *harnessv1.ErrorDetail {
	if data == nil {
		return nil
	}
	lower := strings.ToLower(data.Message)
	msg := sanitizeUTF8(data.Message)
	if isOutputTruncatedMessage(lower) {
		return &harnessv1.ErrorDetail{
			Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			HttpStatusCode: 0,
			Message:        msg,
		}
	}
	if isOutputTokenConfigMessage(lower) && !strings.Contains(lower, "unsupported") {
		return &harnessv1.ErrorDetail{
			Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			HttpStatusCode: 400,
			Message:        msg,
		}
	}
	var statusCode int32
	if data.StatusCode != nil && *data.StatusCode > 0 {
		statusCode = *data.StatusCode
	}
	cat := categoryFromSessionErrorType(data.ErrorType, statusCode, lower)
	if statusCode == 0 {
		statusCode = defaultStatusForCategory(cat)
	}
	return &harnessv1.ErrorDetail{
		Category:       cat,
		HttpStatusCode: statusCode,
		Message:        msg,
	}
}

func categoryFromSessionErrorType(errType string, statusCode int32, lowerMsg string) harnessv1.ErrorCategory {
	switch strings.ToLower(strings.TrimSpace(errType)) {
	case "rate_limit":
		return harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT
	case "authentication":
		return harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION
	case "authorization":
		return harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION
	case "quota":
		return harnessv1.ErrorCategory_ERROR_CATEGORY_QUOTA
	case "context_limit":
		return harnessv1.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT
	case "unsupported_capability":
		return harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY
	default:
		return categoryFromStatusAndMessage(statusCode, lowerMsg)
	}
}

func categoryFromStatusAndMessage(statusCode int32, lowerMsg string) harnessv1.ErrorCategory {
	switch {
	case statusCode == 429:
		return harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT
	case statusCode == 401:
		return harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION
	case statusCode == 403:
		return harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION
	case statusCode == 408 || statusCode >= 500:
		return harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT
	}

	switch {
	case strings.Contains(lowerMsg, "session not found"):
		return harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND
	case strings.Contains(lowerMsg, "rate_limit") ||
		strings.Contains(lowerMsg, "rate limit") ||
		strings.Contains(lowerMsg, "too many requests") ||
		strings.Contains(lowerMsg, "http 429") ||
		strings.Contains(lowerMsg, "status 429"):
		return harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT
	case strings.Contains(lowerMsg, "context_limit") ||
		strings.Contains(lowerMsg, "context length") ||
		strings.Contains(lowerMsg, "context window") ||
		strings.Contains(lowerMsg, "maximum context"):
		return harnessv1.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT
	case strings.Contains(lowerMsg, "quota") ||
		strings.Contains(lowerMsg, "insufficient_quota"):
		return harnessv1.ErrorCategory_ERROR_CATEGORY_QUOTA
	case strings.Contains(lowerMsg, "authentication") ||
		strings.Contains(lowerMsg, "unauthorized") ||
		strings.Contains(lowerMsg, "invalid api key") ||
		strings.Contains(lowerMsg, "401"):
		return harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION
	case strings.Contains(lowerMsg, "authorization") ||
		strings.Contains(lowerMsg, "forbidden") ||
		strings.Contains(lowerMsg, "403"):
		return harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION
	case strings.Contains(lowerMsg, "unsupported"):
		return harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY
	case isParameterValidationMessage(lowerMsg):
		return harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL
	case statusCode >= 400 && statusCode < 500:
		return harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL
	case isTransientMessage(lowerMsg):
		return harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT
	default:
		return harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL
	}
}

func isTransientMessage(lowerMsg string) bool {
	for _, needle := range []string{
		"connection reset",
		"connection refused",
		"connection closed",
		"connection aborted",
		"broken pipe",
		"stream disconnected",
		"stream closed",
		"upstream request failed",
		"unexpected eof",
		// SDK stdio pipe / child process teardown. copilot-sdk/go surfaces these as opaque
		// errors such as "failed to disconnect session: unknown error"; they never become
		// healthy again without rebuilding the client, so they must stay retryable.
		"closed pipe",
		"file already closed",
		"client not connected",
		"client is not running",
		"process exited",
		"eof",
		"timeout",
		"timed out",
		"temporarily unavailable",
		"service unavailable",
		"bad gateway",
		"gateway timeout",
		"deadline exceeded",
	} {
		if strings.Contains(lowerMsg, needle) {
			return true
		}
	}
	return false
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
	case harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND:
		return 404
	case harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY:
		return 400
	default:
		return 0
	}
}

// isOutputTruncatedMessage recognizes provider output-ceiling failures while
// rejecting parameter/config validation errors that merely mention the field.
func isOutputTruncatedMessage(lower string) bool {
	for _, excluded := range []string{
		"unsupported", "invalid value", "must be", "unknown parameter", "unrecognized",
	} {
		if strings.Contains(lower, excluded) {
			return false
		}
	}
	if strings.Contains(lower, "finish_reason_max_tokens") ||
		strings.Contains(lower, "stop_reason_max_tokens") ||
		strings.Contains(lower, "output token limit") ||
		strings.Contains(lower, "output tokens limit") {
		return true
	}
	if containsReasonValue(lower, "finish_reason") ||
		containsReasonValue(lower, "stop_reason") ||
		containsReasonValue(lower, "reason") {
		return true
	}
	if strings.Contains(lower, "max_output_tokens") ||
		strings.Contains(lower, "max output tokens") ||
		strings.Contains(lower, "maximum output tokens") {
		for _, context := range []string{
			"truncat", "exceed", "limit", "reached", "hit", "incomplete",
			"cut off", "stopped", "length",
		} {
			if strings.Contains(lower, context) {
				return true
			}
		}
	}
	return false
}

var reasonValueNormalizer = strings.NewReplacer(
	" ", "", "\t", "", "\n", "", "\r", "", `"`, "", "'", "", "`", "",
)

func containsReasonValue(lower, field string) bool {
	normalized := reasonValueNormalizer.Replace(lower)
	for _, separator := range []string{":", "="} {
		for _, value := range []string{"max_tokens", "length"} {
			needle := field + separator + value
			start := 0
			for {
				index := strings.Index(normalized[start:], needle)
				if index < 0 {
					break
				}
				index += start
				if index == 0 || !isIdentifierByte(normalized[index-1]) {
					return true
				}
				start = index + 1
			}
		}
	}
	return false
}

func isIdentifierByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isParameterValidationMessage(lower string) bool {
	for _, needle := range []string{
		"invalid value", "must be", "unknown parameter", "unrecognized", "invalid parameter",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isOutputTokenConfigMessage(lower string) bool {
	if !strings.Contains(lower, "max_output_tokens") &&
		!strings.Contains(lower, "max_tokens") &&
		!strings.Contains(lower, "output token") {
		return false
	}
	return isParameterValidationMessage(lower) || strings.Contains(lower, "unsupported")
}
