package session_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateArbitratorOpinion(t *testing.T) {
	criteria := map[string]string{
		"spec":   "The implementation matches the specification.",
		"limits": "The implementation respects the limits.",
	}

	tests := []struct {
		name         string
		op           session.ArbitratorOpinion
		wantErr      string
		wantVerdict  string
		wantCriteria []string
	}{
		{
			name: "valid overrule",
			op: session.ArbitratorOpinion{
				Verdict: session.ArbitratorVerdictOverruleQC,
				Summary: "QC misread the requirement.",
				Evidence: []session.ArbitratorEvidence{
					{File: "internal/session/runner.go", Line: 42, Quote: "the requirement is met"},
				},
			},
			wantVerdict: session.ArbitratorVerdictOverruleQC,
		},
		{
			name: "valid uphold normalizes failed criteria",
			op: session.ArbitratorOpinion{
				Verdict:         session.ArbitratorVerdictUpholdQC,
				Summary:         "Both limits are missing.",
				FailedCriteria:  []string{"limits", "spec", "limits"},
				RemediationPlan: "Add the missing limits and document them.",
			},
			wantVerdict:  session.ArbitratorVerdictUpholdQC,
			wantCriteria: []string{"limits", "spec"},
		},
		{
			name: "invalid verdict",
			op: session.ArbitratorOpinion{
				Verdict: "maybe",
				Summary: "unsure",
			},
			wantErr: `verdict must be "overrule_qc" or "uphold_qc"`,
		},
		{
			name: "missing summary",
			op: session.ArbitratorOpinion{
				Verdict: session.ArbitratorVerdictOverruleQC,
				Evidence: []session.ArbitratorEvidence{
					{File: "main.go", Line: 1},
				},
			},
			wantErr: "summary is required",
		},
		{
			name: "overrule with failed criteria",
			op: session.ArbitratorOpinion{
				Verdict:        session.ArbitratorVerdictOverruleQC,
				Summary:        "QC is wrong.",
				FailedCriteria: []string{"spec"},
				Evidence: []session.ArbitratorEvidence{
					{File: "main.go", Line: 1},
				},
			},
			wantErr: "overrule_qc verdict must not include failed_criteria",
		},
		{
			name: "overrule without evidence",
			op: session.ArbitratorOpinion{
				Verdict: session.ArbitratorVerdictOverruleQC,
				Summary: "QC is wrong.",
			},
			wantErr: "overrule_qc verdict requires at least one file:line evidence entry",
		},
		{
			name: "overrule with empty evidence file",
			op: session.ArbitratorOpinion{
				Verdict: session.ArbitratorVerdictOverruleQC,
				Summary: "QC is wrong.",
				Evidence: []session.ArbitratorEvidence{
					{File: "  ", Line: 3},
				},
			},
			wantErr: "overrule_qc verdict requires at least one file:line evidence entry",
		},
		{
			name: "overrule with non-positive evidence line",
			op: session.ArbitratorOpinion{
				Verdict: session.ArbitratorVerdictOverruleQC,
				Summary: "QC is wrong.",
				Evidence: []session.ArbitratorEvidence{
					{File: "main.go", Line: 0},
				},
			},
			wantErr: "overrule_qc verdict requires at least one file:line evidence entry",
		},
		{
			name: "uphold without failed criteria",
			op: session.ArbitratorOpinion{
				Verdict:         session.ArbitratorVerdictUpholdQC,
				Summary:         "QC is right.",
				RemediationPlan: "Fix it.",
			},
			wantErr: "uphold_qc verdict requires at least one failed_criterion",
		},
		{
			name: "uphold with unknown criterion",
			op: session.ArbitratorOpinion{
				Verdict:         session.ArbitratorVerdictUpholdQC,
				Summary:         "QC is right.",
				FailedCriteria:  []string{"unknown"},
				RemediationPlan: "Fix it.",
			},
			wantErr: `unknown criterion "unknown" in failed_criteria`,
		},
		{
			name: "uphold without remediation plan",
			op: session.ArbitratorOpinion{
				Verdict:        session.ArbitratorVerdictUpholdQC,
				Summary:        "QC is right.",
				FailedCriteria: []string{"spec"},
			},
			wantErr: "uphold_qc verdict requires a non-empty remediation_plan",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := session.ValidateArbitratorOpinion(tc.op, criteria)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantVerdict, got.Verdict)
			if tc.wantCriteria != nil {
				assert.Equal(t, tc.wantCriteria, got.FailedCriteria)
			}
			assert.NotEmpty(t, got.Summary)
		})
	}
}

