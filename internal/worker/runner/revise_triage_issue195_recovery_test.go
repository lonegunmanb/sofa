package runner

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/stretchr/testify/require"
)

const (
	issue195RecoverySummaryA = "The default request path still needs guards."
	issue195RecoverySummaryB = "Default callers are covered; only a debug-only configuration remains."
)

func newIssue195RecoveryLedger(t *testing.T) (*session.QCLedger, map[string]string) {
	t.Helper()
	criteria := map[string]string{"quality": "Implementation quality"}
	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	ledger.SetCurrentRound(1)
	_, err = ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "MISSING_GUARD",
		Message:          "missing guard on the default request path",
		Severity:         session.QCSeverityBlocker,
		RealisticTrigger: "A default request omits optional inputs.",
		ReproSnippet:     "Handle(Request{})",
		RepairHint:       "Guard the optional input before processing it.",
	}})
	require.NoError(t, err)
	return ledger, criteria
}

func newIssue195RecoveryControlPlane(t *testing.T, statePath string) *LocalNodeControlPlane {
	t.Helper()
	cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{
		InitialEpoch: triageTestEpoch,
		StatePath:    statePath,
	})
	require.NoError(t, err)
	return cp
}

func keepBlockerIssue195Assessment(issues []session.QCIssue) ReviseTriageAssessment {
	decisions := make([]ReviseTriageDecision, 0, len(issues))
	for _, issue := range issues {
		decisions = append(decisions, ReviseTriageDecision{
			IssueID:   issue.ID,
			Decision:  ReviseTriageDecisionKeepBlocker,
			Rationale: "Issue #195 recovery fixture keeps the blocker",
		})
	}
	return ReviseTriageAssessment{Decisions: decisions}
}

