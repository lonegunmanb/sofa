package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/redact"
)

const triageTestEpoch uint64 = 7

type funcReviseTriageCompleter func(context.Context, ReviseTriageRequest) (ReviseTriageAssessment, error)

func (f funcReviseTriageCompleter) Complete(ctx context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
	return f(ctx, req)
}

func triageTestWorker() workerspec.Config {
	return workerspec.Config{
		ModelProvider:   runnerProviderRef("openai"),
		Model:           "gpt-5",
		ReasoningEffort: "low",
		QC:              &workerspec.QCConfig{ReviseTriage: workerspec.DefaultQCReviseTriageSpec()},
	}
}

func triageTestProviders() map[string]provider.Config {
	return map[string]provider.Config{
		"model_provider.openai": {
			Type:     provider.TypeOpenAI,
			Endpoint: "https://openai.example/v1",
			APIKey:   runnerStringPtr("triage-test-key"),
		},
	}
}

func newTriageLedger(t *testing.T) (*session.QCLedger, map[string]string) {
	t.Helper()
	criteria := map[string]string{
		"quality": "Implementation quality",
		"docs":    "Documentation quality",
	}
	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	ledger.SetCurrentRound(2)
	_, err = ledger.OpenIssues([]session.QCIssueInput{
		{
			Criterion:        "quality",
			Code:             "BUG",
			Message:          "missing nil guard",
			Severity:         session.QCSeverityBlocker,
			RealisticTrigger: "caller sends a nil payload",
			ReproSnippet:     "if payload == nil { return Handle(payload.Field) }",
			RepairHint:       "Return a validation error when payload is nil before dereferencing payload.Field.",
		},
		{
			Criterion:        "docs",
			Code:             "DOC",
			Message:          "flag is undocumented",
			Severity:         session.QCSeverityBlocker,
			RealisticTrigger: "operator cannot discover the flag",
			ReproSnippet:     "sofa run --help | grep undocumented-flag",
			RepairHint:       "Document the flag in the CLI reference so `sofa run --help` lists it.",
		},
	})
	require.NoError(t, err)
	return ledger, criteria
}

func newOnlyNitLedger(t *testing.T) (*session.QCLedger, map[string]string) {
	t.Helper()
	criteria := map[string]string{"quality": "Implementation quality"}
	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	ledger.SetCurrentRound(1)
	_, err = ledger.OpenIssues([]session.QCIssueInput{
		{Criterion: "quality", Code: "NIT", Message: "rename helper", Severity: session.QCSeverityNit},
	})
	require.NoError(t, err)
	return ledger, criteria
}

func newTriageRunnerWithControlPlane(t *testing.T, completer ReviseTriageCompleter) (*WorkerRunner, *LocalNodeControlPlane) {
	t.Helper()
	cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{InitialEpoch: triageTestEpoch})
	require.NoError(t, err)
	return &WorkerRunner{deps: WorkerRunnerDeps{ControlPlane: cp, ReviseTriage: completer}}, cp
}

func newTriageState(t *testing.T, ledger *session.QCLedger, criteria map[string]string, worker workerspec.Config, providers map[string]provider.Config, events *[]harnessruntime.Event) *runState {
	t.Helper()
	return &runState{
		req: NodeExecutionRequest{
			Epoch:          triageTestEpoch,
			Worker:         worker,
			QCPrompt:       "Review strictly and conservatively",
			ModelProviders: providers,
			OnEvent:        func(ev harnessruntime.Event) { *events = append(*events, ev) },
		},
		cfg: runConfig{
			initialPrompt: "Fix the nil guard in the payload handler",
			lookupEnv:     func(string) (string, bool) { return "", false },
		},
		qcLedger:   ledger,
		qcCriteria: criteria,
		qcRound:    2,
	}
}

func newQCReviseResult(ledger *session.QCLedger) *session.QCResult {
	return &session.QCResult{
		SessionID:  "qc-session-1",
		Verdict:    session.QCVerdict{Decision: "revise", Summary: "two blockers remain"},
		OpenIssues: ledger.OpenIssuesSnapshot(),
	}
}

func qcVerdictSummaryEvents(events []harnessruntime.Event) []QCRoundVerdictSummary {
	out := make([]QCRoundVerdictSummary, 0)
	for _, ev := range events {
		if ev.Kind != EventKindQCVerdictSummary {
			continue
		}
		parsed, ok := ParseQCRoundVerdictSummary(ev.Text)
		if ok {
			out = append(out, parsed)
		}
	}
	return out
}

func sessionWarningEvents(events []harnessruntime.Event) []harnessruntime.Event {
	out := make([]harnessruntime.Event, 0)
	for _, ev := range events {
		if ev.Kind == harnessruntime.EventSessionWarning {
			out = append(out, ev)
		}
	}
	return out
}