func TestEvaluateDuoReviewRoutes(t *testing.T) {
	overrule := func() session.ArbitratorOpinion {
		return session.ArbitratorOpinion{
			Verdict: session.ArbitratorVerdictOverruleQC,
			Summary: "QC is wrong.",
			Evidence: []session.ArbitratorEvidence{
				{File: "main.go", Line: 7},
			},
		}
	}
	uphold := func(criteria ...string) session.ArbitratorOpinion {
		return session.ArbitratorOpinion{
			Verdict:         session.ArbitratorVerdictUpholdQC,
			Summary:         "QC is right.",
			FailedCriteria:  criteria,
			RemediationPlan: "Fix the defects.",
		}
	}

	tests := []struct {
		name       string
		in         session.DuoReviewInput
		wantErr    string
		wantAction session.ArbitrationAction
		wantSplit  string
		wantReason string
	}{
		{
			name: "gatekeeper veto",
			in: session.DuoReviewInput{
				GatekeepersPassed: false,
				Expert1:           overrule(),
				Expert2:           overrule(),
			},
			wantErr: "gatekeepers did not pass",
		},
		{
			name: "both overrule auto pass",
			in: session.DuoReviewInput{
				GatekeepersPassed: true,
				Expert1:           overrule(),
				Expert2:           overrule(),
			},
			wantAction: session.ArbitrationActionPassOverride,
			wantReason: "both experts overruled the QC verdict",
		},
		{
			name: "both overrule requires human confirmation",
			in: session.DuoReviewInput{
				GatekeepersPassed:             true,
				RequireHumanConfirmOnOverride: true,
				Expert1:                       overrule(),
				Expert2:                       overrule(),
			},
			wantAction: session.ArbitrationActionConfirmOverrideHuman,
			wantReason: "both experts overruled the QC verdict and the arbitrator requires human confirmation",
		},
		{
			name: "both uphold identical normalized criteria",
			in: session.DuoReviewInput{
				GatekeepersPassed: true,
				Expert1:           uphold("spec", "limits", "spec"),
				Expert2:           uphold("limits", "spec"),
			},
			wantAction: session.ArbitrationActionProceedE3,
			wantReason: "both experts upheld the QC verdict on overlapping failed criteria",
		},
		{
			name: "both uphold overlapping criteria",
			in: session.DuoReviewInput{
				GatekeepersPassed: true,
				Expert1:           uphold("spec", "limits"),
				Expert2:           uphold("limits", "security"),
			},
			wantAction: session.ArbitrationActionProceedE3,
			wantReason: "both experts upheld the QC verdict on overlapping failed criteria",
		},
		{
			name: "both uphold normalized overlapping criteria",
			in: session.DuoReviewInput{
				GatekeepersPassed: true,
				Expert1:           uphold(" spec ", "", "spec"),
				Expert2:           uphold("  ", "spec", "spec"),
			},
			wantAction: session.ArbitrationActionProceedE3,
			wantReason: "both experts upheld the QC verdict on overlapping failed criteria",
		},
		{
			name: "both uphold mismatched criteria",
			in: session.DuoReviewInput{
				GatekeepersPassed: true,
				Expert1:           uphold("spec"),
				Expert2:           uphold("limits"),
			},
			wantAction: session.ArbitrationActionEscalateSplitHuman,
			wantSplit:  session.ArbitrationSplitReasonCriteriaMismatch,
			wantReason: "experts upheld the QC verdict but disagreed on the failed criteria",
		},
		{
			name: "both uphold blank and duplicate criteria only",
			in: session.DuoReviewInput{
				GatekeepersPassed: true,
				Expert1:           uphold("", "  ", "spec", "spec"),
				Expert2:           uphold(" ", "limits", "limits"),
			},
			wantAction: session.ArbitrationActionEscalateSplitHuman,
			wantSplit:  session.ArbitrationSplitReasonCriteriaMismatch,
			wantReason: "experts upheld the QC verdict but disagreed on the failed criteria",
		},
		{
			name: "both uphold empty criteria sets",
			in: session.DuoReviewInput{
				GatekeepersPassed: true,
				Expert1:           uphold("", " "),
				Expert2:           uphold(""),
			},
			wantAction: session.ArbitrationActionEscalateSplitHuman,
			wantSplit:  session.ArbitrationSplitReasonCriteriaMismatch,
			wantReason: "experts upheld the QC verdict but disagreed on the failed criteria",
		},
		{
			name: "verdict conflict uphold then overrule",
			in: session.DuoReviewInput{
				GatekeepersPassed: true,
				Expert1:           uphold("spec"),
				Expert2:           overrule(),
			},
			wantAction: session.ArbitrationActionEscalateSplitHuman,
			wantSplit:  session.ArbitrationSplitReasonVerdictConflict,
			wantReason: "experts disagreed on the QC verdict",
		},
		{
			name: "verdict conflict overrule then uphold",
			in: session.DuoReviewInput{
				GatekeepersPassed: true,
				Expert1:           overrule(),
				Expert2:           uphold("spec"),
			},
			wantAction: session.ArbitrationActionEscalateSplitHuman,
			wantSplit:  session.ArbitrationSplitReasonVerdictConflict,
			wantReason: "experts disagreed on the QC verdict",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := session.EvaluateDuoReview(tc.in)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantAction, got.Action)
			assert.Equal(t, tc.wantSplit, got.SplitReason)
			assert.Equal(t, tc.wantReason, got.Reason)
		})
	}
}

