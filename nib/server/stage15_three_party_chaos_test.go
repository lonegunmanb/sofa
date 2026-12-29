package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/require"
)

const stage15APIHeader = "dapr-api-token"

func stage15DoHTTP(r *stage15Rig, method, path string, payload any) *httptest.ResponseRecorder {
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			panic(err)
		}
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testAPIToken)
	rec := httptest.NewRecorder()
	r.handler().ServeHTTP(rec, req)
	return rec
}

func stage15TaskHTTP(t *testing.T, r *stage15Rig, taskID string, gen uint64) *task.GetTaskResp {
	t.Helper()
	rec := stage15DoHTTP(r, http.MethodGet, fmt.Sprintf("/api/v1/tasks/%s?generation=%d", taskID, gen), nil)
	require.Less(t, rec.Code, 300, "GET task %s body=%s", taskID, rec.Body.String())
	var resp task.GetTaskResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return &resp
}

func stage15RouterTask(t *testing.T, r *stage15Rig, taskID string, gen uint64) *task.GetTaskResp {
	t.Helper()
	resp, err := r.router.GetTask(context.Background(), &task.GetTaskReq{TaskID: taskID, Generation: gen})
	require.NoError(t, err)
	require.True(t, resp.Found)
	return resp
}

func stage15WaitTask(t *testing.T, r *stage15Rig, taskID string, gen uint64, status model.TaskStatus) *task.GetTaskResp {
	t.Helper()
	got, ok := stage15PollTask(r, taskID, gen, status, 10*time.Second, 10*time.Millisecond)
	require.True(t, ok, "task %s did not reach %s", taskID, status)
	return got
}

func stage15PollTask(r *stage15Rig, taskID string, gen uint64, status model.TaskStatus, timeout, interval time.Duration) (*task.GetTaskResp, bool) {
	deadline := time.Now().Add(timeout)
	for {
		resp, err := r.router.GetTask(context.Background(), &task.GetTaskReq{TaskID: taskID, Generation: gen})
		if err == nil && resp != nil && resp.Found && resp.Status == status {
			return resp, true
		}
		if time.Now().After(deadline) {
			return nil, false
		}
		time.Sleep(interval)
	}
}

func TestStage15WaitTaskIsObservational(t *testing.T) {
	r := newStage15Rig(t, stage15RigConfig{maxConcurrency: 1})
	ctx := context.Background()
	suspect, err := r.regAdapter.ReportSuspect(ctx, &registry.ReportSuspectReq{
		ProcessID: r.w.ProcessID(), Reason: "fixture suspect",
	})
	require.NoError(t, err)
	require.Equal(t, registry.StatusSuspect, suspect.Status)
	owner := stage15Owner("run-wait-suspect", "node-a")
	taskID := model.TaskID(owner, 1)
	r.submitTaskHTTP(owner, taskID, 1)
	before := stage15ProcessRecord(t, r, r.w.ProcessID())
	require.Equal(t, registry.StatusSuspect, before.Status)

	got, ok := stage15PollTask(r, taskID, 1, model.TaskStatusRunning, 80*time.Millisecond, 10*time.Millisecond)
	require.False(t, ok)
	require.Nil(t, got)
	after := stage15ProcessRecord(t, r, r.w.ProcessID())
	require.Equal(t, registry.StatusSuspect, after.Status)
	require.Equal(t, before.LastHeartbeatAt, after.LastHeartbeatAt)
}

func stage15ProcessRecord(t *testing.T, r *stage15Rig, processID string) registry.ProcessRecord {
	t.Helper()
	resp, err := r.listProcessesErr()
	require.NoError(t, err)
	for _, proc := range resp.Processes {
		if proc.ProcessID == processID {
			return proc
		}
	}
	t.Fatalf("process %s not found", processID)
	return registry.ProcessRecord{}
}

func stage15WaitStarted(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for executor start")
	}
}

func stage15WaitStartedTask(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case id := <-ch:
		return id
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for executor task start")
		return ""
	}
}

