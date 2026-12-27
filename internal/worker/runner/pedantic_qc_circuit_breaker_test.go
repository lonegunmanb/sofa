package runner

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

type stubGatekeeperEngine struct {
	sandboxruntime.Engine
	batches [][]workerspec.GatekeeperConfig
	failure *GatekeeperFailure
}

func (e *stubGatekeeperEngine) RunCommands(_ context.Context, batch sandboxruntime.CommandBatchSpec) (*sandboxruntime.CommandFailure, error) {
	gatekeepers := make([]workerspec.GatekeeperConfig, 0, len(batch.Commands))
	for _, command := range batch.Commands {
		gatekeepers = append(gatekeepers, workerspec.GatekeeperConfig{
			Name:             command.Name,
			Command:          slices.Clone(command.Command),
			WorkingDir:       command.WorkingDir,
			Timeout:          command.Timeout,
			ExpectExitCode:   command.ExpectExitCode,
			RequireCleanTree: command.RequireCleanWorktree,
		})
	}
	e.batches = append(e.batches, append([]workerspec.GatekeeperConfig(nil), gatekeepers...))
	if e.failure == nil {
		return nil, nil
	}
	return &sandboxruntime.CommandFailure{
		CommandName: e.failure.Name,
		Command:     slices.Clone(e.failure.Command),
		ExitCode:    e.failure.ExitCode,
		Expected:    e.failure.ExpectedExitCode,
		Stdout:      e.failure.Stdout,
		Stderr:      e.failure.Stderr,
		DirtyPaths:  slices.Clone(e.failure.DirtyFiles),
		TimedOut:    e.failure.TimedOut,
		Message:     e.failure.Message,
	}, nil
}

func pedanticThresholdWorker(value int, set bool) workerspec.Config {
	w := triageTestWorker()
	rt := *w.QC.ReviseTriage
	rt.MaxConsecutivePedanticRounds = value
	rt.MaxConsecutivePedanticRoundsSet = set
	w.QC.ReviseTriage = &rt
	return w
}

func downgradeAllTriageCompleter(calls *int) ReviseTriageCompleter {
	return funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
		*calls++
		decisions := make([]ReviseTriageDecision, 0, len(req.Input.Issues))
		for _, issue := range req.Input.Issues {
			decisions = append(decisions, ReviseTriageDecision{
				IssueID:   issue.ID,
				Decision:  ReviseTriageDecisionDowngradeToNit,
				Rationale: "pedantic nit",
			})
		}
		return ReviseTriageAssessment{Decisions: decisions}, nil
	})
}

func openNewBlockerRound(t *testing.T, ledger *session.QCLedger, st *runState, round int, codes ...string) *session.QCResult {
	t.Helper()
	ledger.SetCurrentRound(round)
	st.qcRound = round
	inputs := make([]session.QCIssueInput, 0, len(codes))
	for _, code := range codes {
		inputs = append(inputs, session.QCIssueInput{
			Criterion:        "quality",
			Code:             code,
			Message:          "new pedantic claim " + code,
			Severity:         session.QCSeverityBlocker,
			RealisticTrigger: "reviewer nitpicks",
			ReproSnippet:     "repro: pedantic counterexample for " + code,
			RepairHint:       "Satisfy the reported invariant for " + code + " and add a regression test.",
		})
	}
	_, err := ledger.OpenIssues(inputs)
	require.NoError(t, err)
	return newQCReviseResult(ledger)
}

