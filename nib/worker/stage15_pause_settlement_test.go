package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	domain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

func stage259ServePost(h http.Handler, path string, body any) *httptest.ResponseRecorder {
	raw, err := json.Marshal(body)
	if err != nil {
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusInternalServerError)
		return rec
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func stage259AwaitRec(t *testing.T, ch <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case rec := <-ch:
		return rec
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for response")
		return nil
	}
}

func stage259AwaitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func stage259DecodeControl(t *testing.T, rec *httptest.ResponseRecorder) ControlTaskResp {
	t.Helper()
	var resp ControlTaskResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return resp
}

func stage259AssertPause200(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	require.NotNil(t, rec)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	resp := stage259DecodeControl(t, rec)
	assert.True(t, resp.Accepted)
	assert.True(t, resp.Found)
}

func stage259WaitStatePaused(t *testing.T, w *TaskWorker) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, dom := w.stateMachine.Snapshot()
		for _, entry := range dom.Active {
			if entry.Paused {
				return true
			}
		}
		return false
	}, 2*time.Second, time.Millisecond)
}

func stage259PauseExec(checkpoint bool) testExec {
	return testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		select {
		case <-rt.PauseRequested():
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		if checkpoint {
			if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "pause-ack"}); err != nil {
				return executor.Outcome{}, err
			}
		}
		return executor.Outcome{Status: model.TaskStatusCanceled}, nil
	})
}

func TestTaskWorker_PauseHandoffConfirmedAndRetainedReplayReturns200(t *testing.T) {
	tasks := &fakeTasks{}
	w := newTestWorker(t, &fakeRegistry{}, tasks, stage259PauseExec(true))
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-1", "lease-1")
	rec := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	pause := ControlTaskReq{TaskID: "task-1", Generation: 1, Attempt: 1, LeaseID: "lease-1", ProcessID: "proc-1"}
	first := postJSON(t, h, "/pause_task", pause)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	resp := stage259DecodeControl(t, first)
	assert.True(t, resp.Accepted)
	assert.True(t, resp.Found)
	assert.Empty(t, resp.Reason)
	assert.Zero(t, tasks.completeCount())
	stage15WaitZero(t, w)

	replays := []ControlTaskReq{
		pause,
		{TaskID: pause.TaskID, Generation: pause.Generation, LeaseID: pause.LeaseID, ProcessID: pause.ProcessID},
		{TaskID: pause.TaskID, Generation: pause.Generation, Attempt: pause.Attempt, ProcessID: pause.ProcessID},
	}
	for _, replay := range replays {
		replayRec := postJSON(t, h, "/pause_task", replay)
		stage259AssertPause200(t, replayRec)
	}
	dup := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, dup.Code, dup.Body.String())
	var startResp StartTaskResp
	require.NoError(t, json.Unmarshal(dup.Body.Bytes(), &startResp))
	assert.True(t, startResp.Accepted)
	assert.True(t, startResp.Duplicate)
	assert.Zero(t, tasks.completeCount())
}

func TestTaskWorker_PauseAfterReservingCommitImmediatelyTriggersHandoff(t *testing.T) {
	tasks := &fakeTasks{}
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	resolver := &stage15SecretResolver{fn: func(context.Context, model.OwnerRef, []model.SecretRef) (*secrets.ResolvedSecrets, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-gate
		return secrets.NewEmpty(), nil
	}}
	var execCalls atomic.Int32
	baseExec := stage259PauseExec(true)
	exec := testExec(func(ctx context.Context, task executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		execCalls.Add(1)
		return baseExec.Execute(ctx, task, rt)
	})
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, tasks, exec, func(opts *Options) {
		opts.SecretResolver = resolver
	})
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-res-pause", "lease-res-pause")
	req.Spec.Owner = stage15Owner()
	startCh := make(chan *httptest.ResponseRecorder, 1)
	go func() { startCh <- stage259ServePost(h, "/start_task", req) }()
	<-entered

	pause := ControlTaskReq{TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID, ProcessID: "proc-1"}
	pauseCh := make(chan *httptest.ResponseRecorder, 1)
	go func() { pauseCh <- stage259ServePost(h, "/pause_task", pause) }()
	stage259WaitStatePaused(t, w)
	close(gate)

	startRec := stage259AwaitRec(t, startCh)
	require.Equal(t, http.StatusOK, startRec.Code, startRec.Body.String())
	pauseRec := stage259AwaitRec(t, pauseCh)
	require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())
	resp := stage259DecodeControl(t, pauseRec)
	assert.True(t, resp.Accepted)
	assert.True(t, resp.Found)
	assert.Equal(t, int32(1), execCalls.Load())
	assert.Zero(t, tasks.completeCount())
}