func stage15WaitNoLeases(t *testing.T, r *stage15Rig) {
	t.Helper()
	stage15PollUntil(t, 10*time.Second, "registry leases did not drain", func() (bool, error) {
		resp, err := r.listProcessesErr()
		if err != nil {
			return false, err
		}
		return len(resp.Leases) == 0, nil
	})
}

func testStage15E2EHappyPath(t *testing.T) {
	r := newStage15Rig(t, stage15RigConfig{exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		_, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "sha-1", Data: []byte(`{"step":1}`)})
		if err != nil {
			return executor.Outcome{}, err
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-1"}, nil
	}})
	ctx := context.Background()
	owner := stage15Owner("run-happy", "node-a")
	taskID := model.TaskID(owner, 1)
	r.submitTaskHTTP(owner, taskID, 1)
	r.step(ctx)
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusSucceeded)
	got := stage15TaskHTTP(t, r, taskID, 1)
	require.Equal(t, model.TaskStatusSucceeded, got.Status)
	require.GreaterOrEqual(t, got.CheckpointSeq, uint64(1))
	r.requireQuiescentRegistry()
}

func TestStage15E2E_HappyPathSubmitDispatchExecuteCompleteAndRelease(t *testing.T) {
	testStage15E2EHappyPath(t)
}

func stage15AssertRunningAttempt2Lease(t *testing.T, r *stage15Rig, taskID, liveLease string) *task.GetTaskResp {
	t.Helper()
	live := stage15RouterTask(t, r, taskID, 1)
	require.Equal(t, model.TaskStatusRunning, live.Status)
	require.Equal(t, uint64(2), live.Attempt)
	require.Equal(t, liveLease, live.LeaseID)
	found := false
	for _, lease := range r.listProcesses().Leases {
		if lease.LeaseID == liveLease && lease.OwnerActorID == taskID {
			found = true
		}
	}
	require.True(t, found, "attempt 2 live lease missing from registry: %+v", r.listProcesses().Leases)
	return live
}

func stage15AssertStaleAttempt1Rejected(
	t *testing.T, ctx context.Context, r *stage15Rig, taskID, oldLease string, live *task.GetTaskResp,
) {
	t.Helper()
	cpResp, err := r.router.Checkpoint(ctx, &task.CheckpointReq{TaskID: taskID, Generation: 1, Attempt: 1, LeaseID: oldLease, CheckpointSeq: 99, OutcomeDigest: "stale", SavedAt: r.now()})
	require.NoError(t, err)
	require.False(t, cpResp.Accepted)
	doneResp, err := r.router.CompleteTask(ctx, &task.CompleteTaskReq{TaskID: taskID, Generation: 1, Attempt: 1, LeaseID: oldLease, Status: model.TaskStatusSucceeded, OutcomeDigest: "stale", FinishedAt: r.now()})
	require.NoError(t, err)
	require.False(t, doneResp.Accepted)
	after := stage15RouterTask(t, r, taskID, 1)
	require.Equal(t, live.Status, after.Status)
	require.Equal(t, live.Attempt, after.Attempt)
	require.Equal(t, live.LeaseID, after.LeaseID)
	require.Equal(t, live.LeaseKey, after.LeaseKey)
	require.Equal(t, live.CheckpointSeq, after.CheckpointSeq)
}

func stage15WaitWorkerIdle(t *testing.T, r *stage15Rig) {
	t.Helper()
	require.Eventually(t, func() bool { return r.w.ActiveTasks() == 0 }, 10*time.Second, 10*time.Millisecond,
		"worker did not release its local active slot")
}