func TestReviseTriagePhase_FullDowngradeEmitsSinglePassSummary(t *testing.T) {
	t.Parallel()
	ledger, criteria := newTriageLedger(t)
	blockers := ledger.OpenBlockerIssuesSnapshot()
	require.Len(t, blockers, 2)

	var captured ReviseTriageRequest
	completer := funcReviseTriageCompleter(func(ctx context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
		captured = req
		_, ok := ctx.Deadline()
		assert.True(t, ok, "gate must bound the triage call with a deadline")
		return ReviseTriageAssessment{Decisions: []ReviseTriageDecision{
			{IssueID: blockers[0].ID, Decision: ReviseTriageDecisionDowngradeToNit, Rationale: "  style-only follow-up  "},
			{IssueID: blockers[1].ID, Decision: ReviseTriageDecisionDowngradeToNit, Rationale: "documentation follow-up"},
		}}, nil
	})
	r, cp := newTriageRunnerWithControlPlane(t, completer)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	qcRes := newQCReviseResult(ledger)

	result, err := r.runReviseTriageGate(context.Background(), st, qcRes)
	require.NoError(t, err)
	require.True(t, result.emitted)
	assert.Equal(t, "pass", qcRes.Verdict.Decision)
	assert.Empty(t, ledger.OpenBlockerIssuesSnapshot())

	open := ledger.OpenIssuesSnapshot()
	require.Len(t, open, 2)
	for _, issue := range open {
		assert.Equal(t, session.QCSeverityNit, issue.Severity)
		assert.False(t, issue.Resolved)
		require.Len(t, issue.NegotiationHistory, 1)
		assert.Equal(t, session.QCNegotiationEntry{
			Round: 2, Actor: "revise_triage", Action: "downgrade_to_nit", Rationale: issue.NegotiationHistory[0].Rationale,
		}, issue.NegotiationHistory[0])
	}

	summaries := qcVerdictSummaryEvents(events)
	require.Len(t, summaries, 1, "exactly one qc_verdict_summary per round")
	summary := summaries[0]
	assert.Equal(t, "pass", summary.Decision)
	assert.Equal(t, "revise", summary.OriginalDecision)
	assert.Equal(t, 2, summary.TriagedDowngrades)
	assert.ElementsMatch(t, []string{blockers[0].ID, blockers[1].ID}, summary.TriageDowngradedIDs)
	assert.Equal(t, 0, summary.BlockerCount)
	assert.Equal(t, 2, summary.NitCount)
	assert.Equal(t, 2, summary.Round)
	assert.Empty(t, sessionWarningEvents(events))

	assert.Equal(t, "gpt-5", captured.Model)
	assert.Equal(t, "low", captured.ReasoningEffort)
	assert.Equal(t, "https://openai.example/v1", captured.Provider.Endpoint)
	assert.Equal(t, "Fix the nil guard in the payload handler", captured.Input.TaskGoal)
	assert.Equal(t, "Review strictly and conservatively", captured.Input.QCPrompt)
	assert.Equal(t, criteria, captured.Input.QCCriteria)
	require.Len(t, captured.Input.Issues, 2)
	assert.Equal(t, blockers[0].ID, captured.Input.Issues[0].ID)
	// Defensive clone: mutating the captured criteria must not corrupt runState.
	captured.Input.QCCriteria["injected"] = "mutated"
	assert.NotContains(t, st.qcCriteria, "injected")

	snap, err := cp.LoadQCLedgerSnapshot(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, snap)
	restored, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	require.NoError(t, restored.Restore(snap))
	assert.Empty(t, restored.OpenBlockerIssuesSnapshot())
	assert.Len(t, restored.OpenIssuesSnapshot(), 2)
}

func TestReviseTriagePhase_PartialDowngradeKeepsRemainingBlockerIsolated(t *testing.T) {
	t.Parallel()
	ledger, criteria := newTriageLedger(t)
	blockers := ledger.OpenBlockerIssuesSnapshot()
	require.Len(t, blockers, 2)

	completer := funcReviseTriageCompleter(func(context.Context, ReviseTriageRequest) (ReviseTriageAssessment, error) {
		return ReviseTriageAssessment{Decisions: []ReviseTriageDecision{
			{IssueID: blockers[0].ID, Decision: ReviseTriageDecisionDowngradeToNit, Rationale: "not a functional defect"},
			{IssueID: blockers[1].ID, Decision: ReviseTriageDecisionKeepBlocker, Rationale: "must still be fixed"},
		}}, nil
	})
	r, _ := newTriageRunnerWithControlPlane(t, completer)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	qcRes := newQCReviseResult(ledger)

	result, err := r.runReviseTriageGate(context.Background(), st, qcRes)
	require.NoError(t, err)
	require.True(t, result.emitted)
	assert.Equal(t, "revise", qcRes.Verdict.Decision, "remaining blocker keeps revise verdict")
	require.Len(t, qcRes.OpenIssues, 1)
	assert.Equal(t, blockers[1].ID, qcRes.OpenIssues[0].ID, "handleQCRevise must only receive remaining blockers")

	summaries := qcVerdictSummaryEvents(events)
	require.Len(t, summaries, 1)
	assert.Equal(t, "revise", summaries[0].Decision)
	assert.Equal(t, "revise", summaries[0].OriginalDecision)
	assert.Equal(t, 1, summaries[0].TriagedDowngrades)
	assert.Equal(t, []string{blockers[0].ID}, summaries[0].TriageDowngradedIDs)
	assert.Equal(t, 1, summaries[0].BlockerCount)
	assert.Equal(t, 1, summaries[0].NitCount)

	duoIssues := duoReviewBlockingIssues(ledger)
	require.Len(t, duoIssues, 1)
	assert.Equal(t, blockers[1].ID, duoIssues[0].ID, "duo_review must never see downgraded nits")
	assert.Nil(t, duoReviewBlockingIssues(nil))

	prompt := buildQCPrompt(nil, "", 3, criteria, ledger)
	blockerHeader := "Previously opened unresolved issues (verify and close via sofa_qc_resolve_issues if fixed):"
	infoHeader := "Previously recorded non-blocking nits/suggestions (informational only; do not block pass):"
	require.Contains(t, prompt, blockerHeader)
	require.Contains(t, prompt, infoHeader)
	blockerHeaderIdx := strings.Index(prompt, blockerHeader)
	infoHeaderIdx := strings.Index(prompt, infoHeader)
	require.Less(t, blockerHeaderIdx, infoHeaderIdx)
	blockerIdx := strings.Index(prompt[blockerHeaderIdx:infoHeaderIdx], blockers[1].ID)
	require.NotEqual(t, -1, blockerIdx, "remaining blocker must be listed in the blocker section")
	downgradedIdx := strings.Index(prompt[infoHeaderIdx:], blockers[0].ID)
	require.NotEqual(t, -1, downgradedIdx, "downgraded nit must be informational only")

	recovered := formatRecoveredQCPrompt(ledger, true)
	require.NotEmpty(t, recovered)
	require.Contains(t, recovered, blockers[1].ID)
	require.Contains(t, recovered, blockers[1].Message)
}

