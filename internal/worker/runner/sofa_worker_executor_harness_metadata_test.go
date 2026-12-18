package runner

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
)

type harnessMetadataScrubAccess struct{}

func (harnessMetadataScrubAccess) ValuesForScope(string) map[string]string { return nil }

func (harnessMetadataScrubAccess) Scrub(value string) string {
	return strings.ReplaceAll(value, "topsecret", "[redacted]")
}

func (harnessMetadataScrubAccess) ScrubStreamChunk(raw []byte) (string, []byte) {
	return string(raw), nil
}

func TestHarnessEventPayloadForwardsSessionRuntimeMetadataAndClonesUsage(t *testing.T) {
	usage := &harnessruntime.TokenUsage{
		Model:            "gpt-5",
		APICallID:        "call-1",
		InputTokens:      11,
		OutputTokens:     4,
		ReasoningTokens:  2,
		CacheReadTokens:  1,
		CacheWriteTokens: 3,
	}
	payload := harnessEventPayloadFor(harnessruntime.Event{
		Kind:        harnessruntime.EventAssistantUsage,
		SessionRole: "worker",
		Round:       2,
		SessionID:   "sess-1",
		Model:       "gpt-5",
		Usage:       usage,
	}, nil)

	assert.Equal(t, "worker", payload.SessionRole)
	assert.Equal(t, 2, payload.Round)
	assert.Equal(t, "sess-1", payload.SessionID)
	assert.Equal(t, "gpt-5", payload.Model)
	require.NotNil(t, payload.Usage)
	assert.Equal(t, *usage, *payload.Usage)

	usage.InputTokens = 999
	assert.Equal(t, int64(11), payload.Usage.InputTokens, "usage must be copied before leaving the event callback")
}

func TestHarnessEventPayloadScrubsSessionMetadata(t *testing.T) {
	payload := harnessEventPayloadFor(harnessruntime.Event{
		Kind:        harnessruntime.EventAssistantUsage,
		SessionRole: "worker",
		SessionID:   "sess-topsecret",
		Model:       "model-topsecret",
		Usage:       &harnessruntime.TokenUsage{InputTokens: 1},
	}, harnessMetadataScrubAccess{})

	assert.Equal(t, "sess-[redacted]", payload.SessionID)
	assert.Equal(t, "model-[redacted]", payload.Model)
}
