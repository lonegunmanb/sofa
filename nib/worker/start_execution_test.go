package worker

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

func TestRunTaskStartsExecutionWithExactFenceBeforeExecute(t *testing.T) {
	tasks := &fakeTasks{}
	executed := make(chan struct{})
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		close(executed)
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)

	rec := postJSON(t, w.Handler(), "/start_task", startTaskRequest("proc-1", "task-start", "lease-start"))
	require.Equal(t, http.StatusOK, rec.Code)
	select {
	case <-executed:
	case <-time.After(2 * time.Second):
		t.Fatal("executor did not run after accepted execution start")
	}
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, 2*time.Second, 10*time.Millisecond)

	starts := tasks.startSnapshot()
	require.Len(t, starts, 1)
	assert.Equal(t, "task-start", starts[0].TaskID)
	assert.Equal(t, uint64(1), starts[0].Generation)
	assert.Equal(t, uint64(1), starts[0].Attempt)
	assert.Equal(t, "lease-start", starts[0].LeaseID)
}

func TestRunTaskRetriesExecutionStartIdempotently(t *testing.T) {
	var calls atomic.Int32
	tasks := &fakeTasks{}
	tasks.startFn = func(_ context.Context, _ *task.StartExecutionReq) (*task.StartExecutionResp, error) {
		if calls.Add(1) < 3 {
			return nil, errors.New("transient task actor failure")
		}
		return &task.StartExecutionResp{Accepted: true, Status: model.TaskStatusRunning}, nil
	}
	executed := make(chan struct{})
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		close(executed)
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)

	rec := postJSON(t, w.Handler(), "/start_task", startTaskRequest("proc-1", "task-retry", "lease-retry"))
	require.Equal(t, http.StatusOK, rec.Code)
	select {
	case <-executed:
	case <-time.After(2 * time.Second):
		t.Fatal("executor did not run after retry succeeded")
	}
	starts := tasks.startSnapshot()
	require.Len(t, starts, 3)
	for _, req := range starts {
		assert.Equal(t, "task-retry", req.TaskID)
		assert.Equal(t, "lease-retry", req.LeaseID)
	}
}

func TestRunTaskSkipsExecutionWhenStartFenceIsRejected(t *testing.T) {
	tasks := &fakeTasks{}
	tasks.startFn = func(context.Context, *task.StartExecutionReq) (*task.StartExecutionResp, error) {
		return &task.StartExecutionResp{Accepted: false, Reason: "lease mismatch"}, nil
	}
	var executed atomic.Bool
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		executed.Store(true)
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)

	rec := postJSON(t, w.Handler(), "/start_task", startTaskRequest("proc-1", "task-stale", "lease-stale"))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Eventually(t, func() bool { return w.ActiveTasks() == 0 }, 2*time.Second, 10*time.Millisecond)
	assert.False(t, executed.Load(), "a stale execution fence must not enter the executor")
	assert.Zero(t, tasks.completeCount(), "a fenced start must not settle the task")
}