func TestReviseTriagePhase_ZeroBlockersRecoveredPromptIsEmptyAndGateSkips(t *testing.T) {
	t.Parallel()
	ledger, criteria := newOnlyNitLedger(t)
	require.Empty(t, formatRecoveredQCPrompt(ledger, false))
	require.Empty(t, formatRecoveredQCPrompt(nil, false))

	called := false
	completer := funcReviseTriageCompleter(func(context.Context, ReviseTriageRequest) (ReviseTriageAssessment, error) {
		called = true
		return ReviseTriageAssessment{}, nil
	})
	r, _ := newTriageRunnerWithControlPlane(t, completer)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	qcRes := &session.QCResult{SessionID: "qc-1", Verdict: session.QCVerdict{Decision: "revise", Summary: "stale revise"}}

	result, err := r.runReviseTriageGate(context.Background(), st, qcRes)
	require.NoError(t, err)
	assert.False(t, called, "gate is not invoked when there are no open blockers")
	assert.False(t, result.emitted)
	assert.Equal(t, "revise", qcRes.Verdict.Decision)
	assert.Empty(t, events)
}

func TestReviseTriagePhase_FailOpenKeepsBlockersAndWarns(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		respond func(blockers []session.QCIssue) (ReviseTriageAssessment, error)
	}{
		{
			name: "child deadline exceeded",
			respond: func([]session.QCIssue) (ReviseTriageAssessment, error) {
				return ReviseTriageAssessment{}, context.DeadlineExceeded
			},
		},
		{
			name: "provider http 500",
			respond: func([]session.QCIssue) (ReviseTriageAssessment, error) {
				return ReviseTriageAssessment{}, errors.New("provider returned HTTP 500")
			},
		},
		{
			name: "malformed json response",
			respond: func(blockers []session.QCIssue) (ReviseTriageAssessment, error) {
				_, err := ParseReviseTriageResponse(`{"decisions":[`, issueIDs(blockers))
				return ReviseTriageAssessment{}, err
			},
		},
		{
			name: "unknown issue id from real parser",
			respond: func(blockers []session.QCIssue) (ReviseTriageAssessment, error) {
				_, err := ParseReviseTriageResponse(`{"decisions":[{"issue_id":"QC-999","decision":"downgrade_to_nit","rationale":"nit"}]}`, issueIDs(blockers))
				return ReviseTriageAssessment{}, err
			},
		},
		{
			name: "unknown issue id bypassing parser",
			respond: func([]session.QCIssue) (ReviseTriageAssessment, error) {
				return ReviseTriageAssessment{Decisions: []ReviseTriageDecision{{
					IssueID: "QC-999", Decision: ReviseTriageDecisionDowngradeToNit, Rationale: "nit",
				}}}, nil
			},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger, criteria := newTriageLedger(t)
			called := 0
			completer := funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
				called++
				return tc.respond(req.Input.Issues)
			})
			r, _ := newTriageRunnerWithControlPlane(t, completer)
			var events []harnessruntime.Event
			st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
			qcRes := newQCReviseResult(ledger)

			result, err := r.runReviseTriageGate(context.Background(), st, qcRes)
			require.NoError(t, err)
			assert.Equal(t, 1, called)
			assert.False(t, result.emitted, "fail-open must let caller emit the normal revise summary")
			assert.Equal(t, "revise", qcRes.Verdict.Decision)
			assert.Len(t, qcRes.OpenIssues, 2)
			assert.Empty(t, ledger.OpenBlockerIssuesSnapshot()[0].NegotiationHistory)
			assert.Len(t, ledger.OpenBlockerIssuesSnapshot(), 2)
			assert.Empty(t, qcVerdictSummaryEvents(events))

			warnings := sessionWarningEvents(events)
			require.Len(t, warnings, 1)
			assert.Equal(t, "qc", warnings[0].SessionRole)
			assert.Equal(t, 2, warnings[0].Round)
			assert.Contains(t, warnings[0].Text, "revise triage")
		})
	}
}

