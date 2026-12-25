package session

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConvergencePolicyDefaultsAndCustomQuotas(t *testing.T) {
	t.Parallel()

	t.Run("default schedule N=4", func(t *testing.T) {
		p := ConvergencePolicy{MaxQCRounds: 4}
		assert.Equal(t, 3, p.EffectiveFreezeRound())
		assert.False(t, p.IsFrozenRelRound(1))
		assert.False(t, p.IsFrozenRelRound(3))
		assert.True(t, p.IsFrozenRelRound(4))

		// Round 1 is unlimited.
		q1, lim1 := p.QuotaForRelRound(1)
		assert.False(t, lim1)
		assert.Equal(t, 0, q1)

		q2, lim2 := p.QuotaForRelRound(2)
		assert.True(t, lim2)
		assert.Equal(t, 2, q2)

		q3, lim3 := p.QuotaForRelRound(3)
		assert.True(t, lim3)
		assert.Equal(t, 1, q3)

		q4, lim4 := p.QuotaForRelRound(4)
		assert.True(t, lim4)
		assert.Equal(t, 0, q4)

		// Non-host tool caps: R1 uncapped (0), R2..F = 20, Frozen = 10.
		assert.Equal(t, 0, p.NonHostToolCapForRelRound(1, 0))
		assert.Equal(t, 20, p.NonHostToolCapForRelRound(2, 0))
		assert.Equal(t, 20, p.NonHostToolCapForRelRound(3, 0))
		assert.Equal(t, 10, p.NonHostToolCapForRelRound(4, 0))
		// Custom baseline 30 -> half is 15 in R2..F, 10 in frozen.
		assert.Equal(t, 30, p.NonHostToolCapForRelRound(1, 30))
		assert.Equal(t, 15, p.NonHostToolCapForRelRound(2, 30))
		assert.Equal(t, 10, p.NonHostToolCapForRelRound(4, 30))
	})

	t.Run("explicit freeze_after_round and custom quotas", func(t *testing.T) {
		p := ConvergencePolicy{
			MaxQCRounds:      5,
			FreezeAfterRound: 2,
			BlockerQuotas:    []int{0, 3, 1},
		}
		assert.Equal(t, 2, p.EffectiveFreezeRound())
		assert.False(t, p.IsFrozenRelRound(2))
		assert.True(t, p.IsFrozenRelRound(3))

		// Index 0 == 0 means unlimited in Round 1.
		_, lim1 := p.QuotaForRelRound(1)
		assert.False(t, lim1)

		q2, lim2 := p.QuotaForRelRound(2)
		assert.True(t, lim2)
		assert.Equal(t, 3, q2)

		// Frozen round overrides quota to 0 even though BlockerQuotas[2] == 1.
		q3, lim3 := p.QuotaForRelRound(3)
		assert.True(t, lim3)
		assert.Equal(t, 0, q3)

		// Positive index 0 caps Round 1.
		pCap := ConvergencePolicy{MaxQCRounds: 4, BlockerQuotas: []int{5}}
		q1Cap, lim1Cap := pCap.QuotaForRelRound(1)
		assert.True(t, lim1Cap)
		assert.Equal(t, 5, q1Cap)
		// Beyond slice length falls back to 1.
		q2, lim2 = pCap.QuotaForRelRound(2)
		assert.True(t, lim2)
		assert.Equal(t, 1, q2)
	})

	t.Run("N=1 resolves F=1", func(t *testing.T) {
		p := ConvergencePolicy{MaxQCRounds: 1}
		assert.Equal(t, 1, p.EffectiveFreezeRound())
		assert.False(t, p.IsFrozenRelRound(1))
		assert.True(t, p.IsFrozenRelRound(2))
	})
}

func TestUnifiedDiffDeltaSpansParsingAndContainment(t *testing.T) {
	t.Parallel()

	diff := `diff --git a/pkg/foo.go b/pkg/foo.go
--- a/pkg/foo.go
+++ b/pkg/foo.go
@@ -18,0 +20,3 @@ func A()
+line20
+line21
+line22
@@ -95,2 +100 @@ func B()
+line100
diff --git a/pkg/deleted.go b/pkg/deleted.go
--- a/pkg/deleted.go
+++ /dev/null
@@ -1,5 +0,0 @@
-gone
`
	spans := ParseUnifiedDiffDeltaSpans(diff, 10)
	require.False(t, spans.IsEmpty())
	// Hunk 1: +20,3 -> [10, 32]
	assert.False(t, spans.Contains("pkg/foo.go", 9))
	assert.True(t, spans.Contains("pkg/foo.go", 10))
	assert.True(t, spans.Contains("./pkg/foo.go", 21))
	assert.True(t, spans.Contains("pkg/foo.go", 32))
	assert.False(t, spans.Contains("pkg/foo.go", 33))
	// Hunk 2: +100 -> [90, 110]
	assert.True(t, spans.Contains("pkg/foo.go", 90))
	assert.True(t, spans.Contains("pkg/foo.go", 110))
	assert.False(t, spans.Contains("pkg/foo.go", 111))
	// Deleted file is excluded.
	assert.False(t, spans.Contains("pkg/deleted.go", 1))
	// Invalid line <= 0.
	assert.False(t, spans.Contains("pkg/foo.go", 0))

	summary := spans.FormatSummary()
	assert.Contains(t, summary, "`pkg/foo.go`: lines 10-32, 90-110")
}

