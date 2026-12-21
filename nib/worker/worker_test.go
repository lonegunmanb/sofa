package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	domain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
)

type fakeRegistry struct {
	mu        sync.Mutex
	regs      []*registry.RegisterProcessReq
	heartbeat func(call int, req *registry.HeartbeatReq) (*registry.HeartbeatResp, error)
	hbCalls   int
	regCh     chan *registry.RegisterProcessReq
}

func (f *fakeRegistry) RegisterProcess(_ context.Context, req *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	f.mu.Lock()
	f.regs = append(f.regs, req)
	f.mu.Unlock()
	if f.regCh != nil {
		f.regCh <- req
	}
	return &registry.RegisterProcessResp{Registered: true, Status: registry.StatusHealthy, HeartbeatIntervalMs: 1234}, nil
}

func (f *fakeRegistry) Heartbeat(_ context.Context, req *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	f.mu.Lock()
	call := f.hbCalls
	f.hbCalls++
	hook := f.heartbeat
	f.mu.Unlock()
	if hook != nil {
		return hook(call, req)
	}
	return &registry.HeartbeatResp{Status: registry.StatusHealthy}, nil
}

func (f *fakeRegistry) ReportSuspect(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{Status: registry.StatusSuspect}, nil
}

type fakeTasks struct {
	mu           sync.Mutex
	starts       []*task.StartExecutionReq
	checkpoints  []*task.CheckpointReq
	completes    []*task.CompleteTaskReq
	waits        []*task.WaitForHumanReq
	binds        []*task.BindLeaseReq
	decisions    []*task.SubmitDecisionReq
	checkpointFn func(*task.CheckpointReq) (*task.CheckpointResp, error)
	startFn      func(context.Context, *task.StartExecutionReq) (*task.StartExecutionResp, error)
	waitFn       func(context.Context, *task.WaitForHumanReq) (*task.WaitForHumanResp, error)
}

func (f *fakeTasks) StartExecution(ctx context.Context, req *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	f.mu.Lock()
	f.starts = append(f.starts, req)
	hook := f.startFn
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, req)
	}
	return &task.StartExecutionResp{Accepted: true, Status: model.TaskStatusRunning}, nil
}

func (f *fakeTasks) startSnapshot() []*task.StartExecutionReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*task.StartExecutionReq(nil), f.starts...)
}

func (f *fakeTasks) BindLease(_ context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	f.mu.Lock()
	f.binds = append(f.binds, req)
	f.mu.Unlock()
	return &task.BindLeaseResp{Accepted: true, Attempt: req.Attempt}, nil
}

func (f *fakeTasks) Checkpoint(_ context.Context, req *task.CheckpointReq) (*task.CheckpointResp, error) {
	f.mu.Lock()
	f.checkpoints = append(f.checkpoints, req)
	hook := f.checkpointFn
	f.mu.Unlock()
	if hook != nil {
		return hook(req)
	}
	return &task.CheckpointResp{Accepted: true}, nil
}

func (f *fakeTasks) CompleteTask(_ context.Context, req *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	f.mu.Lock()
	f.completes = append(f.completes, req)
	f.mu.Unlock()
	return &task.CompleteTaskResp{Accepted: true, Terminal: true}, nil
}

func (f *fakeTasks) WaitForHuman(ctx context.Context, req *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
	f.mu.Lock()
	f.waits = append(f.waits, req)
	hook := f.waitFn
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, req)
	}
	return &task.WaitForHumanResp{Accepted: true, Status: model.TaskStatusWaitingHuman}, nil
}

func (f *fakeTasks) SubmitDecision(_ context.Context, req *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	f.mu.Lock()
	f.decisions = append(f.decisions, req)
	f.mu.Unlock()
	return &task.SubmitDecisionResp{Accepted: true}, nil
}

func (f *fakeTasks) GetTask(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
	return &task.GetTaskResp{Found: true}, nil
}

func (f *fakeTasks) completeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.completes)
}

func (f *fakeTasks) waitCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.waits)
}

type testExec func(ctx context.Context, task executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error)

func (f testExec) Execute(ctx context.Context, task executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
	return f(ctx, task, rt)
}

func noopExec() executor.TaskExecutor {
	return testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
}

func newTestWorker(t *testing.T, reg RegistryClient, tasks TaskClient, exec executor.TaskExecutor) *TaskWorker {
	t.Helper()
	return newTestWorkerWithOptions(t, reg, tasks, exec, nil)
}

