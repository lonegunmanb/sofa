package task_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestQCDependencyFailureSurvivesLateCancel(t *testing.T) {
	ctx := t.Context()
	sm := actorrt.NewMemStateManager()
	scheduler := recordingScheduler{sink: &logSink{}}
	a := newTaskActor(t, sm, scheduler)
	req := submitReq(1)
	req.Spec.DependsOn = []model.TaskDependency{{TaskID: "upstream", Condition: model.DepOnSucceeded, OnUpstreamFail: model.UpstreamFailFail}}
	submitted, err := a.SubmitTask(ctx, req)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusWaitingDeps, submitted.Status)
	key := tasktypes.DependencyFailedReq{TaskID: submitted.TaskID, Generation: submitted.Generation, Policy: model.UpstreamFailFail}
	failed, err := a.DependencyFailed(ctx, &key)
	require.NoError(t, err)
	require.True(t, failed.Accepted)
	require.Equal(t, model.TaskStatusFailed, failed.Status)
	before, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm.SimulateDeactivate())
	require.NoError(t, err)
	require.Equal(t, string(model.TaskStatusFailed), before.Control.TerminalStatus)
	a = newTaskActor(t, sm, scheduler)
	canceled, err := a.CancelTask(ctx, &tasktypes.CancelTaskReq{TaskID: key.TaskID, Generation: key.Generation, ControlVersion: 1})
	require.NoError(t, err)
	require.True(t, canceled.Accepted)
	require.Equal(t, model.TaskStatusFailed, canceled.Status)
	after, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm.SimulateDeactivate())
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusFailed, after.Domain.Terminal.Status)
	require.Equal(t, model.TerminationReasonDependencyFailed, after.Domain.Terminal.TerminationReason)
	require.Equal(t, before.Outbox, after.Outbox)
	require.Equal(t, before.Control, after.Control, "idempotent late cancel must preserve the persisted FAILED control projection")
}
