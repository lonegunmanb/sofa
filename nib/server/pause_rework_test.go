package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

func submittedBoundTask(t *testing.T, runID, executorName string, now time.Time) (model.TaskSpec, *taskdomain.State) {
	t.Helper()
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: runID, SubID: "node.a"}
	spec := model.TaskSpec{
		TaskID: model.TaskID(owner, 1), Owner: owner, Executor: executorName, Generation: 1,
	}
	state := taskdomain.NewState()
	verdict, resp := taskdomain.Submit(&state, &task.SubmitTaskReq{
		Spec: spec, IssuedAt: now.Add(-time.Minute), SubmitDeadline: now.Add(10 * time.Minute),
	}, now)
	require.Equal(t, taskdomain.SubmitAccepted, verdict, "%+v", resp)
	bindVerdict, bindResp := taskdomain.BindLease(&state, &task.BindLeaseReq{
		TaskID: spec.TaskID, Generation: 1, LeaseID: "lease-1", LeaseKey: "key-1",
	}, now)
	require.Equal(t, taskdomain.BindAccepted, bindVerdict, "%+v", bindResp)
	return spec, &state
}

func snapshotFromState(state *taskdomain.State) *task.GetTaskResp {
	return &task.GetTaskResp{
		Found:          true,
		Generation:     state.Task.Generation,
		ControlVersion: state.Task.AppliedControlVersion,
		Status:         state.Task.Status,
		Attempt:        state.Task.Attempt,
		LeaseID:        state.Task.LeaseID,
		LeaseKey:       state.Task.LeaseKey,
		ManualPaused:   state.Task.ManualPaused,
	}
}

func activeLeaseRegistry() *fakeRegistryClient {
	return &fakeRegistryClient{
		listFn: func(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
			return &registry.ListProcessesResp{Leases: []registry.SlotLease{{
				LeaseID: "lease-1", LeaseKey: "key-1", ProcessID: "proc-1", AppID: "app-1",
			}}}, nil
		},
	}
}

func TestPauseTaskRejectsSnapshotErrorWithExplicitControlVersion(t *testing.T) {
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	spec, state := submittedBoundTask(t, "run-snapshot-error", "sofa.worker.v1", now)
	tasks := &fakeTaskClient{}
	tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return nil, context.DeadlineExceeded
	}
	tasks.pauseFn = func(_ context.Context, req *task.PauseTaskReq) (*task.PauseTaskResp, error) {
		_, pauseResp := taskdomain.Pause(state, req, now)
		return pauseResp, nil
	}
	workers := &fakeWorkerInvoker{}
	srv := newTestServer(t, server.Config{
		Tasks: tasks, Registry: activeLeaseRegistry(), Workers: workers, Clock: fixedClock(now),
	})
	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost,
		"/api/v1/tasks/"+spec.TaskID+"/pause", testAPIToken,
		task.PauseTaskReq{Generation: 1, ControlVersion: 2}, nil)
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	assert.Equal(t, "TASK_SERVICE_ERROR", decodeResponse[map[string]string](t, rec)["code"])
	assert.Empty(t, workers.pauses, "a snapshot failure must not contact the worker")
	assert.Empty(t, tasks.pauses, "a snapshot failure must not delegate to the task actor")
	assert.Equal(t, model.TaskStatusLaunching, state.Task.Status)
	assert.Equal(t, "lease-1", state.Task.LeaseID)
	assert.Equal(t, "key-1", state.Task.LeaseKey)
	assert.Empty(t, state.PendingReleases)
}

