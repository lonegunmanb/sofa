package server

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	sdk "github.com/github/copilot-sdk/go"
	"github.com/github/copilot-sdk/go/rpc"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClassifyErrorSanitizesInvalidUTF8(t *testing.T) {
	t.Parallel()

	got := classifyError(errors.New("rate limit exceeded: \xff\xfe"))
	require.NotNil(t, got)
	assert.Equal(t, harnessv2.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT, got.GetCategory())
	assert.Equal(t, int32(429), got.GetHttpStatusCode())
	assert.True(t, utf8.ValidString(got.GetMessage()))
	assert.Contains(t, got.GetMessage(), "rate limit exceeded:")
	assert.Contains(t, got.GetMessage(), "\uFFFD")

	status429 := int32(429)
	modelErr := &modelCallError{
		data: sdk.SessionErrorData{
			ErrorType:  "rate_limit",
			StatusCode: &status429,
			Message:    "upstream said: \xff\xfe",
		},
		err: errors.New("upstream said: \xff\xfe"),
	}
	got = classifyError(modelErr)
	require.NotNil(t, got)
	assert.Equal(t, harnessv2.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT, got.GetCategory())
	assert.Equal(t, int32(429), got.GetHttpStatusCode())
	assert.True(t, utf8.ValidString(got.GetMessage()))
	assert.Contains(t, got.GetMessage(), "\uFFFD")

	got = classifyError(errors.New("session not found \xff\xfe"))
	require.NotNil(t, got)
	assert.Equal(t, harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, got.GetCategory())
	assert.True(t, utf8.ValidString(got.GetMessage()))
}

func TestClassifySessionErrorDataSanitizesInvalidUTF8(t *testing.T) {
	t.Parallel()

	got := classifySessionErrorData(&sdk.SessionErrorData{
		ErrorType: "authentication",
		Message:   "invalid api key \xff\xfe",
	})
	require.NotNil(t, got)
	assert.Equal(t, harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION, got.GetCategory())
	assert.Equal(t, int32(401), got.GetHttpStatusCode())
	assert.True(t, utf8.ValidString(got.GetMessage()))
	assert.Contains(t, got.GetMessage(), "\uFFFD")
}

func TestReadMCPResourceSanitizesInvalidUTF8(t *testing.T) {
	t.Parallel()

	mime := "text/plain-\xff\xfe"
	text := "resource \xff\xfe"
	fc := &fakeSDKClient{session: &fakeSDKSession{
		id: "sess-mcp-utf8",
		mcpContents: []rpc.MCPResourceContent{{
			URI:      "doc://readme-\xff\xfe",
			MIMEType: &mime,
			Text:     &text,
			Meta:     map[string]any{"source-\xff": "docs-\xfe"},
		}},
	}}
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
	)
	client := startTestGRPCServer(t, srv)

	openResp, err := client.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
		SessionId: "sess-mcp-utf8",
		Model:     "gpt-5",
	})
	require.NoError(t, err)
	require.Nil(t, openResp.GetError())

	resp, err := client.ReadMCPResource(t.Context(), &harnessv2.ReadMCPResourceRequest{
		SessionId:  "sess-mcp-utf8",
		ServerName: "docs",
		Uri:        "doc://readme",
	})
	require.NoError(t, err)
	require.Nil(t, resp.GetError())
	require.Len(t, resp.GetContents(), 1)

	content := resp.GetContents()[0]
	assert.True(t, utf8.ValidString(content.GetUri()))
	assert.True(t, utf8.ValidString(content.GetMimeType()))
	assert.True(t, utf8.ValidString(content.GetText()))
	assert.Contains(t, content.GetUri(), "doc://readme-")
	assert.Contains(t, content.GetMimeType(), "text/plain-")
	assert.Contains(t, content.GetText(), "resource ")
	assert.Equal(t, map[string]string{"source-\uFFFD": "docs-\uFFFD"}, content.GetMeta())
	for key, value := range content.GetMeta() {
		assert.True(t, utf8.ValidString(key))
		assert.True(t, utf8.ValidString(value))
	}
}

func TestTruncateCommandPreviewSanitizesInvalidUTF8(t *testing.T) {
	t.Parallel()

	short := "echo \xff\xfe"
	got := truncateCommandPreview(short)
	assert.True(t, utf8.ValidString(got))
	assert.Contains(t, got, "echo ")
	assert.Contains(t, got, "\uFFFD")

	for offset := 1; offset <= 3; offset++ {
		prefix := strings.Repeat("a", maxCommandPreviewBytes-offset)
		got := truncateCommandPreview(prefix + "界tail")
		assert.True(t, utf8.ValidString(got), "offset=%d", offset)
		assert.LessOrEqual(t, len(got), maxCommandPreviewBytes, "offset=%d", offset)
		assert.NotContains(t, got, "\uFFFD", "offset=%d", offset)
		assert.True(t, strings.HasPrefix(got, prefix), "offset=%d", offset)
	}

	longInvalid := strings.Repeat("a", maxCommandPreviewBytes) + "\xff\xfe"
	got = truncateCommandPreview(longInvalid)
	assert.True(t, utf8.ValidString(got))
	assert.Equal(t, strings.Repeat("a", maxCommandPreviewBytes), got)
}

func TestSessionEventsSanitizeInvalidUTF8(t *testing.T) {
	t.Parallel()

	tel := newCopilotTelemetry(0, 0)
	warning := toProtoSessionEvents(sdk.SessionEvent{
		ID:   "ev-\xff",
		Data: &sdk.SessionWarningData{WarningType: "policy", Message: "warn \xff\xfe"},
	}, nil, tel, nil)
	require.Len(t, warning, 1)
	assert.True(t, utf8.ValidString(warning[0].GetEventId()))
	assert.True(t, utf8.ValidString(warning[0].GetText()))
	assert.Contains(t, warning[0].GetText(), "\uFFFD")

	subagent := toProtoSessionEvents(sdk.SessionEvent{
		ID: "ev-sub",
		Data: &sdk.SubagentFailedData{
			ToolCallID: "tc-\xff",
			AgentName:  "agent-\xfe",
			Error:      "failed \xff\xfe",
		},
	}, nil, tel, nil)
	require.Len(t, subagent, 1)
	assert.True(t, utf8.ValidString(subagent[0].GetToolCallId()))
	assert.True(t, utf8.ValidString(subagent[0].GetSubagentName()))
	assert.True(t, utf8.ValidString(subagent[0].GetErrorMessage()))
	assert.Contains(t, subagent[0].GetErrorMessage(), "\uFFFD")
}
