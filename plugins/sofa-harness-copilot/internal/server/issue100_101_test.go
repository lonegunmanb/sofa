package server

import (
	"errors"
	"strings"
	"testing"

	sdk "github.com/github/copilot-sdk/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

func TestIssue100CopilotOutputTruncationClassification(t *testing.T) {
	t.Parallel()

	positive := []string{
		"max_output_tokens limit reached",
		"response truncated: max_output_tokens exceeded",
		"output token limit reached",
		"output tokens limit exceeded",
		"stop_reason: max_tokens",
		"finish_reason: length",
		"reason: max_tokens",
		`{"finish_reason":"length"}`,
		"finish_reason_max_tokens",
		"stop_reason_max_tokens",
	}
	for _, message := range positive {
		detail := classifyError(errors.New(message))
		require.NotNil(t, detail, message)
		assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, detail.GetCategory(), message)
		assert.Equal(t, int32(0), detail.GetHttpStatusCode(), message)
		assert.Equal(t, message, detail.GetMessage(), message)
	}

	code500 := int32(500)
	upstreamCases := []struct {
		name string
		err  error
	}{
		{
			name: "modelCallError status 500",
			err: &modelCallError{
				data: sdk.SessionErrorData{
					ErrorType:  "query",
					StatusCode: &code500,
					Message:    "max_output_tokens limit reached",
				},
				err: errors.New("http 500"),
			},
		},
		{
			name: "modelCallError context_limit type",
			err: &modelCallError{
				data: sdk.SessionErrorData{
					ErrorType:  "context_limit",
					StatusCode: &code500,
					Message:    "output token limit reached",
				},
				err: errors.New("context_limit"),
			},
		},
	}
	for _, tc := range upstreamCases {
		t.Run(tc.name, func(t *testing.T) {
			detail := classifyError(tc.err)
			require.NotNil(t, detail)
			assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, detail.GetCategory())
			assert.Equal(t, int32(0), detail.GetHttpStatusCode())
		})
	}

	sessionDetail := classifySessionErrorData(&sdk.SessionErrorData{
		ErrorType:  "context_limit",
		StatusCode: &code500,
		Message:    "stop_reason: max_tokens",
	})
	require.NotNil(t, sessionDetail)
	assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, sessionDetail.GetCategory())
	assert.Equal(t, int32(0), sessionDetail.GetHttpStatusCode())

	configErrors := []string{
		"unsupported parameter max_output_tokens",
		"invalid value for max_output_tokens",
		"max_output_tokens must be between 1 and 4096",
		"unknown parameter max_output_tokens",
		"unrecognized field max_output_tokens",
	}
	for _, message := range configErrors {
		assert.False(t, isOutputTruncatedMessage(strings.ToLower(message)), message)
	}

	code400 := int32(400)
	for _, message := range configErrors {
		detail := classifyError(&modelCallError{
			data: sdk.SessionErrorData{ErrorType: "query", StatusCode: &code400, Message: message},
			err:  errors.New("http 400"),
		})
		require.NotNil(t, detail, message)
		assert.False(t, detail.GetCategory() == harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL &&
			detail.GetHttpStatusCode() == 0, message)
		assert.Equal(t, int32(400), detail.GetHttpStatusCode(), message)

		statusless := classifyError(errors.New(message))
		require.NotNil(t, statusless, message)
		assert.False(t, statusless.GetCategory() == harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL &&
			statusless.GetHttpStatusCode() == 0, message)
		assert.Equal(t, int32(400), statusless.GetHttpStatusCode(), message)
	}
}

func TestIssue100CopilotTruncationReasonBoundariesAndOutputContext(t *testing.T) {
	t.Parallel()

	code503 := int32(503)
	positive := []string{
		"provider ended early finish_reason: length",
		"model stopped stop_reason = 'max_tokens'",
	}
	for _, message := range positive {
		assert.True(t, isOutputTruncatedMessage(strings.ToLower(message)), message)
		err := &modelCallError{
			data: sdk.SessionErrorData{ErrorType: "query", Message: message, StatusCode: &code503},
			err:  errors.New("http 503"),
		}
		for _, detail := range []*harnessv1.ErrorDetail{
			classifyError(err),
			classifySessionErrorData(&sdk.SessionErrorData{
				ErrorType: "query", Message: message, StatusCode: &code503,
			}),
		} {
			require.NotNil(t, detail, message)
			assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, detail.GetCategory(), message)
			assert.Equal(t, int32(0), detail.GetHttpStatusCode(), message)
			assert.Equal(t, message, detail.GetMessage(), message)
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
		assert.False(t, isOutputTruncatedMessage(strings.ToLower(tc.message)), tc.message)
		for _, detail := range []*harnessv1.ErrorDetail{
			classifyError(errors.New(tc.message)),
			classifySessionErrorData(&sdk.SessionErrorData{ErrorType: "query", Message: tc.message}),
		} {
			require.NotNil(t, detail, tc.message)
			assert.Equal(t, tc.cat, detail.GetCategory(), tc.message)
			assert.Equal(t, tc.status, detail.GetHttpStatusCode(), tc.message)
			assert.Equal(t, tc.message, detail.GetMessage(), tc.message)
		}
	}
}