// TestIssue195_ChangedSummaryReopensTriageAfterRestart proves QC-001: the previous
// normalized verdict summary survives a full worker replacement via the persisted QC
// ledger/control-plane state, so a changed Round 2+ revise rationale still reopens
// revise-triage against the restored blocker IDs while an unchanged one skips it.
func TestIssue195_ChangedSummaryReopensTriageAfterRestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "control-plane.json")

	ledger1, criteria := newIssue195RecoveryLedger(t)
	round1Calls := 0
	cp1 := newIssue195RecoveryControlPlane(t, statePath)
	r1 := &WorkerRunner{deps: WorkerRunnerDeps{
		ControlPlane: cp1,
		ReviseTriage: funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
			round1Calls++
			return keepBlockerIssue195Assessment(req.Input.Issues), nil
		}),
	}}
	var events1 []harnessruntime.Event
	st1 := newTriageState(t, ledger1, criteria, triageTestWorker(), triageTestProviders(), &events1)
	st1.qcRound = 1
	qcRes1 := &session.QCResult{
		SessionID:  "qc-session-1",
		Verdict:    session.QCVerdict{Decision: "revise", Summary: issue195RecoverySummaryA},
		OpenIssues: ledger1.OpenIssuesSnapshot(),
	}
	gateResult1, err := r1.maybeRunReviseTriageGate(ctx, st1, qcRes1, false)
	require.NoError(t, err)
	require.False(t, gateResult1.emitted)
	require.Equal(t, 1, round1Calls, "Round 1 triage must run for the newly opened blocker")
	require.NoError(t, r1.persistQCLedgerForState(ctx, st1))

	saved, err := cp1.LoadQCLedgerSnapshot(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, saved)
	restoredRound, ok := session.QCLedgerSnapshotCurrentRound(saved)
	require.True(t, ok)
	require.Equal(t, 1, restoredRound)
	sessionView := new(session.QCLedger)
	require.NoError(t, sessionView.Restore(saved), "session ledger restore must tolerate the runner-owned summary field")
	require.Len(t, sessionView.OpenBlockerIssuesSnapshot(), 1)

	for _, tc := range []struct {
		name       string
		summary    string
		wantCalls  int
		wantPrompt string
	}{
		{name: "changed_summary_reopens_triage", summary: issue195RecoverySummaryB, wantCalls: 1, wantPrompt: issue195RecoverySummaryB},
		{name: "unchanged_summary_skips_triage", summary: issue195RecoverySummaryA, wantCalls: 0},
		{name: "whitespace_only_change_skips_triage", summary: " \t" + issue195RecoverySummaryA + "\n ", wantCalls: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cp2 := newIssue195RecoveryControlPlane(t, statePath)
			var seen []ReviseTriagePromptInput
			r2 := &WorkerRunner{deps: WorkerRunnerDeps{
				ControlPlane: cp2,
				ReviseTriage: funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
					seen = append(seen, req.Input)
					return keepBlockerIssue195Assessment(req.Input.Issues), nil
				}),
			}}
			ledger2, err := session.NewQCLedger(criteria)
			require.NoError(t, err)
			var events2 []harnessruntime.Event
			st2 := newTriageState(t, ledger2, criteria, triageTestWorker(), triageTestProviders(), &events2)
			st2.qcRound = 0
			require.NoError(t, r2.restoreQCLedgerSnapshot(ctx, st2))
			require.Equal(t, qcVerdictSummaryDigest(issue195RecoverySummaryA, nil), st2.prevQCVerdictSummaryDigest,
				"restored runner state must carry the previous round's verdict summary digest")
			st2.initLoopState()
			require.Equal(t, 1, st2.qcRound)
			st2.qcRound++
			ledger2.SetCurrentRound(st2.qcRound)
			require.False(t, ledger2.HasNewBlockerOrHintUpdateInRound(st2.effectiveQCAuditRound()),
				"Round 2 reuses the restored blocker without a new blocker or hint update")

			qcRes2 := &session.QCResult{
				SessionID:  "qc-session-2",
				Verdict:    session.QCVerdict{Decision: "revise", Summary: tc.summary},
				OpenIssues: ledger2.OpenIssuesSnapshot(),
			}
			_, err = r2.maybeRunReviseTriageGate(ctx, st2, qcRes2, false)
			require.NoError(t, err)
			require.Len(t, seen, tc.wantCalls)
			if tc.wantCalls == 1 {
				require.Equal(t, 2, seen[0].Round)
				require.Equal(t, tc.wantPrompt, seen[0].QCVerdictSummary)
				require.ElementsMatch(t, []string{"QC-001"}, issue195RecoveryIDs(seen[0].Issues))
			}
		})
	}
}