func newTestWorkerWithOptions(t *testing.T, reg RegistryClient, tasks TaskClient, exec executor.TaskExecutor, mutate func(*Options)) *TaskWorker {
	t.Helper()
	builtin := executor.NewBuiltinExecutor()
	if exec != nil {
		require.NoError(t, builtin.Register("test.exec", exec))
	}
	opts := Options{
		ProcessID: "proc-1",
		AppID:     "worker-app",
		Executors: builtin,
		Capacity: Capacity{
			MaxConcurrency:         1,
			Arch:                   "amd64",
			TotalMilliCPU:          4000,
			AllocatableMilliCPU:    3000,
			TotalMemoryBytes:       8 << 30,
			AllocatableMemoryBytes: 6 << 30,
			AllowHostSandbox:       true,
		},
		Taints:   []string{"gpu:none"},
		Registry: reg,
		Tasks:    tasks,
	}
	if mutate != nil {
		mutate(&opts)
	}
	w, err := NewTaskWorker(opts)
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	return w
}

func postJSON(t *testing.T, h http.Handler, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func startTaskRequest(pid, taskID, leaseID string) StartTaskReq {
	return StartTaskReq{
		TaskID: taskID, Generation: 1, Attempt: 1, LeaseID: leaseID, LeaseKey: "claim-" + leaseID,
		ProcessID: pid, Spec: model.TaskSpec{TaskID: taskID, Executor: "test.exec", Generation: 1},
	}
}

func TestWorkerExposesLiveSessionRegistryWhileExecuting(t *testing.T) {
	registered := make(chan struct{})
	release := make(chan struct{})
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		registrar, ok := rt.Sessions().(executor.SessionRegistrar)
		if !ok {
			return executor.Outcome{Status: model.TaskStatusFailed}, errors.New("runtime does not expose a session registrar")
		}
		if err := registrar.RegisterSession(ctx, executor.SessionRegistration{
			Role: "work", SessionID: "real-work-session", SupportsSessionFork: true, HarnessName: "codex",
		}); err != nil {
			return executor.Outcome{Status: model.TaskStatusFailed}, err
		}
		close(registered)
		select {
		case <-release:
			return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
	})
	w := newTestWorker(t, &fakeRegistry{}, &fakeTasks{}, exec)
	defer w.Stop()
	rec := postJSON(t, w.Handler(), "/start_task", startTaskRequest("proc-1", "task-live", "lease-live"))
	require.Equal(t, http.StatusOK, rec.Code)
	select {
	case <-registered:
	case <-time.After(2 * time.Second):
		t.Fatal("executor did not register its live session")
	}

	sessions := w.SessionsForTask("task-live")
	require.NotNil(t, sessions, "the host must be able to resolve the task's live session registry")
	record, err := sessions.Resolve("work")
	require.NoError(t, err)
	assert.Equal(t, "real-work-session", record.SessionID)
	assert.Equal(t, "codex", record.HarnessName)
	assert.True(t, record.SupportsSessionFork)
	close(release)
}

func TestWorkerRegistersOnlyRealBuiltinExecutorsAndAdoptsHeartbeatInterval(t *testing.T) {
	reg := &fakeRegistry{regCh: make(chan *registry.RegisterProcessReq, 2)}
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("z.exec", noopExec()))
	require.NoError(t, builtin.Register("a.exec", noopExec()))
	w, err := NewTaskWorker(Options{
		ProcessID: "pid", AppID: "app", Executors: builtin, Taints: []string{"t1"},
		Registry: reg, Tasks: &fakeTasks{},
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Start(ctx) }()
	select {
	case req := <-reg.regCh:
		assert.Equal(t, []string{"a.exec", "z.exec"}, req.SupportedExecutors)
		assert.NotContains(t, req.SupportedExecutors, "fabricated")
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not register")
	}
	assert.Equal(t, 1234*time.Millisecond, w.HeartbeatInterval())
	cancel()
	require.NoError(t, <-done)
}