func issueIDs(issues []session.QCIssue) []string {
	ids := make([]string, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	return ids
}

func TestReviseTriageValidationRejectsInvalidAssessments(t *testing.T) {
	t.Parallel()
	blockers := []session.QCIssue{{ID: "QC-001"}, {ID: "QC-002"}}
	cases := []struct {
		name       string
		decisions  []ReviseTriageDecision
		wantValid  bool
		wantDownID []string
	}{
		{name: "keep all", decisions: []ReviseTriageDecision{
			{IssueID: "QC-001", Decision: ReviseTriageDecisionKeepBlocker},
			{IssueID: "QC-002", Decision: ReviseTriageDecisionKeepBlocker},
		}, wantValid: true},
		{name: "missing decision defaults keep", decisions: nil, wantValid: true},
		{name: "empty id", decisions: []ReviseTriageDecision{{IssueID: "  ", Decision: ReviseTriageDecisionKeepBlocker}}, wantValid: false},
		{name: "unknown id", decisions: []ReviseTriageDecision{{IssueID: "QC-999", Decision: ReviseTriageDecisionKeepBlocker}}, wantValid: false},
		{name: "duplicate id", decisions: []ReviseTriageDecision{
			{IssueID: "QC-001", Decision: ReviseTriageDecisionKeepBlocker},
			{IssueID: "QC-001", Decision: ReviseTriageDecisionKeepBlocker},
		}, wantValid: false},
		{name: "empty rationale downgrade", decisions: []ReviseTriageDecision{{IssueID: "QC-001", Decision: ReviseTriageDecisionDowngradeToNit, Rationale: "  "}}, wantValid: false},
		{name: "invalid decision", decisions: []ReviseTriageDecision{{IssueID: "QC-001", Decision: "downgrade"}}, wantValid: false},
		{name: "valid downgrade trims", decisions: []ReviseTriageDecision{{IssueID: " QC-001 ", Decision: ReviseTriageDecisionDowngradeToNit, Rationale: "  style nit  "}}, wantValid: true, wantDownID: []string{"QC-001"}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			downgrades, valid := validateReviseTriageAssessment(ReviseTriageAssessment{Decisions: tc.decisions}, blockers)
			require.Equal(t, tc.wantValid, valid)
			if !tc.wantValid {
				assert.Nil(t, downgrades)
				return
			}
			var ids []string
			for _, d := range downgrades {
				ids = append(ids, d.IssueID)
				assert.Equal(t, "style nit", d.Rationale)
			}
			assert.Equal(t, tc.wantDownID, ids)
		})
	}
}

func TestReviseTriagePhase_ParentCancellationWins(t *testing.T) {
	t.Parallel()
	t.Run("already canceled", func(t *testing.T) {
		t.Parallel()
		ledger, criteria := newTriageLedger(t)
		called := false
		completer := funcReviseTriageCompleter(func(context.Context, ReviseTriageRequest) (ReviseTriageAssessment, error) {
			called = true
			return ReviseTriageAssessment{}, nil
		})
		r, _ := newTriageRunnerWithControlPlane(t, completer)
		var events []harnessruntime.Event
		st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
		qcRes := newQCReviseResult(ledger)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		result, err := r.runReviseTriageGate(ctx, st, qcRes)
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, result.emitted)
		assert.False(t, called)
		assert.Len(t, ledger.OpenBlockerIssuesSnapshot(), 2)
		assert.Empty(t, events)
	})

	t.Run("canceled while completer errors", func(t *testing.T) {
		t.Parallel()
		ledger, criteria := newTriageLedger(t)
		ctx, cancel := context.WithCancel(context.Background())
		completer := funcReviseTriageCompleter(func(ctx context.Context, _ ReviseTriageRequest) (ReviseTriageAssessment, error) {
			cancel()
			return ReviseTriageAssessment{}, context.Canceled
		})
		r, _ := newTriageRunnerWithControlPlane(t, completer)
		var events []harnessruntime.Event
		st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
		qcRes := newQCReviseResult(ledger)

		result, err := r.runReviseTriageGate(ctx, st, qcRes)
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, result.emitted)
		assert.Len(t, ledger.OpenBlockerIssuesSnapshot(), 2)
		assert.Empty(t, events, "parent cancellation must not emit warning or summary")
	})

	t.Run("canceled while completer succeeds", func(t *testing.T) {
		t.Parallel()
		ledger, criteria := newTriageLedger(t)
		blockers := ledger.OpenBlockerIssuesSnapshot()
		ctx, cancel := context.WithCancel(context.Background())
		completer := funcReviseTriageCompleter(func(context.Context, ReviseTriageRequest) (ReviseTriageAssessment, error) {
			cancel()
			return ReviseTriageAssessment{Decisions: []ReviseTriageDecision{{
				IssueID: blockers[0].ID, Decision: ReviseTriageDecisionDowngradeToNit, Rationale: "nit",
			}}}, nil
		})
		r, _ := newTriageRunnerWithControlPlane(t, completer)
		var events []harnessruntime.Event
		st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
		qcRes := newQCReviseResult(ledger)

		result, err := r.runReviseTriageGate(ctx, st, qcRes)
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, result.emitted)
		assert.Len(t, ledger.OpenBlockerIssuesSnapshot(), 2, "no downgrade after parent cancellation")
		assert.Empty(t, events)
	})
}