// TestIssue195_PersistedVerdictSummaryDigestIsFixedSizeAndLegacyCompatible proves the
// persisted comparison token is fixed-size and never carries rationale text, while legacy
// snapshots without the runner-owned field still restore their round and blockers with an
// empty baseline.
func TestIssue195_PersistedVerdictSummaryDigestIsFixedSizeAndLegacyCompatible(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ledger, criteria := newIssue195RecoveryLedger(t)
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), new([]harnessruntime.Event))
	st.qcRound = 1
	longSummary := strings.Repeat("界", reviseTriageQCVerdictSummaryMaxBytes) + "tail beyond prompt cap"
	st.recordQCVerdictSummary(ctx, longSummary)
	require.Len(t, st.prevQCVerdictSummaryDigest, 64)
	require.True(t, isQCVerdictSummaryDigest(st.prevQCVerdictSummaryDigest))

	cp := newIssue195RecoveryControlPlane(t, filepath.Join(t.TempDir(), "bounded.json"))
	r := &WorkerRunner{deps: WorkerRunnerDeps{ControlPlane: cp}}
	require.NoError(t, r.persistQCLedgerForState(ctx, st))
	boundedSnap, err := cp.LoadQCLedgerSnapshot(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, boundedSnap)
	require.NotContains(t, string(boundedSnap), "界", "snapshot must persist only the digest, never rationale text")
	restoredView := new(session.QCLedger)
	require.NoError(t, restoredView.Restore(boundedSnap))
	require.Equal(t, st.prevQCVerdictSummaryDigest, extractPrevQCVerdictSummaryDigest(boundedSnap, nil))

	legacyWithSummary, err := json.Marshal(map[string]any{
		"criteria":                       criteria,
		"current_round":                  1,
		"runner_prev_qc_verdict_summary": issue195RecoverySummaryA,
	})
	require.NoError(t, err)
	require.Equal(t, qcVerdictSummaryDigest(issue195RecoverySummaryA, nil),
		extractPrevQCVerdictSummaryDigest(legacyWithSummary, nil))

	legacyLedger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	legacyLedger.SetCurrentRound(1)
	_, err = legacyLedger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "LEGACY",
		Message:          "legacy open blocker",
		Severity:         session.QCSeverityBlocker,
		RealisticTrigger: "legacy trigger",
		ReproSnippet:     "Handle(Request{})",
		RepairHint:       "legacy hint",
	}})
	require.NoError(t, err)
	legacySnap, err := legacyLedger.Snapshot()
	require.NoError(t, err)
	require.Empty(t, extractPrevQCVerdictSummaryDigest(legacySnap, nil))
	legacyCP := newIssue195RecoveryControlPlane(t, filepath.Join(t.TempDir(), "legacy.json"))
	require.NoError(t, legacyCP.SaveQCLedgerSnapshot(ctx, triageTestEpoch, legacySnap))

	legacyStateLedger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	legacyState := newTriageState(t, legacyStateLedger, criteria, triageTestWorker(), triageTestProviders(), new([]harnessruntime.Event))
	legacyState.qcRound = 0
	legacyRunner := &WorkerRunner{deps: WorkerRunnerDeps{ControlPlane: legacyCP}}
	require.NoError(t, legacyRunner.restoreQCLedgerSnapshot(ctx, legacyState))
	require.Empty(t, legacyState.prevQCVerdictSummaryDigest)
	require.Equal(t, 1, legacyState.resumeRound)
	require.Len(t, legacyStateLedger.OpenBlockerIssuesSnapshot(), 1)
}

func issue195ReviseQCResult(ledger *session.QCLedger, summary string) *session.QCResult {
	return &session.QCResult{
		SessionID:  "qc-session-issue195",
		Verdict:    session.QCVerdict{Decision: "revise", Summary: summary},
		OpenIssues: ledger.OpenIssuesSnapshot(),
	}
}

func newIssue195RecordingRunner(cp *LocalNodeControlPlane, seen *[]ReviseTriagePromptInput) *WorkerRunner {
	return &WorkerRunner{deps: WorkerRunnerDeps{
		ControlPlane: cp,
		ReviseTriage: funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
			*seen = append(*seen, req.Input)
			return keepBlockerIssue195Assessment(req.Input.Issues), nil
		}),
	}}
}

func issue195RestoreRoundTwoState(
	t *testing.T,
	ctx context.Context,
	statePath string,
	criteria map[string]string,
) (*WorkerRunner, *runState, *session.QCLedger, *[]ReviseTriagePromptInput) {
	t.Helper()
	var seen []ReviseTriagePromptInput
	cp := newIssue195RecoveryControlPlane(t, statePath)
	r := newIssue195RecordingRunner(cp, &seen)
	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), new([]harnessruntime.Event))
	st.qcRound = 0
	require.NoError(t, r.restoreQCLedgerSnapshot(ctx, st))
	require.Equal(t, 1, st.resumeRound)
	st.initLoopState()
	require.Equal(t, 1, st.qcRound)
	st.qcRound++
	ledger.SetCurrentRound(st.qcRound)
	require.False(t, ledger.HasNewBlockerOrHintUpdateInRound(st.effectiveQCAuditRound()),
		"Round 2 must reuse the restored blocker without a new blocker or hint update")
	return r, st, ledger, &seen
}

