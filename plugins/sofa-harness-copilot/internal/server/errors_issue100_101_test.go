package server

import (
	"errors"
	"strings"
	"testing"

	sdk "github.com/github/copilot-sdk/go"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type issue100StatusError struct {
	status int
	msg    string
}

func (e issue100StatusError) Error() string       { return e.msg }
func (e issue100StatusError) HTTPStatusCode() int { return e.status }

func TestIssue100ClassifyOutputTruncation(t *testing.T) {
	t.Parallel()

	code500 := int32(500)
	code400 := int32(400)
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
		"context window exceeded: max_output_tokens limit reached",
		"stream disconnected: max_output_tokens limit reached",
	}
	for _, message := range positive {
		t.Run("classifyError/"+message, func(t *testing.T) {
			t.Parallel()
			detail := classifyError(errors.New(message))
			require.NotNil(t, detail)
			assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, detail.GetCategory())
			assert.Equal(t, int32(0), detail.GetHttpStatusCode())
			assert.True(t, strings.Contains(detail.GetMessage(), message))
		})
	}

	t.Run("modelCallError context_limit with 500", func(t *testing.T) {
		t.Parallel()
		err := &modelCallError{
			data: sdk.SessionErrorData{
				ErrorType:  "context_limit",
				StatusCode: &code500,
				Message:    "output token limit reached",
			},
			err: errors.New("context limit"),
		}
		detail := classifyError(err)
		require.NotNil(t, detail)
		assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, detail.GetCategory())
		assert.Equal(t, int32(0), detail.GetHttpStatusCode())
		assert.Contains(t, detail.GetMessage(), "output token limit reached")
	})

	t.Run("classifySessionErrorData context_limit with 500", func(t *testing.T) {
		t.Parallel()
		detail := classifySessionErrorData(&sdk.SessionErrorData{
			ErrorType:  "context_limit",
			StatusCode: &code500,
			Message:    "max_output_tokens exceeded",
		})
		require.NotNil(t, detail)
		assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, detail.GetCategory())
		assert.Equal(t, int32(0), detail.GetHttpStatusCode())
		assert.Contains(t, detail.GetMessage(), "max_output_tokens exceeded")
	})

	negative := []struct {
		name     string
		err      error
		wantCat  harnessv1.ErrorCategory
		wantCode int32
	}{
		{
			name:     "unsupported parameter",
			err:      errors.New("unsupported parameter: max_output_tokens"),
			wantCat:  harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
			wantCode: 400,
		},
		{
			name:     "invalid value with 400",
			err:      issue100StatusError{status: 400, msg: "invalid value for max_output_tokens: must be <= 4096"},
			wantCat:  harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantCode: 400,
		},
		{
			name:     "must be with 400",
			err:      issue100StatusError{status: 400, msg: "max_output_tokens must be a positive integer"},
			wantCat:  harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantCode: 400,
		},
		{
			name:     "unknown parameter with 400",
			err:      issue100StatusError{status: 400, msg: "unknown parameter: max_output_tokens"},
			wantCat:  harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantCode: 400,
		},
		{
			name:     "unrecognized field with 400",
			err:      issue100StatusError{status: 400, msg: "unrecognized field: max_output_tokens"},
			wantCat:  harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantCode: 400,
		},
	}
	for _, tc := range negative {
		t.Run("negative/"+tc.name, func(t *testing.T) {
			t.Parallel()
			detail := classifyError(tc.err)
			require.NotNil(t, detail)
			assert.Equal(t, tc.wantCat, detail.GetCategory())
			assert.Equal(t, tc.wantCode, detail.GetHttpStatusCode())
			assert.False(t, detail.GetCategory() == harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL && detail.GetHttpStatusCode() == 0,
				"config validation must not match the INTERNAL/0 truncation shape")
		})
	}

	t.Run("session error context_limit keeps config validation classification", func(t *testing.T) {
		t.Parallel()
		detail := classifySessionErrorData(&sdk.SessionErrorData{
			ErrorType:  "context_limit",
			StatusCode: &code400,
			Message:    "invalid value for max_output_tokens: must be <= 4096",
		})
		require.NotNil(t, detail)
		assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT, detail.GetCategory())
		assert.Equal(t, int32(400), detail.GetHttpStatusCode())
	})
}

func TestIssue101ClassifyTransientMidStreamDisconnect(t *testing.T) {
	t.Parallel()

	positive := []string{
		"stream disconnected before completion: Upstream request failed",
		"stream disconnected",
		"upstream request failed",
		"connection closed",
		"broken pipe",
		"bad gateway",
		"service unavailable",
	}
	for _, message := range positive {
		t.Run("classifyError/"+message, func(t *testing.T) {
			t.Parallel()
			detail := classifyError(errors.New(message))
			require.NotNil(t, detail)
			assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT, detail.GetCategory())
			assert.Equal(t, int32(503), detail.GetHttpStatusCode())
			assert.Contains(t, detail.GetMessage(), message)
		})
	}

	t.Run("session error stream disconnected", func(t *testing.T) {
		t.Parallel()
		detail := classifySessionErrorData(&sdk.SessionErrorData{
			ErrorType: "query",
			Message:   "stream disconnected before completion: Upstream request failed",
		})
		require.NotNil(t, detail)
		assert.Equal(t, harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT, detail.GetCategory())
		assert.Equal(t, int32(503), detail.GetHttpStatusCode())
	})

	negative := []struct {
		name     string
		err      error
		wantCat  harnessv1.ErrorCategory
		wantCode int32
	}{
		{
			name:     "auth wins",
			err:      errors.New("stream disconnected before completion: 401 Unauthorized"),
			wantCat:  harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION,
			wantCode: 401,
		},
		{
			name:     "authorization wins",
			err:      errors.New("stream disconnected before completion: 403 Forbidden"),
			wantCat:  harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION,
			wantCode: 403,
		},
		{
			name:     "bad request is not transient",
			err:      errors.New("stream disconnected before completion: 400 Bad Request"),
			wantCat:  harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantCode: 0,
		},
		{
			name:     "config invalid value is not transient",
			err:      errors.New("stream disconnected: invalid value for max_output_tokens"),
			wantCat:  harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantCode: 0,
		},
		{
			name:     "unsupported config is not transient",
			err:      errors.New("stream disconnected: unsupported parameter max_output_tokens"),
			wantCat:  harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
			wantCode: 400,
		},
		{
			name:     "truncation wins over transient",
			err:      errors.New("stream disconnected: max_output_tokens limit reached"),
			wantCat:  harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			wantCode: 0,
		},
	}
	for _, tc := range negative {
		t.Run("negative/"+tc.name, func(t *testing.T) {
			t.Parallel()
			detail := classifyError(tc.err)
			require.NotNil(t, detail)
			assert.NotEqual(t, harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT, detail.GetCategory())
			assert.Equal(t, tc.wantCat, detail.GetCategory())
			assert.Equal(t, tc.wantCode, detail.GetHttpStatusCode())
		})
	}
}
