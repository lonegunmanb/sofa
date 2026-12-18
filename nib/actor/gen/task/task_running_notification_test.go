package task_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/model"
)

var qc104Now = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

func qc104TaskActor(sm *actorrt.MemStateManager, rec *recordedTaskEvent, releaser tasktypes.ClaimReleaser) *gentask.TaskActor {
	a := gentask.NewTaskActor(gentask.Options{
		Clock:             func() time.Time { return qc104Now },
		EventNotifier:     rec.notify,
		ReminderScheduler: recordingScheduler{sink: &logSink{}},
		Releaser:          releaser,
	})
	a.SetID("qc-task")
	a.SetStateManager(sm)
	return a
}

func qc104SubmitReq() *tasktypes.SubmitTaskReq {
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "worker.one"}
	return &tasktypes.SubmitTaskReq{
		Spec: model.TaskSpec{
			TaskID:     model.TaskID(owner, 2),
			Owner:      owner,
			Generation: 2,
			Executor:   "sofa.worker.v1",
			Payload:    json.RawMessage(`{"run_id":"run-1","node_addr":"worker.one","epoch":2}`),
		},
		IssuedAt:       qc104Now.Add(-time.Minute),
		SubmitDeadline: qc104Now.Add(time.Minute),
	}
}

func countTaskRunning(notifications []tasktypes.TaskEventNotification) int {
	count := 0
	for _, notification := range notifications {
		if notification.Type == "task_running" {
			count++
		}
	}
	return count
}

func TestTaskRunningNotificationAfterResume(t *testing.T) {
	ctx := context.Background()
	rec := &recordedTaskEvent{}
	a := qc104TaskActor(actorrt.NewMemStateManager(), rec, nil)
	req := qc104SubmitReq()
	_, err := a.SubmitTask(ctx, req)
	require.NoError(t, err)
	taskID := req.Spec.TaskID

	bind, err := a.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: taskID, Generation: 2, Attempt: 1, LeaseID: "lease-1", LeaseKey: "key-1",
	})
	require.NoError(t, err)
	require.True(t, bind.Accepted)
	for attempt := 0; attempt < 2; attempt++ {
		resp, markErr := a.MarkRunning(ctx, &tasktypes.MarkRunningReq{
			TaskID: taskID, Generation: 2, Attempt: 1, LeaseID: "lease-1",
		})
		require.NoError(t, markErr)
		require.True(t, resp.Accepted)
	}
	assert.Equal(t, 1, countTaskRunning(rec.snapshot()))

	paused, err := a.PauseTask(ctx, &tasktypes.PauseTaskReq{TaskID: taskID, Generation: 2, ControlVersion: 1})
	require.NoError(t, err)
	require.True(t, paused.Accepted)
	confirmed, err := a.ConfirmRelease(ctx, &tasktypes.ConfirmReleaseReq{
		TaskID: taskID, Generation: 2, LeaseID: "lease-1", LeaseKey: "key-1", Closed: true, ConfirmedAt: qc104Now,
	})
	require.NoError(t, err)
	require.True(t, confirmed.Released)
	resumed, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 2, ControlVersion: 2, ResumedAt: qc104Now,
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted)

	bind2, err := a.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: taskID, Generation: 2, Attempt: 2, LeaseID: "lease-2", LeaseKey: "key-2",
	})
	require.NoError(t, err)
	require.True(t, bind2.Accepted)
	for attempt := 0; attempt < 2; attempt++ {
		resp, markErr := a.MarkRunning(ctx, &tasktypes.MarkRunningReq{
			TaskID: taskID, Generation: 2, Attempt: 2, LeaseID: "lease-2",
		})
		require.NoError(t, markErr)
		require.True(t, resp.Accepted)
	}
	assert.Equal(t, 2, countTaskRunning(rec.snapshot()))
}

func TestTaskRunningNotificationAfterWorkerDeadRebind(t *testing.T) {
	ctx := context.Background()
	rec := &recordedTaskEvent{}
	a := qc104TaskActor(actorrt.NewMemStateManager(), rec, &closedClaimsReleaser{})
	req := qc104SubmitReq()
	_, err := a.SubmitTask(ctx, req)
	require.NoError(t, err)
	taskID := req.Spec.TaskID

	bind, err := a.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: taskID, Generation: 2, Attempt: 1, LeaseID: "lease-1", LeaseKey: "key-1",
		ProcessID: "w1", AppID: "worker",
	})
	require.NoError(t, err)
	require.True(t, bind.Accepted)
	running, err := a.MarkRunning(ctx, &tasktypes.MarkRunningReq{
		TaskID: taskID, Generation: 2, Attempt: 1, LeaseID: "lease-1",
	})
	require.NoError(t, err)
	require.True(t, running.Accepted)
	require.Equal(t, 1, countTaskRunning(rec.snapshot()))

	dead, err := a.OnWorkerDead(ctx, &tasktypes.WorkerDeadReq{
		LeaseID: "lease-1", LeaseKey: "key-1", ProcessID: "w1", Reason: "killed",
	})
	require.NoError(t, err)
	require.True(t, dead.Accepted)
	require.True(t, dead.Requeued)

	bind2, err := a.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: taskID, Generation: 2, Attempt: 2, LeaseID: "lease-2", LeaseKey: "key-2",
		ProcessID: "w2", AppID: "worker",
	})
	require.NoError(t, err)
	require.True(t, bind2.Accepted)
	resumed, err := a.MarkRunning(ctx, &tasktypes.MarkRunningReq{
		TaskID: taskID, Generation: 2, Attempt: 2, LeaseID: "lease-2",
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted)
	assert.Equal(t, 2, countTaskRunning(rec.snapshot()))
}
