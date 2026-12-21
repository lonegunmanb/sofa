package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	domain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
)

func TestWorkerRetriesHumanHandoffAndPreservesActorFence(t *testing.T) {
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-human", SubID: "node.a"}
	taskID := model.TaskID(owner, 1)
	spec := model.TaskSpec{TaskID: taskID, Owner: owner, Executor: "test.exec", Generation: 1}
	state := taskdomain.NewState()
	verdict, submitResp := taskdomain.Submit(&state, &task.SubmitTaskReq{
		Spec: spec, IssuedAt: now.Add(-time.Minute), SubmitDeadline: now.Add(10 * time.Minute),
	}, now)
	require.Equal(t, taskdomain.SubmitAccepted, verdict, "%+v", submitResp)
	bindVerdict, bindResp := taskdomain.BindLease(&state, &task.BindLeaseReq{
		TaskID: taskID, Generation: 1, LeaseID: "lease-human", LeaseKey: "lease-human-key",
	}, now)
	require.Equal(t, taskdomain.BindAccepted, bindVerdict, "%+v", bindResp)

	var execCalls atomic.Int32
	var waitCalls atomic.Int32
	firstWaitFailed := make(chan struct{})
	releaseRetry := make(chan struct{})
	tasks := &fakeTasks{}
	tasks.waitFn = func(ctx context.Context, req *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
		if waitCalls.Add(1) == 1 {
			close(firstWaitFailed)
			return nil, context.DeadlineExceeded
		}
		select {
		case <-releaseRetry:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		_, resp := taskdomain.WaitForHuman(&state, req, now)
		return resp, nil
	}
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		execCalls.Add(1)
		return executor.Outcome{Status: model.TaskStatusWaitingHuman}, nil
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	h := w.Handler()
	req := startTaskRequest("proc-1", taskID, "lease-human")

	rec := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	select {
	case <-firstWaitFailed:
	case <-time.After(2 * time.Second):
		t.Fatal("first human handoff attempt was not attempted")
	}
	assert.Equal(t, model.TaskStatusLaunching, state.Task.Status)
	assert.Equal(t, "lease-human", state.Task.LeaseID)

	dup := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, dup.Code, dup.Body.String())
	var dupResp StartTaskResp
	require.NoError(t, json.Unmarshal(dup.Body.Bytes(), &dupResp))
	assert.True(t, dupResp.Duplicate)
	assert.Equal(t, int32(1), execCalls.Load(), "retrying handoff must not rerun the executor")
	assert.Equal(t, 1, w.ActiveTasks())
	assert.Zero(t, tasks.completeCount())

	close(releaseRetry)
	require.Eventually(t, func() bool { return w.ActiveTasks() == 0 }, 3*time.Second, 10*time.Millisecond)
	assert.GreaterOrEqual(t, waitCalls.Load(), int32(2))
	assert.Zero(t, tasks.completeCount(), "a human handoff must never settle as a terminal receipt")
	require.Equal(t, model.TaskStatusPausing, state.Task.Status)
	require.Len(t, state.PendingReleases, 1)

	releaseVerdict, releaseResp := taskdomain.ConfirmRelease(&state, &task.ConfirmReleaseReq{
		TaskID: taskID, Generation: 1, LeaseID: "lease-human", Closed: true,
	}, now)
	require.Equal(t, taskdomain.ReleaseWaitingHuman, releaseVerdict, "%+v", releaseResp)
	require.Equal(t, model.TaskStatusWaitingHuman, state.Task.Status)
	decisionVerdict, decisionResp := taskdomain.SubmitDecision(&state, &task.SubmitDecisionReq{
		TaskID: taskID, Generation: 1, DecisionID: "decision-1", Answer: json.RawMessage(`"yes"`),
	}, now)
	require.Equal(t, taskdomain.DecisionAccepted, decisionVerdict, "%+v", decisionResp)

	completedRetry := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, completedRetry.Code, completedRetry.Body.String())
	var completedResp StartTaskResp
	require.NoError(t, json.Unmarshal(completedRetry.Body.Bytes(), &completedResp))
	assert.True(t, completedResp.Duplicate)
	assert.Equal(t, int32(1), execCalls.Load())
}

func TestWorkerUnacknowledgedHumanHandoffDoesNotRecordCompletion(t *testing.T) {
	waitStarted := make(chan struct{})
	var waitCalls atomic.Int32
	tasks := &fakeTasks{}
	tasks.waitFn = func(ctx context.Context, _ *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
		if waitCalls.Add(1) == 1 {
			close(waitStarted)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		return executor.Outcome{Status: model.TaskStatusWaitingHuman}, nil
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-human-cancel", "lease-human-cancel")

	rec := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	select {
	case <-waitStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("human handoff was not attempted")
	}
	abort := postJSON(t, h, "/abort_task", ControlTaskReq{
		TaskID: "task-human-cancel", Generation: 1, Attempt: 1, LeaseID: "lease-human-cancel", ProcessID: "proc-1",
	})
	require.Equal(t, http.StatusOK, abort.Code, abort.Body.String())
	require.Eventually(t, func() bool { return w.ActiveTasks() == 0 }, 2*time.Second, 10*time.Millisecond)
	assert.Zero(t, tasks.completeCount())
	assert.GreaterOrEqual(t, waitCalls.Load(), int32(1))

	_, dom := w.stateMachine.Snapshot()
	recorded := dom.Completed.Matches(w.ProcessID(), "lease-human-cancel", domain.AttemptIdentity{
		TaskID: "task-human-cancel", Generation: 1, Attempt: 1,
	})
	assert.False(t, recorded, "an unacknowledged human handoff must stay recoverable, not completed")
}
