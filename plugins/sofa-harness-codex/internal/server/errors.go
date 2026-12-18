package server

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa-harness-codex/internal/appserver"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

// errorDetail builds a classified ErrorDetail, preserving an explicit status
// (including 0) supplied by the caller.
func errorDetail(cat harnessv1.ErrorCategory, status int32, format string, args ...any) *harnessv1.ErrorDetail {
	message := strings.ToValidUTF8(fmt.Sprintf(format, args...), "\uFFFD")
	return &harnessv1.ErrorDetail{
		Category:       cat,
		HttpStatusCode: status,
		Message:        message,
	}
}

// errorDetailWithDefaultStatus applies the category default when no explicit
// status was provided.
func errorDetailWithDefaultStatus(cat harnessv1.ErrorCategory, status int32, format string, args ...any) *harnessv1.ErrorDetail {
	if status == 0 {
		status = defaultStatusForCategory(cat)
	}
	return errorDetail(cat, status, format, args...)
}

// invalidArgument reports a malformed OpenSession/RunTurn request.
func invalidArgument(format string, args ...any) *harnessv1.ErrorDetail {
	return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 400, format, args...)
}

// authFailure reports a rejected credential or a refused host-login reuse.
func authFailure(status int32, format string, args ...any) *harnessv1.ErrorDetail {
	if status == 0 {
		status = defaultStatusForCategory(harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION)
	}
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
	textStatus := explicitHTTPStatus(lower)
	if isOrphanedToolOutputMessage(lower) {
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 400, "%s", truncate(message, 2000))
	}
	if detail := classifyPermanentMessage(lower, message); detail != nil {
		return detail
	}
	if cat, ok := permanentCodeCategory(code); ok {
		return errorDetail(cat, int32(code), "%s", truncate(message, 2000))
	}
	if isOutputTruncatedMessage(lower) {
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 0, "%s", truncate(message, 2000))
	}
	if detail := classifyRequestMessage(lower, message); detail != nil {
		return detail
	}
	if detail := classifySessionNotFoundMessage(lower, message); detail != nil {
		return detail
	}
	if isPermanentText4xx(textStatus) {
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, textStatus, "%s", truncate(message, 2000))
	}
	if (code <= 0 || code == 408 || code >= 500) &&
		isTransientMessage(lower) && !isPermanentClientConfigMessage(lower) {
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT, 503, "%s", truncate(message, 2000))
	}
	if isPermanentClientConfigMessage(lower) {
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 400, "%s", truncate(message, 2000))
	}
	status := int32(0)
	if code != 0 {
		status = int32(code)
	}
	return errorDetailWithDefaultStatus(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status, "%s", truncate(message, 2000))
}

func classifyPermanentMessage(lower, message string) *harnessv1.ErrorDetail {
	bounded := truncate(message, 2000)
	switch explicitHTTPStatus(lower) {
	case 401:
		return authFailure(401, "%s", bounded)
	case 402:
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_QUOTA, 402, "%s", bounded)
	case 403:
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION, 403, "%s", bounded)
	case 429:
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT, 429, "%s", bounded)
	}
	switch {
	case strings.Contains(lower, "unauthorized"), strings.Contains(lower, "invalid api key"),
		strings.Contains(lower, "incorrect api key"), strings.Contains(lower, "authentication"):
		return authFailure(401, "%s", bounded)
	case strings.Contains(lower, "forbidden"):
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION, 403, "%s", bounded)
	case strings.Contains(lower, "rate limit"), strings.Contains(lower, "too many requests"):
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT, 429, "%s", bounded)
	case strings.Contains(lower, "insufficient_quota"), strings.Contains(lower, "quota"), strings.Contains(lower, "credit balance"):
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_QUOTA, 402, "%s", bounded)
	}
	return nil
}

func permanentCodeCategory(code int64) (harnessv1.ErrorCategory, bool) {
	switch code {
	case 401:
		return harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION, true
	case 402:
		return harnessv1.ErrorCategory_ERROR_CATEGORY_QUOTA, true
	case 403:
		return harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION, true
	case 429:
		return harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT, true
	default:
		return harnessv1.ErrorCategory_ERROR_CATEGORY_UNSPECIFIED, false
	}
}

func isPermanentText4xx(status int32) bool {
	return status >= 400 && status < 500 && status != 408 && status != 429
}

