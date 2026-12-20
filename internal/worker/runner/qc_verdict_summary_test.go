package runner

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/session"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
)

func TestBuildAndParseQCRoundVerdictSummary(t *testing.T) {
	t.Parallel()
	verdict := session.QCVerdict{Decision: " Revise ", Summary: "  fix the bug  "}
	issues := []session.QCIssue{
		{ID: "qc-1", Criterion: "correctness", Code: "BUG", Message: "nil deref", Path: "a.go"},
		{ID: "qc-2", Criterion: "style", Code: "NIT", Severity: "suggestion", Message: "rename"},
		{ID: "qc-3", Criterion: "old", Code: "OLD", Message: "gone", Resolved: true},
	}
	summary := BuildQCRoundVerdictSummary(3, verdict, issues)

	assert.Equal(t, 3, summary.Round)
	assert.Equal(t, "revise", summary.Decision)
	assert.Equal(t, "fix the bug", summary.Summary)
	assert.Equal(t, 1, summary.BlockerCount, "empty severity defaults to blocker")
	assert.Equal(t, 1, summary.NitCount)
	require.Len(t, summary.Issues, 2, "resolved issues must be dropped")
	assert.Equal(t, "blocker", summary.Issues[0].Severity)
	assert.Equal(t, "suggestion", summary.Issues[1].Severity)
	assert.True(t, summary.Timestamp.IsZero(), "the pure builder must not read the wall clock")

	encoded, err := json.Marshal(summary)
	require.NoError(t, err)
	parsed, ok := ParseQCRoundVerdictSummary(string(encoded))
	require.True(t, ok)
	assert.Equal(t, summary.Round, parsed.Round)
	assert.Equal(t, summary.Decision, parsed.Decision)
	assert.Equal(t, summary.BlockerCount, parsed.BlockerCount)
	assert.Equal(t, summary.NitCount, parsed.NitCount)
	require.Len(t, parsed.Issues, 2)
}

func TestParseQCRoundVerdictSummaryRejectsInvalidPayloads(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"", "   ", "not-json", `{"round":1}`, `{"decision":"   "}`} {
		_, ok := ParseQCRoundVerdictSummary(raw)
		assert.False(t, ok, "payload %q must be rejected", raw)
	}
}

func TestEmitQCVerdictSummaryUsesSentinelKindAndJSONText(t *testing.T) {
	t.Parallel()
	var emitted []harnessruntime.Event
	st := &runState{
		req:     NodeExecutionRequest{OnEvent: func(ev harnessruntime.Event) { emitted = append(emitted, ev) }},
		qcRound: 2,
	}
	st.emitQCVerdictSummary(session.QCVerdict{Decision: "pass", Summary: "ok"}, []session.QCIssue{
		{ID: "qc-1", Criterion: "c", Code: "N", Severity: session.QCSeveritySuggestion, Message: "nit"},
	})
	require.Len(t, emitted, 1)
	assert.Equal(t, EventKindQCVerdictSummary, emitted[0].Kind)
	assert.Equal(t, QCVerdictSummaryKind, harnessEventKindName(emitted[0].Kind))
	assert.Equal(t, "qc", emitted[0].SessionRole)
	assert.Equal(t, 2, emitted[0].Round)

	parsed, ok := ParseQCRoundVerdictSummary(emitted[0].Text)
	require.True(t, ok)
	assert.Equal(t, "pass", parsed.Decision)
	assert.Equal(t, 0, parsed.BlockerCount)
	assert.Equal(t, 1, parsed.NitCount)
	assert.Equal(t, time.UTC, parsed.Timestamp.Location())
	assert.NotEmpty(t, parsed.VerdictID)
	assert.Equal(t, parsed.VerdictID, emitted[0].EventID)
}

func TestEmitQCVerdictSummaryAssignsDistinctProducerVerdictIDs(t *testing.T) {
	t.Parallel()
	var emitted []harnessruntime.Event
	st := &runState{
		req:     NodeExecutionRequest{OnEvent: func(ev harnessruntime.Event) { emitted = append(emitted, ev) }},
		qcRound: 1,
	}
	verdict := session.QCVerdict{Decision: "pass", Summary: "identical skip summary"}
	st.emitQCVerdictSummary(verdict, nil)
	st.emitQCVerdictSummary(verdict, nil)
	require.Len(t, emitted, 2)
	first, ok := ParseQCRoundVerdictSummary(emitted[0].Text)
	require.True(t, ok)
	second, ok := ParseQCRoundVerdictSummary(emitted[1].Text)
	require.True(t, ok)
	assert.NotEmpty(t, first.VerdictID)
	assert.NotEmpty(t, second.VerdictID)
	assert.NotEqual(t, first.VerdictID, second.VerdictID)
	assert.Equal(t, first.VerdictID, emitted[0].EventID)
	assert.Equal(t, second.VerdictID, emitted[1].EventID)
}