func TestIssue136_ConsecutiveAllPedanticRoundsTripCircuitBreaker(t *testing.T) {
	t.Parallel()
	ledger, criteria := newTriageLedger(t)
	calls := 0
	r, cp := newTriageRunnerWithControlPlane(t, downgradeAllTriageCompleter(&calls))
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)

	qcRes := newQCReviseResult(ledger)
	result, err := r.runReviseTriageGate(context.Background(), st, qcRes)
	require.NoError(t, err)
	require.True(t, result.allPedantic)
	assert.Equal(t, 1, st.consecutivePedanticQCRounds)
	assert.False(t, st.qcCircuitBroken)
	assert.Equal(t, "pass", qcRes.Verdict.Decision)
	assert.Equal(t, 1, calls)

	summaries := qcVerdictSummaryEvents(events)
	require.Len(t, summaries, 1)
	assert.Equal(t, "pass", summaries[0].Decision)
	assert.Equal(t, 1, summaries[0].ConsecutivePedanticRounds)
	assert.False(t, summaries[0].QCCircuitBroken)

	qcRes2 := openNewBlockerRound(t, ledger, st, 3, "PED")
	result2, err := r.runReviseTriageGate(context.Background(), st, qcRes2)
	require.NoError(t, err)
	require.True(t, result2.allPedantic)
	assert.Equal(t, 2, st.consecutivePedanticQCRounds)
	assert.True(t, st.qcCircuitBroken)
	assert.Equal(t, "pass", qcRes2.Verdict.Decision)
	assert.Equal(t, 2, calls)

	summaries = qcVerdictSummaryEvents(events)
	require.Len(t, summaries, 2)
	second := summaries[1]
	assert.Equal(t, "pass", second.Decision)
	assert.Equal(t, "revise", second.OriginalDecision)
	assert.Equal(t, 2, second.ConsecutivePedanticRounds)
	assert.True(t, second.QCCircuitBroken)

	snap, err := cp.LoadQCLedgerSnapshot(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, snap)
	restored, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	require.NoError(t, restored.Restore(snap))
	consecutive, broken := restored.PedanticCircuitState()
	assert.Equal(t, 2, consecutive)
	assert.True(t, broken)
}

func TestIssue136_RealBlockerResetsConsecutivePedanticCounter(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		keep bool
	}{
		{name: "partial downgrade keeps blocker", keep: true},
		{name: "all blockers kept", keep: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger, criteria := newTriageLedger(t)
			calls := 0
			r, cp := newTriageRunnerWithControlPlane(t, downgradeAllTriageCompleter(&calls))
			var events []harnessruntime.Event
			st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)

			result, err := r.runReviseTriageGate(context.Background(), st, newQCReviseResult(ledger))
			require.NoError(t, err)
			require.True(t, result.allPedantic)
			require.Equal(t, 1, st.consecutivePedanticQCRounds)

			r.deps.ReviseTriage = funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
				calls++
				decisions := make([]ReviseTriageDecision, 0, len(req.Input.Issues))
				for i, issue := range req.Input.Issues {
					if tc.keep && i == 0 {
						decisions = append(decisions, ReviseTriageDecision{
							IssueID:   issue.ID,
							Decision:  ReviseTriageDecisionDowngradeToNit,
							Rationale: "pedantic nit",
						})
						continue
					}
					decisions = append(decisions, ReviseTriageDecision{
						IssueID:   issue.ID,
						Decision:  ReviseTriageDecisionKeepBlocker,
						Rationale: "real defect",
					})
				}
				return ReviseTriageAssessment{Decisions: decisions}, nil
			})
			qcRes := openNewBlockerRound(t, ledger, st, 3, "REAL-A", "REAL-B")
			next, err := r.runReviseTriageGate(context.Background(), st, qcRes)
			require.NoError(t, err)
			assert.False(t, next.allPedantic)
			assert.Equal(t, 0, st.consecutivePedanticQCRounds)
			assert.False(t, st.qcCircuitBroken)
			assert.Equal(t, "revise", qcRes.Verdict.Decision)

			summaries := qcVerdictSummaryEvents(events)
			if tc.keep {
				require.Len(t, summaries, 2)
				last := summaries[1]
				assert.Equal(t, "revise", last.Decision)
				assert.Equal(t, 0, last.ConsecutivePedanticRounds)
				assert.False(t, last.QCCircuitBroken)
			} else {
				require.Len(t, summaries, 1, "all-kept verdict is emitted by the QC round phase, not the gate")
			}

			snap, err := cp.LoadQCLedgerSnapshot(context.Background())
			require.NoError(t, err)
			restored, err := session.NewQCLedger(criteria)
			require.NoError(t, err)
			require.NoError(t, restored.Restore(snap))
			consecutive, broken := restored.PedanticCircuitState()
			assert.Equal(t, 0, consecutive)
			assert.False(t, broken)
		})
	}
}