func testStage15E2EWaitHuman(t *testing.T) {
	var mu sync.Mutex
	var lease1, lease2 string
	started2 := make(chan struct{})
	release2 := make(chan struct{})
	var releaseOnce sync.Once
	releaseAttempt2 := func() { releaseOnce.Do(func() { close(release2) }) }
	t.Cleanup(releaseAttempt2)
	r := newStage15Rig(t, stage15RigConfig{exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		if assigned.Attempt == 1 {
			mu.Lock()
			lease1 = assigned.LeaseID
			mu.Unlock()
			return executor.Outcome{Status: model.TaskStatusWaitingHuman}, nil
		}
		mu.Lock()
		lease2 = assigned.LeaseID
		mu.Unlock()
		close(started2)
		select {
		case <-release2:
			return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-a2"}, nil
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: "fenced"}, nil
		}
	}})
	ctx := context.Background()
	owner := stage15Owner("run-human", "node-a")
	taskID := model.TaskID(owner, 1)
	r.submitTaskHTTP(owner, taskID, 1)
	r.step(ctx)
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusWaitingHuman)
	stage15WaitNoLeases(t, r)
	payload := map[string]any{
		"owner_ref": map[string]any{"namespace": owner.Namespace, "kind": owner.Kind, "id": owner.ID, "sub_id": owner.SubID},
		"task_id":   taskID, "generation": 1, "answer": map[string]any{"approved": true},
	}
	rec := stage15DoHTTP(r, http.MethodPost, "/api/v1/decisions/dec-1/answer", payload)
	require.Less(t, rec.Code, 300, "answer decision body=%s", rec.Body.String())
	answered := stage15TaskHTTP(t, r, taskID, 1)
	require.Equal(t, model.TaskStatusDecisionAnswered, answered.Status)
	require.Equal(t, "dec-1", answered.PendingDecisionID)
	rec = stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskID+"/resume", task.ResumeTaskReq{TaskID: taskID, Generation: 1, DecisionID: "dec-1"})
	require.Less(t, rec.Code, 300, "resume body=%s", rec.Body.String())
	resumed := stage15TaskHTTP(t, r, taskID, 1)
	require.Equal(t, model.TaskStatusQueued, resumed.Status)
	require.Equal(t, uint64(2), resumed.Attempt)
	stage15WaitWorkerIdle(t, r)
	r.advance(r.disp.Interval + time.Millisecond)
	r.step(ctx)
	stage15WaitStarted(t, started2)
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusRunning)
	mu.Lock()
	oldLease, liveLease := lease1, lease2
	mu.Unlock()
	require.NotEmpty(t, oldLease)
	require.NotEmpty(t, liveLease)
	require.NotEqual(t, oldLease, liveLease)
	live := stage15AssertRunningAttempt2Lease(t, r, taskID, liveLease)
	stage15AssertStaleAttempt1Rejected(t, ctx, r, taskID, oldLease, live)
	releaseAttempt2()
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusSucceeded)
	r.requireQuiescentRegistry()
}

func TestStage15E2E_WaitForHumanSubmitDecisionResumeAndSecondAttempt(t *testing.T) {
	testStage15E2EWaitHuman(t)
}

// Note: Pure in-memory actor state-interleaving chaos tests (ghost-slot stale-gen replay,
// superseded drain retargeting, self-fence rotate storm, cancel-vs-dispatch race, and
// pause-vs-cancel/delayed-complete race) were pruned because those state-space interleavings
// are exhaustively model-checked by TLA+ (Task, ProcessRegistry, ClaimLifecycleGC, TaskWorker,
// TaskWorkerCluster, TaskRegistryCluster) and runtime domain parity checks.
// This file retains E2E happy-path wiring, HTTP wire/retry contracts, auth/header-spoofing,
// cross-tenant isolation, and proofs.lock.json budget checks.

