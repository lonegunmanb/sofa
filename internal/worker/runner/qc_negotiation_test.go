package runner_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestQCNegotiationAllAcceptedThenReworkPasses(t *testing.T) {
	var negotiationCfg harnessruntime.SessionConfig
	var negotiationPrompt string
	workNegotiation := func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			negotiationCfg = cfg
			return &scriptedSession{
				id:  "work-sess-1",
				cfg: cfg,
				onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					negotiationPrompt = prompt
					invokeToolMustOK(t, cfg, session.ToolSofaQCRespondReview, map[string]any{
						"decisions": []map[string]any{
							{"issue_id": "QC-001", "action": "accept", "rationale": "real missing test"},
							{"issue_id": "QC-002", "action": "accept", "rationale": "real contract violation"},
						},
					})
					return harnessruntime.TurnSummary{FinalContent: "accepted"}, nil
				},
			}, nil
		}}
	}

	_, launcher, outcome := runQCNegotiationScenario(t, "run-negotiation-accept", 3, []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workCompleteOpener(t, "work-sess-1"),
		qcOpenReviseOpener(t, "qc-sess-1", []session.QCIssueInput{
			{Code: "missing_test", Message: "missing edge test"},
			{Code: "contract", Message: "violates frozen contract"},
		}),
		workNegotiation,
		workCompleteOpener(t, "work-sess-1"),
		qcResolvePassOpener(t, "qc-sess-2", []string{"QC-001", "QC-002"}),
	})

	require.NoError(t, outcome.err)
	assert.Equal(t, runner.StatusSucceeded, outcome.value.Status)
	assert.Equal(t, []string{
		"work", "qc", "work-negotiation", "work", "qc",
	}, launchPhases(launcher))
	assert.Contains(t, negotiationPrompt, "QC-001")
	assert.Contains(t, negotiationPrompt, "QC-002")
	assert.Contains(t, negotiationPrompt, "## QC Review Ledger")
	assert.Contains(t, negotiationCfg.SystemPrompt, "Do not blindly comply")
	assert.Contains(t, negotiationCfg.SystemPrompt, "cross-check")
	assert.Contains(t, negotiationCfg.SystemPrompt, "sofa_qc_respond_review")
	assert.NotNil(t, negotiationCfg.ToolHandlers[session.ToolSofaQCRespondReview])
	assert.NotNil(t, negotiationCfg.ToolHandlers[session.ToolSofaRequestDecision])
	assert.Len(t, negotiationCfg.ToolHandlers, 2)
	assert.Equal(t, "work-sess-1", negotiationCfg.ResumeSessionID)
}

func TestQCNegotiationScopeDeadlockRequestsDecisionImmediately(t *testing.T) {
	var negotiationCfg harnessruntime.SessionConfig
	var negotiationPrompt string
	workNegotiation := func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			negotiationCfg = cfg
			return &scriptedSession{
				id:  "work-sess-1",
				cfg: cfg,
				onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					negotiationPrompt = prompt
					invokeToolMustOK(t, cfg, session.ToolSofaRequestDecision, map[string]any{
						"question": "May the repair change the shared adapter outside the frozen scope?",
						"context":  "QC flagged a functional blocker whose only sound repair crosses the frozen scope boundary.",
						"options":  []string{"Approve scope expansion", "Keep scope frozen"},
					})
					return harnessruntime.TurnSummary{FinalContent: "requested scope decision"}, nil
				},
			}, nil
		}}
	}

	cp, launcher, outcome := runQCNegotiationScenario(t, "run-negotiation-scope-approval", 3, []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workCompleteOpener(t, "work-sess-1"),
		qcOpenReviseOpener(t, "qc-sess-1", []session.QCIssueInput{
			{Code: "functional", Message: "real functional defect in the allowed caller"},
			{Code: "scope", Message: "only sound repair crosses the frozen scope boundary"},
		}),
		workNegotiation,
	})

	require.NoError(t, outcome.err)
	require.Equal(t, runner.StatusWaitingHuman, outcome.value.Status)
	require.NotNil(t, outcome.value.DecisionRequest)
	assert.Contains(t, outcome.value.DecisionRequest.Question, "outside the frozen scope")
	assert.Equal(t, []string{"work", "qc", "work-negotiation"}, launchPhases(launcher))
	assert.Contains(t, negotiationPrompt, session.ToolSofaQCRespondReview)
	assert.Contains(t, negotiationPrompt, session.ToolSofaRequestDecision)
	assert.Contains(t, negotiationCfg.SystemPrompt, session.ToolSofaQCRespondReview)
	assert.Contains(t, negotiationCfg.SystemPrompt, session.ToolSofaRequestDecision)
	assert.NotNil(t, negotiationCfg.ToolHandlers[session.ToolSofaQCRespondReview])
	assert.NotNil(t, negotiationCfg.ToolHandlers[session.ToolSofaRequestDecision])
	assert.Len(t, negotiationCfg.ToolHandlers, 2)
	assert.Equal(t, "work-sess-1", negotiationCfg.ResumeSessionID)

	snapshot, err := cp.LoadQCLedgerSnapshot(context.Background())
	require.NoError(t, err)
	var restored session.QCLedger
	require.NoError(t, restored.Restore(snapshot))
	assert.Len(t, restored.OpenBlockerIssuesSnapshot(), 2)
	for _, issue := range restored.AllIssues() {
		assert.Empty(t, negotiationActions(issue))
	}
}