// TestIssue195_OversizedUnchangedSummarySkipsTriageInProcessAndAfterRestore proves QC-002:
// identical normalized rationales over the 8 KiB prompt cap must not reopen revise-triage,
// while an edit beyond byte 8192 must still reopen it exactly once.
func TestIssue195_OversizedUnchangedSummarySkipsTriageInProcessAndAfterRestore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	longPrefix := strings.Repeat("Same evidence. ", 650)
	original := longPrefix + "The default request path still needs guards."
	changed := longPrefix + "debug-only path remains."
	require.Greater(t, len(original), reviseTriageQCVerdictSummaryMaxBytes)

	t.Run("in_process", func(t *testing.T) {
		t.Parallel()
		ledger, criteria := newIssue195RecoveryLedger(t)
		var seen []ReviseTriagePromptInput
		cp := newIssue195RecoveryControlPlane(t, filepath.Join(t.TempDir(), "in-process.json"))
		r := newIssue195RecordingRunner(cp, &seen)
		st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), new([]harnessruntime.Event))
		st.qcRound = 1
		ledger.SetCurrentRound(1)
		_, err := r.maybeRunReviseTriageGate(ctx, st, issue195ReviseQCResult(ledger, original), false)
		require.NoError(t, err)
		require.Len(t, seen, 1)

		st.qcRound++
		ledger.SetCurrentRound(st.qcRound)
		require.False(t, ledger.HasNewBlockerOrHintUpdateInRound(st.effectiveQCAuditRound()))
		_, err = r.maybeRunReviseTriageGate(ctx, st, issue195ReviseQCResult(ledger, " \t"+original+"\n"), false)
		require.NoError(t, err)
		require.Len(t, seen, 1, "identical normalized oversized rationale must not reopen triage in-process")

		_, err = r.maybeRunReviseTriageGate(ctx, st, issue195ReviseQCResult(ledger, changed), false)
		require.NoError(t, err)
		require.Len(t, seen, 2, "suffix edit past byte 8192 must reopen triage in-process")
		require.ElementsMatch(t, []string{"QC-001"}, issue195RecoveryIDs(seen[1].Issues))
	})

	t.Run("after_snapshot_restore", func(t *testing.T) {
		t.Parallel()
		statePath := filepath.Join(t.TempDir(), "restore.json")
		ledger, criteria := newIssue195RecoveryLedger(t)
		var seedSeen []ReviseTriagePromptInput
		seedCP := newIssue195RecoveryControlPlane(t, statePath)
		seedRunner := newIssue195RecordingRunner(seedCP, &seedSeen)
		seedState := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), new([]harnessruntime.Event))
		seedState.qcRound = 1
		ledger.SetCurrentRound(1)
		_, err := seedRunner.maybeRunReviseTriageGate(ctx, seedState, issue195ReviseQCResult(ledger, original), false)
		require.NoError(t, err)
		require.Len(t, seedSeen, 1)
		require.NoError(t, seedRunner.persistQCLedgerForState(ctx, seedState))

		unchangedRunner, unchangedState, unchangedLedger, unchangedSeen := issue195RestoreRoundTwoState(t, ctx, statePath, criteria)
		_, err = unchangedRunner.maybeRunReviseTriageGate(ctx, unchangedState,
			issue195ReviseQCResult(unchangedLedger, " \t"+original+"\n"), false)
		require.NoError(t, err)
		require.Empty(t, *unchangedSeen, "identical normalized oversized rationale must not reopen triage after restore")

		changedRunner, changedState, changedLedger, changedSeen := issue195RestoreRoundTwoState(t, ctx, statePath, criteria)
		_, err = changedRunner.maybeRunReviseTriageGate(ctx, changedState,
			issue195ReviseQCResult(changedLedger, changed), false)
		require.NoError(t, err)
		require.Len(t, *changedSeen, 1, "suffix edit past byte 8192 must reopen triage after restore")
		require.ElementsMatch(t, []string{"QC-001"}, issue195RecoveryIDs((*changedSeen)[0].Issues))
	})
}

