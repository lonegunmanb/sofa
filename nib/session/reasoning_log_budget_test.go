package session

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReasoningLogGate_40kDeltas20MiBPreserves100PercentToolLogs(t *testing.T) {
	const (
		deltaCount     = 40000
		deltaBytes     = 550
		cycles         = 100
		deltasPerCycle = deltaCount / cycles
	)
	gate := NewReasoningLogGate(ReasoningLogGateConfig{})
	var emitted []runtime.Event
	emit := func(ev runtime.Event) {
		emitted = append(emitted, ev)
	}

	deltaText := strings.Repeat("r", deltaBytes)
	shellText := strings.Repeat("o", 4*1024)
	messageText := strings.Repeat("m", 2*1024)
	for cycle := 0; cycle < cycles; cycle++ {
		for i := 0; i < deltasPerCycle; i++ {
			gate.Process(runtime.Event{
				EventID:     fmt.Sprintf("reason-%d-%d", cycle, i),
				Kind:        runtime.EventAssistantReasoningDelta,
				MessageID:   "assistant-message-1",
				Text:        deltaText,
				SessionRole: "worker",
				Round:       1,
				SessionID:   "session-1",
			}, emit)
		}
		gate.Process(runtime.Event{
			EventID:     fmt.Sprintf("tool-start-%d", cycle),
			Kind:        runtime.EventToolExecutionStart,
			ToolCallID:  fmt.Sprintf("call-%d", cycle),
			ToolName:    "shell",
			SessionRole: "worker",
			Round:       1,
			SessionID:   "session-1",
		}, emit)
		gate.Process(runtime.Event{
			EventID:     fmt.Sprintf("tool-output-%d", cycle),
			Kind:        runtime.EventToolShellOutput,
			ToolCallID:  fmt.Sprintf("call-%d", cycle),
			Text:        shellText,
			SessionRole: "worker",
			Round:       1,
			SessionID:   "session-1",
		}, emit)
		gate.Process(runtime.Event{
			EventID:     fmt.Sprintf("tool-complete-%d", cycle),
			Kind:        runtime.EventToolExecutionComplete,
			ToolCallID:  fmt.Sprintf("call-%d", cycle),
			ToolName:    "shell",
			SessionRole: "worker",
			Round:       1,
			SessionID:   "session-1",
		}, emit)
		gate.Process(runtime.Event{
			EventID:     fmt.Sprintf("assistant-message-%d", cycle),
			Kind:        runtime.EventAssistantMessage,
			Text:        messageText,
			SessionRole: "worker",
			Round:       1,
			SessionID:   "session-1",
		}, emit)
	}
	gate.Flush(emit)

	var (
		reasoningEvents int
		reasoningBytes  int64
		warnings        []runtime.Event
		toolStarts      int
		shellOutputs    int
		toolCompletes   int
		assistantMsgs   int
		lastNonReason   runtime.Event
	)
	for _, ev := range emitted {
		switch ev.Kind {
		case runtime.EventAssistantReasoningDelta:
			reasoningEvents++
			reasoningBytes += int64(len(ev.Text))
		case runtime.EventSessionWarning:
			warnings = append(warnings, ev)
		case runtime.EventToolExecutionStart:
			toolStarts++
			lastNonReason = ev
		case runtime.EventToolShellOutput:
			shellOutputs++
			lastNonReason = ev
		case runtime.EventToolExecutionComplete:
			toolCompletes++
			lastNonReason = ev
		case runtime.EventAssistantMessage:
			assistantMsgs++
			lastNonReason = ev
		}
	}

	assert.LessOrEqual(t, reasoningEvents, 1100, "4 KiB coalescing must compress 40k deltas below 1,100 events")
	assert.LessOrEqual(t, reasoningBytes, int64(DefaultMaxReasoningLogBytes), "reasoning text must stay within the 4 MiB sub-quota")
	require.Len(t, warnings, 1, "exactly one observable truncation warning must be emitted")
	assert.True(t, strings.HasPrefix(warnings[0].Text, ReasoningTruncatedPrefix), "warning must carry the stable prefix: %q", warnings[0].Text)
	assert.Equal(t, 100, toolStarts, "all tool starts must survive")
	assert.Equal(t, 100, shellOutputs, "all shell outputs must survive")
	assert.Equal(t, 100, toolCompletes, "all tool completions must survive")
	assert.Equal(t, 100, assistantMsgs, "all assistant messages must survive")
	assert.Equal(t, "assistant-message-99", lastNonReason.EventID, "trailing events after exhaustion must flush in order")
}

