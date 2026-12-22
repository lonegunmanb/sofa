package turngate

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/turnrt"
)

func TestIssue147_TurnGate_InvariantHookAcceptsRuntimeToolCallIDs(t *testing.T) {
	t.Parallel()
	fx := newTurnGateTestEffects(false)
	hookCalls := 0
	actor, err := NewTurnGateActor(turnrt.Config[TurnGateCtrl, TurnGateDomain]{
		MachineType: "TurnGate",
		MachineID:   t.Name(),
		InvariantHook: func(TurnGateCtrl, TurnGateDomain) error {
			hookCalls++
			return nil
		},
	}, NewTurnGateLogic(), fx)
	require.NoError(t, err)
	t.Cleanup(actor.Close)
	ctx := context.Background()

	realCallID := "toolu_01RealRuntimeCallID"
	pre, err := actor.OnObservePre(ctx, ObservePreRequest{ToolCall: realCallID, Decision: "ALLOW"})
	require.NoError(t, err)
	require.Equal(t, "ALLOW", pre.Decision)
	require.Positive(t, hookCalls, "generated hook wrapper must invoke caller hook")

	ctrl, _ := actor.Snapshot()
	require.NoError(t, CheckInvariants(ctrl))
	require.True(t, ctrl.Accounted[realCallID], "runtime tool-call ID must be accounted")
	require.Equal(t, int64(1), ctrl.InFlightNonHost)

	require.NoError(t, actor.rt.RegisterAction("Issue147InjectDrift", func(_ context.Context, turn *turnrt.Turn[TurnGateCtrl, TurnGateDomain], _ ...any) error {
		working := turn.WorkControl()
		working.InFlightNonHost++
		turn.SetWorkControl(working)
		return nil
	}))
	err = actor.rt.Run(ctx, "Issue147InjectDrift")
	require.Error(t, err)
	require.Contains(t, err.Error(), "Inv_InFlightAccounting")

	after, _ := actor.Snapshot()
	require.Equal(t, int64(1), after.InFlightNonHost, "rejected transition must roll back")
	require.True(t, after.Accounted[realCallID])

	_, err = actor.OnObservePost(ctx, ObservePostRequest{ToolCall: realCallID})
	require.NoError(t, err)
	finished, _ := actor.Snapshot()
	require.NoError(t, CheckInvariants(finished))
	require.Equal(t, int64(0), finished.InFlightNonHost)
}