func TestTaskWorker_AtomicSettleEliminatesActiveToHandoffVisibilityGap(t *testing.T) {
	tasks := &fakeTasks{}
	started := make(chan struct{})
	baseExec := stage259PauseExec(true)
	exec := testExec(func(ctx context.Context, task executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		close(started)
		return baseExec.Execute(ctx, task, rt)
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-gap", "lease-gap")
	rec := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	<-started

	pause := ControlTaskReq{TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID, ProcessID: "proc-1"}
	trigger := make(chan *httptest.ResponseRecorder, 1)
	go func() { trigger <- stage259ServePost(h, "/pause_task", pause) }()

	loopCh := make(chan []*httptest.ResponseRecorder, 1)
	go func() {
		recs := make([]*httptest.ResponseRecorder, 100)
		for i := range recs {
			recs[i] = stage259ServePost(h, "/pause_task", pause)
		}
		loopCh <- recs
	}()

	stage259AssertPause200(t, stage259AwaitRec(t, trigger))
	select {
	case recs := <-loopCh:
		for _, pauseRec := range recs {
			stage259AssertPause200(t, pauseRec)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent pause loop did not finish")
	}
	assert.Zero(t, tasks.completeCount())
	stage15WaitZero(t, w)
}

func TestTaskWorker_PauseWithoutCheckpointReturns502AndAllowsRetry(t *testing.T) {
	tasks := &fakeTasks{}
	var calls atomic.Int32
	baseExec := stage259PauseExec(false)
	exec := testExec(func(ctx context.Context, task executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		if calls.Add(1) == 1 {
			return baseExec.Execute(ctx, task, rt)
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-no-cp", "lease-no-cp")
	rec := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	pause := ControlTaskReq{TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID, ProcessID: "proc-1"}
	first := postJSON(t, h, "/pause_task", pause)
	require.Equal(t, http.StatusBadGateway, first.Code, first.Body.String())
	resp := stage259DecodeControl(t, first)
	assert.False(t, resp.Accepted)
	assert.True(t, resp.Found)
	assert.Equal(t, "pause checkpoint was not accepted by the task actor", resp.Reason)
	stage15WaitZero(t, w)

	_, dom := w.stateMachine.Snapshot()
	recorded := dom.Completed.Matches("proc-1", req.LeaseID, domain.AttemptIdentity{
		TaskID: req.TaskID, Generation: 1, Attempt: 1,
	})
	assert.False(t, recorded, "an unconfirmed pause handoff must remain retryable")
	assert.Zero(t, tasks.completeCount())

	replay := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, replay.Code, replay.Body.String())
	var startResp StartTaskResp
	require.NoError(t, json.Unmarshal(replay.Body.Bytes(), &startResp))
	assert.True(t, startResp.Accepted)
	assert.False(t, startResp.Duplicate)
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, 2*time.Second, 5*time.Millisecond)
	stage15WaitZero(t, w)

	_, dom = w.stateMachine.Snapshot()
	_, stillRetained := dom.PauseHandoffs.Lookup(domain.PauseHandoffKey{
		ProcessID: "proc-1", LeaseID: req.LeaseID, TaskID: req.TaskID, Generation: 1, Attempt: 1,
	})
	assert.False(t, stillRetained, "a replayed launch must clear the stale 502 handoff")
}

func TestTaskWorker_PauseCheckpointDeadlineExceededReturns504Retained(t *testing.T) {
	tasks := &fakeTasks{}
	tasks.checkpointFn = func(*task.CheckpointReq) (*task.CheckpointResp, error) {
		return nil, context.DeadlineExceeded
	}
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		select {
		case <-rt.PauseRequested():
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		_, saveErr := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "pause-ack"})
		return executor.Outcome{Status: model.TaskStatusFailed}, saveErr
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-504", "lease-504")
	rec := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	pause := ControlTaskReq{TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID, ProcessID: "proc-1"}
	first := postJSON(t, h, "/pause_task", pause)
	require.Equal(t, http.StatusGatewayTimeout, first.Code, first.Body.String())
	resp := stage259DecodeControl(t, first)
	assert.False(t, resp.Accepted)
	assert.True(t, resp.Found)

	replay := postJSON(t, h, "/pause_task", pause)
	require.Equal(t, http.StatusGatewayTimeout, replay.Code, replay.Body.String())
	replayResp := stage259DecodeControl(t, replay)
	assert.False(t, replayResp.Accepted)
	assert.True(t, replayResp.Found)
	assert.Equal(t, resp.Reason, replayResp.Reason)
	stage15WaitZero(t, w)
	assert.Zero(t, tasks.completeCount())
}

func TestTaskWorker_PauseRequestTimeoutReturnsDeadlineMessageWithoutReleasingTask(t *testing.T) {
	tasks := &fakeTasks{}
	started := make(chan struct{})
	finish := make(chan struct{})
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		close(started)
		select {
		case <-finish:
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "pause-ack"}); err != nil {
			return executor.Outcome{}, err
		}
		return executor.Outcome{Status: model.TaskStatusCanceled}, nil
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-timeout", "lease-timeout")
	rec := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	<-started

	pause := ControlTaskReq{TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID, ProcessID: "proc-1"}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	timeoutRec, err := stage15PostJSONWithContext(ctx, h, "/pause_task", pause)
	require.NoError(t, err)
	require.Equal(t, http.StatusGatewayTimeout, timeoutRec.Code, timeoutRec.Body.String())
	timeoutResp := stage259DecodeControl(t, timeoutRec)
	assert.False(t, timeoutResp.Accepted)
	assert.True(t, timeoutResp.Found)
	assert.Equal(t, "pause checkpoint handoff did not complete before the request deadline", timeoutResp.Reason)
	assert.Equal(t, 1, w.ActiveTasks(), "a timed-out pause must not release the task")

	close(finish)
	require.Eventually(t, func() bool { return w.ActiveTasks() == 0 }, 2*time.Second, 5*time.Millisecond)
	replay := postJSON(t, h, "/pause_task", pause)
	require.Equal(t, http.StatusOK, replay.Code, replay.Body.String())
	replayResp := stage259DecodeControl(t, replay)
	assert.True(t, replayResp.Accepted)
	assert.True(t, replayResp.Found)
	assert.Zero(t, tasks.completeCount())
}

func TestTaskWorker_PauseUnknownTaskReturnsFoundFalse(t *testing.T) {
	w := newTestWorker(t, &fakeRegistry{}, &fakeTasks{}, noopExec())
	rec := postJSON(t, w.Handler(), "/pause_task", ControlTaskReq{
		TaskID: "missing-task", Generation: 1, Attempt: 1, LeaseID: "missing-lease", ProcessID: "proc-1",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	resp := stage259DecodeControl(t, rec)
	assert.True(t, resp.Accepted)
	assert.False(t, resp.Found)
	assert.Equal(t, "proc-1", resp.ProcessID)
	ctrl, dom := w.stateMachine.Snapshot()
	assert.Zero(t, ctrl.ActiveCount)
	assert.Empty(t, dom.Active)
	assert.Empty(t, dom.PauseHandoffs.Entries)
}

func TestTaskWorker_AbortInterruptsPausedTaskDuringReservingAndReturns409(t *testing.T) {
	tasks := &fakeTasks{}
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	resolver := &stage15SecretResolver{fn: func(context.Context, model.OwnerRef, []model.SecretRef) (*secrets.ResolvedSecrets, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-gate
		return secrets.NewEmpty(), nil
	}}
	var execCalls atomic.Int32
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		execCalls.Add(1)
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, tasks, exec, func(opts *Options) {
		opts.SecretResolver = resolver
	})
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-abort-paused", "lease-abort-paused")
	req.Spec.Owner = stage15Owner()
	startCh := make(chan *httptest.ResponseRecorder, 1)
	go func() { startCh <- stage259ServePost(h, "/start_task", req) }()
	<-entered

	pause := ControlTaskReq{TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID, ProcessID: "proc-1"}
	pauseCh := make(chan *httptest.ResponseRecorder, 1)
	go func() { pauseCh <- stage259ServePost(h, "/pause_task", pause) }()
	stage259WaitStatePaused(t, w)

	abortRec := postJSON(t, h, "/abort_task", ControlTaskReq{
		TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID, ProcessID: "proc-1",
	})
	require.Equal(t, http.StatusOK, abortRec.Code, abortRec.Body.String())
	var abortResp ControlTaskResp
	require.NoError(t, json.Unmarshal(abortRec.Body.Bytes(), &abortResp))
	assert.True(t, abortResp.Found)
	close(gate)

	startRec := stage259AwaitRec(t, startCh)
	require.Equal(t, http.StatusOK, startRec.Code, startRec.Body.String())
	pauseRec := stage259AwaitRec(t, pauseCh)
	require.Equal(t, http.StatusConflict, pauseRec.Code, pauseRec.Body.String())
	resp := stage259DecodeControl(t, pauseRec)
	assert.False(t, resp.Accepted)
	assert.True(t, resp.Found)
	assert.Equal(t, "pause checkpoint handoff was interrupted by abort", resp.Reason)
	assert.Zero(t, execCalls.Load())

	replay := postJSON(t, h, "/pause_task", pause)
	require.Equal(t, http.StatusConflict, replay.Code, replay.Body.String())
	replayResp := stage259DecodeControl(t, replay)
	assert.False(t, replayResp.Accepted)
	assert.True(t, replayResp.Found)
	assert.Equal(t, "pause checkpoint handoff was interrupted by abort", replayResp.Reason)
	stage15WaitZero(t, w)
	assert.Zero(t, execCalls.Load())
}

func TestTaskWorker_AbortInterruptsPausedRunningTaskReturns409(t *testing.T) {
	tasks := &fakeTasks{}
	started := make(chan struct{})
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		close(started)
		select {
		case <-rt.PauseRequested():
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		<-ctx.Done()
		return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-abort-run", "lease-abort-run")
	rec := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	<-started

	pause := ControlTaskReq{TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID, ProcessID: "proc-1"}
	pauseCh := make(chan *httptest.ResponseRecorder, 1)
	go func() { pauseCh <- stage259ServePost(h, "/pause_task", pause) }()
	stage259WaitStatePaused(t, w)

	abortRec := postJSON(t, h, "/abort_task", ControlTaskReq{
		TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID, ProcessID: "proc-1",
	})
	require.Equal(t, http.StatusOK, abortRec.Code, abortRec.Body.String())

	pauseRec := stage259AwaitRec(t, pauseCh)
	require.Equal(t, http.StatusConflict, pauseRec.Code, pauseRec.Body.String())
	resp := stage259DecodeControl(t, pauseRec)
	assert.False(t, resp.Accepted)
	assert.True(t, resp.Found)
	assert.Equal(t, "pause checkpoint handoff was interrupted by abort", resp.Reason)

	replay := postJSON(t, h, "/pause_task", pause)
	require.Equal(t, http.StatusConflict, replay.Code, replay.Body.String())
	replayResp := stage259DecodeControl(t, replay)
	assert.False(t, replayResp.Accepted)
	assert.Equal(t, "pause checkpoint handoff was interrupted by abort", replayResp.Reason)
	stage15WaitZero(t, w)
	assert.Zero(t, tasks.completeCount())
}

func TestTaskWorker_IdempotentConcurrentPauseRequestsShareSinglePauseEpoch(t *testing.T) {
	tasks := &fakeTasks{}
	started := make(chan struct{})
	checkpointSaved := make(chan struct{})
	release := make(chan struct{})
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		close(started)
		select {
		case <-rt.PauseRequested():
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "pause-ack"}); err != nil {
			return executor.Outcome{}, err
		}
		close(checkpointSaved)
		select {
		case <-release:
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		return executor.Outcome{Status: model.TaskStatusCanceled}, nil
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-shared-epoch", "lease-shared-epoch")
	rec := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	<-started

	pause := ControlTaskReq{TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID, ProcessID: "proc-1"}
	const pauseRequests = 5
	results := make(chan *httptest.ResponseRecorder, pauseRequests)
	for i := 0; i < pauseRequests; i++ {
		go func() { results <- stage259ServePost(h, "/pause_task", pause) }()
	}
	stage259WaitStatePaused(t, w)
	<-checkpointSaved

	_, dom := w.stateMachine.Snapshot()
	require.Len(t, dom.Active, 1)
	for _, entry := range dom.Active {
		assert.True(t, entry.Paused)
		assert.Equal(t, uint64(1), entry.PauseEpoch)
	}
	close(release)
	for i := 0; i < pauseRequests; i++ {
		rec := stage259AwaitRec(t, results)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		resp := stage259DecodeControl(t, rec)
		assert.True(t, resp.Accepted)
		assert.True(t, resp.Found)
	}
	_, dom = w.stateMachine.Snapshot()
	assert.Empty(t, dom.Active)
	_, ok := dom.PauseHandoffs.Lookup(domain.PauseHandoffKey{
		ProcessID: "proc-1", LeaseID: req.LeaseID, TaskID: req.TaskID, Generation: 1, Attempt: 1,
	})
	assert.True(t, ok)
	tasks.mu.Lock()
	assert.Len(t, tasks.checkpoints, 1)
	tasks.mu.Unlock()
	assert.Zero(t, tasks.completeCount())
}

func TestTaskWorker_PauseDuringSelfFenceWakesCleanlyAndClearsOldHandoffs(t *testing.T) {
	tasks := &fakeTasks{}
	started := make(chan struct{})
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
		close(started)
		<-ctx.Done()
		return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-fence-pause", "lease-fence-pause")
	rec := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	<-started

	pause := ControlTaskReq{TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID, ProcessID: "proc-1"}
	pauseCh := make(chan *httptest.ResponseRecorder, 1)
	go func() { pauseCh <- stage259ServePost(h, "/pause_task", pause) }()
	stage259WaitStatePaused(t, w)
	trigger := time.Now()
	require.NoError(t, w.selfFence(context.Background(), nil, false))
	pauseRec := stage259AwaitRec(t, pauseCh)
	assert.Less(t, time.Since(trigger), time.Second)
	require.Equal(t, http.StatusGatewayTimeout, pauseRec.Code, pauseRec.Body.String())
	resp := stage259DecodeControl(t, pauseRec)
	assert.False(t, resp.Accepted)
	assert.True(t, resp.Found)
	assert.Equal(t, "pause checkpoint handoff was not confirmed", resp.Reason)
	p2 := w.ProcessID()
	assert.NotEqual(t, "proc-1", p2)
	assert.Equal(t, p2, resp.ProcessID)

	stalePause := pause
	stalePause.ProcessID = "proc-1"
	staleRec := postJSON(t, h, "/pause_task", stalePause)
	require.Equal(t, http.StatusConflict, staleRec.Code, staleRec.Body.String())
	assert.Contains(t, staleRec.Body.String(), "STALE_PROCESS")
	_, dom := w.stateMachine.Snapshot()
	assert.Equal(t, p2, dom.ProcessID)
	assert.Empty(t, dom.PauseHandoffs.Entries)
	assert.Empty(t, dom.Active)
	stage15WaitZero(t, w)
	assert.Zero(t, tasks.completeCount())
}

func TestTaskWorker_ChaosInterleavingStartPauseAbortFenceStopUnderRace(t *testing.T) {
	tasks := &fakeTasks{}
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		timer := time.NewTimer(2 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-rt.PauseRequested():
			if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "pause-ack"}); err != nil {
				return executor.Outcome{Status: model.TaskStatusFailed}, err
			}
			return executor.Outcome{Status: model.TaskStatusCanceled}, nil
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		case <-timer.C:
			return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
		}
	})
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, tasks, exec, func(opts *Options) {
		opts.Capacity.MaxConcurrency = 2
	})
	h := w.Handler()

	assignments := make([]StartTaskReq, 8)
	for i := range assignments {
		assignments[i] = startTaskRequest("proc-1", fmt.Sprintf("task-chaos-%d", i), fmt.Sprintf("lease-chaos-%d", i))
	}
	halt := make(chan struct{})
	var wg sync.WaitGroup
	startLoop := func(fn func(int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-halt:
					return
				default:
				}
				fn(i)
			}
		}()
	}

	startLoop(func(i int) {
		req := assignments[i%len(assignments)]
		req.ProcessID = w.ProcessID()
		_ = stage259ServePost(h, "/start_task", req)
	})
	startLoop(func(i int) {
		req := assignments[i%len(assignments)]
		_ = stage259ServePost(h, "/pause_task", ControlTaskReq{
			TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt,
			LeaseID: req.LeaseID, ProcessID: w.ProcessID(),
		})
	})
	startLoop(func(i int) {
		req := assignments[i%len(assignments)]
		_ = stage259ServePost(h, "/abort_task", ControlTaskReq{
			TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt,
			LeaseID: req.LeaseID, ProcessID: w.ProcessID(),
		})
	})
	startLoop(func(i int) {
		req := assignments[i%len(assignments)]
		_ = stage259ServePost(h, "/enqueue_decision", EnqueueDecisionReq{
			TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt,
			LeaseID: req.LeaseID, ProcessID: w.ProcessID(),
			Decision: executor.Decision{ID: fmt.Sprintf("dec-chaos-%d", i), Prompt: "approve?"},
		})
	})
	startLoop(func(i int) {
		if i > 0 && i%40 == 0 {
			_ = w.selfFence(context.Background(), nil, false)
		}
	})

	time.Sleep(200 * time.Millisecond)
	w.Stop()
	close(halt)
	wg.Wait()
	require.Eventually(t, func() bool { return w.ActiveTasks() == 0 }, 3*time.Second, 5*time.Millisecond)
}

