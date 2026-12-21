package thinkingproxy

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue146ReportUpstreamErrorScrubsBeforeTruncation(t *testing.T) {
	t.Parallel()

	const secret = "issue146-proxy-boundary-secret-abcdefghijklmnopqrstuvwxyz"
	var got string
	server := &proxyServer{
		scrubWarning: func(text string) string {
			return strings.ReplaceAll(text, secret, "[REDACTED]")
		},
		onUpstreamError: func(msg string) {
			got = msg
		},
	}

	msg := strings.Repeat("a", 480) + secret + strings.Repeat("b", 100)
	server.reportUpstreamError(msg)

	require.NotEmpty(t, got)
	assert.LessOrEqual(t, len(got), maxUpstreamErrorMessageSize)
	assert.Contains(t, got, "[REDACTED]")
	assert.NotContains(t, got, secret[:16], "a credential spanning the truncation boundary must not leak a fragment")
	assert.True(t, strings.HasSuffix(got, "…"), "the scrubbed diagnostic should still be truncated")
}