func TestPauseTaskAllowsSameVersionAlreadyAppliedReplay(t *testing.T) {
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	spec, state := submittedBoundTask(t, "run-pause-replay", "sofa.worker.v1", now)
	tasks := &fakeTaskClient{}
	tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return snapshotFromState(state), nil
	}
	tasks.pauseFn = func(_ context.Context, req *task.PauseTaskReq) (*task.PauseTaskResp, error) {
		_, pauseResp := taskdomain.Pause(state, req, now)
		return pauseResp, nil
	}
	workers := &fakeWorkerInvoker{}
	workers.pauseFn = func(_ context.Context, _ string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
		verdict, checkpointResp := taskdomain.Checkpoint(state, &task.CheckpointReq{
			TaskID: spec.TaskID, Generation: 1, Attempt: state.Task.Attempt, LeaseID: "lease-1",
			CheckpointSeq: 1, OutcomeDigest: "sha-ckpt", BlobKey: "g1-a1/ckpt.json",
		}, now)
		require.Equal(t, taskdomain.CheckpointAccepted, verdict, "%+v", checkpointResp)
		return &worker.ControlTaskResp{Accepted: true, ProcessID: req.ProcessID}, nil
	}
	srv := newTestServer(t, server.Config{
		Tasks: tasks, Registry: activeLeaseRegistry(), Workers: workers, Clock: fixedClock(now),
	})
	h := srv.PublicHandler()
	payload := task.PauseTaskReq{Generation: 1, ControlVersion: 1}
	path := "/api/v1/tasks/" + spec.TaskID + "/pause"

	first := doJSONRequest(t, h, http.MethodPost, path, testAPIToken, payload, nil)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	assert.Len(t, workers.pauses, 1)
	assert.Len(t, tasks.pauses, 1)
	assert.Equal(t, model.TaskStatusPausing, state.Task.Status)

	replayPausing := doJSONRequest(t, h, http.MethodPost, path, testAPIToken, payload, nil)
	require.Equal(t, http.StatusOK, replayPausing.Code, replayPausing.Body.String())
	assert.Len(t, workers.pauses, 1, "an identical pause replay must not signal the worker again")
	assert.Len(t, tasks.pauses, 2)
	assert.Equal(t, model.TaskStatusPausing, state.Task.Status)

	releaseVerdict, releaseResp := taskdomain.ConfirmRelease(state, &task.ConfirmReleaseReq{
		TaskID: spec.TaskID, Generation: 1, LeaseID: "lease-1", Closed: true,
	}, now)
	require.Equal(t, taskdomain.ReleasePaused, releaseVerdict, "%+v", releaseResp)

	replayPaused := doJSONRequest(t, h, http.MethodPost, path, testAPIToken, payload, nil)
	require.Equal(t, http.StatusOK, replayPaused.Code, replayPaused.Body.String())
	assert.Len(t, workers.pauses, 1)
	assert.Len(t, tasks.pauses, 3)
	assert.Equal(t, model.TaskStatusPaused, state.Task.Status)
}

func TestPauseTaskRejectsStaleActiveControl(t *testing.T) {
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	spec, state := submittedBoundTask(t, "run-pause-stale", "sofa.worker.v1", now)
	state.Task.AppliedControlVersion = 2
	tasks := &fakeTaskClient{}
	tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return snapshotFromState(state), nil
	}
	workers := &fakeWorkerInvoker{}
	srv := newTestServer(t, server.Config{
		Tasks: tasks, Registry: activeLeaseRegistry(), Workers: workers, Clock: fixedClock(now),
	})
	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost,
		"/api/v1/tasks/"+spec.TaskID+"/pause", testAPIToken,
		task.PauseTaskReq{Generation: 1, ControlVersion: 2}, nil)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Equal(t, "CONTROL_VERSION_STALE", decodeResponse[map[string]string](t, rec)["code"])
	assert.Empty(t, workers.pauses)
	assert.Empty(t, tasks.pauses)
	assert.Equal(t, model.TaskStatusLaunching, state.Task.Status)
	assert.Equal(t, "lease-1", state.Task.LeaseID)
}