func TestTaskWorker_PauseCheckpointFailureReasonStrictlyScrubsSecrets(t *testing.T) {
	const (
		secret     = "x7k"
		secretName = "SOFA_259_SECRET"
	)
	tasks := &fakeTasks{}
	tasks.checkpointFn = func(*task.CheckpointReq) (*task.CheckpointResp, error) {
		return nil, fmt.Errorf("checkpoint rejected token %s", secret)
	}
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == secretName {
				return secret, true
			}
			return "", false
		},
	})
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		select {
		case <-rt.PauseRequested():
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		_, saveErr := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "pause-ack"})
		return executor.Outcome{Status: model.TaskStatusFailed}, saveErr
	})
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, tasks, exec, func(opts *Options) {
		opts.SecretResolver = resolver
	})
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-secret-scrub", "lease-secret-scrub")
	req.Spec.Owner = stage15Owner()
	req.Spec.SecretRefs = []model.SecretRef{{
		Name: "audit", Source: secretName, Scope: model.SecretScopeRedactOnly,
	}}
	rec := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	pause := ControlTaskReq{TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID, ProcessID: "proc-1"}
	pauseRec := postJSON(t, h, "/pause_task", pause)
	require.Equal(t, http.StatusBadGateway, pauseRec.Code, pauseRec.Body.String())
	assert.NotContains(t, pauseRec.Body.String(), secret)
	resp := stage259DecodeControl(t, pauseRec)
	assert.False(t, resp.Accepted)
	assert.True(t, resp.Found)
	assert.NotContains(t, resp.Reason, secret)
	assert.Contains(t, resp.Reason, redact.Placeholder)

	_, dom := w.stateMachine.Snapshot()
	require.NotEmpty(t, dom.PauseHandoffs.Entries)
	for _, entry := range dom.PauseHandoffs.Entries {
		assert.NotContains(t, entry.Result.Reason, secret)
	}
	stage15WaitZero(t, w)
}