func TestQCLedgerSupersedeAllOpenIssues(t *testing.T) {
	ledger, err := session.NewQCLedger(map[string]string{"spec": "match the spec"})
	require.NoError(t, err)
	ledger.SetCurrentRound(2)

	opened, err := ledger.OpenIssues([]session.QCIssueInput{
		{Criterion: "spec", Code: "MISSING", Message: "the spec item is missing", RepairHint: "Implement the missing spec branch so invokeMissing() returns the documented result.", RealisticTrigger: "A production caller invokes the missing spec branch.", ReproSnippet: "invokeMissing()"},
		{Criterion: "spec", Code: "WRONG", Message: "the spec item is wrong", RepairHint: "Correct the wrong spec branch so invokeWrong() matches the documented contract.", RealisticTrigger: "A production caller hits the wrong spec behavior.", ReproSnippet: "invokeWrong()"},
	})
	require.NoError(t, err)
	require.Len(t, opened, 2)

	_, err = ledger.SubmitVerdict("pass", "looks good")
	require.Error(t, err, "open blockers must deadlock a pass verdict before superseding")

	ledger.MarkArbitrationExecuted(true)
	assert.True(t, ledger.ArbitrationExecuted())
	assert.True(t, ledger.PendingFreshQC())

	count := ledger.SupersedeAllOpenIssues(session.QCSupersededByArbitrationReason, 3)
	assert.Equal(t, 2, count)
	assert.False(t, ledger.PendingFreshQC(), "superseding must clear the pending fresh QC marker")
	assert.True(t, ledger.ArbitrationExecuted(), "the single-arbitration lock must stay set")
	assert.Empty(t, ledger.OpenIssuesSnapshot())

	all := ledger.AllIssues()
	require.Len(t, all, 2)
	for _, issue := range all {
		assert.True(t, issue.Resolved)
		assert.Equal(t, session.QCSupersededByArbitrationReason, issue.ResolutionEvidence)
	}

	verdict, err := ledger.SubmitVerdict("pass", "fresh QC accepted the arbitration result")
	require.NoError(t, err)
	assert.Equal(t, "pass", verdict.Decision)

	snapshot, err := ledger.Snapshot()
	require.NoError(t, err)

	restored, err := session.NewQCLedger(map[string]string{"other": "placeholder"})
	require.NoError(t, err)
	require.NoError(t, restored.Restore(snapshot))
	assert.True(t, restored.ArbitrationExecuted())
	assert.False(t, restored.PendingFreshQC())

	pendingLedger, err := session.NewQCLedger(map[string]string{"spec": "match the spec"})
	require.NoError(t, err)
	pendingLedger.MarkArbitrationExecuted(true)
	pendingSnapshot, err := pendingLedger.Snapshot()
	require.NoError(t, err)
	pendingRestored, err := session.NewQCLedger(map[string]string{"spec": "match the spec"})
	require.NoError(t, err)
	require.NoError(t, pendingRestored.Restore(pendingSnapshot))
	assert.True(t, pendingRestored.ArbitrationExecuted())
	assert.True(t, pendingRestored.PendingFreshQC())
}