func TestIssue101CopilotTransientMidStreamDisconnects(t *testing.T) {
	t.Parallel()

	transient := []string{
		"stream disconnected before completion: Upstream request failed",
		"Upstream request failed",
		"connection closed",
		"broken pipe",
		"bad gateway",
		"service unavailable",
	}
	for _, message := range transient {
		detail := classifyError(errors.New(message))
		require.NotNil(t, detail, message)
		assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT, detail.GetCategory(), message)
		assert.Equal(t, int32(503), detail.GetHttpStatusCode(), message)
	}

	sessionDetail := classifySessionErrorData(&sdk.SessionErrorData{
		ErrorType: "query",
		Message:   "stream disconnected before completion: Upstream request failed",
	})
	require.NotNil(t, sessionDetail)
	assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT, sessionDetail.GetCategory())
	assert.Equal(t, int32(503), sessionDetail.GetHttpStatusCode())

	code401 := int32(401)
	code400 := int32(400)
	permanent := []struct {
		name string
		err  error
		cat  harnessv1.ErrorCategory
		code int32
	}{
		{
			name: "authentication wins",
			err: &modelCallError{
				data: sdk.SessionErrorData{ErrorType: "authentication", StatusCode: &code401, Message: "stream disconnected"},
				err:  errors.New("auth"),
			},
			cat:  harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION,
			code: 401,
		},
		{
			name: "400 client error is not transient",
			err: &modelCallError{
				data: sdk.SessionErrorData{
					ErrorType:  "query",
					StatusCode: &code400,
					Message:    "invalid value: stream disconnected before completion: Upstream request failed",
				},
				err: errors.New("400"),
			},
			cat:  harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			code: 400,
		},
		{
			name: "output truncation wins over disconnect",
			err:  errors.New("max_output_tokens truncated: stream disconnected"),
			cat:  harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			code: 0,
		},
	}
	for _, tc := range permanent {
		t.Run(tc.name, func(t *testing.T) {
			detail := classifyError(tc.err)
			require.NotNil(t, detail)
			assert.Equal(t, tc.cat, detail.GetCategory())
			assert.Equal(t, tc.code, detail.GetHttpStatusCode())
		})
	}
}

func TestIssue101CopilotPermanentStatusAndConfigGuardDisconnectRetry(t *testing.T) {
	t.Parallel()

	textCases := []struct {
		message string
		status  int32
	}{
		{message: "HTTP 422 Unprocessable Entity: upstream request failed", status: 422},
		{message: "HTTP 400: bad gateway", status: 400},
	}
	for _, tc := range textCases {
		for _, detail := range []*harnessv1.ErrorDetail{
			classifyError(errors.New(tc.message)),
			classifySessionErrorData(&sdk.SessionErrorData{ErrorType: "query", Message: tc.message}),
			classifyError(&modelCallError{
				data: sdk.SessionErrorData{ErrorType: "query", Message: tc.message},
				err:  errors.New(tc.message),
			}),
		} {
			require.NotNil(t, detail, tc.message)
			assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, detail.GetCategory(), tc.message)
			assert.Equal(t, tc.status, detail.GetHttpStatusCode(), tc.message)
			assert.Equal(t, tc.message, detail.GetMessage(), tc.message)
		}
	}

	code503 := int32(503)
	configCases := []struct {
		message string
		cat     harnessv1.ErrorCategory
	}{
		{
			message: "unsupported parameter max_output_tokens: stream disconnected",
			cat:     harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
		},
		{
			message: "invalid value for the requested parameter: broken pipe",
			cat:     harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
		},
	}
	for _, tc := range configCases {
		for _, detail := range []*harnessv1.ErrorDetail{
			classifySessionErrorData(&sdk.SessionErrorData{
				ErrorType: "query", StatusCode: &code503, Message: tc.message,
			}),
			classifyError(&modelCallError{
				data: sdk.SessionErrorData{
					ErrorType: "query", StatusCode: &code503, Message: tc.message,
				},
				err: errors.New(tc.message),
			}),
		} {
			require.NotNil(t, detail, tc.message)
			assert.Equal(t, tc.cat, detail.GetCategory(), tc.message)
			assert.Equal(t, int32(400), detail.GetHttpStatusCode(), tc.message)
			assert.Equal(t, tc.message, detail.GetMessage(), tc.message)
		}
	}
}