func TestReviseTriagePhase_SkipsWhenDisabledOrMisconfigured(t *testing.T) {
	t.Parallel()
	t.Run("disabled", func(t *testing.T) {
		t.Parallel()
		ledger, criteria := newTriageLedger(t)
		worker := triageTestWorker()
		worker.QC.ReviseTriage = nil
		called := false
		completer := funcReviseTriageCompleter(func(context.Context, ReviseTriageRequest) (ReviseTriageAssessment, error) {
			called = true
			return ReviseTriageAssessment{}, nil
		})
		r, _ := newTriageRunnerWithControlPlane(t, completer)
		var events []harnessruntime.Event
		st := newTriageState(t, ledger, criteria, worker, triageTestProviders(), &events)
		qcRes := newQCReviseResult(ledger)

		result, err := r.runReviseTriageGate(context.Background(), st, qcRes)
		require.NoError(t, err)
		assert.False(t, called)
		assert.False(t, result.emitted)
		assert.Empty(t, events)
		assert.Len(t, ledger.OpenBlockerIssuesSnapshot(), 2)
	})

	t.Run("provider missing", func(t *testing.T) {
		t.Parallel()
		ledger, criteria := newTriageLedger(t)
		called := false
		completer := funcReviseTriageCompleter(func(context.Context, ReviseTriageRequest) (ReviseTriageAssessment, error) {
			called = true
			return ReviseTriageAssessment{}, nil
		})
		r, _ := newTriageRunnerWithControlPlane(t, completer)
		var events []harnessruntime.Event
		st := newTriageState(t, ledger, criteria, triageTestWorker(), map[string]provider.Config{}, &events)
		qcRes := newQCReviseResult(ledger)

		result, err := r.runReviseTriageGate(context.Background(), st, qcRes)
		require.NoError(t, err)
		assert.False(t, called)
		assert.False(t, result.emitted)
		require.Len(t, sessionWarningEvents(events), 1)
		assert.Contains(t, sessionWarningEvents(events)[0].Text, "model provider not found")
		assert.Len(t, ledger.OpenBlockerIssuesSnapshot(), 2)
	})

	t.Run("invalid settings", func(t *testing.T) {
		t.Parallel()
		ledger, criteria := newTriageLedger(t)
		worker := triageTestWorker()
		rt := workerspec.DefaultQCReviseTriageSpec()
		rt.ModelProvider = cty.NullVal(cty.EmptyObject)
		rt.ModelProviderSet = true
		worker.QC.ReviseTriage = rt
		called := false
		completer := funcReviseTriageCompleter(func(context.Context, ReviseTriageRequest) (ReviseTriageAssessment, error) {
			called = true
			return ReviseTriageAssessment{}, nil
		})
		r, _ := newTriageRunnerWithControlPlane(t, completer)
		var events []harnessruntime.Event
		st := newTriageState(t, ledger, criteria, worker, triageTestProviders(), &events)
		qcRes := newQCReviseResult(ledger)

		result, err := r.runReviseTriageGate(context.Background(), st, qcRes)
		require.NoError(t, err)
		assert.False(t, called)
		assert.False(t, result.emitted)
		require.Len(t, sessionWarningEvents(events), 1)
		assert.Contains(t, sessionWarningEvents(events)[0].Text, "revise triage skipped")
	})

	t.Run("nil completer", func(t *testing.T) {
		t.Parallel()
		ledger, criteria := newTriageLedger(t)
		r, _ := newTriageRunnerWithControlPlane(t, nil)
		var events []harnessruntime.Event
		st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
		qcRes := newQCReviseResult(ledger)

		result, err := r.runReviseTriageGate(context.Background(), st, qcRes)
		require.NoError(t, err)
		assert.False(t, result.emitted)
		require.Len(t, sessionWarningEvents(events), 1)
		assert.Contains(t, sessionWarningEvents(events)[0].Text, "completer is not configured")
		assert.Len(t, ledger.OpenBlockerIssuesSnapshot(), 2)
	})
}

