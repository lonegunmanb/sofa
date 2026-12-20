package runner

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
)

func TestIssue136_RecoveredCheckpointCircuitStateRehydratesFreshControlPlane(t *testing.T) {
	t.Parallel()
	_, criteria := newTriageLedger(t)
	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	calls := 0
	r, cp := newTriageRunnerWithControlPlane(t, downgradeAllTriageCompleter(&calls))
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	st.hasRecoveredPedanticCircuit = true
	st.recoveredConsecutivePedantic = 1
	st.recoveredQCCircuitBroken = false

	require.NoError(t, r.restoreQCLedgerSnapshot(context.Background(), st))
	assert.Equal(t, 1, st.consecutivePedanticQCRounds)
	assert.False(t, st.qcCircuitBroken)
	consecutive, broken := ledger.PedanticCircuitState()
	assert.Equal(t, 1, consecutive)
	assert.False(t, broken)

	snapshot, err := cp.LoadQCLedgerSnapshot(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, snapshot, "recovered breaker state must be persisted so later checkpoint mirrors keep carrying it")
	restored, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	require.NoError(t, restored.Restore(snapshot))
	restoredConsecutive, restoredBroken := restored.PedanticCircuitState()
	assert.Equal(t, 1, restoredConsecutive)
	assert.False(t, restoredBroken)

	qcRes := openNewBlockerRound(t, ledger, st, 3, "PED")
	result, err := r.runReviseTriageGate(context.Background(), st, qcRes)
	require.NoError(t, err)
	require.True(t, result.allPedantic)
	assert.Equal(t, 1, calls)
	assert.Equal(t, 2, st.consecutivePedanticQCRounds)
	assert.True(t, st.qcCircuitBroken)

	summaries := qcVerdictSummaryEvents(events)
	require.Len(t, summaries, 1)
	assert.Equal(t, 2, summaries[0].ConsecutivePedanticRounds)
	assert.True(t, summaries[0].QCCircuitBroken)
}

func TestIssue136_ExistingControlPlaneSnapshotIsAuthoritativeOverCheckpointState(t *testing.T) {
	t.Parallel()
	_, criteria := newTriageLedger(t)
	r, cp := newTriageRunnerWithControlPlane(t, nil)
	seedLedger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	seedSnapshot, err := seedLedger.Snapshot()
	require.NoError(t, err)
	require.NoError(t, cp.SaveQCLedgerSnapshot(context.Background(), triageTestEpoch, seedSnapshot))

	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	st.hasRecoveredPedanticCircuit = true
	st.recoveredConsecutivePedantic = 2
	st.recoveredQCCircuitBroken = true

	require.NoError(t, r.restoreQCLedgerSnapshot(context.Background(), st))
	consecutive, broken := ledger.PedanticCircuitState()
	assert.Zero(t, consecutive, "control-plane ledger snapshot must win over embedded checkpoint state")
	assert.False(t, broken)
	assert.Zero(t, st.consecutivePedanticQCRounds)
	assert.False(t, st.qcCircuitBroken)
}

func TestIssue136_ApplyCheckpointPedanticCircuitRespectsEpochFence(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		record     checkpoint.CheckpointRecord
		wantHas    bool
		wantStreak int
		wantBroken bool
	}{
		{
			name:       "same epoch state captured",
			record:     checkpoint.CheckpointRecord{Epoch: 7, ConsecutivePedanticRounds: 2, QCCircuitBroken: true},
			wantHas:    true,
			wantStreak: 2,
			wantBroken: true,
		},
		{
			name:       "cross epoch record ignored",
			record:     checkpoint.CheckpointRecord{Epoch: 6, ConsecutivePedanticRounds: 2, QCCircuitBroken: true},
			wantHas:    false,
			wantStreak: 0,
			wantBroken: false,
		},
		{
			name:       "legacy same epoch record without fields remains zero",
			record:     checkpoint.CheckpointRecord{Epoch: 7},
			wantHas:    true,
			wantStreak: 0,
			wantBroken: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := &runState{}
			applyCheckpointPedanticCircuit(st, 7, tc.record)
			assert.Equal(t, tc.wantHas, st.hasRecoveredPedanticCircuit)
			assert.Equal(t, tc.wantStreak, st.recoveredConsecutivePedantic)
			assert.Equal(t, tc.wantBroken, st.recoveredQCCircuitBroken)
		})
	}
}

func TestIssue136_LegacyRecoveredCheckpointDoesNotPersistSnapshot(t *testing.T) {
	t.Parallel()
	_, criteria := newTriageLedger(t)
	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	r, cp := newTriageRunnerWithControlPlane(t, nil)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	applyCheckpointPedanticCircuit(st, triageTestEpoch, checkpoint.CheckpointRecord{Epoch: triageTestEpoch})

	require.NoError(t, r.restoreQCLedgerSnapshot(context.Background(), st))
	assert.Zero(t, st.consecutivePedanticQCRounds)
	assert.False(t, st.qcCircuitBroken)
	snapshot, err := cp.LoadQCLedgerSnapshot(context.Background())
	require.NoError(t, err)
	assert.Empty(t, snapshot)
}

func TestIssue136_NegativeRecoveredCircuitStreakFailsClosed(t *testing.T) {
	t.Parallel()
	_, criteria := newTriageLedger(t)
	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	r, _ := newTriageRunnerWithControlPlane(t, nil)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	st.hasRecoveredPedanticCircuit = true
	st.recoveredConsecutivePedantic = -1

	err = r.restoreQCLedgerSnapshot(context.Background(), st)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "negative consecutive_pedantic_rounds")
}

func TestIssue136_RecoveredTrippedBreakerRunsGatekeeperBeforeSkippingQC(t *testing.T) {
	t.Parallel()
	worker := triageTestWorker()
	worker.QC.Gatekeepers = []workerspec.GatekeeperConfig{{
		Name:       "quality",
		Command:    []string{"go", "test", "./..."},
		WorkingDir: ".",
		Timeout:    "1m",
	}}
	_, criteria := newTriageLedger(t)
	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	r, _ := newTriageRunnerWithControlPlane(t, nil)
	engine := &stubGatekeeperEngine{}
	r.deps.SandboxEngine = engine
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, worker, triageTestProviders(), &events)
	st.hasRecoveredPedanticCircuit = true
	st.recoveredConsecutivePedantic = 1
	st.recoveredQCCircuitBroken = true
	st.maxGKReworks = 0
	st.refreshBoard = func() {}

	require.NoError(t, r.restoreQCLedgerSnapshot(context.Background(), st))
	require.True(t, st.qcCircuitBroken)

	outcome, action, err := r.runGatekeeperPhase(context.Background(), st)
	require.NoError(t, err)
	assert.Equal(t, NodeOutcome{}, outcome)
	assert.Equal(t, loopNext, action)
	assert.Len(t, engine.batches, 1, "gatekeeper must still execute after breaker state is recovered")

	outcome, action, err = r.runQCRoundPhase(context.Background(), st)
	require.NoError(t, err)
	assert.Equal(t, NodeOutcome{}, outcome)
	assert.Equal(t, loopNext, action)
	summaries := qcVerdictSummaryEvents(events)
	require.Len(t, summaries, 1)
	assert.Equal(t, "pass", summaries[0].Decision)
	assert.True(t, summaries[0].QCCircuitBroken)
	assert.Equal(t, 1, summaries[0].ConsecutivePedanticRounds)
}