func classifyRequestMessage(lower, message string) *harnessv1.ErrorDetail {
	bounded := truncate(message, 2000)
	switch {
	case strings.Contains(lower, "unsupported"):
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY, 400, "%s", bounded)
	case isParameterValidationMessage(lower):
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 400, "%s", bounded)
	case strings.Contains(lower, "context window"), strings.Contains(lower, "context length"),
		strings.Contains(lower, "too many tokens"), containsTokenBounded(lower, "max_tokens"):
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT, 400, "%s", bounded)
	}
	return nil
}

func classifySessionNotFoundMessage(lower, message string) *harnessv1.ErrorDetail {
	if strings.Contains(lower, "thread not found") || strings.Contains(lower, "session not found") ||
		strings.Contains(lower, "no such thread") || strings.Contains(lower, "unknown thread") {
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404, "%s", truncate(message, 2000))
	}
	return nil
}

var explicitStatusPatterns = []*regexp.Regexp{
	regexp.MustCompile(`\b(?:http(?:/[0-9.]+)?|status(?:\s*code)?|code)\s*(?:[:=]|is)?\s*([45][0-9]{2})\b`),
	regexp.MustCompile(`^\s*([45][0-9]{2})\b`),
	regexp.MustCompile(`\b([45][0-9]{2})\s+(?:bad request|unauthorized|payment required|forbidden|not found|request timeout|conflict|unprocessable entity|too many requests|internal server error|bad gateway|service unavailable|gateway timeout)\b`),
}

var leadingQuantityWithUnitPattern = regexp.MustCompile(`^\s*[45][0-9]{2}\s+(?:tokens?|chars?|characters?|bytes?)\b`)

// explicitHTTPStatus extracts an unambiguous HTTP status mentioned in text,
// avoiding bare numeric substrings such as token counts.
func explicitHTTPStatus(lower string) int32 {
	skipLeadingQuantity := leadingQuantityWithUnitPattern.MatchString(lower)
	for i, pattern := range explicitStatusPatterns {
		if i == 1 && skipLeadingQuantity {
			continue
		}
		match := pattern.FindStringSubmatch(lower)
		if len(match) < 2 {
			continue
		}
		if value, err := strconv.Atoi(match[1]); err == nil {
			return int32(value)
		}
	}
	return 0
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
	for _, field := range []string{"finish_reason", "stop_reason", "reason"} {
		if containsReasonValue(lower, field) {
			return true
		}
	}
	for _, field := range []string{"max_output_tokens", "max output tokens", "maximum output tokens"} {
		if containsOutputTokenTruncation(lower, field) {
			return true
		}
	}
	return false
}

func containsReasonValue(lower, field string) bool {
	for search := 0; search < len(lower); {
		index := strings.Index(lower[search:], field)
		if index < 0 {
			return false
		}
		index += search
		search = index + len(field)
		if index > 0 && isIdentifierByte(lower[index-1]) {
			continue
		}
		cursor := skipReasonValuePadding(lower, index+len(field))
		if cursor >= len(lower) || (lower[cursor] != ':' && lower[cursor] != '=') {
			continue
		}
		cursor = skipReasonValuePadding(lower, cursor+1)
		for _, value := range []string{"max_tokens", "length"} {
			if !strings.HasPrefix(lower[cursor:], value) {
				continue
			}
			end := cursor + len(value)
			if isReasonValueBoundary(lower, end) {
				return true
			}
		}
	}
	return false
}

func isReasonValueBoundary(value string, index int) bool {
	if index >= len(value) {
		return true
	}
	switch value[index] {
	case ' ', '\t', '\n', '\r', '"', '\'', '`', ',', ';', '}', ']', ')', '|', '.', '!', '?':
		return true
	default:
		return false
	}
}

func skipReasonValuePadding(value string, cursor int) int {
	for cursor < len(value) {
		switch value[cursor] {
		case ' ', '\t', '\n', '\r', '"', '\'', '`':
			cursor++
		default:
			return cursor
		}
	}
	return cursor
}

