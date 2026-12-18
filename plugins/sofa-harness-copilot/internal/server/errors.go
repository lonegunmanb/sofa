package server

import (
	"errors"
	"regexp"
	"strconv"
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
	rawMsg := err.Error()
	lower := strings.ToLower(rawMsg)
	message := sanitizeUTF8(rawMsg)
	statusCode := structuredHTTPStatus(err)
	if isOutputTruncatedMessage(lower) {
		return &harnessv1.ErrorDetail{
			Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			HttpStatusCode: 0,
			Message:        message,
		}
	}
	if strings.Contains(lower, "session not found") {
		return classifiedDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, statusCode, message)
	}
	var modelErr *modelCallError
	var errorType string
	if errors.As(err, &modelErr) {
		errorType = modelErr.data.ErrorType
	}
	return classifyNormalized(errorClassification{
		statusCode: statusCode,
		errorType:  errorType,
		lower:      lower,
		message:    message,
	})
}

func classifySessionErrorData(data *sdk.SessionErrorData) *harnessv1.ErrorDetail {
	if data == nil {
		return nil
	}
	statusCode := int32(0)
	if data.StatusCode != nil && *data.StatusCode > 0 {
		statusCode = *data.StatusCode
	}
	return classifyNormalized(errorClassification{
		statusCode: statusCode,
		errorType:  data.ErrorType,
		lower:      strings.ToLower(data.Message),
		message:    sanitizeUTF8(data.Message),
	})
}

type errorClassification struct {
	statusCode int32
	errorType  string
	lower      string
	message    string
}

func classifyNormalized(in errorClassification) *harnessv1.ErrorDetail {
	if isOutputTruncatedMessage(in.lower) {
		return &harnessv1.ErrorDetail{
			Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			HttpStatusCode: 0,
			Message:        in.message,
		}
	}
	if cat, ok := typedErrorCategory(in.errorType); ok {
		return classifiedDetail(cat, in.statusCode, in.message)
	}
	if cat, ok := permanentStatusCategory(in.statusCode); ok {
		return classifiedDetail(cat, in.statusCode, in.message)
	}
	textStatus := explicitHTTPStatus(in.lower)
	if cat, ok := permanentStatusCategory(textStatus); ok {
		return classifiedDetail(cat, textStatus, in.message)
	}
	if strings.Contains(in.lower, "session not found") {
		return classifiedDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, in.statusCode, in.message)
	}
	if detail := permanentTextDetail(in.lower, in.message); detail != nil {
		return detail
	}
	if detail := configValidationDetail(in.lower, in.message); detail != nil {
		return detail
	}
	if isPermanentText4xx(textStatus) {
		return classifiedDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, textStatus, in.message)
	}
	status := in.statusCode
	if status == 0 {
		status = textStatus
	}
	cat := categoryFromStatusAndMessage(status, in.lower)
	if status == 0 {
		status = defaultStatusForCategory(cat)
	}
	return &harnessv1.ErrorDetail{
		Category:       cat,
		HttpStatusCode: status,
		Message:        in.message,
	}
}

func classifiedDetail(cat harnessv1.ErrorCategory, status int32, message string) *harnessv1.ErrorDetail {
	if status == 0 {
		status = defaultStatusForCategory(cat)
	}
	return &harnessv1.ErrorDetail{
		Category:       cat,
		HttpStatusCode: status,
		Message:        message,
	}
}

func structuredHTTPStatus(err error) int32 {
	var statusProvider interface{ HTTPStatusCode() int }
	if errors.As(err, &statusProvider) {
		if code := statusProvider.HTTPStatusCode(); code > 0 {
			return int32(code)
		}
	}
	return 0
}

func typedErrorCategory(errType string) (harnessv1.ErrorCategory, bool) {
	switch strings.ToLower(strings.TrimSpace(errType)) {
	case "rate_limit":
		return harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT, true
	case "authentication":
		return harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION, true
	case "authorization":
		return harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION, true
	case "quota":
		return harnessv1.ErrorCategory_ERROR_CATEGORY_QUOTA, true
	case "context_limit":
		return harnessv1.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT, true
	case "unsupported_capability":
		return harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY, true
	default:
		return harnessv1.ErrorCategory_ERROR_CATEGORY_UNSPECIFIED, false
	}
}

func permanentStatusCategory(status int32) (harnessv1.ErrorCategory, bool) {
	switch status {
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

func permanentTextDetail(lower, message string) *harnessv1.ErrorDetail {
	switch {
	case strings.Contains(lower, "authentication"),
		strings.Contains(lower, "unauthorized"),
		strings.Contains(lower, "invalid api key"):
		return classifiedDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION, 0, message)
	case strings.Contains(lower, "authorization"),
		strings.Contains(lower, "forbidden"):
		return classifiedDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION, 0, message)
	case strings.Contains(lower, "rate_limit"),
		strings.Contains(lower, "rate limit"),
		strings.Contains(lower, "too many requests"):
		return classifiedDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT, 0, message)
	case strings.Contains(lower, "quota"),
		strings.Contains(lower, "insufficient_quota"):
		return classifiedDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_QUOTA, 0, message)
	}
	return nil
}

func configValidationDetail(lower, message string) *harnessv1.ErrorDetail {
	if !isOutputTokenConfigMessage(lower) &&
		!isParameterValidationMessage(lower) &&
		!strings.Contains(lower, "unsupported") {
		return nil
	}
	if strings.Contains(lower, "unsupported") {
		return &harnessv1.ErrorDetail{
			Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
			HttpStatusCode: 400,
			Message:        message,
		}
	}
	return &harnessv1.ErrorDetail{
		Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
		HttpStatusCode: 400,
		Message:        message,
	}
}

func categoryFromStatusAndMessage(statusCode int32, lowerMsg string) harnessv1.ErrorCategory {
	if statusCode == 0 {
		statusCode = explicitHTTPStatus(lowerMsg)
	}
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
		strings.Contains(lowerMsg, "invalid api key"):
		return harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION
	case strings.Contains(lowerMsg, "authorization") ||
		strings.Contains(lowerMsg, "forbidden"):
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
	if status := explicitHTTPStatus(lowerMsg); status == 408 || status >= 500 {
		return true
	}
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