func TestReasoningLogGate_StrictOrderingBeforeToolStart(t *testing.T) {
	gate := NewReasoningLogGate(ReasoningLogGateConfig{})
	var emitted []runtime.Event
	emit := func(ev runtime.Event) {
		emitted = append(emitted, ev)
	}

	reasoning := strings.Repeat("r", 500)
	gate.Process(runtime.Event{
		Kind:        runtime.EventAssistantReasoningDelta,
		MessageID:   "m1",
		Text:        reasoning,
		SessionRole: "worker",
		Round:       1,
		SessionID:   "sess-1",
	}, emit)
	gate.Process(runtime.Event{
		EventID:     "tool-start-1",
		Kind:        runtime.EventToolExecutionStart,
		ToolCallID:  "call-1",
		ToolName:    "shell",
		SessionRole: "worker",
		Round:       1,
		SessionID:   "sess-1",
	}, emit)

	require.Len(t, emitted, 2, "the buffered reasoning tail must flush before the tool event")
	assert.Equal(t, runtime.EventAssistantReasoningDelta, emitted[0].Kind)
	assert.Equal(t, reasoning, emitted[0].Text)
	assert.Equal(t, runtime.EventToolExecutionStart, emitted[1].Kind)
	assert.Equal(t, "tool-start-1", emitted[1].EventID)
}

func TestReasoningLogGate_TruncatesOnUTF8BoundaryAndWarnsOnce(t *testing.T) {
	gate := NewReasoningLogGate(ReasoningLogGateConfig{CoalesceBytes: 1024, MaxBytes: 6})
	var emitted []runtime.Event
	emit := func(ev runtime.Event) {
		emitted = append(emitted, ev)
	}

	gate.Process(runtime.Event{
		Kind:        runtime.EventAssistantReasoningDelta,
		MessageID:   "m1",
		Text:        "é",
		SessionRole: "worker",
		Round:       1,
		SessionID:   "sess-1",
	}, emit)
	gate.Process(runtime.Event{
		Kind:        runtime.EventAssistantReasoningDelta,
		MessageID:   "m1",
		Text:        "😀ab",
		SessionRole: "worker",
		Round:       1,
		SessionID:   "sess-1",
	}, emit)
	gate.Process(runtime.Event{
		Kind:        runtime.EventAssistantReasoningDelta,
		MessageID:   "m1",
		Text:        "z",
		SessionRole: "worker",
		Round:       1,
		SessionID:   "sess-1",
	}, emit)
	gate.Process(runtime.Event{
		EventID:     "tool-after-quota",
		Kind:        runtime.EventToolExecutionStart,
		SessionRole: "worker",
		Round:       1,
		SessionID:   "sess-1",
	}, emit)
	gate.Flush(emit)

	var reasoningText strings.Builder
	var warnings []runtime.Event
	for _, ev := range emitted {
		if ev.Kind == runtime.EventAssistantReasoningDelta {
			reasoningText.WriteString(ev.Text)
		}
		if ev.Kind == runtime.EventSessionWarning {
			warnings = append(warnings, ev)
		}
	}
	assert.Equal(t, "é😀", reasoningText.String(), "the truncated prefix must keep complete UTF-8 characters only")
	assert.LessOrEqual(t, len(reasoningText.String()), 6)
	require.Len(t, warnings, 1, "only one truncation warning may be emitted")
	assert.Equal(t, runtime.EventToolExecutionStart, emitted[len(emitted)-1].Kind, "non-reasoning events continue after quota exhaustion")
}