func TestFormatArbitratorExpertPrompt(t *testing.T) {
	prompt := session.FormatArbitratorExpertPrompt(session.ArbitratorExpertPromptInput{
		ExpertRole:        "expert1",
		Round:             2,
		SpecPrompt:        "Implement the widget loader.",
		Criteria:          map[string]string{"spec": "Loader matches the specification."},
		GatekeeperSummary: "go test ./... passed",
		QCIssues: []session.QCIssue{
			{
				ID:               "QC-001",
				Criterion:        "spec",
				Code:             "MISSING",
				Message:          "the loader rejects nested widgets",
				Path:             "internal/widget/loader.go",
				Evidence:         "line 42",
				RealisticTrigger: "A production config with nested widgets is rejected by LoadWidget.",
				RepairHint:       "use a recursive walk",
			},
		},
	})

	assert.Contains(t, prompt, "expert1")
	assert.Contains(t, prompt, "Implement the widget loader.")
	assert.Contains(t, prompt, "Loader matches the specification.")
	assert.Contains(t, prompt, "go test ./... passed")
	assert.Contains(t, prompt, "QC-001")
	assert.Contains(t, prompt, "- Severity: blocker")
	assert.Contains(t, prompt, "the loader rejects nested widgets")
	assert.Contains(t, prompt, "- Realistic trigger: A production config with nested widgets is rejected by LoadWidget.")
	assert.Contains(t, prompt, "Scrutinize QC's constructed counterexample or reproduction for realism")
	assert.Contains(t, prompt, session.ArbitratorOpinionToolName)
	assert.Contains(t, prompt, "read-only")
	assert.NotContains(t, prompt, "expert2", "an expert must never see the sibling expert's identity or opinion")
}

func TestFormatArbitratorExpertPromptOmitsEmptyRealisticTrigger(t *testing.T) {
	prompt := session.FormatArbitratorExpertPrompt(session.ArbitratorExpertPromptInput{
		ExpertRole: "expert2",
		Round:      1,
		Criteria:   map[string]string{"spec": "Loader matches the specification."},
		QCIssues: []session.QCIssue{
			{
				ID:        "QC-001",
				Criterion: "spec",
				Code:      "NIT",
				Message:   "style note",
				Severity:  session.QCSeverityNit,
			},
		},
	})
	assert.Contains(t, prompt, "- Severity: nit")
	assert.NotContains(t, prompt, "- Realistic trigger:")
	assert.Contains(t, prompt, "style note")
}