func TestIssue100CopilotStructuredAuthBeatsConfigHeuristic(t *testing.T) {
	t.Parallel()

	const message = "invalid value for max_output_tokens; upstream request failed"
	code401 := int32(401)
	for _, detail := range []*harnessv1.ErrorDetail{
		classifySessionErrorData(&sdk.SessionErrorData{
			ErrorType: "query", StatusCode: &code401, Message: message,
		}),
		classifyError(&modelCallError{
			data: sdk.SessionErrorData{
				ErrorType: "query", StatusCode: &code401, Message: message,
			},
			err: errors.New(message),
		}),
	} {
		require.NotNil(t, detail)
		assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION, detail.GetCategory())
		assert.Equal(t, int32(401), detail.GetHttpStatusCode())
		assert.Equal(t, message, detail.GetMessage())
	}
}

func TestIssue100CopilotRound2TruncationBoundariesAndNumericPrecedence(t *testing.T) {
	t.Parallel()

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
			message: "rate_limit exceeded for request with max_output_tokens",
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
		assert.False(t, isOutputTruncatedMessage(strings.ToLower(tc.message)), tc.message)
		details := []*harnessv1.ErrorDetail{
			classifyError(errors.New(tc.message)),
			classifySessionErrorData(&sdk.SessionErrorData{ErrorType: "query", Message: tc.message}),
			classifyError(&modelCallError{
				data: sdk.SessionErrorData{ErrorType: "query", Message: tc.message},
				err:  errors.New(tc.message),
			}),
		}
		for _, detail := range details {
			require.NotNil(t, detail, tc.message)
			assert.Equal(t, tc.cat, detail.GetCategory(), tc.message)
			assert.Equal(t, tc.status, detail.GetHttpStatusCode(), tc.message)
			assert.Equal(t, tc.message, detail.GetMessage(), tc.message)
		}
	}

	const leadingTokens = "429 tokens generated; max_output_tokens limit reached"
	assert.True(t, isOutputTruncatedMessage(strings.ToLower(leadingTokens)))
	for _, detail := range []*harnessv1.ErrorDetail{
		classifyError(errors.New(leadingTokens)),
		classifySessionErrorData(&sdk.SessionErrorData{ErrorType: "query", Message: leadingTokens}),
	} {
		require.NotNil(t, detail)
		assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, detail.GetCategory())
		assert.Equal(t, int32(0), detail.GetHttpStatusCode())
		assert.Equal(t, leadingTokens, detail.GetMessage())
	}
}

func TestIssue101CopilotText422WithWrapper503(t *testing.T) {
	t.Parallel()

	const message = "HTTP 422 Unprocessable Entity: upstream request failed"
	code503 := int32(503)
	for _, detail := range []*harnessv1.ErrorDetail{
		classifySessionErrorData(&sdk.SessionErrorData{
			ErrorType: "query", StatusCode: &code503, Message: message,
		}),
		classifyError(&modelCallError{
			data: sdk.SessionErrorData{
				ErrorType: "query", StatusCode: &code503, Message: message,
			},
			err: errors.New(message),
		}),
	} {
		require.NotNil(t, detail)
		assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, detail.GetCategory())
		assert.Equal(t, int32(422), detail.GetHttpStatusCode())
		assert.Equal(t, message, detail.GetMessage())
	}
}

func TestCopilotLegacySessionErrorPrecedence(t *testing.T) {
	t.Parallel()

	const message = "session not found: unrecognized session ID"
	errData := sdk.SessionErrorData{
		ErrorType: "authentication",
		Message:   message,
	}
	detail := classifyError(&modelCallError{data: errData})
	require.NotNil(t, detail)
	assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, detail.GetCategory())
	assert.Equal(t, int32(404), detail.GetHttpStatusCode())
	assert.Equal(t, message, detail.GetMessage())

	sessionDetail := classifySessionErrorData(&errData)
	require.NotNil(t, sessionDetail)
	assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION, sessionDetail.GetCategory())
	assert.Equal(t, int32(401), sessionDetail.GetHttpStatusCode())
	assert.Equal(t, message, sessionDetail.GetMessage())
}