func testStage15E2EReplayStartTask(t *testing.T) {
	var calls atomic.Int32
	var mu sync.Mutex
	var captured executor.AssignedTask
	r := newStage15Rig(t, stage15RigConfig{exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		calls.Add(1)
		mu.Lock()
		captured = assigned
		mu.Unlock()
		return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-fast"}, nil
	}})
	ctx := context.Background()
	owner := stage15Owner("run-fast", "node-a")
	taskID := model.TaskID(owner, 1)
	r.submitTaskHTTP(owner, taskID, 1)
	r.step(ctx)
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusSucceeded)
	require.Eventually(t, func() bool {
		if r.w.ActiveTasks() != 0 {
			return false
		}
		rec := stage15DoHTTP(r, http.MethodGet, fmt.Sprintf("/api/v1/tasks/%s?generation=1", taskID), nil)
		if rec.Code >= 300 {
			return false
		}
		var resp task.GetTaskResp
		return json.Unmarshal(rec.Body.Bytes(), &resp) == nil && resp.Status == model.TaskStatusSucceeded
	}, 10*time.Second, 10*time.Millisecond)
	require.Equal(t, 0, r.w.ActiveTasks())
	require.Equal(t, model.TaskStatusSucceeded, stage15TaskHTTP(t, r, taskID, 1).Status)
	require.LessOrEqual(t, calls.Load(), int32(1))
	mu.Lock()
	a := captured
	mu.Unlock()
	req := worker.StartTaskReq{
		TaskID: a.TaskID, Spec: a.Spec, Generation: a.Generation, Attempt: a.Attempt,
		LeaseID: a.LeaseID, LeaseKey: a.LeaseKey, ProcessID: a.ProcessID,
	}
	var wg sync.WaitGroup
	errs := make(chan string, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := r.workerRequest("/start_task", req, stage15WorkerToken)
			var resp worker.StartTaskResp
			_ = json.Unmarshal(rec.Body.Bytes(), &resp)
			if rec.Code != http.StatusOK || !resp.Accepted || !resp.Duplicate {
				errs <- fmt.Sprintf("code=%d body=%s", rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Errorf("replayed start_task not idempotent: %s", e)
	}
	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, model.TaskStatusSucceeded, stage15WaitTask(t, r, taskID, 1, model.TaskStatusSucceeded).Status)
	r.requireQuiescentRegistry()
}

func TestStage15E2E_FastCompleteAndStartTaskRetryAtMostOnce(t *testing.T) {
	testStage15E2EReplayStartTask(t)
}

func stage15AssertCancelAbortObserved(
	t *testing.T,
	taskID, wantLease string,
	wantAttempt uint64,
	obs []stage15AbortObservation,
) {
	t.Helper()
	require.Len(t, obs, 1, "cancel must send /abort_task to the fenced worker target")
	require.NoError(t, obs[0].Err)
	require.NotNil(t, obs[0].Resp)
	require.True(t, obs[0].Resp.Accepted)
	require.True(t, obs[0].Resp.Found)
	require.Equal(t, taskID, obs[0].Req.TaskID)
	require.Equal(t, uint64(1), obs[0].Req.Generation)
	require.Equal(t, wantAttempt, obs[0].Req.Attempt)
	require.Equal(t, stage15ProcessID, obs[0].Req.ProcessID)
	require.NotEmpty(t, obs[0].Req.LeaseID)
	if wantLease != "" {
		require.Equal(t, wantLease, obs[0].Req.LeaseID)
	}
}

func stage15StartLongRunningTask(t *testing.T, runID string) (*stage15Rig, string, func() context.Context) {
	t.Helper()
	started := make(chan struct{})
	var startedOnce sync.Once
	var ctxMu sync.Mutex
	var execCtx context.Context
	r := newStage15Rig(t, stage15RigConfig{maxConcurrency: 1, exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		ctxMu.Lock()
		execCtx = ctx
		ctxMu.Unlock()
		startedOnce.Do(func() { close(started) })
		<-ctx.Done()
		return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: "aborted"}, nil
	}})
	ctx := context.Background()
	owner := stage15Owner(runID, "node-a")
	taskID := model.TaskID(owner, 1)
	r.submitTaskHTTP(owner, taskID, 1)
	r.step(ctx)
	stage15WaitStarted(t, started)
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusRunning)
	return r, taskID, func() context.Context {
		ctxMu.Lock()
		defer ctxMu.Unlock()
		return execCtx
	}
}

func stage15WaitExecutorCanceled(t *testing.T, execCtx func() context.Context) {
	t.Helper()
	require.Eventually(t, func() bool {
		got := execCtx()
		return got != nil && got.Err() != nil
	}, 5*time.Second, 5*time.Millisecond, "executor was not canceled by replayed abort")
}