type stage259ClosableExecutor struct {
	executor.ExecutorRegistry
	closeEntered chan struct{}
	releaseClose chan struct{}
	once         sync.Once
}

func (e *stage259ClosableExecutor) Close(ctx context.Context) error {
	e.once.Do(func() { close(e.closeEntered) })
	<-e.releaseClose
	if closer, ok := e.ExecutorRegistry.(executor.ExecutorCloser); ok {
		return closer.Close(ctx)
	}
	return nil
}

func TestTaskWorker_ShutdownAfterAcceptedPauseCheckpointRetainsInterrupted409(t *testing.T) {
	tasks := &fakeTasks{}
	started := make(chan struct{})
	checkpointAccepted := make(chan struct{})
	releaseExecutor := make(chan struct{})
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		close(started)
		select {
		case <-rt.PauseRequested():
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "pause-ack"}); err != nil {
			return executor.Outcome{}, err
		}
		close(checkpointAccepted)
		<-releaseExecutor
		return executor.Outcome{Status: model.TaskStatusCanceled}, nil
	})
	closeEntered := make(chan struct{})
	releaseClose := make(chan struct{})
	var wrapper *stage259ClosableExecutor
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, tasks, exec, func(opts *Options) {
		wrapper = &stage259ClosableExecutor{
			ExecutorRegistry: opts.Executors,
			closeEntered:     closeEntered,
			releaseClose:     releaseClose,
		}
		opts.Executors = wrapper
	})
	require.NotNil(t, wrapper)
	var releaseCloseOnce, releaseExecOnce sync.Once
	releaseCloseFn := func() { releaseCloseOnce.Do(func() { close(releaseClose) }) }
	releaseExecFn := func() { releaseExecOnce.Do(func() { close(releaseExecutor) }) }
	t.Cleanup(releaseCloseFn)
	t.Cleanup(releaseExecFn)
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-shutdown-pause", "lease-shutdown-pause")
	rec := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stage259AwaitSignal(t, started, "task execution start")

	pause := ControlTaskReq{TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID, ProcessID: "proc-1"}
	pauseCh := make(chan *httptest.ResponseRecorder, 1)
	go func() { pauseCh <- stage259ServePost(h, "/pause_task", pause) }()
	stage259AwaitSignal(t, checkpointAccepted, "pause checkpoint acceptance")
	require.Eventually(t, func() bool {
		_, dom := w.stateMachine.Snapshot()
		entry, ok := dom.Active["lease:"+req.LeaseID]
		return ok && entry.Paused && entry.PauseAccepted
	}, 2*time.Second, time.Millisecond)

	stopDone := make(chan struct{})
	go func() {
		w.Stop()
		close(stopDone)
	}()
	select {
	case <-closeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not reach executor cleanup")
	}
	_, dom := w.stateMachine.Snapshot()
	assert.NotContains(t, dom.Active, "lease:"+req.LeaseID)
	retainedBefore, found := dom.PauseHandoffs.Lookup(domain.PauseHandoffKey{
		ProcessID: "proc-1", LeaseID: req.LeaseID, TaskID: req.TaskID, Generation: 1, Attempt: 1,
	})
	require.True(t, found, "Stop must atomically settle the aborted pause handoff before close")
	assert.False(t, retainedBefore.Accepted)
	assert.Equal(t, http.StatusConflict, retainedBefore.HTTPStatus)
	assert.Equal(t, "pause checkpoint handoff was interrupted by abort", retainedBefore.Reason)

	releaseExecFn()
	pauseRec := stage259AwaitRec(t, pauseCh)
	require.Equal(t, http.StatusConflict, pauseRec.Code, pauseRec.Body.String())
	resp := stage259DecodeControl(t, pauseRec)
	assert.False(t, resp.Accepted)
	assert.True(t, resp.Found)
	assert.Equal(t, "pause checkpoint handoff was interrupted by abort", resp.Reason)

	_, dom = w.stateMachine.Snapshot()
	retained, found := dom.PauseHandoffs.Lookup(domain.PauseHandoffKey{
		ProcessID: "proc-1", LeaseID: req.LeaseID, TaskID: req.TaskID, Generation: 1, Attempt: 1,
	})
	assert.True(t, found)
	assert.False(t, retained.Accepted)
	assert.Equal(t, http.StatusConflict, retained.HTTPStatus)
	assert.Equal(t, "pause checkpoint handoff was interrupted by abort", retained.Reason)

	releaseCloseFn()
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not finish after executor release")
	}
	assert.Zero(t, tasks.completeCount())
}