// TestIssue195_VerdictSummarySecretsNeverPersistAndOrdinaryComparisonSurvivesRestart proves
// QC-003: registered credentials in a verdict rationale never reach the saved snapshot, even
// when they straddle the 8 KiB prompt cap, and ordinary unchanged/changed comparison still
// works after reopening the disk-backed control plane.
func TestIssue195_VerdictSummarySecretsNeverPersistAndOrdinaryComparisonSurvivesRestart(t *testing.T) {
	t.Parallel()
	const canary = "test-credential-qc195-canary-"
	secret := canary + strings.Repeat("z", 192)
	redactor := redact.NewStrict([]string{secret})
	ctx := WithSecretRedactor(context.Background(), redactor)
	require.NotEqual(t, secret, redactor.ScrubStrict(secret))

	for _, tc := range []struct {
		name    string
		summary string
	}{
		{name: "below_cap", summary: "Diagnostics pasted this credential: " + secret},
		{name: "straddling_cap", summary: strings.Repeat("x", (reviseTriageQCVerdictSummaryMaxBytes-100)) + " " + secret},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			statePath := filepath.Join(t.TempDir(), tc.name+".json")
			ledger, criteria := newIssue195RecoveryLedger(t)
			var seen []ReviseTriagePromptInput
			cp := newIssue195RecoveryControlPlane(t, statePath)
			r := newIssue195RecordingRunner(cp, &seen)
			st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), new([]harnessruntime.Event))
			st.qcRound = 1
			ledger.SetCurrentRound(1)
			_, err := r.maybeRunReviseTriageGate(ctx, st, issue195ReviseQCResult(ledger, tc.summary), false)
			require.NoError(t, err)
			require.Len(t, seen, 1)
			require.NotContains(t, seen[0].QCVerdictSummary, secret)
			require.NotContains(t, seen[0].QCVerdictSummary, canary)
			require.NoError(t, r.persistQCLedgerForState(ctx, st))

			reopened := newIssue195RecoveryControlPlane(t, statePath)
			snapshot, err := reopened.LoadQCLedgerSnapshot(ctx)
			require.NoError(t, err)
			require.NotEmpty(t, snapshot)
			require.NotContains(t, string(snapshot), secret)
			require.NotContains(t, string(snapshot), canary)
			require.Equal(t, st.prevQCVerdictSummaryDigest, extractPrevQCVerdictSummaryDigest(snapshot, redactor))
			sessionView := new(session.QCLedger)
			require.NoError(t, sessionView.Restore(snapshot))
			require.Len(t, sessionView.OpenBlockerIssuesSnapshot(), 1)

			unchangedRunner, unchangedState, unchangedLedger, unchangedSeen := issue195RestoreRoundTwoState(t, ctx, statePath, criteria)
			_, err = unchangedRunner.maybeRunReviseTriageGate(ctx, unchangedState,
				issue195ReviseQCResult(unchangedLedger, " \t"+tc.summary+"\n"), false)
			require.NoError(t, err)
			require.Empty(t, *unchangedSeen, "unchanged scrubbed rationale must skip triage after restore")

			changedRunner, changedState, changedLedger, changedSeen := issue195RestoreRoundTwoState(t, ctx, statePath, criteria)
			_, err = changedRunner.maybeRunReviseTriageGate(ctx, changedState,
				issue195ReviseQCResult(changedLedger, "The default request path is fixed; only debug mode remains."), false)
			require.NoError(t, err)
			require.Len(t, *changedSeen, 1, "changed ordinary rationale must reopen triage after restore")
		})
	}
}

func issue195RecoveryIDs(issues []session.QCIssue) []string {
	ids := make([]string, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	return ids
}