func TestQCLedgerConvergenceRulesABCDAndPersistence(t *testing.T) {
	t.Parallel()

	criteria := map[string]string{"quality": "must be correct"}
	ledger, err := NewQCLedger(criteria)
	require.NoError(t, err)

	policy := ConvergencePolicy{MaxQCRounds: 4, FreezeAfterRound: 2}
	diff := "--- a/pkg/a.go\n+++ b/pkg/a.go\n@@ -1,0 +20,2 @@\n+x\n+y\n"
	delta := ParseUnifiedDiffDeltaSpans(diff, 10)

	// Round 1: unlimited blockers, no delta restriction.
	ledger.SetCurrentRound(1)
	ledger.SetRoundGate(QCRoundGateConfig{Policy: policy, Enforce: true})
	r1, err := ledger.OpenIssues([]QCIssueInput{{
		Criterion:        "quality",
		Code:             "R1_BUG",
		Message:          "initial bug",
		Path:             "pkg/old.go",
		AnchorLine:       5,
		Severity:         QCSeverityBlocker,
		RealisticTrigger: "production caller hits nil",
		ReproSnippet:     "Do(nil)",
		RepairHint:       "Guard nil and add Regression test: Do(nil) returns error.",
	}})
	require.NoError(t, err)
	require.Len(t, r1, 1)
	assert.Equal(t, QCSeverityBlocker, r1[0].Severity)
	assert.Equal(t, 5, r1[0].AnchorLine)
	assert.Empty(t, r1[0].AutoDowngradedReason)
	assert.True(t, ledger.HasNewBlockerOrHintUpdateInRound(1))
	assert.True(t, ledger.CanUpdateIssueHint())

	// Round 2 (incremental, quota=2, delta=pkg/a.go:10-31):
	ledger.SetCurrentRound(2)
	ledger.SetRoundGate(QCRoundGateConfig{Policy: policy, DeltaSpans: delta, Enforce: true})
	assert.False(t, ledger.HasNewBlockerOrHintUpdateInRound(2))

	// Rule C: out-of-delta blocker silently downgraded to nit, skipping blocker-only fields!
	r2Out, err := ledger.OpenIssues([]QCIssueInput{
		{
			Criterion:  "quality",
			Code:       "OUT_OF_DELTA",
			Message:    "untouched code",
			Path:       "pkg/other.go",
			AnchorLine: 50,
			Severity:   QCSeverityBlocker,
			// Intentionally omit realistic_trigger / repro_snippet / repair_hint
		},
		{
			Criterion: "quality",
			Code:      "NO_ANCHOR",
			Message:   "missing anchor line",
			Path:      "pkg/a.go",
			Severity:  QCSeverityBlocker,
		},
	})
	require.NoError(t, err)
	require.Len(t, r2Out, 2)
	assert.Equal(t, QCSeverityNit, r2Out[0].Severity)
	assert.Equal(t, AutoDowngradeReasonOutsideDeltaDiff, r2Out[0].AutoDowngradedReason)
	assert.Equal(t, QCSeverityNit, r2Out[1].Severity)
	assert.Equal(t, AutoDowngradeReasonOutsideDeltaDiff, r2Out[1].AutoDowngradedReason)
	assert.False(t, ledger.HasNewBlockerOrHintUpdateInRound(2))

	// Rule D: 3 in-delta blockers in one batch when quota=2 -> first 2 accepted, 3rd silently downgraded.
	r2In, err := ledger.OpenIssues([]QCIssueInput{
		{
			Criterion:        "quality",
			Code:             "IN_DELTA_1",
			Message:          "regression 1",
			Path:             "/workspace/pkg/a.go",
			AnchorLine:       20,
			Severity:         QCSeverityBlocker,
			RealisticTrigger: "caller hits regression 1",
			ReproSnippet:     "F(1)",
			RepairHint:       "Fix regression 1. Regression test: F(1).",
		},
		{
			Criterion:        "quality",
			Code:             "IN_DELTA_2",
			Message:          "regression 2",
			Path:             "pkg/a.go",
			AnchorLine:       25,
			Severity:         QCSeverityBlocker,
			RealisticTrigger: "caller hits regression 2",
			ReproSnippet:     "F(2)",
			RepairHint:       "Fix regression 2. Regression test: F(2).",
		},
		{
			Criterion:  "quality",
			Code:       "OVER_QUOTA",
			Message:    "third blocker exceeds quota",
			Path:       "pkg/a.go",
			AnchorLine: 26,
			Severity:   QCSeverityBlocker,
		},
	})
	require.NoError(t, err)
	require.Len(t, r2In, 3)
	assert.Equal(t, QCSeverityBlocker, r2In[0].Severity)
	assert.Equal(t, QCSeverityBlocker, r2In[1].Severity)
	assert.Equal(t, QCSeverityNit, r2In[2].Severity)
	assert.Equal(t, AutoDowngradeReasonRoundQuotaExceeded, r2In[2].AutoDowngradedReason)
	assert.True(t, ledger.HasNewBlockerOrHintUpdateInRound(2))

	// Round 3 (frozen: relRound=3 > F=2):
	ledger.SetCurrentRound(3)
	ledger.SetRoundGate(QCRoundGateConfig{Policy: policy, Enforce: true})
	assert.False(t, ledger.CanUpdateIssueHint())
	assert.False(t, ledger.HasNewBlockerOrHintUpdateInRound(3))

	// Rule A: UpdateIssueHint refused without mutating ledger.
	_, err = ledger.UpdateIssueHint(r1[0].ID, "trying to move goalposts in frozen round")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "frozen")
	assert.False(t, ledger.HasNewBlockerOrHintUpdateInRound(3))

	// Rule B: OpenIssues silently rewrites blocker to nit with frozen_round.
	r3, err := ledger.OpenIssues([]QCIssueInput{{
		Criterion: "quality",
		Code:      "FROZEN_NEW",
		Message:   "new finding in frozen round",
		Severity:  QCSeverityBlocker,
	}})
	require.NoError(t, err)
	require.Len(t, r3, 1)
	assert.Equal(t, QCSeverityNit, r3[0].Severity)
	assert.Equal(t, AutoDowngradeReasonFrozenRound, r3[0].AutoDowngradedReason)
	assert.False(t, ledger.HasNewBlockerOrHintUpdateInRound(3))

	// FreezeBaselineRound persistence across ResetRoundForNewEpoch and Snapshot/Restore.
	ledger.AdvanceFreezeBaselineForScopeExpansion(3)
	assert.Equal(t, 2, ledger.FreezeBaselineRound())
	ledger.SetLastGrantedWritablePathsCount(2)
	ledger.ResetRoundForNewEpoch()
	assert.Equal(t, 2, ledger.FreezeBaselineRound(), "ResetRoundForNewEpoch must preserve FreezeBaselineRound")
	assert.Equal(t, 3, ledger.PriorAuditRounds())

	snap, err := ledger.Snapshot()
	require.NoError(t, err)
	var restored QCLedger
	require.NoError(t, restored.Restore(snap))
	assert.Equal(t, 2, restored.FreezeBaselineRound())
	assert.Equal(t, 2, restored.LastGrantedWritablePathsCount())
	// Next round (currentRound=1 -> effectiveRound=4) has relRound = 4 - 2 = 2 (incremental!).
	assert.Equal(t, 2, restored.RelativeEffectiveRound(4))
}

