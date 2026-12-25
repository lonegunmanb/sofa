package workerstate_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/worker/gen/workerstate"
	"github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
)

func TestDrainMetadataTracksOnlyLiveReservations(t *testing.T) {
	m, err := workerstate.NewMachine("p1", 1, 4)
	require.NoError(t, err)
	t.Cleanup(m.Close)
	ctx := t.Context()
	for i := range 32 {
		id := fmt.Sprintf("task-%d", i)
		req := &domain.BeginReserveReq{ProcessID: "p1", TaskID: id, LeaseID: id, Key: "lease:" + id, ExecutorSupported: true}
		r, err := m.OnBeginReserve(ctx, req)
		require.NoError(t, err)
		require.Equal(t, domain.ReserveAccepted, r.Outcome)
		if i%2 == 0 {
			commit, err := m.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: "p1", Key: r.Key})
			require.NoError(t, err)
			require.Equal(t, domain.CommitAccepted, commit.Outcome)
			done, err := m.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "p1", Key: r.Key})
			require.NoError(t, err)
			require.True(t, done.Removed)
		} else {
			abort, err := m.OnRequestAbort(ctx, &domain.ControlReq{ProcessID: "p1", TaskID: id, LeaseID: id, Key: r.Key})
			require.NoError(t, err)
			require.Equal(t, domain.ControlMatched, abort.Outcome)
			done, err := m.OnRollbackReserve(ctx, &domain.RollbackReserveReq{ProcessID: "p1", Key: r.Key})
			require.NoError(t, err)
			require.True(t, done.Released)
		}
		ctrl, _ := m.Snapshot()
		require.Zero(t, ctrl.ActiveCount)
		require.Empty(t, ctrl.DrainEntryActive, "settled or rolled-back lease must not retain drain-entry metadata")
		require.Empty(t, ctrl.DrainExplicitAbort, "settled or rolled-back lease must not retain explicit-abort metadata")
	}
	ctrl, _ := m.Snapshot()
	require.NoError(t, workerstate.CheckInvariants(ctrl))
	resp, err := m.OnBeginShutdown(ctx, &domain.BeginShutdownReq{})
	require.NoError(t, err)
	require.Equal(t, domain.ShutdownApplied, resp.Outcome)
	ctrl, _ = m.Snapshot()
	require.True(t, ctrl.Draining)
	require.Empty(t, ctrl.DrainEntryActive)
	require.Empty(t, ctrl.DrainExplicitAbort)
	require.NoError(t, workerstate.CheckInvariants(ctrl))
}

func TestDrainMetadataDoesNotRetainAbortProvenanceAcrossKeyReuse(t *testing.T) {
	m, err := workerstate.NewMachine("p1", 1, 4)
	require.NoError(t, err)
	t.Cleanup(m.Close)
	ctx := t.Context()
	const key = "lease:reused"
	reserve := func() {
		t.Helper()
		resp, err := m.OnBeginReserve(ctx, &domain.BeginReserveReq{
			ProcessID: "p1", TaskID: "task-reused", LeaseID: "reused", Key: key, ExecutorSupported: true,
		})
		require.NoError(t, err)
		require.Equal(t, domain.ReserveAccepted, resp.Outcome)
		require.Equal(t, key, resp.Key)
	}
	reserve()
	abort, err := m.OnRequestAbort(ctx, &domain.ControlReq{ProcessID: "p1", TaskID: "task-reused", LeaseID: "reused", Key: key})
	require.NoError(t, err)
	require.Equal(t, domain.ControlMatched, abort.Outcome)
	ctrl, _ := m.Snapshot()
	require.True(t, ctrl.SlotAborted[key])
	require.True(t, ctrl.DrainExplicitAbort[key])
	rolledBack, err := m.OnRollbackReserve(ctx, &domain.RollbackReserveReq{ProcessID: "p1", Key: key})
	require.NoError(t, err)
	require.True(t, rolledBack.Released)
	ctrl, _ = m.Snapshot()
	require.False(t, ctrl.SlotAborted[key])
	require.NotContains(t, ctrl.DrainEntryActive, key)
	require.NotContains(t, ctrl.DrainExplicitAbort, key)

	reserve()
	ctrl, _ = m.Snapshot()
	require.False(t, ctrl.SlotAborted[key], "reused key must not inherit stale abort state")
	require.False(t, ctrl.DrainExplicitAbort[key], "reused key must not inherit stale abort provenance")
	require.False(t, ctrl.DrainEntryActive[key])
	require.NoError(t, workerstate.CheckInvariants(ctrl))
	shutdown, err := m.OnBeginShutdown(ctx, &domain.BeginShutdownReq{})
	require.NoError(t, err)
	require.Equal(t, domain.ShutdownApplied, shutdown.Outcome)
	commit, err := m.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: "p1", Key: key})
	require.NoError(t, err)
	require.Equal(t, domain.CommitAccepted, commit.Outcome)
	ctrl, _ = m.Snapshot()
	require.True(t, ctrl.Draining)
	require.False(t, ctrl.SlotAborted[key])
	require.False(t, ctrl.DrainExplicitAbort[key])
	require.True(t, ctrl.DrainEntryActive[key])
	require.NoError(t, workerstate.CheckInvariants(ctrl))
	settled, err := m.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "p1", Key: key})
	require.NoError(t, err)
	require.True(t, settled.Removed)
	ctrl, _ = m.Snapshot()
	require.Zero(t, ctrl.ActiveCount)
	require.Empty(t, ctrl.DrainEntryActive)
	require.Empty(t, ctrl.DrainExplicitAbort)
	require.NoError(t, workerstate.CheckInvariants(ctrl))
}
