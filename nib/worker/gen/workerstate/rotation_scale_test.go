package workerstate

import (
	"context"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	domain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
)

const rotationScaleAttempts = 4096

func seedCompletedAttemptsForRotationScale(t *testing.T, m *TaskWorkerActor) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < rotationScaleAttempts; i++ {
		lease := fmt.Sprintf("l%d", i)
		task := fmt.Sprintf("t%d", i)
		attempt := uint64(i + 1)
		reserve, err := m.OnBeginReserve(ctx, reserveRequest("uuid-p1", lease, task, 1, attempt))
		require.NoError(t, err)
		require.Equal(t, domain.ReserveAccepted, reserve.Outcome)
		commit, err := m.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: "uuid-p1", Key: reserve.Key})
		require.NoError(t, err)
		require.Equal(t, domain.CommitAccepted, commit.Outcome)
		settle, err := m.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "uuid-p1", Key: reserve.Key})
		require.NoError(t, err)
		require.Equal(t, domain.SettleCompleted, settle.Outcome)
	}
}

func TestMachine_EpochHistoryRotationIsLinearAndBounded(t *testing.T) {
	m, err := NewMachine("uuid-p1", 1, 1)
	require.NoError(t, err)
	t.Cleanup(m.Close)

	seedCompletedAttemptsForRotationScale(t, m)
	ctrlBefore, domBefore := m.Snapshot()
	require.Len(t, ctrlBefore.Completed, 1, "operational ledger must stay bounded")
	require.Equal(t, []string{"lease:l4095"}, ctrlBefore.CompletedOrder)
	require.Len(t, ctrlBefore.ExecCount, rotationScaleAttempts, "epoch execution history must survive eviction")
	require.Equal(t, 1, ctrlBefore.ExecCount["lease:l0"])
	require.Equal(t, ctrlBefore.ExecCount, domBefore.ExecCount)

	runtime.GC()
	var memBefore, memAfter runtime.MemStats
	runtime.ReadMemStats(&memBefore)
	start := time.Now()
	_, err = m.OnSelfFenceRotate(context.Background(), &domain.SelfFenceRotateReq{NewProcessID: "uuid-p2"})
	elapsed := time.Since(start)
	runtime.ReadMemStats(&memAfter)
	require.NoError(t, err)

	allocated := memAfter.TotalAlloc - memBefore.TotalAlloc
	require.Less(t, allocated, uint64(32<<20),
		"rotation cleared %d epoch entries but allocated %d bytes in %s; whole-map reset must stay linear",
		rotationScaleAttempts, allocated, elapsed)

	ctrlAfter, domAfter := m.Snapshot()
	require.Equal(t, "uuid-p2", ctrlAfter.CurrentProcess)
	require.Empty(t, ctrlAfter.ExecCount)
	require.Empty(t, domAfter.ExecCount)
	require.Empty(t, ctrlAfter.Completed)
	require.Empty(t, ctrlAfter.CompletedOrder)
	require.Empty(t, ctrlAfter.CompletedOwner)
	require.Zero(t, ctrlAfter.ActiveCount)

	ctx := context.Background()
	replay, err := m.OnBeginReserve(ctx, reserveRequest("uuid-p2", "l0", "t0", 1, 1))
	require.NoError(t, err)
	require.Equal(t, domain.ReserveAccepted, replay.Outcome)
	require.Equal(t, "lease:l0", replay.Key)
	commit, err := m.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: "uuid-p2", Key: replay.Key})
	require.NoError(t, err)
	require.Equal(t, domain.CommitAccepted, commit.Outcome)
	settle, err := m.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "uuid-p2", Key: replay.Key})
	require.NoError(t, err)
	require.Equal(t, domain.SettleCompleted, settle.Outcome)
	ctrlReused, domReused := m.Snapshot()
	require.Equal(t, map[string]int{"lease:l0": 1}, ctrlReused.ExecCount)
	require.Equal(t, ctrlReused.ExecCount, domReused.ExecCount)
}