func TestTaskWorker_ShutdownBeforeLatePauseSettlementRetainsInterrupted409AfterClose(t *testing.T) {
	tasks := &fakeTasks{}
	started := make(chan struct{})
	checkpointAccepted := make(chan struct{})
	releaseCleanup := make(chan struct{})
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		close(started)
		select {
		case <-rt.PauseRequested():
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "late-shutdown-ack"}); err != nil {
			return executor.Outcome{}, err
		}
		close(checkpointAccepted)
		<-releaseCleanup
		return executor.Outcome{Status: model.TaskStatusCanceled}, nil
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	var releaseCleanupOnce sync.Once
	releaseCleanupFn := func() { releaseCleanupOnce.Do(func() { close(releaseCleanup) }) }
	t.Cleanup(releaseCleanupFn)
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-shutdown-late-pause", "lease-shutdown-late-pause")
	rec := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stage259AwaitSignal(t, started, "task execution start")

	pause := ControlTaskReq{TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID, ProcessID: "proc-1"}
	pauseCh := make(chan *httptest.ResponseRecorder, 1)
	go func() { pauseCh <- stage259ServePost(h, "/pause_task", pause) }()
	stage259AwaitSignal(t, checkpointAccepted, "pause checkpoint acceptance")
	require.Eventually(t, func() bool {
		_, dom := w.stateMachine.Snapshot()
		entry, ok := dom.Active["lease:"+req.LeaseID]
		return ok && entry.Paused && entry.PauseAccepted
	}, 2*time.Second, time.Millisecond)

	stopDone := make(chan struct{})
	go func() {
		w.Stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop must complete before finite task cleanup is released")
	}
	select {
	case rec := <-pauseCh:
		t.Fatalf("pause handler settled before task cleanup release: %d %s", rec.Code, rec.Body.String())
	default:
	}

	releaseCleanupFn()
	pauseRec := stage259AwaitRec(t, pauseCh)
	require.Equal(t, http.StatusConflict, pauseRec.Code, pauseRec.Body.String())
	resp := stage259DecodeControl(t, pauseRec)
	assert.False(t, resp.Accepted)
	assert.True(t, resp.Found)
	assert.Equal(t, "pause checkpoint handoff was interrupted by abort", resp.Reason)

	_, dom := w.stateMachine.Snapshot()
	retained, found := dom.PauseHandoffs.Lookup(domain.PauseHandoffKey{
		ProcessID: "proc-1", LeaseID: req.LeaseID, TaskID: req.TaskID, Generation: 1, Attempt: 1,
	})
	assert.True(t, found)
	assert.False(t, retained.Accepted)
	assert.Equal(t, http.StatusConflict, retained.HTTPStatus)
	assert.Equal(t, "pause checkpoint handoff was interrupted by abort", retained.Reason)
	assert.Zero(t, tasks.completeCount())
}