func TestWorkerSelfFencesCancelsActiveTaskAndPreservesCapacity(t *testing.T) {
	reg := &fakeRegistry{regCh: make(chan *registry.RegisterProcessReq, 4)}
	reg.heartbeat = func(call int, _ *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
		if call == 0 {
			return &registry.HeartbeatResp{Status: registry.StatusDead, FenceRequired: true}, nil
		}
		return &registry.HeartbeatResp{Status: registry.StatusHealthy}, nil
	}
	tasks := &fakeTasks{}
	started := make(chan struct{})
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
		close(started)
		<-ctx.Done()
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w := newTestWorker(t, reg, tasks, exec)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.Start(ctx) }()
	first := <-reg.regCh
	require.Equal(t, "proc-1", first.ProcessID)

	rec := postJSON(t, w.Handler(), "/start_task", startTaskRequest("proc-1", "task-1", "lease-1"))
	require.Equal(t, http.StatusOK, rec.Code)
	<-started

	select {
	case second := <-reg.regCh:
		assert.NotEqual(t, first.ProcessID, second.ProcessID)
		assert.Equal(t, first.AppID, second.AppID)
		assert.Equal(t, first.Taints, second.Taints)
		assert.Equal(t, first.AllocatableMilliCPU, second.AllocatableMilliCPU)
		assert.Equal(t, first.SupportedExecutors, second.SupportedExecutors)
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not rotate and re-register")
	}
	time.Sleep(50 * time.Millisecond)
	assert.Zero(t, tasks.completeCount(), "a fenced task must never settle")
	cancel()
	require.NoError(t, <-done)
}

func TestControlEndpointsValidateProcessIDCapacityDedupeAndPause(t *testing.T) {
	tasks := &fakeTasks{}
	pauseStarted := make(chan struct{})
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		close(pauseStarted)
		<-rt.PauseRequested()
		if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "pause-ack"}); err != nil {
			return executor.Outcome{}, err
		}
		return executor.Outcome{Status: model.TaskStatusCanceled}, nil
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	h := w.Handler()

	assert.Equal(t, http.StatusConflict, postJSON(t, h, "/ping", registry.PingRequest{ProcessID: "stale"}).Code)
	ping := postJSON(t, h, "/ping", registry.PingRequest{ProcessID: "proc-1"})
	require.Equal(t, http.StatusOK, ping.Code)
	var pong registry.PingResponse
	require.NoError(t, json.Unmarshal(ping.Body.Bytes(), &pong))
	assert.True(t, pong.OK)

	assert.Equal(t, http.StatusConflict, postJSON(t, h, "/start_task", startTaskRequest("stale", "t0", "l0")).Code)
	bad := startTaskRequest("proc-1", "t0", "l0")
	bad.Spec.Executor = "missing.exec"
	assert.Equal(t, http.StatusUnprocessableEntity, postJSON(t, h, "/start_task", bad).Code)

	ok := postJSON(t, h, "/start_task", startTaskRequest("proc-1", "task-1", "lease-1"))
	require.Equal(t, http.StatusOK, ok.Code)
	<-pauseStarted
	dup := postJSON(t, h, "/start_task", startTaskRequest("proc-1", "task-1", "lease-1"))
	require.Equal(t, http.StatusOK, dup.Code)
	var dupResp StartTaskResp
	require.NoError(t, json.Unmarshal(dup.Body.Bytes(), &dupResp))
	assert.True(t, dupResp.Duplicate)

	full := postJSON(t, h, "/start_task", startTaskRequest("proc-1", "task-2", "lease-2"))
	assert.Equal(t, http.StatusConflict, full.Code)

	pause := postJSON(t, h, "/pause_task", ControlTaskReq{TaskID: "task-1", Generation: 1, Attempt: 1, LeaseID: "lease-1", ProcessID: "proc-1"})
	require.Equal(t, http.StatusOK, pause.Code)
	time.Sleep(50 * time.Millisecond)
	assert.Zero(t, tasks.completeCount(), "a paused task must never settle")
}

func TestWorkerDeduplicatesRetriedStartAfterCompletion(t *testing.T) {
	var calls atomic.Int32
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		calls.Add(1)
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	tasks := &fakeTasks{}
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	h := w.Handler()

	first := postJSON(t, h, "/start_task", startTaskRequest("proc-1", "task-1", "lease-1"))
	require.Equal(t, http.StatusOK, first.Code)
	require.Eventually(t, func() bool {
		return w.ActiveTasks() == 0 && tasks.completeCount() == 1
	}, time.Second, 10*time.Millisecond)

	retry := postJSON(t, h, "/start_task", startTaskRequest("proc-1", "task-1", "lease-1"))
	require.Equal(t, http.StatusOK, retry.Code)
	var resp StartTaskResp
	require.NoError(t, json.Unmarshal(retry.Body.Bytes(), &resp))
	assert.True(t, resp.Accepted)
	assert.True(t, resp.Duplicate)
	assert.Equal(t, "proc-1", resp.ProcessID)

	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int32(1), calls.Load(), "a completed assignment must not execute again")
	assert.Equal(t, 1, tasks.completeCount())
}