func TestIssue136_CircuitBreakerThresholds(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name            string
		worker          workerspec.Config
		wantThreshold   int
		wantBrokenRound int
	}{
		{
			name:            "legacy omitted default trips at 2",
			worker:          pedanticThresholdWorker(0, false),
			wantThreshold:   2,
			wantBrokenRound: 2,
		},
		{
			name:            "explicit zero disables circuit breaker",
			worker:          pedanticThresholdWorker(0, true),
			wantThreshold:   0,
			wantBrokenRound: 0,
		},
		{
			name:            "custom threshold 3 trips on third round",
			worker:          pedanticThresholdWorker(3, true),
			wantThreshold:   3,
			wantBrokenRound: 3,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			settings, err := workerspec.EffectiveReviseTriageSettings(tc.worker)
			require.NoError(t, err)
			assert.Equal(t, tc.wantThreshold, settings.MaxConsecutivePedanticRounds)

			ledger, criteria := newTriageLedger(t)
			calls := 0
			r, _ := newTriageRunnerWithControlPlane(t, downgradeAllTriageCompleter(&calls))
			var events []harnessruntime.Event
			st := newTriageState(t, ledger, criteria, tc.worker, triageTestProviders(), &events)

			for round := 1; round <= 3; round++ {
				var qcRes *session.QCResult
				if round == 1 {
					qcRes = newQCReviseResult(ledger)
				} else {
					qcRes = openNewBlockerRound(t, ledger, st, round+1, "PED-"+string(rune('A'+round)))
				}
				result, err := r.runReviseTriageGate(context.Background(), st, qcRes)
				require.NoError(t, err)
				require.True(t, result.allPedantic)
				assert.Equal(t, round, st.consecutivePedanticQCRounds)
				wantBroken := tc.wantBrokenRound > 0 && round >= tc.wantBrokenRound
				assert.Equal(t, wantBroken, st.qcCircuitBroken)
				summaries := qcVerdictSummaryEvents(events)
				require.Len(t, summaries, round)
				assert.Equal(t, wantBroken, summaries[round-1].QCCircuitBroken)
				assert.Equal(t, round, summaries[round-1].ConsecutivePedanticRounds)
			}
			assert.Equal(t, 3, calls)
		})
	}
}

func TestIssue136_CleanQCPassBreaksConsecutivePedanticStreak(t *testing.T) {
	t.Parallel()
	ledger, criteria := newTriageLedger(t)
	calls := 0
	r, cp := newTriageRunnerWithControlPlane(t, downgradeAllTriageCompleter(&calls))
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)

	result, err := r.runReviseTriageGate(context.Background(), st, newQCReviseResult(ledger))
	require.NoError(t, err)
	require.True(t, result.allPedantic)
	require.Equal(t, 1, st.consecutivePedanticQCRounds)

	clean := &session.QCResult{Verdict: session.QCVerdict{Decision: "pass", Summary: "clean"}}
	cleanResult, err := r.runReviseTriageGate(context.Background(), st, clean)
	require.NoError(t, err)
	assert.False(t, cleanResult.allPedantic)
	assert.Equal(t, 0, st.consecutivePedanticQCRounds)
	assert.False(t, st.qcCircuitBroken)
	assertPersistedPedanticState(t, cp, criteria, 0, false)

	qcRes := openNewBlockerRound(t, ledger, st, 3, "PED")
	next, err := r.runReviseTriageGate(context.Background(), st, qcRes)
	require.NoError(t, err)
	require.True(t, next.allPedantic)
	assert.Equal(t, 1, st.consecutivePedanticQCRounds, "clean pass must break the earlier all-pedantic streak")
	assert.False(t, st.qcCircuitBroken, "default threshold 2 must not trip on nonconsecutive all-pedantic rounds")
	assert.Equal(t, 2, calls)
	assertPersistedPedanticState(t, cp, criteria, 1, false)
}

func TestIssue136_CleanPassResetKeepsLatchedCircuitBreaker(t *testing.T) {
	t.Parallel()
	ledger, criteria := newTriageLedger(t)
	ledger.SetPedanticCircuitState(2, true)
	r, cp := newTriageRunnerWithControlPlane(t, nil)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)

	clean := &session.QCResult{Verdict: session.QCVerdict{Decision: "pass", Summary: "clean"}}
	_, err := r.runReviseTriageGate(context.Background(), st, clean)
	require.NoError(t, err)
	assert.Equal(t, 0, st.consecutivePedanticQCRounds)
	assert.True(t, st.qcCircuitBroken, "clean reset must not unlatch an already tripped breaker")
	assertPersistedPedanticState(t, cp, criteria, 0, true)
}