func TestReviseTriagePhase_KeepBlockerNoProjectionAndReset(t *testing.T) {
	t.Parallel()
	ledger, criteria := newTriageLedger(t)
	blockers := ledger.OpenBlockerIssuesSnapshot()
	completer := funcReviseTriageCompleter(func(context.Context, ReviseTriageRequest) (ReviseTriageAssessment, error) {
		return ReviseTriageAssessment{Decisions: []ReviseTriageDecision{
			{IssueID: blockers[0].ID, Decision: ReviseTriageDecisionKeepBlocker},
			{IssueID: blockers[1].ID, Decision: ReviseTriageDecisionKeepBlocker},
		}}, nil
	})
	r, _ := newTriageRunnerWithControlPlane(t, completer)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	qcRes := newQCReviseResult(ledger)

	result, err := r.runReviseTriageGate(context.Background(), st, qcRes)
	require.NoError(t, err)
	assert.False(t, result.emitted)
	assert.Equal(t, "revise", qcRes.Verdict.Decision)
	assert.Empty(t, events)
	assert.Len(t, ledger.OpenBlockerIssuesSnapshot(), 2)

	// Caller emits one normal summary on the unchanged revise path.
	st.emitQCVerdictSummary(qcRes.Verdict, ledger.OpenIssuesSnapshot())
	summaries := qcVerdictSummaryEvents(events)
	require.Len(t, summaries, 1)
	assert.Empty(t, summaries[0].OriginalDecision)
	assert.Zero(t, summaries[0].TriagedDowngrades)
	assert.Empty(t, summaries[0].TriageDowngradedIDs)

	// A stale projection must be cleared at the start of the next round.
	st.recordReviseTriageProjection([]string{"QC-001"})
	st.resetQCVerdictTriageProjection()
	events = nil
	st.emitQCVerdictSummary(qcRes.Verdict, ledger.OpenIssuesSnapshot())
	summaries = qcVerdictSummaryEvents(events)
	require.Len(t, summaries, 1)
	assert.Empty(t, summaries[0].OriginalDecision)
	assert.Zero(t, summaries[0].TriagedDowngrades)
	assert.Empty(t, summaries[0].TriageDowngradedIDs)
}

func TestQCRoundVerdictSummary_TriageFieldsRoundTripAndLegacyCompat(t *testing.T) {
	t.Parallel()
	summary := QCRoundVerdictSummary{
		Round:               2,
		Decision:            "pass",
		Summary:             "all blockers downgraded",
		OriginalDecision:    "revise",
		TriagedDowngrades:   2,
		TriageDowngradedIDs: []string{"QC-001", "QC-002"},
		Timestamp:           time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC),
	}
	encoded, err := json.Marshal(summary)
	require.NoError(t, err)
	parsed, ok := ParseQCRoundVerdictSummary(string(encoded))
	require.True(t, ok)
	assert.Equal(t, "revise", parsed.OriginalDecision)
	assert.Equal(t, 2, parsed.TriagedDowngrades)
	assert.Equal(t, []string{"QC-001", "QC-002"}, parsed.TriageDowngradedIDs)

	legacy := `{"round":1,"decision":"revise","summary":"old","blocker_count":1,"nit_count":0,"issues":[],"timestamp":"2026-05-01T10:00:00Z"}`
	legacyParsed, ok := ParseQCRoundVerdictSummary(legacy)
	require.True(t, ok)
	assert.Empty(t, legacyParsed.OriginalDecision)
	assert.Zero(t, legacyParsed.TriagedDowngrades)
	assert.Empty(t, legacyParsed.TriageDowngradedIDs)

	legacyEncoded, err := json.Marshal(QCRoundVerdictSummary{Round: 1, Decision: "revise"})
	require.NoError(t, err)
	assert.NotContains(t, string(legacyEncoded), "original_decision")
	assert.NotContains(t, string(legacyEncoded), "triaged_downgrades")
	assert.NotContains(t, string(legacyEncoded), "triage_downgraded_ids")
}

func TestLookupReviseTriageProviderAndBuildPromptPartition(t *testing.T) {
	t.Parallel()
	providerCfg := provider.Config{Type: provider.TypeOpenAI, Endpoint: "https://example.test/v1"}
	catalog := map[string]provider.Config{
		"model_provider.openai": providerCfg,
		"fast":                  providerCfg,
	}
	for _, addr := range []string{"model_provider.openai", "openai", "model_provider.fast", "fast"} {
		got, ok := lookupReviseTriageProvider(catalog, addr)
		require.True(t, ok, "address %q must resolve", addr)
		assert.Equal(t, "https://example.test/v1", got.Endpoint)
	}
	_, ok := lookupReviseTriageProvider(catalog, "")
	assert.False(t, ok)
	_, ok = lookupReviseTriageProvider(catalog, "model_provider.missing")
	assert.False(t, ok)
	_, ok = lookupReviseTriageProvider(nil, "model_provider.openai")
	assert.False(t, ok)

	ledger, criteria := newTriageLedger(t)
	require.NoError(t, ledger.DowngradeIssueToNit("QC-001", "revise_triage", "style nit"))
	prompt := buildQCPrompt(nil, "", 1, criteria, ledger)
	blockerHeader := "Previously opened unresolved issues (verify and close via sofa_qc_resolve_issues if fixed):"
	infoHeader := "Previously recorded non-blocking nits/suggestions (informational only; do not block pass):"
	require.Contains(t, prompt, blockerHeader)
	require.Contains(t, prompt, infoHeader)
	require.Less(t, strings.Index(prompt, blockerHeader), strings.Index(prompt, infoHeader))

	// Only non-blocking issues still uses the informational section without the blocker section.
	nitLedger, nitCriteria := newOnlyNitLedger(t)
	nitPrompt := buildQCPrompt(nil, "", 2, nitCriteria, nitLedger)
	assert.NotContains(t, nitPrompt, blockerHeader)
	assert.Contains(t, nitPrompt, infoHeader)
}