func TestStage15E2E_CancelReplyLossRetryReplaysPersistedAbort(t *testing.T) {
	r, taskID, execCtx := stage15StartLongRunningTask(t, "run-cancel-reply-loss")
	live := stage15RouterTask(t, r, taskID, 1)
	require.NotEmpty(t, live.LeaseID)
	var drops atomic.Int32
	var firstResp *task.CancelTaskResp
	var firstErr error
	r.router.setAfterCancel(func(req *task.CancelTaskReq, resp *task.CancelTaskResp, err error) (*task.CancelTaskResp, error) {
		if drops.Add(1) == 1 {
			firstResp, firstErr = resp, err
			return nil, errors.New("simulated dapr reply loss after actor commit")
		}
		return resp, err
	})
	first := stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskID+"/cancel", task.CancelTaskReq{TaskID: taskID, Generation: 1, Reason: "reply-loss"})
	require.Equal(t, http.StatusBadGateway, first.Code, "first cancel body=%s", first.Body.String())
	require.NoError(t, firstErr)
	require.NotNil(t, firstResp)
	require.True(t, firstResp.Accepted, "actor must have committed the cancel before the reply was lost")
	require.Equal(t, model.TaskStatusCanceled, stage15TaskHTTP(t, r, taskID, 1).Status)
	require.Empty(t, r.invoker.abortObservations(), "first cancel returned before forwarding abort")
	second := stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskID+"/cancel", task.CancelTaskReq{TaskID: taskID, Generation: 1, Reason: "reply-loss-retry"})
	require.Less(t, second.Code, 300, "retry cancel body=%s", second.Body.String())
	stage15AssertCancelAbortObserved(t, taskID, live.LeaseID, live.Attempt, r.invoker.abortObservations())
	stage15WaitExecutorCanceled(t, execCtx)
	stage15WaitWorkerIdle(t, r)
	require.Equal(t, model.TaskStatusCanceled, stage15TaskHTTP(t, r, taskID, 1).Status)
	r.requireQuiescentRegistry()
}

func TestStage15E2E_CancelDoesNotConsultDelayedRegistryBeforeCommit(t *testing.T) {
	started := make(chan struct{})
	var startedOnce sync.Once
	var execCtxMu sync.Mutex
	var execCtx context.Context
	delayed := &stage15DelayedListRegistry{delay: time.Second}
	r := newStage15Rig(t, stage15RigConfig{
		maxConcurrency: 1,
		serverRegistry: func(base server.RegistryClient) server.RegistryClient {
			delayed.RegistryClient = base
			return delayed
		},
		exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
			execCtxMu.Lock()
			execCtx = ctx
			execCtxMu.Unlock()
			startedOnce.Do(func() { close(started) })
			<-ctx.Done()
			return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: "aborted"}, nil
		},
	})
	owner := stage15Owner("run-cancel-delayed-registry", "node-a")
	taskID := model.TaskID(owner, 1)
	r.submitTaskHTTP(owner, taskID, 1)
	r.step(context.Background())
	stage15WaitStarted(t, started)
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusRunning)
	live := stage15RouterTask(t, r, taskID, 1)
	require.NotEmpty(t, live.LeaseID)

	reqCtx, cancelReq := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancelReq()
	raw, err := json.Marshal(task.CancelTaskReq{TaskID: taskID, Generation: 1, Reason: "delayed-registry"})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+taskID+"/cancel", bytes.NewReader(raw)).WithContext(reqCtx)
	req.Header.Set("Authorization", "Bearer "+testAPIToken)
	rec := httptest.NewRecorder()
	r.handler().ServeHTTP(rec, req)
	require.Less(t, rec.Code, 300, "cancel body=%s", rec.Body.String())
	require.Equal(t, int32(0), delayed.calls.Load(), "production cancel must use the actor response target without a registry read")
	require.Equal(t, model.TaskStatusCanceled, stage15TaskHTTP(t, r, taskID, 1).Status)
	stage15AssertCancelAbortObserved(t, taskID, live.LeaseID, live.Attempt, r.invoker.abortObservations())
	stage15WaitExecutorCanceled(t, func() context.Context {
		execCtxMu.Lock()
		defer execCtxMu.Unlock()
		return execCtx
	})
	stage15WaitWorkerIdle(t, r)
	r.requireQuiescentRegistry()
}