func assertPersistedPedanticState(t *testing.T, cp *LocalNodeControlPlane, criteria map[string]string, wantConsecutive int, wantBroken bool) {
	t.Helper()
	snap, err := cp.LoadQCLedgerSnapshot(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, snap)
	restored, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	require.NoError(t, restored.Restore(snap))
	consecutive, broken := restored.PedanticCircuitState()
	assert.Equal(t, wantConsecutive, consecutive)
	assert.Equal(t, wantBroken, broken)
}

func TestIssue136_CircuitBreakerSkipsQCRoundWithoutLaunchingSession(t *testing.T) {
	t.Parallel()
	ledger, criteria := newTriageLedger(t)
	ledger.SetPedanticCircuitState(2, true)
	r, _ := newTriageRunnerWithControlPlane(t, nil)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	st.refreshBoard = func() {}
	require.False(t, st.qcCircuitBroken)

	outcome, action, err := r.runQCRoundPhase(context.Background(), st)
	require.NoError(t, err)
	assert.Equal(t, loopNext, action)
	assert.Equal(t, NodeOutcome{}, outcome)
	assert.True(t, st.qcCircuitBroken)
	assert.Equal(t, 2, st.consecutivePedanticQCRounds)
	assert.Equal(t, 3, st.qcRound)

	summaries := qcVerdictSummaryEvents(events)
	require.Len(t, summaries, 1)
	summary := summaries[0]
	assert.Equal(t, "pass", summary.Decision)
	assert.True(t, summary.QCCircuitBroken)
	assert.Equal(t, 2, summary.ConsecutivePedanticRounds)
	assert.Equal(t, 3, summary.Round)
	assert.Contains(t, summary.Summary, "circuit breaker")

	consecutive, broken := ledger.PedanticCircuitState()
	assert.Equal(t, 2, consecutive)
	assert.True(t, broken)
}

func TestIssue136_GatekeeperFailureStillBlocksWhenCircuitBroken(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		maxReworks  int
		wantAction  loopAction
		wantFailed  bool
		wantReworks int
	}{
		{name: "exhausted fails", maxReworks: 0, wantAction: loopReturn, wantFailed: true, wantReworks: 0},
		{name: "rework continuation still required", maxReworks: 1, wantAction: loopContinue, wantReworks: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			worker := triageTestWorker()
			worker.QC.Gatekeepers = []workerspec.GatekeeperConfig{{
				Name:       "quality",
				Command:    []string{"go", "test", "./..."},
				WorkingDir: ".",
				Timeout:    "1m",
			}}
			ledger, criteria := newTriageLedger(t)
			ledger.SetPedanticCircuitState(2, true)
			var events []harnessruntime.Event
			st := newTriageState(t, ledger, criteria, worker, triageTestProviders(), &events)
			st.qcCircuitBroken = true
			st.maxGKReworks = tc.maxReworks
			st.refreshBoard = func() {}

			engine := &stubGatekeeperEngine{failure: &GatekeeperFailure{
				Name:     "quality",
				Command:  []string{"go", "test", "./..."},
				ExitCode: 1,
			}}
			r := &WorkerRunner{deps: WorkerRunnerDeps{SandboxEngine: engine}}

			outcome, action, err := r.runGatekeeperPhase(context.Background(), st)
			require.NoError(t, err)
			assert.Equal(t, tc.wantAction, action)
			assert.Len(t, engine.batches, 1, "gatekeeper must still execute even when QC circuit is broken")
			assert.Equal(t, tc.wantReworks, st.gatekeeperReworks)
			if tc.wantFailed {
				assert.Equal(t, StatusFailed, outcome.Status)
				assert.Contains(t, outcome.FailureReason, "quality")
			} else {
				assert.Equal(t, NodeOutcome{}, outcome)
				assert.NotEmpty(t, st.reworkPrompt)
			}
			assert.True(t, st.qcCircuitBroken)
			assert.Equal(t, 2, st.qcRound, "gatekeeper phase must not advance or skip QC admission")
		})
	}
}
