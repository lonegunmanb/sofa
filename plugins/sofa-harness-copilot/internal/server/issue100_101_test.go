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