func TestReasoningLogGate_FlushesOnAttributionChangeAndScalesWithPrimaryMax(t *testing.T) {
	gate := NewReasoningLogGate(ReasoningLogGateConfig{PrimaryMax: 64 * 1024})
	var emitted []runtime.Event
	emit := func(ev runtime.Event) {
		emitted = append(emitted, ev)
	}

	gate.Process(runtime.Event{
		Kind:        runtime.EventAssistantReasoningDelta,
		MessageID:   "m1",
		Text:        "first",
		SessionRole: "worker",
		Round:       1,
		SessionID:   "sess-1",
	}, emit)
	gate.Process(runtime.Event{
		Kind:        runtime.EventAssistantReasoningDelta,
		MessageID:   "m2",
		Text:        "second",
		SessionRole: "worker",
		Round:       1,
		SessionID:   "sess-1",
	}, emit)

	require.Len(t, emitted, 1, "changing MessageID must flush the previous reasoning group")
	assert.Equal(t, "first", emitted[0].Text)

	gate.Flush(emit)
	require.Len(t, emitted, 2)
	assert.Equal(t, "second", emitted[1].Text)

	// PrimaryMax=64 KiB scales the default reasoning cap to 16 KiB.
	scaled := NewReasoningLogGate(ReasoningLogGateConfig{PrimaryMax: 64 * 1024})
	emitted = emitted[:0]
	chunk := strings.Repeat("x", 4*1024)
	for i := 0; i < 8; i++ {
		scaled.Process(runtime.Event{
			Kind:        runtime.EventAssistantReasoningDelta,
			MessageID:   "m1",
			Text:        chunk,
			SessionRole: "worker",
			Round:       1,
			SessionID:   "sess-1",
		}, emit)
	}
	scaled.Flush(emit)
	var reasoningBytes int64
	var warnings int
	for _, ev := range emitted {
		switch ev.Kind {
		case runtime.EventAssistantReasoningDelta:
			reasoningBytes += int64(len(ev.Text))
		case runtime.EventSessionWarning:
			warnings++
		}
	}
	assert.EqualValues(t, 16*1024, reasoningBytes, "reasoning sub-quota must scale to PrimaryMax/4")
	assert.Equal(t, 1, warnings, "the scaled sub-quota must emit exactly one warning")
}