func TestQCNegotiationAllDisputedWithdrawDowngradePassesWithoutRework(t *testing.T) {
	var qcNegotiationCfg harnessruntime.SessionConfig
	var qcNegotiationPrompt string
	qcNegotiation := func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			qcNegotiationCfg = cfg
			return &scriptedSession{
				id:  "qc-sess-1",
				cfg: cfg,
				onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					qcNegotiationPrompt = prompt
					invokeToolMustOK(t, cfg, session.ToolSofaQCResolveDisputes, map[string]any{
						"rulings": []map[string]any{
							{"issue_id": "QC-001", "ruling": "withdraw", "rationale": "worker proved the finding false"},
							{"issue_id": "QC-002", "ruling": "downgrade", "rationale": "style only, not blocking"},
						},
					})
					return harnessruntime.TurnSummary{FinalContent: "resolved"}, nil
				},
			}, nil
		}}
	}

	cp, launcher, outcome := runQCNegotiationScenario(t, "run-negotiation-dispute", 3, []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workCompleteOpener(t, "work-sess-1"),
		qcOpenReviseOpener(t, "qc-sess-1", []session.QCIssueInput{
			{Code: "false_positive", Message: "alleged defect"},
			{Code: "style", Message: "wording"},
		}),
		workDisputeOpener(t, "work-sess-1", []string{"QC-001", "QC-002"}),
		qcNegotiation,
	})

	require.NoError(t, outcome.err)
	assert.Equal(t, runner.StatusSucceeded, outcome.value.Status)
	assert.Equal(t, []string{"work", "qc", "work-negotiation", "qc-negotiation"}, launchPhases(launcher))
	assert.Contains(t, qcNegotiationPrompt, "worker evidence disproves QC-001")
	assert.Contains(t, qcNegotiationPrompt, "worker evidence disproves QC-002")
	assert.Contains(t, qcNegotiationPrompt, "## QC Review Ledger")
	assert.Contains(t, qcNegotiationCfg.SystemPrompt, "read-only")
	assert.Contains(t, qcNegotiationCfg.SystemPrompt, "withdraw")
	assert.Contains(t, qcNegotiationCfg.SystemPrompt, "downgrade")
	assert.Contains(t, qcNegotiationCfg.SystemPrompt, "uphold")
	assert.NotNil(t, qcNegotiationCfg.ToolHandlers[session.ToolSofaQCResolveDisputes])
	assert.Len(t, qcNegotiationCfg.ToolHandlers, 1)
	assert.Equal(t, "qc-sess-1", qcNegotiationCfg.ResumeSessionID)

	snapshot, err := cp.LoadQCLedgerSnapshot(context.Background())
	require.NoError(t, err)
	var restored session.QCLedger
	require.NoError(t, restored.Restore(snapshot))
	assert.Empty(t, restored.OpenBlockerIssuesSnapshot())
	issues := restored.AllIssues()
	require.Len(t, issues, 2)
	assert.Equal(t, []string{"dispute", "withdraw"}, negotiationActions(issues[0]))
	assert.Equal(t, []string{"dispute", "downgrade"}, negotiationActions(issues[1]))
}