func TestFormatArbitratorExpertPromptRendersSeverityPerIssue(t *testing.T) {
	type wantSection struct {
		severity  string
		trigger   string
		forbidden []string
	}
	tests := []struct {
		name         string
		buildPrompt  func(t *testing.T) string
		wantSections map[string]wantSection
	}{
		{
			name: "nit and blocker each keep own severity and trigger",
			buildPrompt: func(t *testing.T) string {
				t.Helper()
				ledger, err := session.NewQCLedger(map[string]string{"quality": "Implementation quality"})
				require.NoError(t, err)
				opened, err := ledger.OpenIssues([]session.QCIssueInput{
					{
						Criterion:        "quality",
						Code:             "WORDING",
						Message:          "Diagnostic wording is unclear.",
						Severity:         session.QCSeverityNit,
						RealisticTrigger: "Read the Production Wiring section",
					},
					{
						Criterion:        "quality",
						Code:             "DATA_LOSS",
						Message:          "Job is dropped on empty public API input.",
						Severity:         session.QCSeverityBlocker,
						RealisticTrigger: "A queued job with an empty payload reaches the dispatcher.",
						ReproSnippet:     "dispatch(Job{Payload: nil})",
						RepairHint:       "Reject a nil payload before dispatch and return a validation error.",
					},
				})
				require.NoError(t, err)
				require.Len(t, opened, 2)
				_, err = ledger.SubmitVerdict("revise", "blocker requires rework")
				require.NoError(t, err)
				return session.FormatArbitratorExpertPrompt(session.ArbitratorExpertPromptInput{
					ExpertRole: "expert1",
					Round:      2,
					Criteria:   map[string]string{"quality": "Implementation quality"},
					QCIssues:   ledger.OpenIssuesSnapshot(),
				})
			},
			wantSections: map[string]wantSection{
				"QC-001": {
					severity:  "- Severity: nit",
					trigger:   "- Realistic trigger: Read the Production Wiring section",
					forbidden: []string{"- Severity: blocker", "A queued job with an empty payload reaches the dispatcher."},
				},
				"QC-002": {
					severity:  "- Severity: blocker",
					trigger:   "- Realistic trigger: A queued job with an empty payload reaches the dispatcher.",
					forbidden: []string{"- Severity: nit", "Read the Production Wiring section"},
				},
			},
		},
		{
			name: "restored legacy blocker defaults severity and omits trigger line",
			buildPrompt: func(t *testing.T) string {
				t.Helper()
				legacy := []byte(`{
					"criteria": {"quality": "Implementation quality"},
					"next_seq": 2,
					"history": [{
						"id": "QC-001",
						"criterion": "quality",
						"code": "legacy",
						"message": "Legacy blocker without severity or trigger",
						"resolved": false
					}]
				}`)
				var ledger session.QCLedger
				require.NoError(t, ledger.Restore(legacy))
				_, err := ledger.SubmitVerdict("revise", "legacy blocker still blocks")
				require.NoError(t, err)
				return session.FormatArbitratorExpertPrompt(session.ArbitratorExpertPromptInput{
					ExpertRole: "expert2",
					Round:      1,
					Criteria:   map[string]string{"quality": "Implementation quality"},
					QCIssues:   ledger.OpenIssuesSnapshot(),
				})
			},
			wantSections: map[string]wantSection{
				"QC-001": {
					severity:  "- Severity: blocker",
					forbidden: []string{"- Realistic trigger:", "- Severity: nit"},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prompt := tc.buildPrompt(t)
			for id, want := range tc.wantSections {
				section := arbitratorPromptIssueSection(t, prompt, id)
				assert.Contains(t, section, want.severity)
				if want.trigger != "" {
					assert.Contains(t, section, want.trigger)
				}
				for _, bad := range want.forbidden {
					assert.NotContains(t, section, bad)
				}
			}
		})
	}
}

func arbitratorPromptIssueSection(t *testing.T, prompt, id string) string {
	t.Helper()
	heading := "### " + id + " "
	start := strings.Index(prompt, heading)
	require.NotEqual(t, -1, start, "prompt missing section for %s", id)
	rest := prompt[start+len(heading):]
	if end := strings.Index(rest, "\n### "); end >= 0 {
		rest = rest[:end]
	} else if end := strings.Index(rest, "\n## "); end >= 0 {
		rest = rest[:end]
	}
	return heading + rest
}

func TestFormatArbitrationReworkPromptStripsRepairHint(t *testing.T) {
	prompt := session.FormatArbitrationReworkPrompt(session.ArbitrationReworkPromptInput{
		SpecPrompt: "Implement the widget loader.",
		Criteria:   map[string]string{"spec": "Loader matches the specification."},
		UnmetIssues: []session.QCIssue{
			{
				ID:         "QC-001",
				Criterion:  "spec",
				Code:       "MISSING",
				Message:    "the loader rejects nested widgets",
				Path:       "internal/widget/loader.go",
				Evidence:   "line 42",
				RepairHint: "DO_NOT_LEAK_OLD_QC_HINT_XYZ",
			},
		},
		Expert1: &session.ArbitratorOpinion{
			Verdict:         session.ArbitratorVerdictUpholdQC,
			Summary:         "missing nested widgets",
			RemediationPlan: "Walk nested widgets recursively and add a regression test.",
		},
		Expert2: &session.ArbitratorOpinion{
			Verdict:         session.ArbitratorVerdictUpholdQC,
			Summary:         "missing nested widgets",
			RemediationPlan: "Reuse the tree walker already present in the loader.",
		},
		HumanDecision:      "adopt_expert1",
		HumanClarification: "Prefer the recursive approach.",
	})

	assert.Contains(t, prompt, "spec")
	assert.Contains(t, prompt, "the loader rejects nested widgets")
	assert.Contains(t, prompt, "internal/widget/loader.go")
	assert.Contains(t, prompt, "line 42")
	assert.Contains(t, prompt, "Walk nested widgets recursively and add a regression test.")
	assert.Contains(t, prompt, "Prefer the recursive approach.")
	assert.NotContains(t, prompt, "DO_NOT_LEAK_OLD_QC_HINT_XYZ")
	assert.NotContains(t, prompt, "repair hint", "the rework prompt must not hint at a repair_hint field")
}

func TestFormatFreshQCArbitrationNotice(t *testing.T) {
	diff := strings.Repeat("x", 200)

	fresh := session.FormatFreshQCArbitrationNotice(session.FreshQCArbitrationInput{
		SpecPrompt:        "Implement the widget loader.",
		Criteria:          map[string]string{"spec": "Loader matches the specification."},
		GatekeeperSummary: "go vet ./... passed",
		BaseSHA:           "base123",
		HeadSHA:           "head456",
		Diff:              diff,
		MaxDiffBytes:      32,
	})

	assert.Contains(t, fresh, "Implement the widget loader.")
	assert.Contains(t, fresh, "go vet ./... passed")
	assert.Contains(t, fresh, "base123")
	assert.Contains(t, fresh, "head456")
	assert.Contains(t, fresh, "truncated")
	assert.Contains(t, fresh, "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx")
	assert.NotContains(t, fresh, strings.Repeat("x", 33))
	assert.NotContains(t, fresh, "human operator has made the final decision")

	human := session.FormatFreshQCArbitrationNotice(session.FreshQCArbitrationInput{
		SpecPrompt:    "Implement the widget loader.",
		Criteria:      map[string]string{"spec": "Loader matches the specification."},
		BaseSHA:       "base123",
		HeadSHA:       "head456",
		Diff:          "diff --git a/loader.go b/loader.go",
		HumanDecision: "adopt_expert1",
		HumanPlan:     "Use the recursive walker exactly as expert1 proposed.",
	})

	assert.Contains(t, human, "human operator has made the final decision")
	assert.Contains(t, human, "accept the work strictly according to the human-approved plan")
	assert.Contains(t, human, "adopt_expert1")
	assert.Contains(t, human, "Use the recursive walker exactly as expert1 proposed.")
}

func TestArbitratorProtocolTool(t *testing.T) {
	criteria := map[string]string{"spec": "match the spec"}
	gates := newTestGateController(session.GateControllerConfig{})
	specs, handlers, state := session.ArbitratorProtocolTools(gates, criteria, "expert1")
	require.True(t, hasHostTool(specs, session.ArbitratorOpinionToolName))
	handler, ok := handlers[session.ArbitratorOpinionToolName]
	require.True(t, ok)

	invoke := func(args map[string]any) runtime.ToolOutput {
		raw, err := json.Marshal(args)
		require.NoError(t, err)
		out, err := handler(context.Background(), runtime.ToolInvocation{
			ToolCallID:    "call-1",
			ToolName:      session.ArbitratorOpinionToolName,
			ArgumentsJSON: raw,
		})
		require.NoError(t, err)
		return out
	}

	rejected := invoke(map[string]any{
		"expert_role": "expert2",
		"verdict":     "overrule_qc",
		"summary":     "QC is wrong.",
	})
	assert.Contains(t, rejected.TextResultForLLM, `"accepted":false`)
	assert.False(t, state.TurnDone())

	accepted := invoke(map[string]any{
		"expert_role":      "expert2",
		"verdict":          "uphold_qc",
		"failed_criteria":  []string{"spec", "spec"},
		"summary":          "QC is right.",
		"remediation_plan": "Fix the spec gap.",
	})
	assert.Contains(t, accepted.TextResultForLLM, `"accepted":true`)
	assert.True(t, state.TurnDone())

	opinion, ok := state.Opinion()
	require.True(t, ok)
	assert.Equal(t, "expert1", opinion.ExpertRole, "the host must force-overwrite the expert role")
	assert.Equal(t, session.ArbitratorVerdictUpholdQC, opinion.Verdict)
	assert.Equal(t, []string{"spec"}, opinion.FailedCriteria)
	assert.Equal(t, "Fix the spec gap.", opinion.RemediationPlan)
}

func TestRunArbitratorPhaseRetriesThenAccepts(t *testing.T) {
	ctx := context.Background()
	var submitted runtime.ToolOutput
	sess := newScriptedSession("arb-1", runtime.SessionConfig{})
	sess.turns = []scriptedTurnAction{
		func(ctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			submitted = mustCallArbitratorTool(t, ctx, s.cfg, map[string]any{
				"verdict": "overrule_qc",
				"summary": "no evidence yet",
			})
			return runtime.TurnSummary{FinalContent: "rejected"}, nil
		},
		func(ctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			submitted = mustCallArbitratorTool(t, ctx, s.cfg, map[string]any{
				"verdict":          "uphold_qc",
				"failed_criteria":  []string{"spec"},
				"summary":          "QC is right.",
				"remediation_plan": "Add the missing spec item.",
			})
			return runtime.TurnSummary{FinalContent: "accepted"}, nil
		},
	}
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	res, err := session.RunArbitratorPhase(ctx, session.ArbitratorSessionConfig{
		Opener:              opener,
		Prompt:              "diagnose the QC dispute",
		Criteria:            map[string]string{"spec": "match the spec"},
		ExpertRole:          "expert1",
		MaxProtocolAttempts: 1,
	})
	require.NoError(t, err)
	assert.Equal(t, "arb-1", res.SessionID)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, session.ArbitratorVerdictUpholdQC, res.Opinion.Verdict)
	assert.Equal(t, "expert1", res.Opinion.ExpertRole)
	assert.Contains(t, submitted.TextResultForLLM, `"accepted":true`)
}