func TestReasoningLogGate_PreservesUsageAcrossCoalescingAndExhaustion(t *testing.T) {
	gate := NewReasoningLogGate(ReasoningLogGateConfig{MaxBytes: 100, CoalesceBytes: 1024})
	var emitted []runtime.Event
	emit := func(ev runtime.Event) {
		emitted = append(emitted, ev)
	}

	meta := func(eventID, text, usageID string) runtime.Event {
		return runtime.Event{
			EventID:     eventID,
			Kind:        runtime.EventAssistantReasoningDelta,
			MessageID:   "msg-usage",
			Text:        text,
			Usage:       &runtime.TokenUsage{APICallID: usageID, InputTokens: 1, OutputTokens: 2},
			SessionRole: "worker",
			Round:       2,
			SessionID:   "sess-usage",
			Model:       "model-usage",
		}
	}

	gate.Process(meta("e0", "hello", "0"), emit)
	gate.Process(meta("e1", " world", "1"), emit)
	gate.Process(runtime.Event{
		EventID:     "e-empty",
		Kind:        runtime.EventAssistantReasoningDelta,
		MessageID:   "msg-usage",
		Usage:       &runtime.TokenUsage{APICallID: "empty", InputTokens: 1},
		SessionRole: "worker",
		Round:       2,
		SessionID:   "sess-usage",
		Model:       "model-usage",
	}, emit)
	gate.Process(meta("e2", strings.Repeat("x", 200), "2"), emit)
	gate.Process(meta("e3", "after-exhaust", "3"), emit)
	gate.Process(runtime.Event{
		EventID:     "tool-after",
		Kind:        runtime.EventToolExecutionStart,
		SessionRole: "worker",
		Round:       2,
		SessionID:   "sess-usage",
	}, emit)
	gate.Flush(emit)

	var (
		usageIDs        []string
		usageEventIDs   []string
		reasoningText   strings.Builder
		warnings        int
		reasoningEvents int
	)
	for _, ev := range emitted {
		if ev.Usage != nil {
			usageIDs = append(usageIDs, ev.Usage.APICallID)
			usageEventIDs = append(usageEventIDs, ev.EventID)
			assert.Equal(t, "worker", ev.SessionRole)
			assert.Equal(t, 2, ev.Round)
			assert.Equal(t, "sess-usage", ev.SessionID)
			assert.Equal(t, "model-usage", ev.Model)
		}
		if ev.Kind == runtime.EventAssistantReasoningDelta {
			reasoningEvents++
			reasoningText.WriteString(ev.Text)
		}
		if ev.Kind == runtime.EventSessionWarning {
			warnings++
		}
	}
	assert.Equal(t, []string{"0", "1", "empty", "2", "3"}, usageIDs,
		"every usage record must survive coalescing, empty text, and exhaustion in order")
	assert.Equal(t, []string{"e0", "e1", "e-empty", "e2", "e3"}, usageEventIDs,
		"usage events must retain the attribution of their originating delta")
	assert.Equal(t, "hello world"+strings.Repeat("x", 89), reasoningText.String(),
		"reasoning text must remain capped while usage metadata is preserved")
	assert.LessOrEqual(t, reasoningText.Len(), 100)
	assert.GreaterOrEqual(t, reasoningEvents, 2, "the first usage rides the text chunk and later usages stay separate")
	assert.Equal(t, 1, warnings, "exhaustion must still produce exactly one warning")
}

func TestReasoningLogGate_EncodedSizeCapsEscapedTextAndReservesWarning(t *testing.T) {
	escapedBytes := func(ev runtime.Event) int64 {
		size := int64(120)
		for i := 0; i < len(ev.Text); i++ {
			switch ev.Text[i] {
			case '<', '>', '&':
				size += 6
			default:
				size++
			}
		}
		return size
	}
	gate := NewReasoningLogGate(ReasoningLogGateConfig{
		PrimaryMax:  4096,
		EncodedSize: escapedBytes,
	})
	var emitted []runtime.Event
	emit := func(ev runtime.Event) {
		emitted = append(emitted, ev)
	}

	delta := strings.Repeat("<", 100)
	for i := 0; i < 100; i++ {
		gate.Process(runtime.Event{
			EventID:     fmt.Sprintf("escaped-%d", i),
			Kind:        runtime.EventAssistantReasoningDelta,
			MessageID:   "msg-escaped",
			Text:        delta,
			SessionRole: "worker",
			Round:       1,
			SessionID:   "sess-escaped",
		}, emit)
	}
	gate.Flush(emit)

	var (
		encodedTotal    int64
		textBytes       int64
		warnings        int
		reasoningEvents int
	)
	for _, ev := range emitted {
		encodedTotal += escapedBytes(ev)
		switch ev.Kind {
		case runtime.EventAssistantReasoningDelta:
			reasoningEvents++
			textBytes += int64(len(ev.Text))
		case runtime.EventSessionWarning:
			warnings++
		}
	}
	assert.Equal(t, 1, warnings, "escaped exhaustion must emit exactly one warning")
	assert.Equal(t, 1, reasoningEvents, "the encoded sub-quota should retain one truncated prefix chunk")
	assert.Greater(t, textBytes, int64(0))
	assert.Less(t, textBytes, int64(100*len(delta)), "escaped '<' expansion must trigger encoded truncation")
	assert.LessOrEqual(t, encodedTotal, int64(4096/4),
		"encoded framing, escaped text, and the warning must all fit inside PrimaryMax/4")
}