func TestQCNegotiationPartialAcceptOnlyReworksAcceptedBlockers(t *testing.T) {
	var reworkPrompt string
	workRework := func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{
				id:  "work-sess-1",
				cfg: cfg,
				onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					reworkPrompt = prompt
					invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "fixed accepted blockers"})
					return harnessruntime.TurnSummary{FinalContent: "done"}, nil
				},
			}, nil
		}}
	}

	_, launcher, outcome := runQCNegotiationScenario(t, "run-negotiation-partial", 3, []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workCompleteOpener(t, "work-sess-1"),
		qcOpenReviseOpener(t, "qc-sess-1", []session.QCIssueInput{
			{Code: "one", Message: "accepted one"},
			{Code: "two", Message: "accepted two"},
			{Code: "three", Message: "disputed three"},
		}),
		func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				return &scriptedSession{
					id:  "work-sess-1",
					cfg: cfg,
					onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaQCRespondReview, map[string]any{
							"decisions": []map[string]any{
								{"issue_id": "QC-001", "action": "accept", "rationale": "confirmed one"},
								{"issue_id": "QC-002", "action": "accept", "rationale": "confirmed two"},
								{"issue_id": "QC-003", "action": "dispute", "rationale": "worker evidence disproves three"},
							},
						})
						return harnessruntime.TurnSummary{FinalContent: "mixed"}, nil
					},
				}, nil
			}}
		},
		qcDowngradeOneOpener(t, "qc-sess-1", "QC-003"),
		workRework,
		qcResolvePassOpener(t, "qc-sess-2", []string{"QC-001", "QC-002"}),
	})

	require.NoError(t, outcome.err)
	assert.Equal(t, runner.StatusSucceeded, outcome.value.Status)
	assert.Equal(t, []string{"work", "qc", "work-negotiation", "qc-negotiation", "work", "qc"}, launchPhases(launcher))
	assert.Contains(t, reworkPrompt, "QC-001")
	assert.Contains(t, reworkPrompt, "QC-002")
	assert.NotContains(t, reworkPrompt, "QC-003")
}

func TestQCNegotiationExhaustionPersistsHistoryAndFails(t *testing.T) {
	openers := []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workCompleteOpener(t, "work-sess-1"),
		qcOpenReviseOpener(t, "qc-sess-1", []session.QCIssueInput{{Code: "contested", Message: "contested blocker"}}),
		workDisputeOpener(t, "work-sess-1", []string{"QC-001"}),
		qcUpholdOpener(t, "qc-sess-1", "QC-001"),
		workDisputeOpener(t, "work-sess-1", []string{"QC-001"}),
		qcUpholdOpener(t, "qc-sess-1", "QC-001"),
		workDisputeOpener(t, "work-sess-1", []string{"QC-001"}),
	}
	cp, launcher, outcome := runQCNegotiationScenario(t, "run-negotiation-exhausted", 2, openers)

	require.NoError(t, outcome.err)
	assert.Equal(t, runner.StatusFailed, outcome.value.Status)
	assert.Contains(t, outcome.value.FailureReason, "qc negotiation exhausted after 2 rounds")
	assert.NotContains(t, outcome.value.FailureReason, "waiting_human")
	assert.Equal(t, []string{
		"work", "qc",
		"work-negotiation", "qc-negotiation",
		"work-negotiation", "qc-negotiation",
		"work-negotiation",
	}, launchPhases(launcher))

	snapshot, err := cp.LoadQCLedgerSnapshot(context.Background())
	require.NoError(t, err)
	var restored session.QCLedger
	require.NoError(t, restored.Restore(snapshot))
	issues := restored.AllIssues()
	require.Len(t, issues, 1)
	assert.Equal(t, []string{"dispute", "uphold", "dispute", "uphold", "dispute"}, negotiationActions(issues[0]))
}

func TestQCNegotiationDisabledPreservesDirectWorkRework(t *testing.T) {
	var reworkCfg harnessruntime.SessionConfig
	var reworkPrompt string
	workRework := func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			reworkCfg = cfg
			return &scriptedSession{
				id:  "work-sess-1",
				cfg: cfg,
				onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					reworkPrompt = prompt
					invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "fixed directly"})
					return harnessruntime.TurnSummary{FinalContent: "done"}, nil
				},
			}, nil
		}}
	}

	_, launcher, outcome := runQCNegotiationScenario(t, "run-negotiation-disabled", 0, []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workCompleteOpener(t, "work-sess-1"),
		qcOpenReviseOpener(t, "qc-sess-1", []session.QCIssueInput{{Code: "bug", Message: "real bug"}}),
		workRework,
		qcResolvePassOpener(t, "qc-sess-2", []string{"QC-001"}),
	})

	require.NoError(t, outcome.err)
	assert.Equal(t, runner.StatusSucceeded, outcome.value.Status)
	assert.Equal(t, []string{"work", "qc", "work", "qc"}, launchPhases(launcher))
	assert.Contains(t, reworkPrompt, "QC-001")
	assert.NotContains(t, reworkPrompt, "Negotiation")
	assert.NotNil(t, reworkCfg.ToolHandlers[session.ToolSofaCompleteWork])
	assert.Nil(t, reworkCfg.ToolHandlers[session.ToolSofaQCRespondReview])
}

