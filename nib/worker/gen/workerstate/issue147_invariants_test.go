package workerstate

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/turnrt"
	domain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
)

func TestIssue147_TaskWorker_InvariantHookAcceptsRuntimeIDs(t *testing.T) {
	t.Parallel()
	hookCalls := 0
	actor, err := NewTaskWorkerActor(turnrt.Config[WorkerStateCtrl, WorkerStateDomain]{
		MachineType: "TaskWorkerActor",
		MachineID:   t.Name(),
		InvariantHook: func(WorkerStateCtrl, WorkerStateDomain) error {
			hookCalls++
			return nil
		},
	}, &WorkerStateLogic{})
	require.NoError(t, err)
	t.Cleanup(actor.Close)
	ctx := context.Background()

	realProcessID := "proc-7f3c9a2e-b2d1-4c5a-9e8f-1a2b3c4d5e6f"
	initResp, err := actor.OnInit(ctx, &domain.InitReq{
		ProcessID:      realProcessID,
		MaxConcurrency: 3,
		LedgerLimit:    8,
	})
	require.NoError(t, err)
	require.Equal(t, domain.InitApplied, initResp.Outcome)

	realLeaseID := "lease-4f2a8c1b-9d3e-4a7f-8b2c-5e6d7f8a9b0c"
	realTaskID := "task-9c8b7a6d-5e4f-4a3b-9c2d-1e0f9a8b7c6d"
	key := mustReserve(t, actor, reserveRequest(realProcessID, realLeaseID, realTaskID, 4, 2))
	require.NotEmpty(t, key)
	require.Positive(t, hookCalls, "generated hook wrapper must invoke caller hook")

	ctrl, _ := actor.Snapshot()
	require.NoError(t, CheckInvariants(ctrl))
	require.Equal(t, realProcessID, ctrl.CurrentProcess)
	require.Equal(t, 1, ctrl.ActiveCount)
	require.Equal(t, 1, ctrl.SlotPhase[key])

	require.NoError(t, actor.rt.RegisterAction("Issue147InjectDrift", func(_ context.Context, turn *turnrt.Turn[WorkerStateCtrl, WorkerStateDomain], _ ...any) error {
		working := turn.WorkControl()
		working.ActiveCount++
		turn.SetWorkControl(working)
		return nil
	}))
	err = actor.rt.Run(ctx, "Issue147InjectDrift")
	require.Error(t, err)
	require.Contains(t, err.Error(), "Inv_CapacityNeverExceeded")

	after, _ := actor.Snapshot()
	require.Equal(t, 1, after.ActiveCount, "rejected transition must roll back")
	require.Equal(t, 1, after.SlotPhase[key])
}
