package server

import (
	"errors"
	"regexp"
	"strconv"
	"strings"

	sdk "github.com/github/copilot-sdk/go"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
)

func sanitizeUTF8(value string) string {
	return strings.ToValidUTF8(value, "\uFFFD")
}

func sanitizeErrorDetail(detail *harnessv2.ErrorDetail) *harnessv2.ErrorDetail {
	if detail == nil {
		return nil
	}
	detail.Message = sanitizeUTF8(detail.Message)
	return detail
}

func classifyError(err error) *harnessv2.ErrorDetail {
	if err == nil {
		return nil
	}

	var statusCode int32
	var statusProvider interface{ HTTPStatusCode() int }
	if errors.As(err, &statusProvider) {
		if code := statusProvider.HTTPStatusCode(); code > 0 {
			statusCode = int32(code) //nolint:gosec // G115: HTTPStatusCode is an HTTP status code bounded to int32 by the SDK
		}
	}

	rawMsg := err.Error()
	lower := strings.ToLower(rawMsg)
	msg := sanitizeUTF8(rawMsg)

	if isOutputTruncatedMessage(lower) {
		return &harnessv2.ErrorDetail{
			Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			HttpStatusCode: 0,
			Message:        msg,
		}
	}

	if strings.Contains(lower, "session not found") {
		if statusCode == 0 {
			statusCode = 404
		}
		return &harnessv2.ErrorDetail{
			Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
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
		return &harnessv2.ErrorDetail{
			Category:       cat,
			HttpStatusCode: statusCode,
			Message:        msg,
		}
	}

	var rpcErr *sdk.RPCError
	if errors.As(err, &rpcErr) && strings.Contains(strings.ToLower(rpcErr.Message), "session not found") {
		return &harnessv2.ErrorDetail{
			Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
			HttpStatusCode: 404,
			Message:        msg,
		}
	}

	cat := categoryFromStatusAndMessage(statusCode, lower)
	if statusCode == 0 {
		statusCode = defaultStatusForCategory(cat)
	}
	return &harnessv2.ErrorDetail{
		Category:       cat,
		HttpStatusCode: statusCode,
		Message:        msg,
	}
}

func classifySessionErrorData(data *sdk.SessionErrorData) *harnessv2.ErrorDetail {
	if data == nil {
		return nil
	}
	var statusCode int32
	if data.StatusCode != nil && *data.StatusCode > 0 {
		statusCode = *data.StatusCode
	}
	lowerMsg := strings.ToLower(data.Message)
	if isOutputTruncatedMessage(lowerMsg) {
		return &harnessv2.ErrorDetail{
			Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			HttpStatusCode: 0,
			Message:        sanitizeUTF8(data.Message),
		}
	}
	cat := categoryFromSessionErrorType(data.ErrorType, statusCode, lowerMsg)
	if statusCode == 0 {
		statusCode = defaultStatusForCategory(cat)
	}
	return &harnessv2.ErrorDetail{
		Category:       cat,
		HttpStatusCode: statusCode,
		Message:        sanitizeUTF8(data.Message),
	}
}

func categoryFromSessionErrorType(errType string, statusCode int32, lowerMsg string) harnessv2.ErrorCategory {
	switch strings.ToLower(strings.TrimSpace(errType)) {
	case "rate_limit":
		return harnessv2.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT
	case "authentication":
		return harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION
	case "authorization":
		return harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION
	case "quota":
		return harnessv2.ErrorCategory_ERROR_CATEGORY_QUOTA
	case "context_limit":
		return harnessv2.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT
	case "unsupported_capability":
		return harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY
	default:
		return categoryFromStatusAndMessage(statusCode, lowerMsg)
	}
}

func categoryFromStatusAndMessage(statusCode int32, lowerMsg string) harnessv2.ErrorCategory {
	switch {
	case statusCode == 429:
		return harnessv2.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT
	case statusCode == 401:
		return harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION
	case statusCode == 403:
		return harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION
	case (statusCode == 408 || statusCode >= 500) && !isConfigValidationMessage(lowerMsg):
		return harnessv2.ErrorCategory_ERROR_CATEGORY_TRANSIENT
	}

	switch {
	case strings.Contains(lowerMsg, "session not found"):
		return harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND
	case strings.Contains(lowerMsg, "rate_limit") ||
		strings.Contains(lowerMsg, "rate limit") ||
		strings.Contains(lowerMsg, "too many requests") ||
		strings.Contains(lowerMsg, "http 429") ||
		strings.Contains(lowerMsg, "status 429"):
		return harnessv2.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT
	case strings.Contains(lowerMsg, "context_limit") ||
		strings.Contains(lowerMsg, "context length") ||
		strings.Contains(lowerMsg, "context window") ||
		strings.Contains(lowerMsg, "maximum context"):
		return harnessv2.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT
	case strings.Contains(lowerMsg, "quota") ||
		strings.Contains(lowerMsg, "insufficient_quota"):
		return harnessv2.ErrorCategory_ERROR_CATEGORY_QUOTA
	case strings.Contains(lowerMsg, "authentication") ||
		strings.Contains(lowerMsg, "unauthorized") ||
		strings.Contains(lowerMsg, "invalid api key") ||
		strings.Contains(lowerMsg, "401"):
		return harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION
	case strings.Contains(lowerMsg, "authorization") ||
		strings.Contains(lowerMsg, "forbidden") ||
		strings.Contains(lowerMsg, "403"):
		return harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION
	case strings.Contains(lowerMsg, "unsupported"):
		return harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY
	case isTransientMessage(lowerMsg) && !isPermanentClientErrorMessage(lowerMsg) && !isPermanentHTTPStatus(statusCode):
		return harnessv2.ErrorCategory_ERROR_CATEGORY_TRANSIENT
	default:
		return harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL
	}
}

var (
	truncationReasonPattern  = regexp.MustCompile(`(?:^|[^a-z0-9_])(?:finish_reason|stop_reason|reason)["']?\s*[:=]\s*["']?(?:max_tokens|length)(?:["']|$|[^a-z0-9_])`)
	labeledHTTPStatusPattern = regexp.MustCompile(`\b(?:http\s+status|http|status)(?:[ _-]?code)?\s*[:=]?\s*([1-5]\d{2})\b`)
)

// isOutputTruncatedMessage recognizes provider messages that report the model
// stopped because it hit its output token budget. Parameter/config validation
// errors that merely mention max_output_tokens stay excluded.
func isOutputTruncatedMessage(lower string) bool {
	if lower == "" || isConfigValidationMessage(lower) {
		return false
	}
	if hasMaxOutputTokens(lower) && hasTruncationContext(lower) {
		return true
	}
	if strings.Contains(lower, "output token limit") || strings.Contains(lower, "output tokens limit") {
		return true
	}
	if strings.Contains(lower, "finish_reason_max_tokens") || strings.Contains(lower, "stop_reason_max_tokens") {
		return true
	}
	return truncationReasonPattern.MatchString(lower)
}

func isConfigValidationMessage(lower string) bool {
	for _, marker := range []string{
		"invalid value",
		"invalid_value",
		"must be",
		"must_be",
		"unknown parameter",
		"unknown_parameter",
		"invalid parameter",
		"invalid_parameter",
		"invalid field",
		"invalid_field",
		"unsupported parameter",
		"unsupported_parameter",
		"unsupported field",
		"unsupported_field",
		"unrecognized parameter",
		"unrecognized_parameter",
		"unrecognized field",
		"unrecognized_field",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	if strings.Contains(lower, "unsupported") || strings.Contains(lower, "unrecognized") {
		for _, marker := range []string{
			"parameter", "field", "option", "argument", "setting",
			"max_output_tokens", "max output tokens", "maxoutputtokens",
		} {
			if strings.Contains(lower, marker) {
				return true
			}
		}
	}
	return false
}

func isPermanentHTTPStatus(status int32) bool {
	return status >= 400 && status <= 499 && status != 408 && status != 429
}

func hasPermanentLabeledHTTPStatus(lower string) bool {
	for _, match := range labeledHTTPStatusPattern.FindAllStringSubmatch(lower, -1) {
		status, err := strconv.Atoi(match[1])
		if err == nil && isPermanentHTTPStatus(int32(status)) { //nolint:gosec // G109: status comes from the 3-digit HTTP status regex
			return true
		}
	}
	return false
}

func hasMaxOutputTokens(lower string) bool {
	return strings.Contains(lower, "max_output_tokens") ||
		strings.Contains(lower, "max output tokens") ||
		strings.Contains(lower, "maxoutputtokens")
}

func hasTruncationContext(lower string) bool {
	for _, marker := range []string{
		"truncat",
		"limit",
		"exceed",
		"reached",
		"hit",
		"cut off",
		"overflow",
		"too long",
		"stopped",
		"incomplete",
		"finish_reason",
		"stop_reason",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isPermanentClientErrorMessage(lower string) bool {
	if isConfigValidationMessage(lower) {
		return true
	}
	if hasPermanentLabeledHTTPStatus(lower) {
		return true
	}
	for _, marker := range []string{
		"bad request",
		"http 400",
		"status 400",
		"status: 400",
		"status_code 400",
		"status_code=400",
		"status code 400",
		"status code: 400",
		"400 bad request",
		"invalid_request",
		"invalid request",
		"invalid model",
		"invalid_model",
		"invalid parameter",
		"invalid_parameter",
		"http 422",
		"status 422",
		"422 unprocessable",
		"http 404",
		"status 404",
		"404 not found",
		"permission denied",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isTransientMessage(lowerMsg string) bool {
	for _, needle := range []string{
		"connection reset",
		"connection refused",
		"connection closed",
		"stream disconnected",
		"upstream request failed",
		"broken pipe",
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

func defaultStatusForCategory(cat harnessv2.ErrorCategory) int32 {
	switch cat {
	case harnessv2.ErrorCategory_ERROR_CATEGORY_TRANSIENT:
		return 503
	case harnessv2.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT:
		return 429
	case harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION:
		return 401
	case harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION:
		return 403
	case harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND:
		return 404
	case harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY:
		return 400
	default:
		return 0
	}
}