type stage15LegacyCancelTasks struct {
	server.TaskClient
	afterActor func(*task.CancelTaskResp)
}

func (c *stage15LegacyCancelTasks) CancelTask(
	ctx context.Context, req *task.CancelTaskReq,
) (*task.CancelTaskResp, error) {
	resp, err := c.TaskClient.CancelTask(ctx, req)
	if err != nil {
		return nil, err
	}
	if c.afterActor != nil {
		c.afterActor(resp)
	}
	if resp == nil {
		return nil, nil
	}
	return &task.CancelTaskResp{
		Accepted: resp.Accepted,
		Status:   resp.Status,
		Reason:   resp.Reason,
	}, nil
}

func TestStage15E2E_CancelLegacyReplyAfterLeaseReleaseAbortsWorker(t *testing.T) {
	started := make(chan struct{})
	var startedOnce sync.Once
	var execCtxMu sync.Mutex
	var execCtx context.Context
	legacy := &stage15LegacyCancelTasks{}
	var rig *stage15Rig
	r := newStage15Rig(t, stage15RigConfig{
		maxConcurrency: 1,
		serverTasks: func(base server.TaskClient) server.TaskClient {
			legacy.TaskClient = base
			return legacy
		},
		exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
			execCtxMu.Lock()
			execCtx = ctx
			execCtxMu.Unlock()
			startedOnce.Do(func() { close(started) })
			<-ctx.Done()
			return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: "aborted"}, nil
		},
	})
	rig = r
	owner := stage15Owner("run-cancel-legacy-release", "node-a")
	taskID := model.TaskID(owner, 1)
	r.submitTaskHTTP(owner, taskID, 1)
	r.step(context.Background())
	stage15WaitStarted(t, started)
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusRunning)
	live := stage15RouterTask(t, r, taskID, 1)
	require.NotEmpty(t, live.LeaseID)
	require.NotEmpty(t, live.ProcessID)
	require.NotEmpty(t, live.AppID)
	var replySeen, leaseStillLive bool
	var listErr error
	legacy.afterActor = func(resp *task.CancelTaskResp) {
		replySeen = true
		procs, err := rig.regActor.ListProcesses(context.Background(), &registry.ListProcessesReq{})
		listErr = err
		if err != nil {
			return
		}
		for _, lease := range procs.Leases {
			if lease.LeaseID == live.LeaseID {
				leaseStillLive = true
			}
		}
	}
	rec := stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskID+"/cancel", task.CancelTaskReq{TaskID: taskID, Generation: 1, Reason: "legacy-release"})
	require.Less(t, rec.Code, 300, "cancel body=%s", rec.Body.String())
	require.True(t, replySeen, "legacy adapter must return a reply")
	require.NoError(t, listErr)
	require.False(t, leaseStillLive, "real actor must release the registry lease before the legacy adapter returns")
	stage15AssertCancelAbortObserved(t, taskID, live.LeaseID, live.Attempt, r.invoker.abortObservations())
	stage15WaitExecutorCanceled(t, func() context.Context {
		execCtxMu.Lock()
		defer execCtxMu.Unlock()
		return execCtx
	})
	stage15WaitWorkerIdle(t, r)
	require.Equal(t, model.TaskStatusCanceled, stage15TaskHTTP(t, r, taskID, 1).Status)
	r.requireQuiescentRegistry()
}

