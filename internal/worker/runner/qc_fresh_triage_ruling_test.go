package runner_test

import (
	"context"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorkerRunnerFreshQCCarriesBindingTriageRulings(t *testing.T) {
	ctx := context.Background()
	const downgradeReason = "wording-only style nit, not blocking"
	const downgradedID = "QC-002"
	cp, fakeGit, blobStore := seededDuoResumeCheckpointWithLedger(t, ctx, func(ledger *session.QCLedger) {
		opened, err := ledger.OpenIssues([]session.QCIssueInput{{
			Criterion:        "polish",
			Code:             "STYLE_NIT",
			Message:          "previously adjudicated style nit",
			Path:             "internal/style.go",
			Severity:         session.QCSeverityBlocker,
			RealisticTrigger: "A reviewer opens an unused style helper.",
			ReproSnippet:     "func unusedStyleHelper() {}",
			RepairHint:       "Remove or document the unused style helper so the file has no dead code.",
		}})
		require.NoError(t, err)
		require.Len(t, opened, 1)
		require.Equal(t, downgradedID, opened[0].ID)
		require.NoError(t, ledger.DowngradeIssueToNit(opened[0].ID, "revise_triage", downgradeReason))
	})
	fakeGit.nextCommitSHAs = []string{shaCkpt2, shaCkpt3, testSHA(4), testSHA(5)}

	var freshSystemPrompt, freshPrompt string
	var freshCfg harnessruntime.SessionConfig
	qcScript := func(_ int, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			freshCfg = cfg
			freshSystemPrompt = cfg.SystemPrompt
			return &scriptedSession{id: "qc-fresh-ruling", cfg: cfg, onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				freshPrompt = prompt
				if err := callTool(cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
					"decision": "pass",
					"summary":  "clean",
				}); err != nil {
					return harnessruntime.TurnSummary{}, err
				}
				return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
			}}, nil
		}}
	}
	var workPrompts []string
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work": workScript(&workPrompts, "e3 done"),
		"qc":   qcScript,
	})
	outcome, err := runArbitrationResume(t, cp, fakeGit, blobStore, launcher,
		duoWorkerConfig(2, 3, true, false, false),
		&runner.ArbitrationResumeDirective{
			Action:             runner.ArbitrationDirectiveAdoptExpert1,
			SelectedExpertRole: "expert1",
			SelectedPlan:       adoptedPlan,
			TriggerRound:       2,
		}, "")
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)

	assert.Contains(t, freshPrompt, "Binding Anti-Resurrection Notice")
	assert.Contains(t, freshPrompt, downgradedID)
	assert.Contains(t, freshPrompt, "adjudicated as non-blocking `nit` by `revise_triage`")
	assert.Contains(t, freshPrompt, downgradeReason)
	for _, text := range []string{freshSystemPrompt, freshPrompt} {
		assert.NotContains(t, text, repairHintText)
		assert.NotContains(t, text, "QC-001")
		assert.NotContains(t, text, "missing_guard")
	}
	assert.Empty(t, freshCfg.ResumeSessionID, "fresh arbitration QC must stay stateless")

	snapshot, err := cp.LoadQCLedgerSnapshot(ctx)
	require.NoError(t, err)
	var restored session.QCLedger
	require.NoError(t, restored.Restore(snapshot))
	actions := map[string][]string{}
	for _, issue := range restored.AllIssues() {
		actions[issue.ID] = negotiationActions(issue)
	}
	assert.NotEmpty(t, actions[downgradedID])
}