func TestWorkerDeduplicatesCompletedAttemptAndRunsNextAttempt(t *testing.T) {
	var calls atomic.Int32
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		calls.Add(1)
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	tasks := &fakeTasks{}
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	h := w.Handler()

	first := postJSON(t, h, "/start_task", startTaskRequest("proc-1", "task-1", "lease-1"))
	require.Equal(t, http.StatusOK, first.Code)
	require.Eventually(t, func() bool {
		return w.ActiveTasks() == 0 && tasks.completeCount() == 1
	}, time.Second, 10*time.Millisecond)

	fallback := startTaskRequest("proc-1", "task-1", "")
	fallback.LeaseKey = ""
	retry := postJSON(t, h, "/start_task", fallback)
	require.Equal(t, http.StatusOK, retry.Code)
	var retryResp StartTaskResp
	require.NoError(t, json.Unmarshal(retry.Body.Bytes(), &retryResp))
	assert.True(t, retryResp.Accepted)
	assert.True(t, retryResp.Duplicate)
	time.Sleep(30 * time.Millisecond)
	assert.Equal(t, int32(1), calls.Load())

	next := startTaskRequest("proc-1", "task-1", "lease-2")
	next.Attempt = 2
	runNext := postJSON(t, h, "/start_task", next)
	require.Equal(t, http.StatusOK, runNext.Code)
	var nextResp StartTaskResp
	require.NoError(t, json.Unmarshal(runNext.Body.Bytes(), &nextResp))
	assert.True(t, nextResp.Accepted)
	assert.False(t, nextResp.Duplicate)
	require.Eventually(t, func() bool { return tasks.completeCount() == 2 }, time.Second, 10*time.Millisecond)
	assert.Equal(t, int32(2), calls.Load())
}

func TestWorkerCompletedAssignmentLedgerIsBoundedAndFenced(t *testing.T) {
	tasks := &fakeTasks{}
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, tasks, noopExec(), func(opts *Options) {
		opts.LedgerLimit = 2
	})
	h := w.Handler()

	for i := 1; i <= 3; i++ {
		taskID := fmt.Sprintf("task-%d", i)
		rec := postJSON(t, h, "/start_task", startTaskRequest("proc-1", taskID, "lease-"+taskID))
		require.Equal(t, http.StatusOK, rec.Code)
		require.Eventually(t, func() bool {
			return w.ActiveTasks() == 0 && tasks.completeCount() == i
		}, time.Second, 10*time.Millisecond)
	}
	ctrl, dom := w.stateMachine.Snapshot()
	assert.Len(t, dom.Completed.Records, 2, "completed assignment ledger must stay bounded")
	assert.Len(t, ctrl.CompletedOrder, 2)

	require.NoError(t, w.selfFence(context.Background(), nil, false))
	ctrl, dom = w.stateMachine.Snapshot()
	assert.Empty(t, dom.Completed.Records, "self-fence must clear the completed assignment ledger")
	assert.Empty(t, ctrl.CompletedOrder)

	stale := postJSON(t, h, "/start_task", startTaskRequest("proc-1", "task-4", "lease-task-4"))
	assert.Equal(t, http.StatusConflict, stale.Code)
}