func TestTaskWorker_StartContextCancelShutdownRetainsInterrupted409BeforeStop(t *testing.T) {
	tasks := &fakeTasks{}
	started := make(chan struct{})
	checkpointAccepted := make(chan struct{})
	releaseCleanup := make(chan struct{})
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		close(started)
		select {
		case <-rt.PauseRequested():
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "start-shutdown-ack"}); err != nil {
			return executor.Outcome{}, err
		}
		close(checkpointAccepted)
		<-releaseCleanup
		return executor.Outcome{Status: model.TaskStatusCanceled}, nil
	})
	reg := &fakeRegistry{regCh: make(chan *registry.RegisterProcessReq, 1)}
	w := newTestWorker(t, reg, tasks, exec)
	var releaseCleanupOnce sync.Once
	releaseCleanupFn := func() { releaseCleanupOnce.Do(func() { close(releaseCleanup) }) }
	t.Cleanup(releaseCleanupFn)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startDone := make(chan error, 1)
	go func() { startDone <- w.Start(ctx) }()
	select {
	case <-reg.regCh:
	case <-time.After(3 * time.Second):
		t.Fatal("worker Start did not register")
	}
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-start-shutdown-pause", "lease-start-shutdown-pause")
	rec := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stage259AwaitSignal(t, started, "task execution start")

	pause := ControlTaskReq{TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID, ProcessID: "proc-1"}
	pauseCh := make(chan *httptest.ResponseRecorder, 1)
	go func() { pauseCh <- stage259ServePost(h, "/pause_task", pause) }()
	stage259AwaitSignal(t, checkpointAccepted, "pause checkpoint acceptance")
	require.Eventually(t, func() bool {
		_, dom := w.stateMachine.Snapshot()
		entry, ok := dom.Active["lease:"+req.LeaseID]
		return ok && entry.Paused && entry.PauseAccepted
	}, 2*time.Second, time.Millisecond)

	// Let the Start loop observe cancellation before Stop runs, reproducing the
	// production CLI shutdown ordering where both lifecycle paths enter shutdown.
	cancel()
	select {
	case err := <-startDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not shut down after context cancellation")
	}
	stopDone := make(chan struct{})
	go func() {
		w.Stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop must complete before finite task cleanup is released")
	}
	select {
	case rec := <-pauseCh:
		t.Fatalf("pause handler settled before task cleanup release: %d %s", rec.Code, rec.Body.String())
	default:
	}
	_, dom := w.stateMachine.Snapshot()
	retained, found := dom.PauseHandoffs.Lookup(domain.PauseHandoffKey{
		ProcessID: "proc-1", LeaseID: req.LeaseID, TaskID: req.TaskID, Generation: 1, Attempt: 1,
	})
	require.True(t, found, "Start shutdown must retain the interrupted handoff before state-machine close")
	assert.False(t, retained.Accepted)
	assert.Equal(t, http.StatusConflict, retained.HTTPStatus)
	assert.Equal(t, "pause checkpoint handoff was interrupted by abort", retained.Reason)

	releaseCleanupFn()
	pauseRec := stage259AwaitRec(t, pauseCh)
	require.Equal(t, http.StatusConflict, pauseRec.Code, pauseRec.Body.String())
	resp := stage259DecodeControl(t, pauseRec)
	assert.False(t, resp.Accepted)
	assert.True(t, resp.Found)
	assert.Equal(t, "pause checkpoint handoff was interrupted by abort", resp.Reason)
	assert.Zero(t, tasks.completeCount())
}