func TestReasoningLogGate_UsageOnlyOverflowRoutesToMetadataAndPreservesOrder(t *testing.T) {
	const maxBytes = int64(4096)
	var (
		primary      []runtime.Event
		metadata     []runtime.Event
		ordered      []runtime.Event
		primaryBytes int64
	)
	gate := NewReasoningLogGate(ReasoningLogGateConfig{
		CoalesceBytes: 1024,
		PrimaryMax:    maxBytes * 4,
		EncodedSize:   encodedTestEventBytes,
		EmitMetadata: func(ev runtime.Event) {
			metadata = append(metadata, ev)
			ordered = append(ordered, ev)
		},
	})
	emit := func(ev runtime.Event) {
		primary = append(primary, ev)
		ordered = append(ordered, ev)
		primaryBytes += encodedTestEventBytes(ev)
	}

	base := runtime.Event{
		MessageID:         "msg-usage-overflow",
		Kind:              runtime.EventAssistantReasoningDelta,
		SessionRole:       "worker",
		Round:             1,
		SessionID:         "sess-usage-overflow",
		Model:             "model-usage-overflow",
		TimestampUnixNano: 1,
	}
	first := base
	first.EventID = "usage-0"
	first.Text = testTextForEncodedSize(first, 3200)
	first.Usage = &runtime.TokenUsage{APICallID: "0", InputTokens: 1}
	gate.Process(first, emit)
	for i := 1; i <= 5; i++ {
		ev := base
		ev.EventID = fmt.Sprintf("usage-%d", i)
		ev.Usage = &runtime.TokenUsage{APICallID: fmt.Sprintf("%d", i), InputTokens: 1}
		gate.Process(ev, emit)
	}
	gate.Flush(emit)

	var usageIDs []string
	for _, ev := range ordered {
		if ev.Usage != nil {
			usageIDs = append(usageIDs, ev.Usage.APICallID)
		}
	}
	assert.LessOrEqual(t, primaryBytes, maxBytes,
		"usage-only reasoning records must not consume primary space beyond the sub-quota")
	assert.NotEmpty(t, metadata, "usage-only overflow must be routed to the metadata allowance")
	assert.Equal(t, []string{"0", "1", "2", "3", "4", "5"}, usageIDs,
		"every usage record must survive in order across primary and metadata emission")
}

func TestReasoningLogGate_WarningReservationAcrossAttributionChange(t *testing.T) {
	const maxBytes = int64(4096)
	var primaryBytes int64
	var primary []runtime.Event
	gate := NewReasoningLogGate(ReasoningLogGateConfig{
		PrimaryMax:  maxBytes * 4,
		EncodedSize: encodedTestEventBytes,
	})
	emit := func(ev runtime.Event) {
		primary = append(primary, ev)
		primaryBytes += encodedTestEventBytes(ev)
	}

	worker := runtime.Event{
		EventID:           "worker-chunk",
		Kind:              runtime.EventAssistantReasoningDelta,
		MessageID:         "worker-msg",
		SessionRole:       "worker",
		Round:             1,
		SessionID:         "w",
		Model:             "m",
		TimestampUnixNano: 1,
	}
	workerWarning := gate.truncationWarningEvent(worker)
	worker.Text = testTextForEncodedSize(worker, maxBytes-encodedTestEventBytes(workerWarning))
	gate.Process(worker, emit)

	qc := runtime.Event{
		EventID:           "qc-delta",
		Kind:              runtime.EventAssistantReasoningDelta,
		MessageID:         "qc-msg",
		SessionRole:       "qc",
		Round:             2,
		SessionID:         "123e4567-e89b-12d3-a456-426614174000",
		Model:             "deepseek-v4.1-flash-1214",
		Text:              strings.Repeat("q", 200),
		TimestampUnixNano: 2,
	}
	gate.Process(qc, emit)
	gate.Flush(emit)

	var warnings int
	for _, ev := range primary {
		if ev.Kind == runtime.EventSessionWarning {
			warnings++
		}
	}
	assert.LessOrEqual(t, primaryBytes, maxBytes,
		"a longer attribution warning must still fit inside the reserved reasoning sub-quota")
	assert.Equal(t, 1, warnings, "exactly one truncation warning must be emitted")
}