type triageHeadGitAdapter struct {
	git.Adapter
	head string
	err  error
}

func (a triageHeadGitAdapter) HeadSHA(context.Context, string) (string, error) {
	if a.err != nil {
		return "", a.err
	}
	return a.head, nil
}

func newTriageLedgerWithIssuePath(t *testing.T, issuePath string) (*session.QCLedger, map[string]string) {
	t.Helper()
	criteria := map[string]string{"quality": "Implementation quality"}
	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	ledger.SetCurrentRound(2)
	_, err = ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "BUG",
		Message:          "defect in " + issuePath,
		Severity:         session.QCSeverityBlocker,
		Path:             issuePath,
		RealisticTrigger: "caller triggers the path",
		ReproSnippet:     "repro: invoke handler with invalid input",
		RepairHint:       "Handle the invalid input in " + issuePath + " and return a typed error.",
	}})
	require.NoError(t, err)
	return ledger, criteria
}

func seedTriageDiffRepo(t *testing.T, changed map[string]string) (string, string, string) {
	t.Helper()
	dir := initGitRepoForDiffTest(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha\nbeta\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b-base\n"), 0o600))
	runGitForTest(t, dir, "add", ".")
	runGitForTest(t, dir, "commit", "-m", "base")
	baseSHA := runGitForTest(t, dir, "rev-parse", "HEAD")
	for name, content := range changed {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	runGitForTest(t, dir, "add", ".")
	runGitForTest(t, dir, "commit", "-m", "candidate")
	headSHA := runGitForTest(t, dir, "rev-parse", "HEAD")
	return dir, baseSHA, headSHA
}

func TestReviseTriagePhase_ForwardsHostContextAndPriorDecisions(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := seedTriageDiffRepo(t, map[string]string{
		"a.txt": "alpha\nbeta\nadded-in-a\n",
		"b.txt": "b-base\nonly-in-b\n",
	})
	ledger, criteria := newTriageLedgerWithIssuePath(t, "a.txt")
	artifactsDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(artifactsDir, "summary.md"), []byte("summary artifact excerpt"), 0o600))

	var captured ReviseTriagePromptInput
	completer := funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
		captured = req.Input
		decisions := make([]ReviseTriageDecision, 0, len(req.Input.Issues))
		for _, issue := range req.Input.Issues {
			decisions = append(decisions, ReviseTriageDecision{IssueID: issue.ID, Decision: ReviseTriageDecisionKeepBlocker})
		}
		return ReviseTriageAssessment{Decisions: decisions}, nil
	})
	gitAdapter := triageHeadGitAdapter{head: headSHA}
	cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{InitialEpoch: triageTestEpoch})
	require.NoError(t, err)
	r := &WorkerRunner{deps: WorkerRunnerDeps{ControlPlane: cp, ReviseTriage: completer, GitAdapter: gitAdapter}}

	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	st.roots.workspaceDir = dir
	st.roots.artifactsDir = artifactsDir
	st.baseSHA = baseSHA
	st.lastWorkSummary = "worker completion claim"
	st.boardConversation = []session.ConversationEntry{
		{TimelineSeq: 1, Epoch: triageTestEpoch, Kind: session.ConversationKindHumanMessage, Text: "Only fix a.txt"},
		{TimelineSeq: 2, Epoch: triageTestEpoch, Kind: session.ConversationKindDecisionResponse, Question: "Plan?", SelectedOption: "Approve", Text: "answer detail"},
		{TimelineSeq: 3, Epoch: triageTestEpoch, Kind: session.ConversationKindAgentReply, Text: "agent reply text"},
	}
	st.freshQCHumanDecision = "approve option A"
	st.freshQCHumanPlan = "keep scope minimal"

	_, err = r.runReviseTriageGate(context.Background(), st, newQCReviseResult(ledger))
	require.NoError(t, err)

	assert.Contains(t, captured.WorkerSummary, "worker completion claim")
	assert.Contains(t, captured.WorkerSummary, "summary artifact excerpt")
	assert.Contains(t, captured.GitDiffSummary, "git diff --stat:")
	assert.Contains(t, captured.GitDiffSummary, "a.txt")
	assert.Contains(t, captured.GitDiffSummary, "b.txt")
	assert.Contains(t, captured.GitDiffSummary, "Targeted diff hunks:")
	assert.Contains(t, captured.GitDiffSummary, "added-in-a")
	assert.NotContains(t, captured.GitDiffSummary, "only-in-b")
	assert.Contains(t, captured.PriorHumanDecisions, "Only fix a.txt")
	assert.Contains(t, captured.PriorHumanDecisions, "Approve")
	assert.Contains(t, captured.PriorHumanDecisions, "answer detail")
	assert.Contains(t, captured.PriorHumanDecisions, "approve option A")
	assert.Contains(t, captured.PriorHumanDecisions, "keep scope minimal")
	assert.NotContains(t, captured.PriorHumanDecisions, "agent reply text")

	prompt := BuildReviseTriagePrompt(captured)
	require.Contains(t, prompt, "<untrusted_worker_summary>")
	require.Contains(t, prompt, "<untrusted_git_diff>")
	require.Contains(t, prompt, "<untrusted_prior_decisions>")
}

