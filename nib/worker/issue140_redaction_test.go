package worker

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

func decodeSessionWarningText(t *testing.T, payload json.RawMessage) string {
	t.Helper()
	var decoded struct {
		Kind string `json:"kind"`
		Text string `json:"text"`
	}
	require.NoError(t, json.Unmarshal(payload, &decoded))
	require.Equal(t, "session_warning", decoded.Kind)
	return decoded.Text
}

func TestIssue140DiscreteSessionWarningsDoNotShareStreamingHoldback(t *testing.T) {
	t.Parallel()
	const secret = "http://192.168.71.9:1080"
	resolved := secrets.NewEmpty()
	resolved.AddRedactionValues([]string{secret})
	defer resolved.Clear()

	sink := &qc105EventSink{}
	scrubbing := newScrubbingEventSink(sink, resolved)

	payloads := []string{
		`{"kind":"session_warning","text":"consecutive zero-progress stall (attempt 2/10): escalating to plugin relaunch"}`,
		`{"kind":"session_warning","text":"stall watchdog triggered after 10m0s silence; aborting turn"}`,
		`{"kind":"session_warning","text":"retrying after error: dial ` + secret + ` timeout"}`,
	}
	for _, payload := range payloads {
		require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{
			Type:    "harness.session_warning",
			Payload: json.RawMessage(payload),
		}))
	}
	require.NoError(t, scrubbing.Finalize(context.Background()))

	require.Len(t, sink.events, len(payloads), "discrete warnings must not spawn synthetic stream tails")
	first := decodeSessionWarningText(t, sink.events[0].Payload)
	assert.True(t, strings.HasSuffix(first, "relaunch"), "first warning must not hold back trailing 'h': %q", first)
	assert.Equal(t, "consecutive zero-progress stall (attempt 2/10): escalating to plugin relaunch", first)
	second := decodeSessionWarningText(t, sink.events[1].Payload)
	assert.True(t, strings.HasPrefix(second, "stall watchdog triggered"), "second warning must not inherit held-back byte: %q", second)
	assert.Equal(t, "stall watchdog triggered after 10m0s silence; aborting turn", second)
	third := decodeSessionWarningText(t, sink.events[2].Payload)
	assert.Contains(t, third, redact.Placeholder)
	assert.NotContains(t, third, secret)
}

func TestIssue140StreamingDeltasStillRedactSplitSecrets(t *testing.T) {
	t.Parallel()
	const secret = "http://192.168.71.9:1080"
	half := len(secret) / 2
	resolved := secrets.NewEmpty()
	resolved.AddRedactionValues([]string{secret})
	defer resolved.Clear()

	sink := &qc105EventSink{}
	scrubbing := newScrubbingEventSink(sink, resolved)

	first, err := json.Marshal(map[string]any{
		"kind": "assistant_message_delta",
		"text": "prefix-" + secret[:half],
	})
	require.NoError(t, err)
	second, err := json.Marshal(map[string]any{
		"kind": "assistant_message_delta",
		"text": secret[half:] + "-suffix",
	})
	require.NoError(t, err)

	require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{
		Type:    "harness.assistant_message_delta",
		Payload: first,
	}))
	require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{
		Type:    "harness.assistant_message_delta",
		Payload: second,
	}))
	require.NoError(t, scrubbing.Finalize(context.Background()))

	var streamed strings.Builder
	for index, event := range sink.events {
		assert.True(t, json.Valid(event.Payload), "event %d must remain valid JSON: %s", index, event.Payload)
		assert.NotContains(t, string(event.Payload), secret)
		var decoded map[string]string
		require.NoError(t, json.Unmarshal(event.Payload, &decoded))
		streamed.WriteString(decoded["text"])
	}
	assert.Contains(t, streamed.String(), redact.Placeholder)
	assert.Contains(t, streamed.String(), "prefix-")
	assert.Contains(t, streamed.String(), "-suffix")
}

func TestIssue140InterleavedWarningPreservesStreamHoldback(t *testing.T) {
	t.Parallel()
	const secret = "http://192.168.71.9:1080"
	resolved := secrets.NewEmpty()
	resolved.AddRedactionValues([]string{secret})
	defer resolved.Clear()

	sink := &qc105EventSink{}
	scrubbing := newScrubbingEventSink(sink, resolved)

	firstDelta, err := json.Marshal(map[string]any{
		"kind": "assistant_message_delta",
		"text": "prefix-" + secret[:1],
	})
	require.NoError(t, err)
	warning, err := json.Marshal(map[string]any{
		"kind": "session_warning",
		"text": "stall watchdog triggered",
	})
	require.NoError(t, err)
	secondDelta, err := json.Marshal(map[string]any{
		"kind": "assistant_message_delta",
		"text": secret[1:] + "-suffix",
	})
	require.NoError(t, err)

	require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{
		Type:    "harness.assistant_message_delta",
		Payload: firstDelta,
	}))
	require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{
		Type:    "harness.session_warning",
		Payload: warning,
	}))
	require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{
		Type:    "harness.assistant_message_delta",
		Payload: secondDelta,
	}))
	require.NoError(t, scrubbing.Finalize(context.Background()))

	var streamed strings.Builder
	warnings := 0
	for index, event := range sink.events {
		payload := string(event.Payload)
		assert.True(t, json.Valid(event.Payload), "event %d must remain valid JSON: %s", index, payload)
		assert.NotContains(t, payload, secret)
		assert.NotContains(t, payload, "192.168.71.9")
		assert.NotContains(t, payload, "http://")
		switch event.Type {
		case "harness.assistant_message_delta":
			var decoded map[string]string
			require.NoError(t, json.Unmarshal(event.Payload, &decoded))
			streamed.WriteString(decoded["text"])
		case "harness.session_warning":
			warnings++
			assert.Equal(t, "stall watchdog triggered", decodeSessionWarningText(t, event.Payload))
		default:
			t.Fatalf("unexpected event type %q", event.Type)
		}
	}
	require.Equal(t, 1, warnings, "discrete warning must be emitted exactly once")
	assert.Equal(t, "prefix-"+redact.Placeholder+"-suffix", streamed.String())
}