func TestReasoningLogGate_HugeAttributionWarningRoutesToMetadata(t *testing.T) {
	const maxBytes = int64(4096)
	var (
		primaryBytes int64
		metadata     []runtime.Event
	)
	gate := NewReasoningLogGate(ReasoningLogGateConfig{
		PrimaryMax:  maxBytes * 4,
		EncodedSize: encodedTestEventBytes,
		EmitMetadata: func(ev runtime.Event) {
			metadata = append(metadata, ev)
		},
	})
	emit := func(ev runtime.Event) {
		primaryBytes += encodedTestEventBytes(ev)
	}

	worker := runtime.Event{
		EventID:           "worker-fill",
		Kind:              runtime.EventAssistantReasoningDelta,
		MessageID:         "worker-msg",
		SessionRole:       "worker",
		Round:             1,
		SessionID:         "w",
		Model:             "m",
		TimestampUnixNano: 1,
	}
	worker.Text = testTextForEncodedSize(worker, maxBytes-1024)
	gate.Process(worker, emit)

	qc := runtime.Event{
		EventID:           "qc-huge-attribution",
		Kind:              runtime.EventAssistantReasoningDelta,
		MessageID:         "qc-msg",
		SessionRole:       "qc",
		Round:             2,
		SessionID:         strings.Repeat("q", 5000),
		Model:             "model-with-long-attribution",
		Text:              "tail",
		TimestampUnixNano: 2,
	}
	gate.Process(qc, emit)
	gate.Flush(emit)

	assert.LessOrEqual(t, primaryBytes, maxBytes,
		"an oversized warning must not consume primary reasoning headroom")
	require.Len(t, metadata, 1, "the oversized warning must be routed to the metadata allowance")
	assert.Equal(t, runtime.EventSessionWarning, metadata[0].Kind)
	assert.True(t, strings.HasPrefix(metadata[0].Text, ReasoningTruncatedPrefix))
}

func encodedTestEventBytes(ev runtime.Event) int64 {
	payload := struct {
		EventID     string              `json:"event_id,omitempty"`
		Kind        runtime.EventKind   `json:"kind"`
		Text        string              `json:"text,omitempty"`
		SessionRole string              `json:"session_role,omitempty"`
		Round       int                 `json:"round,omitempty"`
		SessionID   string              `json:"session_id,omitempty"`
		Model       string              `json:"model,omitempty"`
		Usage       *runtime.TokenUsage `json:"usage,omitempty"`
	}{
		EventID:     ev.EventID,
		Kind:        ev.Kind,
		Text:        ev.Text,
		SessionRole: ev.SessionRole,
		Round:       ev.Round,
		SessionID:   ev.SessionID,
		Model:       ev.Model,
		Usage:       ev.Usage,
	}
	raw, _ := json.Marshal(payload)
	return int64(len(raw) + 1)
}

func testTextForEncodedSize(ev runtime.Event, target int64) string {
	ev.Text = ""
	emptySize := encodedTestEventBytes(ev)
	probe := ev
	probe.Text = "x"
	overhead := encodedTestEventBytes(probe) - emptySize - 1
	n := target - emptySize - overhead
	if n <= 0 {
		return ""
	}
	return strings.Repeat("w", int(n))
}