func TestPauseTaskExplicitVersionPreservesConfirmedAbsentTask(t *testing.T) {
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	spec, _ := submittedBoundTask(t, "run-pause-absent", "sofa.worker.v1", now)
	state := taskdomain.NewState()
	tasks := &fakeTaskClient{}
	tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{Found: false}, nil
	}
	tasks.pauseFn = func(_ context.Context, req *task.PauseTaskReq) (*task.PauseTaskResp, error) {
		_, pauseResp := taskdomain.Pause(&state, req, now)
		return pauseResp, nil
	}
	workers := &fakeWorkerInvoker{}
	srv := newTestServer(t, server.Config{
		Tasks: tasks, Registry: activeLeaseRegistry(), Workers: workers, Clock: fixedClock(now),
	})
	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost,
		"/api/v1/tasks/"+spec.TaskID+"/pause", testAPIToken,
		task.PauseTaskReq{Generation: 1, ControlVersion: 7}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, workers.pauses, "a confirmed-absent task must not contact a worker")
	require.Len(t, tasks.pauses, 1)
	assert.Equal(t, uint64(7), tasks.pauses[0].ControlVersion)
	require.NotNil(t, state.Tombstone)
	assert.Equal(t, spec.TaskID, state.Tombstone.TaskID)
}

type pauseTestExec func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error)

func (f pauseTestExec) Execute(ctx context.Context, assign executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
	return f(ctx, assign, rt)
}

type pauseWorkerTasks struct {
	checkpointCalls atomic.Int32
	completeCalls   atomic.Int32
}

func (*pauseWorkerTasks) BindLease(context.Context, *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	return &task.BindLeaseResp{Accepted: true}, nil
}

func (*pauseWorkerTasks) StartExecution(context.Context, *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	return &task.StartExecutionResp{Accepted: true, Status: model.TaskStatusRunning}, nil
}

func (p *pauseWorkerTasks) Checkpoint(context.Context, *task.CheckpointReq) (*task.CheckpointResp, error) {
	p.checkpointCalls.Add(1)
	return nil, context.DeadlineExceeded
}

func (p *pauseWorkerTasks) CompleteTask(context.Context, *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	p.completeCalls.Add(1)
	return &task.CompleteTaskResp{Accepted: true, Terminal: true}, nil
}

func (*pauseWorkerTasks) WaitForHuman(context.Context, *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
	return &task.WaitForHumanResp{Accepted: true, Status: model.TaskStatusWaitingHuman}, nil
}

func (*pauseWorkerTasks) SubmitDecision(context.Context, *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	return &task.SubmitDecisionResp{Accepted: true}, nil
}

func (*pauseWorkerTasks) GetTask(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
	return &task.GetTaskResp{Found: true}, nil
}

type pauseWorkerRegistry struct{}

func (pauseWorkerRegistry) RegisterProcess(context.Context, *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	return &registry.RegisterProcessResp{Registered: true, Status: registry.StatusHealthy}, nil
}

func (pauseWorkerRegistry) Heartbeat(context.Context, *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	return &registry.HeartbeatResp{Status: registry.StatusHealthy}, nil
}

func (pauseWorkerRegistry) ReportSuspect(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{Status: registry.StatusSuspect}, nil
}

type pauseHandlerWorkerInvoker struct {
	handler http.Handler
}

