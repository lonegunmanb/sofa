package runner

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

func decodeHarnessPayload(t *testing.T, payload any) tasktypes.TaskLogEvent {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	var decoded tasktypes.TaskLogEvent
	require.NoError(t, json.Unmarshal(raw, &decoded))
	return decoded
}

func TestHarnessEventPayloadPreservesRuntimeUsage(t *testing.T) {
	event := harnessruntime.Event{
		Kind:         harnessruntime.EventAssistantUsage,
		SessionRole:  "worker",
		Round:        2,
		SessionID:    "work-2",
		Model:        "model-2",
		Usage: &harnessruntime.TokenUsage{
			Model:            "usage-model",
			APICallID:        "call-1",
			InputTokens:      11,
			OutputTokens:     7,
			ReasoningTokens:  3,
			CacheReadTokens:  5,
			CacheWriteTokens: 9,
		},
	}
	decoded := decodeHarnessPayload(t, harnessEventPayloadFor(event, nil))
	assert.Equal(t, "worker", decoded.SessionRole)
	assert.Equal(t, 2, decoded.Round)
	assert.Equal(t, "work-2", decoded.SessionID)
	assert.Equal(t, "model-2", decoded.Model)
	require.NotNil(t, decoded.Usage)
	assert.Equal(t, "usage-model", decoded.Usage.Model)
	assert.Equal(t, "call-1", decoded.Usage.APICallID)
	assert.Equal(t, int64(11), decoded.Usage.InputTokens)
	assert.Equal(t, int64(7), decoded.Usage.OutputTokens)
	assert.Equal(t, int64(3), decoded.Usage.ReasoningTokens)
	assert.Equal(t, int64(5), decoded.Usage.CacheReadTokens)
	assert.Equal(t, int64(9), decoded.Usage.CacheWriteTokens)
}

func TestHarnessEventPayloadHandlesQCRoleAndNilUsage(t *testing.T) {
	qcEvent := harnessruntime.Event{
		Kind:        harnessruntime.EventAssistantUsage,
		SessionRole: "qc",
		Round:       4,
		SessionID:   "qc-4",
		Model:       "claude",
		Usage:       &harnessruntime.TokenUsage{InputTokens: 1, CacheReadTokens: 2},
	}
	qc := decodeHarnessPayload(t, harnessEventPayloadFor(qcEvent, nil))
	assert.Equal(t, "qc", qc.SessionRole)
	assert.Equal(t, "qc-4", qc.SessionID)
	require.NotNil(t, qc.Usage)
	assert.Equal(t, int64(2), qc.Usage.CacheReadTokens)

	noUsage := harnessEventPayloadFor(harnessruntime.Event{
		Kind: harnessruntime.EventAssistantMessage, SessionRole: "worker", Round: 1,
	}, nil)
	assert.Nil(t, noUsage.Usage)
	raw, err := json.Marshal(noUsage)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), `"usage"`)
}

func TestForwardHarnessEventsPreservesUsageIdentityAndScrubsSecrets(t *testing.T) {
	const secret = "model-secret-0123456789"
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) { return secret, key == "SOFA_LLM_KEY" },
	})
	resolved, err := resolver.Resolve(context.Background(),
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "worker.one"},
		[]model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}},
	)
	require.NoError(t, err)
	defer resolved.Clear()

	sink := &outcomeEventCapture{}
	emit, flush := forwardHarnessEvents(context.Background(), sink, resolved)
	require.NotNil(t, emit)
	emit(harnessruntime.Event{
		Kind:        harnessruntime.EventAssistantUsage,
		SessionRole: "worker",
		Round:       2,
		SessionID:   "work-2",
		Model:       "m-" + secret,
		Text:        "token " + secret,
		Usage: &harnessruntime.TokenUsage{
			Model:           "usage-" + secret,
			APICallID:       "call-" + secret,
			InputTokens:     11,
			CacheReadTokens: 5,
		},
	})
	flush()

	require.Len(t, sink.events, 1)
	assert.NotContains(t, string(sink.events[0].Payload), secret)
	decoded := decodeHarnessPayload(t, sink.events[0].Payload)
	assert.Equal(t, "work-2", decoded.SessionID)
	assert.NotContains(t, decoded.Model, secret)
	assert.Contains(t, decoded.Model, "[redacted]")
	assert.NotContains(t, decoded.Text, secret)
	require.NotNil(t, decoded.Usage)
	assert.Equal(t, int64(11), decoded.Usage.InputTokens)
	assert.Equal(t, int64(5), decoded.Usage.CacheReadTokens)
	assert.NotContains(t, decoded.Usage.Model, secret)
	assert.NotContains(t, decoded.Usage.APICallID, secret)
}