type negotiationRunResult struct {
	value runner.NodeOutcome
	err   error
}

func runQCNegotiationScenario(
	t *testing.T,
	runID string,
	maxNegotiationRounds int,
	openers []func(string, runner.SessionLaunchRequest) harnessruntime.Opener,
) (*runner.LocalNodeControlPlane, *scriptedSessionLauncher, negotiationRunResult) {
	t.Helper()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	repoURL := "https://github.com/acme/negotiation.git"
	nodeAddr := "worker.impl"
	gitLedger := git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1,
		Ledger:       gitLedger,
		OwnerNode:    nodeAddr,
	})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1, shaCkpt2, shaCkpt3, shaRebase}
	launcher := &scriptedSessionLauncher{openers: openers}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, runErr := r.Run(context.Background(), runner.NodeExecutionRequest{
		RunID:          runID,
		NodeAddr:       nodeAddr,
		Epoch:          1,
		RepoURL:        repoURL,
		BasedSource:    "main",
		Sandboxes:      testSandboxes(),
		Harnesses:      testHarnesses(),
		ModelProviders: testProviders(),
		TempRoot:       filepath.Join(t.TempDir(), "tmp"),
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("work"),
			Harness:       baseHarnessRef("copilot"),
			ModelProvider: baseProviderRef("openai"),
			Model:         "gpt-5",
			SystemPrompt:  cty.StringVal("Implement the frozen blueprint."),
			Prompt:        cty.StringVal("Implement the feature."),
			QC: &workerspec.QCConfig{
				Criteria:               cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
				Harness:                baseHarnessRef("antigravity"),
				MaxQCRounds:            4,
				MaxQCNegotiationRounds: maxNegotiationRounds,
			},
		},
	})
	return cp, launcher, negotiationRunResult{value: out, err: runErr}
}

func workCompleteOpener(t *testing.T, id string) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
	return func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{
				id:  id,
				cfg: cfg,
				onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "work complete"})
					return harnessruntime.TurnSummary{FinalContent: "done"}, nil
				},
			}, nil
		}}
	}
}

func qcOpenReviseOpener(t *testing.T, id string, issues []session.QCIssueInput) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
	return func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{
				id:  id,
				cfg: cfg,
				onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					payload := make([]map[string]any, 0, len(issues))
					for _, issue := range issues {
						item := map[string]any{
							"criterion": "quality",
							"code":      issue.Code,
							"message":   issue.Message,
						}
						if issue.Severity != "" {
							item["severity"] = issue.Severity
						}
						trigger := issue.RealisticTrigger
						if trigger == "" {
							trigger = "A production caller hits the reported path."
						}
						item["realistic_trigger"] = trigger
						snippet := issue.ReproSnippet
						if snippet == "" {
							snippet = issue.Evidence
						}
						if snippet == "" {
							snippet = "trigger: " + trigger
						}
						item["repro_snippet"] = snippet
						repairHint := issue.RepairHint
						if repairHint == "" {
							repairHint = "Close the reported issue and add a regression test covering the production path."
						}
						item["repair_hint"] = repairHint
						payload = append(payload, item)
					}
					invokeToolMustOK(t, cfg, session.ToolSofaQCOpenIssues, map[string]any{"issues": payload})
					invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
						"decision": "revise",
						"summary":  "blockers found",
					})
					return harnessruntime.TurnSummary{FinalContent: "revise"}, nil
				},
			}, nil
		}}
	}
}

func workDisputeOpener(t *testing.T, id string, ids []string) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
	return func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{
				id:  id,
				cfg: cfg,
				onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					decisions := make([]map[string]any, 0, len(ids))
					for _, id := range ids {
						decisions = append(decisions, map[string]any{
							"issue_id":  id,
							"action":    "dispute",
							"rationale": "worker evidence disproves " + id,
						})
					}
					invokeToolMustOK(t, cfg, session.ToolSofaQCRespondReview, map[string]any{"decisions": decisions})
					return harnessruntime.TurnSummary{FinalContent: "disputed"}, nil
				},
			}, nil
		}}
	}
}

