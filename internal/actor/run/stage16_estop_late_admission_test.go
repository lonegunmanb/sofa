package run_test

import (
	"sync/atomic"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/stretchr/testify/require"
)

func TestQCStage16DeferredEstopIncludesLateRun(t *testing.T) {
	f := newStage16EvacuationRig(t, false)
	var reject atomic.Bool
	reject.Store(true)
	endpoint := stage16EstopLatchOutageEndpoint(t, f, &reject)
	ctrl := newStage16BlockingRunController()
	close(ctrl.releasePause)
	op, _ := stage16NewOperatorWithEndpoint(t, endpoint.URL, f.client.Token, run.OperatorOptions{SystemRunController: ctrl})

	pending, err := op.SystemEmergencyStop(t.Context(), &run.SystemEmergencyStopReq{Reason: "latch outage"})
	require.NoError(t, err)
	require.NotEmpty(t, pending.RegistryLatchError)
	require.False(t, pending.EStop)

	// Use the new-run admission check that RunActor.ApplyPlan uses.
	const runID = "started-during-latch-outage"
	admitted, err := op.UpsertRun(t.Context(), &run.UpsertRunReq{
		RequireNotPaused: true,
		Summary:          run.RunSummary{RunID: runID, Status: run.RunStatusRunning},
	})
	require.NoError(t, err)
	if !admitted.OK {
		require.Equal(t, run.ErrCodeSystemPaused, admitted.ErrorCode)
	}

	reject.Store(false)
	_, err = op.RecoverActiveRuns(t.Context(), &run.RecoverActiveRunsReq{})
	require.NoError(t, err)
	active, err := op.GetSystemPause(t.Context(), &run.GetSystemPauseReq{})
	require.NoError(t, err)
	require.True(t, active.EStop)
	latch, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
	require.NoError(t, err)
	require.True(t, latch.Blocked)
	if admitted.OK {
		managed := append(append([]string{}, active.PendingRunIDs...), active.AppliedRunIDs...)
		require.Contains(t, managed, runID, "active E-Stop must fence a running Run admitted while pending")
	}
}
