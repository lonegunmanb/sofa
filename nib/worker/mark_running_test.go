package worker

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

type markingTasks struct {
	*fakeTasks
	mu       sync.Mutex
	markReqs []*task.MarkRunningReq
	markFn   func(*task.MarkRunningReq) (*task.MarkRunningResp, error)
}

func (f *markingTasks) MarkRunning(_ context.Context, req *task.MarkRunningReq) (*task.MarkRunningResp, error) {
	f.mu.Lock()
	f.markReqs = append(f.markReqs, req)
	hook := f.markFn
	f.mu.Unlock()
	if hook != nil {
		return hook(req)
	}
	return &task.MarkRunningResp{Accepted: true, Status: model.TaskStatusRunning}, nil
}

func (f *markingTasks) snapshot() []*task.MarkRunningReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*task.MarkRunningReq(nil), f.markReqs...)
}

func TestWorkerMarksRunningBeforeExecutorStarts(t *testing.T) {
	tasks := &markingTasks{fakeTasks: &fakeTasks{}}
	var markedBeforeExecute bool
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		markedBeforeExecute = len(tasks.snapshot()) == 1
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	defer w.Stop()

	rec := postJSON(t, w.Handler(), "/start_task", startTaskRequest("proc-1", "task-running", "lease-running"))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, 2*time.Second, 10*time.Millisecond)
	assert.True(t, markedBeforeExecute, "MarkRunning must complete before executers.Execute")
	reqs := tasks.snapshot()
	require.Len(t, reqs, 1)
	assert.Equal(t, "task-running", reqs[0].TaskID)
	assert.Equal(t, uint64(1), reqs[0].Generation)
	assert.Equal(t, uint64(1), reqs[0].Attempt)
	assert.Equal(t, "lease-running", reqs[0].LeaseID)
}

func TestWorkerRetriesMarkRunningAndIgnoresStaleFence(t *testing.T) {
	t.Run("transient error retries with identical fence", func(t *testing.T) {
		tasks := &markingTasks{fakeTasks: &fakeTasks{}}
		tasks.markFn = func(req *task.MarkRunningReq) (*task.MarkRunningResp, error) {
			if len(tasks.snapshot()) == 1 {
				return nil, errors.New("temporary actor transport failure")
			}
			return &task.MarkRunningResp{Accepted: true, Duplicate: true, Status: model.TaskStatusRunning}, nil
		}
		executed := make(chan struct{})
		exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
			close(executed)
			return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
		})
		w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
		defer w.Stop()
		postJSON(t, w.Handler(), "/start_task", startTaskRequest("proc-1", "task-retry", "lease-retry"))
		select {
		case <-executed:
		case <-time.After(2 * time.Second):
			t.Fatal("executor did not start after MarkRunning retry")
		}
		require.Eventually(t, func() bool { return len(tasks.snapshot()) == 2 }, time.Second, 10*time.Millisecond)
		reqs := tasks.snapshot()
		assert.Equal(t, reqs[0], reqs[1])
	})

	t.Run("stale rejection never blocks execution or completion", func(t *testing.T) {
		tasks := &markingTasks{fakeTasks: &fakeTasks{}}
		tasks.markFn = func(*task.MarkRunningReq) (*task.MarkRunningResp, error) {
			return &task.MarkRunningResp{Accepted: false, Status: model.TaskStatusPaused, Reason: "stale fence"}, nil
		}
		executed := make(chan struct{})
		exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
			close(executed)
			return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
		})
		w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
		defer w.Stop()
		postJSON(t, w.Handler(), "/start_task", startTaskRequest("proc-1", "task-stale", "lease-stale"))
		select {
		case <-executed:
		case <-time.After(2 * time.Second):
			t.Fatal("stale MarkRunning rejection must not block execution")
		}
		require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, 2*time.Second, 10*time.Millisecond)
		assert.Len(t, tasks.snapshot(), 1, "a definitive fence rejection must not be retried")
	})
}