func (i pauseHandlerWorkerInvoker) invoke(ctx context.Context, path string, req, resp any) error {
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	innerCtx := context.WithValue(ctx, chi.RouteCtxKey, nil)
	httpReq := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw)).WithContext(innerCtx)
	rec := httptest.NewRecorder()
	i.handler.ServeHTTP(rec, httpReq)
	if rec.Code < http.StatusOK || rec.Code >= http.StatusMultipleChoices {
		return fmt.Errorf("worker %s returned %d: %s", path, rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	if resp == nil || rec.Body.Len() == 0 {
		return nil
	}
	return json.Unmarshal(rec.Body.Bytes(), resp)
}

func (i pauseHandlerWorkerInvoker) StartTask(ctx context.Context, _ string, req *worker.StartTaskReq) (*worker.StartTaskResp, error) {
	var resp worker.StartTaskResp
	if err := i.invoke(ctx, "/start_task", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (i pauseHandlerWorkerInvoker) PauseTask(ctx context.Context, _ string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	var resp worker.ControlTaskResp
	if err := i.invoke(ctx, "/pause_task", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (i pauseHandlerWorkerInvoker) AbortTask(ctx context.Context, _ string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	var resp worker.ControlTaskResp
	if err := i.invoke(ctx, "/abort_task", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (i pauseHandlerWorkerInvoker) EnqueueDecision(ctx context.Context, _ string, req *worker.EnqueueDecisionReq) (*worker.EnqueueDecisionResp, error) {
	var resp worker.EnqueueDecisionResp
	if err := i.invoke(ctx, "/enqueue_decision", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func TestPauseTaskFailedWorkerCheckpointKeepsLeaseAcrossRetry(t *testing.T) {
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	spec, state := submittedBoundTask(t, "run-worker-pause", "test.exec", now)
	workerTasks := &pauseWorkerTasks{}
	ready := make(chan struct{})
	exec := pauseTestExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		close(ready)
		select {
		case <-rt.PauseRequested():
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		_, saveErr := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "pause"})
		return executor.Outcome{Status: model.TaskStatusFailed}, saveErr
	})
	w := startPauseHandoffWorker(t, spec, workerTasks, exec)
	<-ready

	serverTasks := &fakeTaskClient{}
	serverTasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return snapshotFromState(state), nil
	}
	serverTasks.pauseFn = func(_ context.Context, req *task.PauseTaskReq) (*task.PauseTaskResp, error) {
		_, pauseResp := taskdomain.Pause(state, req, now)
		return pauseResp, nil
	}
	srv := newTestServer(t, server.Config{
		Tasks: serverTasks, Registry: activeLeaseRegistry(),
		Workers: pauseHandlerWorkerInvoker{handler: w.Handler()}, Clock: fixedClock(now),
	})
	h := srv.PublicHandler()
	path := "/api/v1/tasks/" + spec.TaskID + "/pause"

	first := doJSONRequest(t, h, http.MethodPost, path, testAPIToken, nil, nil)
	require.Equal(t, http.StatusBadGateway, first.Code, first.Body.String())
	assert.Equal(t, "WORKER_PAUSE_FAILED", decodeResponse[map[string]string](t, first)["code"])
	assert.Empty(t, serverTasks.pauses, "a failed worker handoff must not release the actor lease")
	assert.Equal(t, model.TaskStatusLaunching, state.Task.Status)
	assert.Equal(t, "lease-1", state.Task.LeaseID)
	assert.Equal(t, "key-1", state.Task.LeaseKey)
	assert.Empty(t, state.PendingReleases)
	require.Eventually(t, func() bool { return w.ActiveTasks() == 0 }, time.Second, 10*time.Millisecond)

	retry := doJSONRequest(t, h, http.MethodPost, path, testAPIToken, nil, nil)
	require.Equal(t, http.StatusBadGateway, retry.Code, retry.Body.String())
	assert.Empty(t, serverTasks.pauses, "retrying a failed handoff must still not release the lease")
	assert.Equal(t, "lease-1", state.Task.LeaseID)
	assert.Equal(t, int32(1), workerTasks.checkpointCalls.Load(), "the retained handoff result must prevent executor reruns")
	assert.Zero(t, workerTasks.completeCalls.Load())
}

func startPauseHandoffWorker(
	t *testing.T,
	spec model.TaskSpec,
	tasks worker.TaskClient,
	exec executor.TaskExecutor,
) *worker.TaskWorker {
	t.Helper()
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("test.exec", exec))
	w, err := worker.NewTaskWorker(worker.Options{
		ProcessID: "proc-1", AppID: "app-1", Executors: builtin,
		Capacity: worker.Capacity{MaxConcurrency: 1},
		Registry: pauseWorkerRegistry{}, Tasks: tasks,
	})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	raw, err := json.Marshal(worker.StartTaskReq{
		TaskID: spec.TaskID, Spec: spec, Generation: 1, Attempt: 1,
		LeaseID: "lease-1", LeaseKey: "key-1", ProcessID: "proc-1",
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/start_task", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	w.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	return w
}