func TestRunArbitratorPhaseExhaustsProtocolAttempts(t *testing.T) {
	ctx := context.Background()
	sess := newScriptedSession("arb-2", runtime.SessionConfig{})
	invalid := func(ctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		mustCallArbitratorTool(t, ctx, s.cfg, map[string]any{
			"verdict": "overrule_qc",
			"summary": "no evidence",
		})
		return runtime.TurnSummary{FinalContent: "rejected"}, nil
	}
	sess.turns = []scriptedTurnAction{invalid, invalid, invalid}
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	_, err := session.RunArbitratorPhase(ctx, session.ArbitratorSessionConfig{
		Opener:              opener,
		Prompt:              "diagnose",
		Criteria:            map[string]string{"spec": "match the spec"},
		ExpertRole:          "expert1",
		MaxProtocolAttempts: 1,
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, session.ErrProtocolAttemptsExhausted), "got %v", err)
}

func TestRunArbitratorPhaseRequiresOpener(t *testing.T) {
	_, err := session.RunArbitratorPhase(context.Background(), session.ArbitratorSessionConfig{
		Criteria:   map[string]string{"spec": "match the spec"},
		ExpertRole: "expert1",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "arbitrator session opener is required")
}

func mustCallArbitratorTool(t *testing.T, ctx context.Context, cfg runtime.SessionConfig, args map[string]any) runtime.ToolOutput {
	t.Helper()
	out, err := callHostTool(ctx, cfg, "arb-call", session.ArbitratorOpinionToolName, args)
	require.NoError(t, err)
	return out
}