func TestStage15E2E_WorkerAppAPITokenEnforcementAndHeaderSpoofingBlocked(t *testing.T) {
	var calls atomic.Int32
	r := newStage15Rig(t, stage15RigConfig{exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		calls.Add(1)
		return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha"}, nil
	}})
	paths := []string{"/ping", "/start_task", "/pause_task", "/abort_task", "/enqueue_decision"}
	tokens := []struct {
		name string
		set  bool
		val  string
	}{{"missing", false, ""}, {"empty", true, ""}, {"wrong", true, "spoof-token"}}
	for _, path := range paths {
		for _, tok := range tokens {
			body := map[string]any{"task_id": "t-token", "process_id": stage15ProcessID, "generation": 1, "attempt": 1, "lease_id": "l", "lease_key": "k"}
			raw, _ := json.Marshal(body)
			req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
			if tok.set {
				req.Header.Set(stage15APIHeader, tok.val)
			}
			rec := httptest.NewRecorder()
			mux := r.w.MuxWithAppToken(stage15WorkerToken)
			mux.ServeHTTP(rec, req)
			require.Equal(t, http.StatusUnauthorized, rec.Code, "path=%s token=%s body=%s", path, tok.name, rec.Body.String())
		}
	}
	require.Equal(t, int32(0), calls.Load())
	require.Equal(t, 0, r.w.ActiveTasks())
	require.Equal(t, 0, len(r.router.actors))
	r.requireQuiescentRegistry()
	rec := r.workerRequest("/ping", map[string]any{"process_id": stage15ProcessID}, stage15WorkerToken)
	require.Equal(t, http.StatusOK, rec.Code)
}

func testStage15E2ECrossTenant(t *testing.T) {
	started := make(chan string, 2)
	release := make(chan struct{})
	var closeOnce sync.Once
	t.Cleanup(func() { closeOnce.Do(func() { close(release) }) })
	owner1 := stage15Owner("run:a", "b")
	owner2 := stage15Owner("run", "a:b")
	task1 := model.TaskID(owner1, 6)
	task2 := model.TaskID(owner2, 3)
	r := newStage15Rig(t, stage15RigConfig{maxConcurrency: 2, exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		started <- assigned.TaskID
		<-release
		return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-" + assigned.TaskID}, nil
	}})
	ctx := context.Background()
	r.submitTaskHTTP(owner1, task1, 6)
	r.step(ctx)
	require.Equal(t, task1, stage15WaitStartedTask(t, started))
	stage15WaitTask(t, r, task1, 6, model.TaskStatusRunning)
	first := stage15RouterTask(t, r, task1, 6)
	require.NotEmpty(t, first.LeaseKey)
	stage15PollUntil(t, 5*time.Second, "tenant lease not visible", func() (bool, error) {
		resp, err := r.listProcessesErr()
		if err != nil {
			return false, err
		}
		leases := resp.Leases
		return len(leases) == 1 &&
			leases[0].LeaseKey == first.LeaseKey &&
			leases[0].RunID == owner1.ID &&
			leases[0].NodeAddr == owner1.SubID, nil
	})
	r.submitTaskHTTP(owner2, task2, 3)
	r.step(ctx)
	require.Equal(t, task2, stage15WaitStartedTask(t, started))
	stage15WaitTask(t, r, task2, 3, model.TaskStatusRunning)
	list := r.listProcesses()
	require.Len(t, list.Leases, 2)
	t1 := stage15RouterTask(t, r, task1, 6)
	deadResp, err := r.router.WorkerDead(ctx, task1, &task.WorkerDeadReq{
		LeaseID: t1.LeaseID, LeaseKey: t1.LeaseKey, ProcessID: "proc-forged", AppID: stage15AppID, Reason: "forged",
	})
	require.NoError(t, err)
	require.True(t, deadResp.Accepted)
	require.False(t, deadResp.Requeued)
	cpResp, err := r.router.Checkpoint(ctx, &task.CheckpointReq{
		TaskID: task1, Generation: 6, Attempt: t1.Attempt, LeaseID: "lease-forged",
		CheckpointSeq: 1, OutcomeDigest: "forged", SavedAt: r.now(),
	})
	require.NoError(t, err)
	require.False(t, cpResp.Accepted)
	doneResp, err := r.router.CompleteTask(ctx, &task.CompleteTaskReq{
		TaskID: task1, Generation: 6, Attempt: t1.Attempt, LeaseID: "lease-forged",
		Status: model.TaskStatusSucceeded, OutcomeDigest: "forged", FinishedAt: r.now(),
	})
	require.NoError(t, err)
	require.False(t, doneResp.Accepted)
	closeOnce.Do(func() { close(release) })
	stage15WaitTask(t, r, task1, 6, model.TaskStatusSucceeded)
	stage15WaitTask(t, r, task2, 3, model.TaskStatusSucceeded)
	r.requireQuiescentRegistry()
}