func TestQCProtocolToolsFrozenModeAndAnchorLineSchema(t *testing.T) {
	t.Parallel()

	criteria := map[string]string{"quality": "must be correct"}
	ledger, err := NewQCLedger(criteria)
	require.NoError(t, err)
	ledger.SetCurrentRound(3)
	ledger.SetRoundGate(QCRoundGateConfig{
		Policy:  ConvergencePolicy{MaxQCRounds: 4, FreezeAfterRound: 2},
		Enforce: true,
	})

	gates := newTestGateController(GateControllerConfig{})
	specs, handlers := QCProtocolToolsWithOptions(gates, ledger, QCProtocolOptions{
		WritablePaths: []string{"pkg/allowed.go"},
		Frozen:        true,
	})

	// Frozen mode omits sofa_qc_update_issue_hint.
	assert.NotContains(t, handlers, ToolSofaQCUpdateIssueHint)
	for _, spec := range specs {
		assert.NotEqual(t, ToolSofaQCUpdateIssueHint, spec.Name)
		if spec.Name != ToolSofaQCOpenIssues {
			continue
		}
		var schema struct {
			Properties struct {
				Issues struct {
					Items struct {
						Properties map[string]map[string]any `json:"properties"`
					} `json:"items"`
				} `json:"issues"`
			} `json:"properties"`
		}
		require.NoError(t, json.Unmarshal(spec.ParametersJSONSchema, &schema))
		assert.Equal(t, []any{QCSeverityNit, QCSeveritySuggestion}, schema.Properties.Issues.Items.Properties["severity"]["enum"])
		assert.Equal(t, "integer", schema.Properties.Issues.Items.Properties["anchor_line"]["type"])
		assert.Equal(t, float64(1), schema.Properties.Issues.Items.Properties["anchor_line"]["minimum"])
	}

	// Frozen mode lets out-of-scope blocker silently downgrade to nit instead of path-scope error.
	raw := []byte(`{"issues":[{"criterion":"quality","code":"F1","message":"minor note","path":"outside/file.go","severity":"blocker"}]}`)
	out, err := handlers[ToolSofaQCOpenIssues](context.Background(), runtime.ToolInvocation{
		ToolCallID:    "tc-frozen-open",
		ToolName:      ToolSofaQCOpenIssues,
		ArgumentsJSON: raw,
	})
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
	assert.Contains(t, out.TextResultForLLM, `"auto_downgraded_reason":"frozen_round"`)
	assert.Empty(t, ledger.OpenBlockerIssuesSnapshot())
}