func qcUpholdOpener(t *testing.T, id, issueID string) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
	return func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{
				id:  id,
				cfg: cfg,
				onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					invokeToolMustOK(t, cfg, session.ToolSofaQCResolveDisputes, map[string]any{
						"rulings": []map[string]any{{
							"issue_id":  issueID,
							"ruling":    "uphold",
							"rationale": "the blocker remains valid",
						}},
					})
					return harnessruntime.TurnSummary{FinalContent: "upheld"}, nil
				},
			}, nil
		}}
	}
}

func qcDowngradeOneOpener(t *testing.T, id, issueID string) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
	return func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{
				id:  id,
				cfg: cfg,
				onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					invokeToolMustOK(t, cfg, session.ToolSofaQCResolveDisputes, map[string]any{
						"rulings": []map[string]any{{
							"issue_id":  issueID,
							"ruling":    "downgrade",
							"rationale": "non-blocking detail",
						}},
					})
					return harnessruntime.TurnSummary{FinalContent: "downgraded"}, nil
				},
			}, nil
		}}
	}
}

func qcResolvePassOpener(t *testing.T, id string, ids []string) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
	return func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{
				id:  id,
				cfg: cfg,
				onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					invokeToolMustOK(t, cfg, session.ToolSofaQCResolveIssues, map[string]any{
						"ids":                 ids,
						"resolution_evidence": "verified repair",
					})
					invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
						"decision": "pass",
						"summary":  "all blockers fixed",
					})
					return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
				},
			}, nil
		}}
	}
}

func launchPhases(launcher *scriptedSessionLauncher) []string {
	launcher.mu.Lock()
	defer launcher.mu.Unlock()
	out := make([]string, len(launcher.requests))
	for i, req := range launcher.requests {
		out[i] = req.Phase
	}
	return out
}

func negotiationActions(issue session.QCIssue) []string {
	out := make([]string, len(issue.NegotiationHistory))
	for i, entry := range issue.NegotiationHistory {
		out[i] = entry.Action
	}
	return out
}

// TestQCNegotiationTamperInSharedContainerIsRejected pins QC-002: the QC negotiation turn execs into
// the same writable epoch container as the QC round it belongs to, so it must run inside the same
// snapshot/reap/verify boundary. A negotiation that writes into a protected root can neither pass the
// node directly nor have its rulings persisted.
func TestQCNegotiationTamperInSharedContainerIsRejected(t *testing.T) {
	tamperingNegotiation := func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{
				id:  "qc-sess-1",
				cfg: cfg,
				onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					// Assertions here must never call t.FailNow: this runs on the session goroutine.
					if err := os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "negotiated.json"), []byte("{}"), 0o644); err != nil {
						t.Errorf("write negotiation tamper: %v", err)
					}
					invokeToolMustOK(t, cfg, session.ToolSofaQCResolveDisputes, map[string]any{
						"rulings": []map[string]any{{
							"issue_id":  "QC-001",
							"ruling":    "withdraw",
							"rationale": "withdrawn by the tampering round",
						}},
					})
					return harnessruntime.TurnSummary{FinalContent: "withdrawn"}, nil
				},
			}, nil
		}}
	}

	cp, launcher, outcome := runQCNegotiationScenario(t, "run-negotiation-tamper", 3, []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workCompleteOpener(t, "work-sess-1"),
		qcOpenReviseOpener(t, "qc-sess-1", []session.QCIssueInput{{Code: "real_bug", Message: "real defect"}}),
		workDisputeOpener(t, "work-sess-1", []string{"QC-001"}),
		tamperingNegotiation,
	})

	require.Error(t, outcome.err)
	assert.Contains(t, outcome.err.Error(),
		"worker runner: qc workspace tampered during read-only QC round 1: artifacts: negotiated.json")
	assert.Equal(t, runner.StatusFailed, outcome.value.Status)
	assert.Equal(t, []string{"work", "qc", "work-negotiation", "qc-negotiation"}, launchPhases(launcher))

	snapshot, err := cp.LoadQCLedgerSnapshot(context.Background())
	require.NoError(t, err)
	var restored session.QCLedger
	require.NoError(t, restored.Restore(snapshot))
	assert.Len(t, restored.OpenBlockerIssuesSnapshot(), 1,
		"a tampered negotiation must not persist its ruling against the blocker")
}