func TestStage15E2E_CrossTenantOwnerCollisionAndForgedLeaseCannotHijack(t *testing.T) {
	testStage15E2ECrossTenant(t)
}

func TestStage15E2E_FourFormalFortressesPresentAndWithinStateBudgets(t *testing.T) {
	lockPath := filepath.Join("..", "..", "verification", "tla", "generated", "proofs.lock.json")
	_, statErr := os.Stat(lockPath)
	lockExists := statErr == nil
	if statErr != nil && !os.IsNotExist(statErr) {
		require.NoError(t, statErr)
	}
	if !lockExists && shouldSkipMissingProofLock(stage15ModulePath(t), false) {
		t.Skip("monorepo-only: proofs.lock.json absent in standalone nib module")
	}
	raw, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	var lock struct {
		Models map[string]struct {
			DistinctStates int64    `json:"distinct_states"`
			SourceSpecs    []string `json:"source_specs"`
			TLAFile        string   `json:"tla_file"`
			CfgFile        string   `json:"cfg_file"`
		} `json:"models"`
	}
	require.NoError(t, json.Unmarshal(raw, &lock))
	budgets := map[string]int64{
		"ProcessRegistry": 500000, "TaskRegistryCluster": 800000,
		"TaskWorker": 100000, "TaskWorkerCluster": 400000,
	}
	for name, max := range budgets {
		m, ok := lock.Models[name]
		require.True(t, ok, "missing formal model %s", name)
		require.Greater(t, m.DistinctStates, int64(0), name)
		require.LessOrEqual(t, m.DistinctStates, max, name)
	}
	for name, m := range lock.Models {
		require.NotEmpty(t, m.TLAFile, name)
		require.NotEmpty(t, m.CfgFile, name)
		require.NotEmpty(t, m.SourceSpecs, name)
		paths := append([]string{m.TLAFile, m.CfgFile}, m.SourceSpecs...)
		for _, p := range paths {
			require.False(t, strings.Contains(p, ".."), "%s path traversal: %s", name, p)
			require.False(t, strings.Contains(p, "\\"), "%s backslash path: %s", name, p)
			require.False(t, strings.HasPrefix(p, "/"), "%s absolute path: %s", name, p)
		}
	}
}

func stage15ModulePath(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		raw, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				fields := strings.Fields(line)
				if len(fields) == 2 && fields[0] == "module" {
					return fields[1]
				}
			}
			t.Fatalf("go.mod at %s has no module directive", dir)
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, parent, dir, "go.mod not found above %s", dir)
		dir = parent
	}
}

func shouldSkipMissingProofLock(modulePath string, lockExists bool) bool {
	return modulePath == "github.com/lonegunmanb/nib" && !lockExists
}

func TestStage15ProofLockPortabilityPredicate(t *testing.T) {
	for _, tc := range []struct {
		name, modulePath string
		lockExists       bool
		wantSkip         bool
	}{
		{"standalone nib missing lock", "github.com/lonegunmanb/nib", false, true},
		{"standalone nib present lock", "github.com/lonegunmanb/nib", true, false},
		{"monorepo missing lock", "github.com/lonegunmanb/sofa", false, false},
		{"monorepo present lock", "github.com/lonegunmanb/sofa", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.wantSkip, shouldSkipMissingProofLock(tc.modulePath, tc.lockExists))
		})
	}
}