func containsOutputTokenTruncation(lower, field string) bool {
	for search := 0; search < len(lower); {
		index := strings.Index(lower[search:], field)
		if index < 0 {
			return false
		}
		index += search
		search = index + len(field)
		cursor := index + len(field)
		for cursor < len(lower) && (lower[cursor] == ' ' || lower[cursor] == '\t') {
			cursor++
		}
		if cursor < len(lower) && lower[cursor] == '=' {
			continue
		}
		if hasOutputTruncationContext(clauseAround(lower, index, index+len(field))) {
			return true
		}
	}
	return false
}

func clauseAround(value string, start, end int) string {
	left := start
	for left > 0 && !isClauseBoundary(value[left-1]) {
		left--
	}
	right := end
	for right < len(value) && !isClauseBoundary(value[right]) {
		right++
	}
	return value[left:right]
}

func isClauseBoundary(b byte) bool {
	return b == ';' || b == '\n' || b == '|'
}

var rateLimitPhraseReplacer = strings.NewReplacer(
	"exceeded rate limits", " ",
	"exceeded rate limit", " ",
	"exceeded rate_limit", " ",
	"exceeded rate_limits", " ",
	"exceeded rate-limit", " ",
	"exceeded rate-limits", " ",
	"rate limits exceeded", " ",
	"rate limit exceeded", " ",
	"rate_limit exceeded", " ",
	"rate_limits exceeded", " ",
	"rate-limit exceeded", " ",
	"rate-limits exceeded", " ",
	"rate_limit_exceeded", " ",
	"rate_limits_exceeded", " ",
	"rate limit reached", " ",
	"rate limits reached", " ",
	"rate_limit reached", " ",
	"rate-limit reached", " ",
	"rate limit hit", " ",
	"rate limits hit", " ",
	"rate_limit hit", " ",
	"rate-limit hit", " ",
	"rate limit", " ",
	"rate limits", " ",
	"rate_limit", " ",
	"rate_limits", " ",
	"rate-limit", " ",
	"rate-limits", " ",
	"too many requests", " ",
)

func hasOutputTruncationContext(clause string) bool {
	clause = rateLimitPhraseReplacer.Replace(clause)
	for _, prefix := range []string{"truncat", "exceed", "limit"} {
		if containsWordPrefix(clause, prefix) {
			return true
		}
	}
	for _, word := range []string{"reached", "hit", "incomplete", "cut off", "stopped", "length", "ceiling"} {
		if containsWord(clause, word) {
			return true
		}
	}
	return false
}

func containsWordPrefix(value, prefix string) bool {
	for search := 0; search < len(value); {
		index := strings.Index(value[search:], prefix)
		if index < 0 {
			return false
		}
		index += search
		if index == 0 || !isIdentifierByte(value[index-1]) {
			return true
		}
		search = index + 1
	}
	return false
}

func containsWord(value, word string) bool {
	for search := 0; search < len(value); {
		index := strings.Index(value[search:], word)
		if index < 0 {
			return false
		}
		index += search
		end := index + len(word)
		if (index == 0 || !isIdentifierByte(value[index-1])) &&
			(end == len(value) || !isIdentifierByte(value[end])) {
			return true
		}
		search = index + 1
	}
	return false
}

func isIdentifierByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func containsTokenBounded(lower, needle string) bool {
	for search := 0; search < len(lower); {
		index := strings.Index(lower[search:], needle)
		if index < 0 {
			return false
		}
		index += search
		end := index + len(needle)
		if !isTokenContinuation(lower, index-1) && !isTokenContinuation(lower, end) {
			return true
		}
		search = index + 1
	}
	return false
}

func isTokenContinuation(value string, index int) bool {
	if index < 0 || index >= len(value) {
		return false
	}
	c := value[index]
	return isIdentifierByte(c) || c == '-' || c == '/'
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

func isPermanentClientConfigMessage(lower string) bool {
	for _, needle := range []string{
		"unsupported", "invalid value", "must be", "unknown parameter",
		"unrecognized", "invalid parameter", "invalid_request_error", "invalid request",
		"bad request", "http 400", "status 400",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isTransientMessage(lower string) bool {
	if status := explicitHTTPStatus(lower); status == 408 || status >= 500 {
		return true
	}
	for _, needle := range []string{
		"connection reset", "connection refused",
		"connection closed", "connection aborted", "broken pipe", "timeout",
		"timed out", "eof", "unavailable", "overloaded", "stream disconnected",
		"upstream request failed", "bad gateway",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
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