func TestTaskWorker_StaleProcessPauseNeverInterruptsOrLeaksNewProcessHandoff(t *testing.T) {
	tasks := &fakeTasks{}
	p2Started := make(chan struct{})
	releaseP2 := make(chan struct{})
	p2PauseRequested := make(chan struct{}, 1)
	baseExec := stage259PauseExec(true)
	exec := testExec(func(ctx context.Context, task executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		if task.Attempt == 1 {
			return baseExec.Execute(ctx, task, rt)
		}
		close(p2Started)
		select {
		case <-rt.PauseRequested():
			select {
			case p2PauseRequested <- struct{}{}:
			default:
			}
			return executor.Outcome{Status: model.TaskStatusCanceled}, nil
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		case <-releaseP2:
			return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
		}
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	h := w.Handler()
	p1Req := startTaskRequest("proc-1", "task-shared", "lease-shared")
	rec := postJSON(t, h, "/start_task", p1Req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	pauseP1 := ControlTaskReq{TaskID: "task-shared", Generation: 1, Attempt: 1, LeaseID: "lease-shared", ProcessID: "proc-1"}
	firstPause := postJSON(t, h, "/pause_task", pauseP1)
	stage259AssertPause200(t, firstPause)
	stage15WaitZero(t, w)

	require.NoError(t, w.selfFence(context.Background(), nil, false))
	p2 := w.ProcessID()
	require.NotEqual(t, "proc-1", p2)
	p2Req := startTaskRequest(p2, "task-shared", "lease-shared")
	p2Req.Attempt = 2
	p2Rec := postJSON(t, h, "/start_task", p2Req)
	require.Equal(t, http.StatusOK, p2Rec.Code, p2Rec.Body.String())
	<-p2Started

	stalePause := ControlTaskReq{TaskID: "task-shared", Generation: 1, Attempt: 2, LeaseID: "lease-shared", ProcessID: "proc-1"}
	staleRec := postJSON(t, h, "/pause_task", stalePause)
	require.Equal(t, http.StatusConflict, staleRec.Code, staleRec.Body.String())
	assert.Contains(t, staleRec.Body.String(), "STALE_PROCESS")

	oldAttemptOnP2 := ControlTaskReq{TaskID: "task-shared", Generation: 1, Attempt: 1, LeaseID: "lease-shared", ProcessID: p2}
	oldAttemptRec := postJSON(t, h, "/pause_task", oldAttemptOnP2)
	require.Equal(t, http.StatusOK, oldAttemptRec.Code, oldAttemptRec.Body.String())
	oldAttemptResp := stage259DecodeControl(t, oldAttemptRec)
	assert.True(t, oldAttemptResp.Accepted)
	assert.False(t, oldAttemptResp.Found, "stale p1 retained handoff must never leak into p2")
	select {
	case <-p2PauseRequested:
		t.Fatal("a stale process pause must not close p2 PauseRequested")
	default:
	}
	_, dom := w.stateMachine.Snapshot()
	assert.Empty(t, dom.PauseHandoffs.Entries, "p2 ledger must not carry p1 handoff")
	assert.Len(t, dom.Active, 1)

	close(releaseP2)
	stage15WaitZero(t, w)
}