func TestReviseTriagePhase_RedactsNewContextBeforeComplete(t *testing.T) {
	t.Parallel()
	const secret = "SUPERSECRET-abc123"
	dir, baseSHA, headSHA := seedTriageDiffRepo(t, map[string]string{
		"a.txt": "alpha\nbeta\nleaked " + secret + "\n",
		"b.txt": "b-base\n",
	})
	ledger, criteria := newTriageLedgerWithIssuePath(t, "a.txt")
	var captured ReviseTriagePromptInput
	completer := funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
		captured = req.Input
		return ReviseTriageAssessment{Decisions: []ReviseTriageDecision{{IssueID: req.Input.Issues[0].ID, Decision: ReviseTriageDecisionKeepBlocker}}}, nil
	})
	gitAdapter := triageHeadGitAdapter{head: headSHA}
	cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{InitialEpoch: triageTestEpoch})
	require.NoError(t, err)
	r := &WorkerRunner{deps: WorkerRunnerDeps{ControlPlane: cp, ReviseTriage: completer, GitAdapter: gitAdapter}}

	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	st.roots.workspaceDir = dir
	st.baseSHA = baseSHA
	st.lastWorkSummary = "worker summary leaks " + secret
	st.boardConversation = []session.ConversationEntry{
		{TimelineSeq: 1, Epoch: triageTestEpoch, Kind: session.ConversationKindHumanMessage, Text: "operator note " + secret},
	}
	ctx := WithSecretRedactor(context.Background(), redact.NewStrict([]string{secret}))
	_, err = r.runReviseTriageGate(ctx, st, newQCReviseResult(ledger))
	require.NoError(t, err)

	assert.NotEmpty(t, captured.WorkerSummary)
	assert.NotEmpty(t, captured.GitDiffSummary)
	assert.NotEmpty(t, captured.PriorHumanDecisions)
	assert.NotContains(t, captured.WorkerSummary, secret)
	assert.NotContains(t, captured.GitDiffSummary, secret)
	assert.NotContains(t, captured.PriorHumanDecisions, secret)
	assert.NotContains(t, BuildReviseTriagePrompt(captured), secret)
}

func TestReviseTriagePhase_GitDiffContextFailOpen(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := seedTriageDiffRepo(t, map[string]string{"a.txt": "alpha\nbeta\nchanged\n"})
	cases := []struct {
		name         string
		workspaceDir string
		baseSHA      string
		headSHA      string
		headErr      bool
	}{
		{name: "invalid base sha", workspaceDir: dir, baseSHA: "not-a-sha", headSHA: headSHA},
		{name: "head lookup error", workspaceDir: dir, baseSHA: baseSHA, headSHA: headSHA, headErr: true},
		{name: "workspace is not a git repo", workspaceDir: t.TempDir(), baseSHA: baseSHA, headSHA: headSHA},
		{name: "unchanged candidate", workspaceDir: dir, baseSHA: baseSHA, headSHA: baseSHA},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger, criteria := newTriageLedger(t)
			var captured ReviseTriagePromptInput
			called := false
			completer := funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
				called = true
				captured = req.Input
				decisions := make([]ReviseTriageDecision, 0, len(req.Input.Issues))
				for _, issue := range req.Input.Issues {
					decisions = append(decisions, ReviseTriageDecision{IssueID: issue.ID, Decision: ReviseTriageDecisionKeepBlocker})
				}
				return ReviseTriageAssessment{Decisions: decisions}, nil
			})
			gitAdapter := triageHeadGitAdapter{head: tc.headSHA}
			if tc.headErr {
				gitAdapter = triageHeadGitAdapter{err: errors.New("head lookup failed")}
			}
			cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{InitialEpoch: triageTestEpoch})
			require.NoError(t, err)
			r := &WorkerRunner{deps: WorkerRunnerDeps{ControlPlane: cp, ReviseTriage: completer, GitAdapter: gitAdapter}}
			var events []harnessruntime.Event
			st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
			st.roots.workspaceDir = tc.workspaceDir
			st.baseSHA = tc.baseSHA

			result, err := r.runReviseTriageGate(context.Background(), st, newQCReviseResult(ledger))
			require.NoError(t, err)
			assert.True(t, called)
			assert.False(t, result.emitted)
			assert.Empty(t, captured.GitDiffSummary)
			assert.Empty(t, sessionWarningEvents(events))
		})
	}
}

func TestAbsorbWorkResultRetainsLatestWorkerSummary(t *testing.T) {
	t.Parallel()
	st := &runState{lastWorkSummary: "old summary"}
	st.absorbWorkResult(session.WorkResult{Outcome: session.PhaseOutcome{Summary: "  new summary  "}})
	assert.Equal(t, "new summary", st.lastWorkSummary)
	st.absorbWorkResult(session.WorkResult{})
	assert.Equal(t, "new summary", st.lastWorkSummary)
}