func TestCheckpointPersistsBlobFirstAndAdvancesOnlyOnAcceptance(t *testing.T) {
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	// Wrap the store so the TaskClient can prove the blob is already durable
	// when the fenced TaskActor RPC arrives.
	reg := &fakeRegistry{}
	tasks := &fakeTasks{}
	w, err := NewTaskWorker(Options{ProcessID: "p", AppID: "a", Registry: reg, Tasks: tasks})
	require.NoError(t, err)
	w.opts.BlobStore = store

	rt := &taskRuntime{worker: w, assign: executor.AssignedTask{
		TaskID: "task-1", Generation: 1, Attempt: 1, LeaseID: "lease-1",
	}}
	rt.cp = &taskCheckpointStore{worker: w, assign: rt.assign}

	rejectOnce := true
	tasks.checkpointFn = func(req *task.CheckpointReq) (*task.CheckpointResp, error) {
		_, statErr := store.Stat(context.Background(), req.BlobKey)
		assert.NoError(t, statErr, "blob must be written before the actor checkpoint RPC")
		if req.CheckpointSeq == 2 && rejectOnce {
			rejectOnce = false
			return &task.CheckpointResp{Accepted: false, Reason: "stale"}, nil
		}
		return &task.CheckpointResp{Accepted: true}, nil
	}

	seq, err := rt.Checkpoints().Save(context.Background(), executor.Checkpoint{Data: []byte(`{"step":1}`)})
	require.NoError(t, err)
	assert.Equal(t, uint64(1), seq)
	require.Len(t, tasks.checkpoints, 1)
	assert.Equal(t, "lease-1", tasks.checkpoints[0].LeaseID)
	assert.Equal(t, uint64(1), tasks.checkpoints[0].CheckpointSeq)
	assert.NotEmpty(t, tasks.checkpoints[0].BlobKey)
	assert.NotEmpty(t, tasks.checkpoints[0].OutcomeDigest)

	_, err = rt.Checkpoints().Save(context.Background(), executor.Checkpoint{Seq: 3, Data: []byte("x")})
	assert.ErrorIs(t, err, ErrCheckpointSequence)
	_, err = rt.Checkpoints().Save(context.Background(), executor.Checkpoint{Data: []byte("x")})
	assert.ErrorIs(t, err, ErrCheckpointRejected)
	seq, err = rt.Checkpoints().Save(context.Background(), executor.Checkpoint{Seq: 2, Data: []byte("x")})
	require.NoError(t, err)
	assert.Equal(t, uint64(2), seq)
}

func TestWorkerCompletesOnlyTerminalOutcomes(t *testing.T) {
	tasks := &fakeTasks{}
	done := make(chan struct{})
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		defer close(done)
		return executor.Outcome{Status: model.TaskStatusRunning}, nil
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	rec := postJSON(t, w.Handler(), "/start_task", startTaskRequest("proc-1", "task-1", "lease-1"))
	require.Equal(t, http.StatusOK, rec.Code)
	<-done
	time.Sleep(30 * time.Millisecond)
	assert.Zero(t, tasks.completeCount(), "non-terminal outcomes must not be settled")

	failed := make(chan struct{})
	exec2 := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		defer close(failed)
		return executor.Outcome{}, errors.New("boom")
	})
	w2 := newTestWorker(t, &fakeRegistry{}, tasks, exec2)
	rec = postJSON(t, w2.Handler(), "/start_task", startTaskRequest("proc-1", "task-2", "lease-2"))
	require.Equal(t, http.StatusOK, rec.Code)
	<-failed
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, time.Second, 10*time.Millisecond)
	tasks.mu.Lock()
	assert.Equal(t, model.TaskStatusFailed, tasks.completes[0].Status)
	tasks.mu.Unlock()
}

func TestWorkerWaitingHumanParksThroughHumanWaitWithoutCompleting(t *testing.T) {
	tasks := &fakeTasks{}
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		return executor.Outcome{Status: model.TaskStatusWaitingHuman}, nil
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	rec := postJSON(t, w.Handler(), "/start_task", startTaskRequest("proc-1", "task-wait", "lease-wait"))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Eventually(t, func() bool { return tasks.waitCount() == 1 }, time.Second, 10*time.Millisecond)
	assert.Zero(t, tasks.completeCount(), "a human handoff must never be settled as a terminal receipt")
	tasks.mu.Lock()
	defer tasks.mu.Unlock()
	assert.Equal(t, "task-wait", tasks.waits[0].TaskID)
	assert.Equal(t, uint64(1), tasks.waits[0].Generation)
	assert.Equal(t, uint64(1), tasks.waits[0].Attempt)
	assert.Equal(t, "lease-wait", tasks.waits[0].LeaseID)
}

func TestWorkerPauseEndpointWaitsForCheckpointBeforeReturning(t *testing.T) {
	tasks := &fakeTasks{}
	pauseRequestBody, err := json.Marshal(ControlTaskReq{
		TaskID: "task-coop", Generation: 1, Attempt: 1, LeaseID: "lease-coop", ProcessID: "proc-1",
	})
	require.NoError(t, err)
	pauseSeen := make(chan struct{})
	checkpointSaved := make(chan struct{})
	finish := make(chan struct{})
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		close(pauseSeen)
		select {
		case <-rt.PauseRequested():
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		if _, saveErr := rt.Checkpoints().Save(ctx, executor.Checkpoint{Data: []byte(`{"pause":true}`)}); saveErr != nil {
			return executor.Outcome{}, saveErr
		}
		close(checkpointSaved)
		select {
		case <-finish:
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		return executor.Outcome{Status: model.TaskStatusCanceled}, nil
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	w.opts.BlobStore = store
	h := w.Handler()
	rec := postJSON(t, h, "/start_task", startTaskRequest("proc-1", "task-coop", "lease-coop"))
	require.Equal(t, http.StatusOK, rec.Code)
	<-pauseSeen

	sendPause := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/pause_task", bytes.NewReader(pauseRequestBody))
		recorder := httptest.NewRecorder()
		h.ServeHTTP(recorder, req)
		return recorder
	}
	pauseDone := make(chan *httptest.ResponseRecorder, 2)
	go func() { pauseDone <- sendPause() }()
	<-checkpointSaved
	go func() { pauseDone <- sendPause() }()
	select {
	case <-pauseDone:
		t.Fatal("pause endpoint returned before the executing task finished its checkpoint")
	case <-time.After(50 * time.Millisecond):
	}
	close(finish)
	for i := 0; i < 2; i++ {
		select {
		case resp := <-pauseDone:
			require.Equal(t, http.StatusOK, resp.Code)
		case <-time.After(2 * time.Second):
			t.Fatal("pause endpoint did not return after execution completed")
		}
	}
	require.Eventually(t, func() bool { return w.ActiveTasks() == 0 }, time.Second, 10*time.Millisecond)
	assert.Zero(t, tasks.completeCount(), "a cooperatively paused task must not be completed as a running task")
	tasks.mu.Lock()
	require.Len(t, tasks.checkpoints, 1)
	assert.Equal(t, "lease-coop", tasks.checkpoints[0].LeaseID)
	assert.Equal(t, uint64(1), tasks.checkpoints[0].CheckpointSeq)
	tasks.mu.Unlock()
}

func TestWorkerPauseEndpointReportsTimeoutWithoutReleasingTask(t *testing.T) {
	tasks := &fakeTasks{}
	pauseSeen := make(chan struct{})
	finish := make(chan struct{})
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		select {
		case <-rt.PauseRequested():
			close(pauseSeen)
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		select {
		case <-finish:
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		return executor.Outcome{Status: model.TaskStatusCanceled}, nil
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	h := w.Handler()
	rec := postJSON(t, h, "/start_task", startTaskRequest("proc-1", "task-timeout", "lease-timeout"))
	require.Equal(t, http.StatusOK, rec.Code)

	body, err := json.Marshal(ControlTaskReq{
		TaskID: "task-timeout", Generation: 1, Attempt: 1, LeaseID: "lease-timeout", ProcessID: "proc-1",
	})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/pause_task", bytes.NewReader(body)).WithContext(ctx)
	pauseRec := httptest.NewRecorder()
	h.ServeHTTP(pauseRec, req)

	require.Equal(t, http.StatusGatewayTimeout, pauseRec.Code, pauseRec.Body.String())
	var pauseResp ControlTaskResp
	require.NoError(t, json.Unmarshal(pauseRec.Body.Bytes(), &pauseResp))
	assert.False(t, pauseResp.Accepted)
	assert.True(t, pauseResp.Found)
	<-pauseSeen
	assert.Equal(t, 1, w.ActiveTasks(), "timed-out pause must leave the active task in place")
	assert.Zero(t, tasks.completeCount())

	close(finish)
	require.Eventually(t, func() bool { return w.ActiveTasks() == 0 }, time.Second, 10*time.Millisecond)
	assert.Zero(t, tasks.completeCount(), "a cooperatively paused task must not settle")
}

func TestWorkerPauseCheckpointFailureIsRetainedAndNotAcknowledged(t *testing.T) {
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
		_, saveErr := rt.Checkpoints().Save(ctx, executor.Checkpoint{Data: []byte(`{"pause":true}`)})
		return executor.Outcome{Status: model.TaskStatusFailed}, saveErr
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	w.opts.BlobStore = store
	h := w.Handler()
	rec := postJSON(t, h, "/start_task", startTaskRequest("proc-1", "task-pause-fail", "lease-pause-fail"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	pauseBody := ControlTaskReq{
		TaskID: "task-pause-fail", Generation: 1, Attempt: 1,
		LeaseID: "lease-pause-fail", ProcessID: "proc-1",
	}
	first := postJSON(t, h, "/pause_task", pauseBody)
	require.Equal(t, http.StatusGatewayTimeout, first.Code, first.Body.String())
	var firstResp ControlTaskResp
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &firstResp))
	assert.False(t, firstResp.Accepted)
	assert.True(t, firstResp.Found)

	require.Eventually(t, func() bool { return w.ActiveTasks() == 0 }, time.Second, 10*time.Millisecond)
	retry := postJSON(t, h, "/pause_task", pauseBody)
	require.Equal(t, http.StatusGatewayTimeout, retry.Code, retry.Body.String())
	var retryResp ControlTaskResp
	require.NoError(t, json.Unmarshal(retry.Body.Bytes(), &retryResp))
	assert.False(t, retryResp.Accepted, "a failed checkpoint handoff must stay rejected across retries")
	assert.True(t, retryResp.Found)

	withoutAttempt := pauseBody
	withoutAttempt.Attempt = 0
	retryNoAttempt := postJSON(t, h, "/pause_task", withoutAttempt)
	require.Equal(t, http.StatusGatewayTimeout, retryNoAttempt.Code, retryNoAttempt.Body.String())
	var noAttemptResp ControlTaskResp
	require.NoError(t, json.Unmarshal(retryNoAttempt.Body.Bytes(), &noAttemptResp))
	assert.False(t, noAttemptResp.Accepted)
	assert.True(t, noAttemptResp.Found)

	withoutLease := pauseBody
	withoutLease.LeaseID = ""
	retryNoLease := postJSON(t, h, "/pause_task", withoutLease)
	require.Equal(t, http.StatusGatewayTimeout, retryNoLease.Code, retryNoLease.Body.String())
	var noLeaseResp ControlTaskResp
	require.NoError(t, json.Unmarshal(retryNoLease.Body.Bytes(), &noLeaseResp))
	assert.False(t, noLeaseResp.Accepted)
	assert.True(t, noLeaseResp.Found)

	assert.Zero(t, tasks.completeCount())
	tasks.mu.Lock()
	assert.Len(t, tasks.checkpoints, 1)
	tasks.mu.Unlock()
}

func TestPauseHandoffLedgerMatchesExactFenceAndRemovesStaleResult(t *testing.T) {
	var st domain.State
	outcome, _ := domain.Init(&st, domain.InitReq{ProcessID: "proc-1", MaxConcurrency: 2, LedgerLimit: 2})
	require.Equal(t, domain.InitApplied, outcome)

	req := domain.BeginReserveReq{
		ProcessID: "proc-1", LeaseID: "lease-1", TaskID: "task-1",
		Generation: 1, Attempt: 1, ExecutorSupported: true,
	}
	reserveOutcome, reserved := domain.BeginReserve(&st, req)
	require.Equal(t, domain.ReserveAccepted, reserveOutcome)
	commitOutcome, _ := domain.CommitLaunch(&st, domain.CommitLaunchReq{ProcessID: "proc-1", Key: reserved.Key})
	require.Equal(t, domain.CommitAccepted, commitOutcome)

	pauseOutcome, pauseResp := domain.RequestPause(&st, domain.ControlReq{
		ProcessID: "proc-1", LeaseID: "lease-1", TaskID: "task-1", Generation: 1, Attempt: 1,
	})
	require.Equal(t, domain.ControlMatched, pauseOutcome)
	_, _ = domain.RecordPauseCheckpoint(&st, domain.RecordPauseCheckpointReq{
		ProcessID: "proc-1", Key: reserved.Key, PauseEpoch: pauseResp.PauseEpoch,
		Accepted: false, ErrReason: "denied", TimedOut: true,
	})
	settleOutcome, _ := domain.SettleActive(&st, domain.SettleActiveReq{ProcessID: "proc-1", Key: reserved.Key})
	require.Equal(t, domain.SettleSuppressed, settleOutcome)

	key := domain.PauseHandoffKey{
		ProcessID: "proc-1", LeaseID: "lease-1", TaskID: "task-1", Generation: 1, Attempt: 1,
	}
	result, ok := st.PauseHandoffs.Lookup(key)
	require.True(t, ok)
	assert.Equal(t, http.StatusGatewayTimeout, result.NormalizedStatus())
	assert.Equal(t, "denied", result.NormalizedReason())

	withoutAttempt := key
	withoutAttempt.Attempt = 0
	_, ok = st.PauseHandoffs.Lookup(withoutAttempt)
	assert.True(t, ok, "lease-scoped retry without attempt must retain the handoff result")

	withoutLease := key
	withoutLease.LeaseID = ""
	_, ok = st.PauseHandoffs.Lookup(withoutLease)
	assert.True(t, ok, "attempt-scoped retry without lease must retain the handoff result")

	otherLease := key
	otherLease.LeaseID = "lease-2"
	_, ok = st.PauseHandoffs.Lookup(otherLease)
	assert.False(t, ok, "a different lease must not inherit another assignment's result")

	otherAttempt := key
	otherAttempt.Attempt = 2
	_, ok = st.PauseHandoffs.Lookup(otherAttempt)
	assert.False(t, ok, "a different attempt must not inherit another assignment's result")

	replayOutcome, replayed := domain.BeginReserve(&st, req)
	require.Equal(t, domain.ReserveAccepted, replayOutcome)
	recommitOutcome, _ := domain.CommitLaunch(&st, domain.CommitLaunchReq{ProcessID: "proc-1", Key: replayed.Key})
	require.Equal(t, domain.CommitAccepted, recommitOutcome)
	_, ok = st.PauseHandoffs.Lookup(key)
	assert.False(t, ok)
}

func TestWorkerPauseWithoutCheckpointIsNotAcknowledged(t *testing.T) {
	tasks := &fakeTasks{}
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		select {
		case <-rt.PauseRequested():
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		return executor.Outcome{Status: model.TaskStatusCanceled}, nil
	})
	w := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	h := w.Handler()
	rec := postJSON(t, h, "/start_task", startTaskRequest("proc-1", "task-pause-none", "lease-pause-none"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	pauseBody := ControlTaskReq{
		TaskID: "task-pause-none", Generation: 1, Attempt: 1,
		LeaseID: "lease-pause-none", ProcessID: "proc-1",
	}
	first := postJSON(t, h, "/pause_task", pauseBody)
	require.Equal(t, http.StatusBadGateway, first.Code, first.Body.String())
	var firstResp ControlTaskResp
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &firstResp))
	assert.False(t, firstResp.Accepted)
	assert.True(t, firstResp.Found)

	require.Eventually(t, func() bool { return w.ActiveTasks() == 0 }, time.Second, 10*time.Millisecond)
	retry := postJSON(t, h, "/pause_task", pauseBody)
	require.Equal(t, http.StatusBadGateway, retry.Code, retry.Body.String())
	var retryResp ControlTaskResp
	require.NoError(t, json.Unmarshal(retry.Body.Bytes(), &retryResp))
	assert.False(t, retryResp.Accepted)
	assert.True(t, retryResp.Found)
	assert.Zero(t, tasks.completeCount())

	_, dom := w.stateMachine.Snapshot()
	recorded := dom.Completed.Matches(w.ProcessID(), "lease-pause-none", domain.AttemptIdentity{
		TaskID: "task-pause-none", Generation: 1, Attempt: 1,
	})
	assert.False(t, recorded, "an unconfirmed pause handoff must stay recoverable")
}

func TestWorkerMuxWithAppTokenRequiresDaprToken(t *testing.T) {
	w := newTestWorker(t, &fakeRegistry{}, &fakeTasks{}, nil)
	body, err := json.Marshal(registry.PingRequest{ProcessID: "proc-1"})
	require.NoError(t, err)

	call := func(h http.Handler, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/ping", bytes.NewReader(body))
		if token != "" {
			req.Header.Set(common.APITokenKey, token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	authed := w.MuxWithAppToken("secret")
	assert.Equal(t, http.StatusUnauthorized, call(authed, "").Code)
	assert.Equal(t, http.StatusUnauthorized, call(authed, "wrong").Code)
	ok := call(authed, "secret")
	require.Equal(t, http.StatusOK, ok.Code)
	var pong registry.PingResponse
	require.NoError(t, json.Unmarshal(ok.Body.Bytes(), &pong))
	assert.True(t, pong.OK)
	assert.Equal(t, http.StatusOK, call(w.Mux(), "").Code)
}

func TestCheckpointDataFailsClosedWithoutBlobStore(t *testing.T) {
	tasks := &fakeTasks{}
	w, err := NewTaskWorker(Options{ProcessID: "p", AppID: "a", Registry: &fakeRegistry{}, Tasks: tasks})
	require.NoError(t, err)
	rt := &taskRuntime{worker: w, assign: executor.AssignedTask{
		TaskID: "task-1", Generation: 1, Attempt: 1, LeaseID: "lease-1",
	}}
	rt.cp = &taskCheckpointStore{worker: w, assign: rt.assign}

	_, err = rt.Checkpoints().Save(context.Background(), executor.Checkpoint{Data: []byte("payload")})
	require.ErrorIs(t, err, ErrNoBlobStore)
	assert.Empty(t, tasks.checkpoints)
}
