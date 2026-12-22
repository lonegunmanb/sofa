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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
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
	var got *task.GetTaskResp
	require.Eventually(t, func() bool {
		resp, err := r.router.GetTask(context.Background(), &task.GetTaskReq{TaskID: taskID, Generation: gen})
		if err != nil || resp == nil || !resp.Found || resp.Status != status {
			return false
		}
		got = resp
		return true
	}, 10*time.Second, 10*time.Millisecond, "task %s did not reach %s", taskID, status)
	return got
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

func stage15WaitHealthy(t *testing.T, r *stage15Rig, processID string) {
	t.Helper()
	stage15PollUntil(t, 10*time.Second, "process "+processID+" not HEALTHY", func() (bool, error) {
		resp, err := r.listProcessesErr()
		if err != nil {
			return false, err
		}
		for _, p := range resp.Processes {
			if p.ProcessID == processID && fmt.Sprint(p.Status) == "HEALTHY" {
				return true, nil
			}
		}
		return false, nil
	})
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

func testStage15E2EGhostSlot(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	var releaseOnce sync.Once
	releaseAttempt1 := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseAttempt1)
	r := newStage15Rig(t, stage15RigConfig{maxConcurrency: 1, exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		if calls.Add(1) == 1 {
			once.Do(func() { close(started) })
			select {
			case <-release:
			case <-ctx.Done():
				return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: "fenced"}, nil
			}
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha"}, nil
	}})
	ctx := context.Background()
	owner := stage15Owner("run-137", "node.s025")
	taskG6 := model.TaskID(owner, 6)
	r.submitTaskHTTP(owner, taskG6, 6)
	r.step(ctx)
	stage15WaitStarted(t, started)
	taskG3 := model.TaskID(owner, 3)
	staleResp, err := r.regActor.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey: taskG3 + "|g3|a0|c1", OwnerActorType: task.ActorType, OwnerActorID: taskG3,
		OwnerNamespace: owner.Namespace, OwnerKind: owner.Kind,
		RunID: owner.ID, NodeAddr: owner.SubID, Executor: "chaos.exec", IssuedAt: r.now(),
	})
	require.NoError(t, err)
	require.False(t, staleResp.Granted)
	require.False(t, staleResp.Pending)
	list := r.listProcesses()
	require.Empty(t, list.PendingQueue, "stale g3 claim must not be queued: %+v", list.PendingQueue)
	require.Nil(t, list.ActiveDrain, "stale g3 claim must not own a drain")
	owner2 := stage15Owner("run-137", "node.s026")
	task138 := model.TaskID(owner2, 1)
	r.submitTaskHTTP(owner2, task138, 1)
	r.step(ctx)
	list = r.listProcesses()
	require.Len(t, list.PendingQueue, 1)
	pending := list.PendingQueue[0]
	require.Equal(t, task138, pending.OwnerActorID)
	require.Equal(t, owner2.Namespace, pending.OwnerNamespace)
	require.Equal(t, owner2.Kind, pending.OwnerKind)
	require.Equal(t, owner2.ID, pending.RunID)
	require.Equal(t, owner2.SubID, pending.NodeAddr)
	require.NotNil(t, list.ActiveDrain)
	require.Equal(t, pending.LeaseKey, list.ActiveDrain.LeaseKey)
	require.Equal(t, owner2.Namespace, list.ActiveDrain.OwnerNamespace)
	require.Equal(t, owner2.Kind, list.ActiveDrain.OwnerKind)
	require.Equal(t, owner2.ID, list.ActiveDrain.RunID)
	require.Equal(t, owner2.SubID, list.ActiveDrain.NodeAddr)
	releaseAttempt1()
	stage15WaitTask(t, r, taskG6, 6, model.TaskStatusSucceeded)
	stage15WaitNoLeases(t, r)
	stage15WaitWorkerIdle(t, r)
	r.advance(registry.DefaultClaimRetryInterval + time.Second)
	r.step(ctx)
	stage15WaitTask(t, r, task138, 1, model.TaskStatusSucceeded)
	r.requireQuiescentRegistry()
}

func TestStage15E2E_GhostSlotStaleGenReplayNeverStarvesQueuedSibling(t *testing.T) {
	testStage15E2EGhostSlot(t)
}

func stage15AssertDrainOwner(
	t *testing.T,
	list *registry.ListProcessesResp,
	owner model.OwnerRef,
	taskID string,
) registry.PendingClaim {
	t.Helper()
	var pending registry.PendingClaim
	matches := 0
	for _, claim := range list.PendingQueue {
		if claim.OwnerActorID == taskID {
			pending = claim
			matches++
		}
	}
	require.Equal(t, 1, matches, "expected one pending claim for %s: %+v", taskID, list.PendingQueue)
	require.Equal(t, taskID, pending.OwnerActorID)
	require.Equal(t, owner.Namespace, pending.OwnerNamespace)
	require.Equal(t, owner.Kind, pending.OwnerKind)
	require.Equal(t, owner.ID, pending.RunID)
	require.Equal(t, owner.SubID, pending.NodeAddr)
	require.NotNil(t, list.ActiveDrain)
	require.Equal(t, pending.LeaseKey, list.ActiveDrain.LeaseKey)
	require.Equal(t, owner.Namespace, list.ActiveDrain.OwnerNamespace)
	require.Equal(t, owner.Kind, list.ActiveDrain.OwnerKind)
	require.Equal(t, owner.ID, list.ActiveDrain.RunID)
	require.Equal(t, owner.SubID, list.ActiveDrain.NodeAddr)
	return pending
}

func testStage15E2EDrainRetarget(t *testing.T) {
	var calls atomic.Int32
	releaseWarm := make(chan struct{})
	startedWarm := make(chan struct{})
	startOrder := make(chan string, 3)
	var once sync.Once
	var releaseOnce sync.Once
	releaseAttempt1 := func() { releaseOnce.Do(func() { close(releaseWarm) }) }
	t.Cleanup(releaseAttempt1)
	r := newStage15Rig(t, stage15RigConfig{maxConcurrency: 1, exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		if calls.Add(1) == 1 {
			once.Do(func() { close(startedWarm) })
			select {
			case <-releaseWarm:
				return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha"}, nil
			case <-ctx.Done():
				return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: "fenced"}, nil
			}
		}
		startOrder <- assigned.TaskID
		return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha"}, nil
	}})
	ctx := context.Background()
	warmOwner := stage15Owner("run-warm", "node-w")
	warmID := model.TaskID(warmOwner, 1)
	r.submitTaskHTTP(warmOwner, warmID, 1)
	r.step(ctx)
	stage15WaitStarted(t, startedWarm)
	owner := stage15Owner("run-137", "node.s025")
	taskG3 := model.TaskID(owner, 3)
	r.submitTaskHTTP(owner, taskG3, 3)
	r.step(ctx)
	stage15AssertDrainOwner(t, r.listProcesses(), owner, taskG3)
	owner2 := stage15Owner("run-137", "node.s026")
	task138 := model.TaskID(owner2, 1)
	r.advance(time.Second)
	r.submitTaskHTTP(owner2, task138, 1)
	r.step(ctx)
	taskG6 := model.TaskID(owner, 6)
	r.advance(time.Second)
	r.submitTaskHTTP(owner, taskG6, 6)
	r.step(ctx)
	stage15AssertDrainOwner(t, r.listProcesses(), owner2, task138)
	for _, claim := range r.listProcesses().PendingQueue {
		require.NotEqual(t, taskG3, claim.OwnerActorID, "superseded g3 claim must be evicted from pending queue")
	}
	rec := stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskG3+"/cancel", task.CancelTaskReq{TaskID: taskG3, Generation: 3, Reason: "chaos"})
	require.Less(t, rec.Code, 300, "cancel body=%s", rec.Body.String())
	stage15WaitTask(t, r, taskG3, 3, model.TaskStatusCanceled)
	releaseAttempt1()
	stage15WaitNoLeases(t, r)
	stage15WaitWorkerIdle(t, r)
	r.advance(registry.DefaultClaimRetryInterval + time.Second)
	r.step(ctx)
	stage15WaitTask(t, r, task138, 1, model.TaskStatusSucceeded)
	stage15WaitWorkerIdle(t, r)
	r.advance(registry.DefaultClaimRetryInterval + time.Second)
	r.step(ctx)
	stage15WaitTask(t, r, taskG6, 6, model.TaskStatusSucceeded)
	require.Equal(t, task138, <-startOrder, "retargeted sibling must start before generation 6")
	require.Equal(t, taskG6, <-startOrder)
	r.requireQuiescentRegistry()
}

func TestStage15E2E_SupersededPendingDrainRetargetsToSiblingAndConverges(t *testing.T) {
	testStage15E2EDrainRetarget(t)
}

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

func stage15OldPath(i int) string {
	return []string{"/start_task", "/pause_task", "/abort_task"}[i%3]
}

func stage15OldProcessBody(path string, assignment executor.AssignedTask) map[string]any {
	body := map[string]any{
		"task_id": assignment.TaskID, "generation": assignment.Generation,
		"attempt": assignment.Attempt, "lease_id": assignment.LeaseID,
		"lease_key": assignment.LeaseKey, "process_id": assignment.ProcessID,
	}
	if path == "/start_task" {
		body["spec"] = assignment.Spec
	}
	return body
}

func stage15SetBoundedHeartbeatGate(t *testing.T, r *stage15Rig) func() {
	t.Helper()
	releaseHB := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHB) }) }
	t.Cleanup(release)
	var gateOnce sync.Once
	var gateErr error
	r.regAdapter.setHeartbeatGate(func(ctx context.Context, req *registry.HeartbeatReq) error {
		gateOnce.Do(func() {
			select {
			case <-releaseHB:
			case <-ctx.Done():
				gateErr = ctx.Err()
			case <-time.After(15 * time.Second):
				gateErr = fmt.Errorf("heartbeat gate timed out")
			}
		})
		return gateErr
	})
	return release
}

func stage15StartWorker(t *testing.T, r *stage15Rig) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	startDone := make(chan struct{})
	go func() {
		defer close(startDone)
		_ = r.w.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		r.w.Stop()
		<-startDone
	})
	select {
	case <-r.w.Ready():
	case <-time.After(10 * time.Second):
		t.Fatal("worker not ready")
	}
	return ctx
}

func stage15MarkWorkerDeadAndRequeue(t *testing.T, r *stage15Rig, ctx context.Context, taskID string) {
	t.Helper()
	r.prober.fail.Store(true)
	_, err := r.regActor.ReportSuspect(ctx, &registry.ReportSuspectReq{ProcessID: stage15ProcessID, Reason: "chaos"})
	require.NoError(t, err)
	r.regActor.ReminderCall(genregistry.LivenessReminderName, nil, "", "")
	stage15PollUntil(t, 10*time.Second, "worker process did not become DEAD", func() (bool, error) {
		resp, err := r.listProcessesErr()
		if err != nil {
			return false, err
		}
		for _, p := range resp.Processes {
			if p.ProcessID == stage15ProcessID && fmt.Sprint(p.Status) == "DEAD" {
				return true, nil
			}
		}
		return false, nil
	})
	require.Eventually(t, func() bool {
		resp, err := r.router.GetTask(ctx, &task.GetTaskReq{TaskID: taskID, Generation: 1})
		return err == nil && resp != nil && resp.Status == model.TaskStatusQueued && resp.Attempt == 2
	}, 10*time.Second, 10*time.Millisecond)
	r.prober.fail.Store(false)
}

type stage15OldReply struct {
	Path string
	Code int
	Body string
}

const stage15HeldStormSlot = 2

type stage15HoldRequestKey struct{}

func stage15HoldRequest(ctx context.Context, slot int) context.Context {
	return context.WithValue(ctx, stage15HoldRequestKey{}, slot)
}

func stage15WrapWorkerEntry(
	r *stage15Rig, heldSlot int, heldEntered chan<- struct{}, releaseHeld <-chan struct{},
) (<-chan string, http.Handler) {
	base := r.workerMux
	entered := make(chan string, 16)
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if slot, ok := req.Context().Value(stage15HoldRequestKey{}).(int); ok && slot == heldSlot {
			select {
			case heldEntered <- struct{}{}:
			case <-req.Context().Done():
				return
			}
			select {
			case <-releaseHeld:
			case <-req.Context().Done():
				return
			}
			base.ServeHTTP(w, req)
			return
		}
		select {
		case entered <- req.URL.Path:
		case <-req.Context().Done():
		}
		base.ServeHTTP(w, req)
	})
	return entered, wrapped
}

func stage15DriveOldStormRequests(
	t *testing.T,
	reqCtx context.Context,
	r *stage15Rig,
	wrapped http.Handler,
	assignment executor.AssignedTask,
	replies []stage15OldReply,
	pauseObserved, heldEntered <-chan struct{},
	entered <-chan string,
) *sync.WaitGroup {
	t.Helper()
	var wg sync.WaitGroup
	launch := func(i int) {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			callCtx := reqCtx
			if i == stage15HeldStormSlot {
				callCtx = stage15HoldRequest(reqCtx, stage15HeldStormSlot)
			}
			path := stage15OldPath(i)
			rec := r.workerRequestCtxWithHandler(wrapped, callCtx, path, stage15OldProcessBody(path, assignment), stage15WorkerToken)
			replies[i] = stage15OldReply{Path: path, Code: rec.Code, Body: rec.Body.String()}
		}(i)
	}
	launch(1)
	select {
	case <-pauseObserved:
	case <-time.After(10 * time.Second):
		t.Fatal("old-process pause did not reach the active assignment before rotation")
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("old-process pause did not enter worker handler")
	}
	for _, i := range []int{0, 2, 3, 4, 5, 6, 7} {
		launch(i)
	}
	for i := 0; i < 6; i++ {
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("old-process request did not enter worker handler")
		}
	}
	select {
	case <-heldEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("held old-process request did not enter worker handler")
	}
	return &wg
}

func stage15RunOldStormFirstWave(
	t *testing.T,
	r *stage15Rig,
	assignment executor.AssignedTask,
	releaseHeartbeat func(),
	pauseObserved <-chan struct{},
	confirmRotation func(),
) ([]stage15OldReply, int) {
	t.Helper()
	reqCtx, cancelReq := context.WithCancel(context.Background())
	t.Cleanup(cancelReq)
	releaseHeld := make(chan struct{})
	var releaseHeldOnce sync.Once
	releaseHeldBarrier := func() { releaseHeldOnce.Do(func() { close(releaseHeld) }) }
	t.Cleanup(releaseHeldBarrier)
	heldEntered := make(chan struct{}, 1)
	entered, wrapped := stage15WrapWorkerEntry(r, stage15HeldStormSlot, heldEntered, releaseHeld)
	replies := make([]stage15OldReply, 8)
	wg := stage15DriveOldStormRequests(t, reqCtx, r, wrapped, assignment, replies, pauseObserved, heldEntered, entered)
	releaseHeartbeat()
	confirmRotation()
	releaseHeldBarrier()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("first old-process storm did not settle after rotation")
	}
	return replies, stage15HeldStormSlot
}

func stage15AssertFirstWaveReplies(t *testing.T, replies []stage15OldReply, heldIndex int) {
	t.Helper()
	require.GreaterOrEqual(t, heldIndex, 0)
	require.Less(t, heldIndex, len(replies))
	held := replies[heldIndex]
	require.Equal(t, "/abort_task", held.Path, "held old-process RPC must be an abort")
	require.Equal(t, http.StatusConflict, held.Code, "held old-process RPC must be fenced after rotation: %s", held.Body)
	require.Contains(t, held.Body, "STALE_PROCESS", "held old-process RPC must be rejected as STALE_PROCESS: %s", held.Body)
	for i, reply := range replies {
		if i == heldIndex {
			continue
		}
		if reply.Code == http.StatusConflict && strings.Contains(reply.Body, "STALE_PROCESS") {
			continue
		}
		switch reply.Path {
		case "/start_task":
			require.Equal(t, http.StatusOK, reply.Code, reply.Body)
			var resp worker.StartTaskResp
			require.NoError(t, json.Unmarshal([]byte(reply.Body), &resp))
			require.True(t, resp.Accepted, reply.Body)
			require.True(t, resp.Duplicate, "old-process start must never start new work: %s", reply.Body)
		case "/abort_task":
			require.Equal(t, http.StatusOK, reply.Code, reply.Body)
			var resp worker.ControlTaskResp
			require.NoError(t, json.Unmarshal([]byte(reply.Body), &resp))
			require.True(t, resp.Accepted, reply.Body)
		case "/pause_task":
			if reply.Code == http.StatusGatewayTimeout || reply.Code == http.StatusConflict {
				var resp worker.ControlTaskResp
				require.NoError(t, json.Unmarshal([]byte(reply.Body), &resp))
				require.False(t, resp.Accepted, reply.Body)
				require.True(t, resp.Found, reply.Body)
				require.Contains(t, reply.Body, "pause checkpoint handoff", reply.Body)
				continue
			}
			require.Equal(t, http.StatusOK, reply.Code, reply.Body)
			var resp worker.ControlTaskResp
			require.NoError(t, json.Unmarshal([]byte(reply.Body), &resp))
			if !resp.Accepted {
				require.True(t, resp.Found, reply.Body)
				require.Contains(t, reply.Body, "pause checkpoint handoff", reply.Body)
				continue
			}
		default:
			t.Fatalf("unexpected old-process path %s", reply.Path)
		}
	}
}

func stage15RunOldProcessSecondWave(t *testing.T, r *stage15Rig, assignment executor.AssignedTask) {
	t.Helper()
	var wg sync.WaitGroup
	errs := make([]string, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			path := stage15OldPath(i)
			rec := r.workerRequestCtx(context.Background(), path, stage15OldProcessBody(path, assignment), stage15WorkerToken)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "STALE_PROCESS") {
				errs[i] = fmt.Sprintf("path=%s code=%d body=%s", path, rec.Code, rec.Body.String())
			}
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		if e != "" {
			require.Failf(t, "stale request after rotation", "slot=%d %s", i, e)
		}
	}
}

type stage15SelfFenceState struct {
	assignmentCh  chan executor.AssignedTask
	exec1Started  chan struct{}
	pauseObserved chan struct{}
	pauseOnce     sync.Once
	calls         atomic.Int32
	newID         atomic.Value
	rotated       chan struct{}
	rotOnce       sync.Once
}

func stage15NewSelfFenceRig(t *testing.T) (*stage15Rig, *stage15SelfFenceState) {
	s := &stage15SelfFenceState{
		assignmentCh:  make(chan executor.AssignedTask, 1),
		exec1Started:  make(chan struct{}),
		pauseObserved: make(chan struct{}),
		rotated:       make(chan struct{}),
	}
	r := newStage15Rig(t, stage15RigConfig{
		maxConcurrency: 1, heartbeatInterval: 20 * time.Millisecond, deadThreshold: 1, workerOnly: true,
		onProcessIDChanged: func(oldID, id string) {
			s.newID.Store(id)
			s.rotOnce.Do(func() { close(s.rotated) })
		},
		exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
			s.calls.Add(1)
			if assigned.Attempt == 1 {
				s.assignmentCh <- assigned
				close(s.exec1Started)
				select {
				case <-rt.PauseRequested():
					s.pauseOnce.Do(func() { close(s.pauseObserved) })
				case <-ctx.Done():
				}
				<-ctx.Done()
				return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: "fenced"}, nil
			}
			return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-attempt2"}, nil
		},
	})
	return r, s
}

func testStage15E2ESelfFence(t *testing.T) {
	r, s := stage15NewSelfFenceRig(t)
	releaseHB := stage15SetBoundedHeartbeatGate(t, r)
	ctx := stage15StartWorker(t, r)
	owner := stage15Owner("run-fence", "node-a")
	taskID := model.TaskID(owner, 1)
	r.submitTaskHTTP(owner, taskID, 1)
	r.step(ctx)
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusRunning)
	stage15WaitStarted(t, s.exec1Started)
	assignment := <-s.assignmentCh
	stage15MarkWorkerDeadAndRequeue(t, r, ctx, taskID)
	replies, heldIndex := stage15RunOldStormFirstWave(t, r, assignment, releaseHB, s.pauseObserved, func() {
		select {
		case <-s.rotated:
		case <-time.After(10 * time.Second):
			t.Fatal("worker did not rotate process id while old-process request was held")
		}
		id, _ := s.newID.Load().(string)
		require.NotEmpty(t, id)
		require.NotEqual(t, stage15ProcessID, id)
		stage15WaitHealthy(t, r, id)
	})
	stage15AssertFirstWaveReplies(t, replies, heldIndex)
	require.Equal(t, int32(1), s.calls.Load(), "old-process storm must not start extra work")
	queued := stage15RouterTask(t, r, taskID, 1)
	require.Equal(t, model.TaskStatusQueued, queued.Status)
	require.Equal(t, uint64(2), queued.Attempt)
	stage15RunOldProcessSecondWave(t, r, assignment)
	stage15PollUntil(t, 15*time.Second, "task did not reach SUCCEEDED after requeue", func() (bool, error) {
		r.advance(r.disp.Interval + time.Millisecond)
		if err := r.disp.Step(ctx); err != nil {
			return false, err
		}
		resp, err := r.router.GetTask(ctx, &task.GetTaskReq{TaskID: taskID, Generation: 1})
		if err != nil {
			return false, err
		}
		return resp != nil && resp.Status == model.TaskStatusSucceeded, nil
	})
	require.Equal(t, int32(2), s.calls.Load())
	r.requireQuiescentRegistry()
}

func TestStage15E2E_SelfFenceRotateStormZeroTOCTOUAndRequeue(t *testing.T) {
	testStage15E2ESelfFence(t)
}

func testStage15E2EPauseResume(t *testing.T) {
	attempt2Checkpoint := make(chan uint64, 1)
	started1 := make(chan struct{})
	var startedOnce sync.Once
	r := newStage15Rig(t, stage15RigConfig{exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		if assigned.Attempt == 1 {
			startedOnce.Do(func() { close(started1) })
			select {
			case <-rt.PauseRequested():
				_, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "sha-pause", Data: []byte(`{"paused":true}`)})
				if err != nil {
					return executor.Outcome{}, err
				}
				return executor.Outcome{Status: model.TaskStatusFailed, OutcomeDigest: "sha-pause"}, nil
			case <-ctx.Done():
				return executor.Outcome{Status: model.TaskStatusFailed}, nil
			}
		}
		attempt2Checkpoint <- assigned.CheckpointSeq
		return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-resumed"}, nil
	}})
	ctx := context.Background()
	owner := stage15Owner("run-pause", "node-a")
	taskID := model.TaskID(owner, 1)
	r.submitTaskHTTP(owner, taskID, 1)
	r.step(ctx)
	stage15WaitStarted(t, started1)
	rec := stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskID+"/pause", task.PauseTaskReq{TaskID: taskID, Generation: 1, Reason: "chaos"})
	require.Less(t, rec.Code, 300, "pause body=%s", rec.Body.String())
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusPaused)
	stage15WaitNoLeases(t, r)
	require.Equal(t, uint64(1), stage15RouterTask(t, r, taskID, 1).CheckpointSeq)
	rec = stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskID+"/resume", task.ResumeTaskReq{TaskID: taskID, Generation: 1})
	require.Less(t, rec.Code, 300, "resume body=%s", rec.Body.String())
	require.Eventually(t, func() bool {
		resp, err := r.router.GetTask(ctx, &task.GetTaskReq{TaskID: taskID, Generation: 1})
		return err == nil && resp.Status == model.TaskStatusQueued && resp.Attempt == 2
	}, 10*time.Second, 10*time.Millisecond)
	stage15WaitWorkerIdle(t, r)
	r.advance(r.disp.Interval + time.Millisecond)
	r.step(ctx)
	select {
	case cp := <-attempt2Checkpoint:
		require.Equal(t, uint64(1), cp)
	case <-time.After(10 * time.Second):
		t.Fatal("attempt 2 did not start")
	}
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusSucceeded)
	r.requireQuiescentRegistry()
}

type stage15CompleteReply struct {
	resp *task.CompleteTaskResp
	err  error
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

func stage15AssertDelayedCompleteRejected(t *testing.T, replyCh <-chan stage15CompleteReply) {
	t.Helper()
	select {
	case reply := <-replyCh:
		require.NoError(t, reply.err)
		require.NotNil(t, reply.resp)
		require.False(t, reply.resp.Accepted, "delayed CompleteTask must be rejected after cancel")
	case <-time.After(10 * time.Second):
		t.Fatal("delayed complete did not return")
	}
}

func testStage15E2ECancelDelayed(t *testing.T) {
	completeEntered := make(chan struct{})
	releaseComplete := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(releaseComplete) }) }
	t.Cleanup(unblock)
	started := make(chan struct{})
	var execCtxMu sync.Mutex
	var execCtx context.Context
	r := newStage15Rig(t, stage15RigConfig{exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		execCtxMu.Lock()
		execCtx = ctx
		execCtxMu.Unlock()
		close(started)
		return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-delayed"}, nil
	}})
	r.router.setBeforeComplete(func(req *task.CompleteTaskReq) {
		if req.Attempt == 1 && req.Status == model.TaskStatusSucceeded {
			close(completeEntered)
			<-releaseComplete
		}
	})
	completeReply := make(chan stage15CompleteReply, 1)
	r.router.setAfterComplete(func(req *task.CompleteTaskReq, resp *task.CompleteTaskResp, err error) {
		if req.Attempt == 1 && req.Status == model.TaskStatusSucceeded {
			completeReply <- stage15CompleteReply{resp: resp, err: err}
		}
	})
	ctx := context.Background()
	owner := stage15Owner("run-cancel", "node-a")
	taskID := model.TaskID(owner, 1)
	r.submitTaskHTTP(owner, taskID, 1)
	r.step(ctx)
	stage15WaitStarted(t, started)
	select {
	case <-completeEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("complete hook not reached")
	}
	rec := stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskID+"/cancel", task.CancelTaskReq{TaskID: taskID, Generation: 1, Reason: "chaos"})
	require.Less(t, rec.Code, 300, "cancel body=%s", rec.Body.String())
	stage15AssertCancelAbortObserved(t, taskID, "", 1, r.invoker.abortObservations())
	execCtxMu.Lock()
	gotCtx := execCtx
	execCtxMu.Unlock()
	require.NotNil(t, gotCtx)
	require.Eventually(t, func() bool { return gotCtx.Err() != nil }, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, model.TaskStatusCanceled, stage15TaskHTTP(t, r, taskID, 1).Status)
	unblock()
	stage15AssertDelayedCompleteRejected(t, completeReply)
	stage15WaitWorkerIdle(t, r)
	require.Equal(t, model.TaskStatusCanceled, stage15TaskHTTP(t, r, taskID, 1).Status)
	r.requireQuiescentRegistry()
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

func TestStage15E2E_CancelRacingDispatchAbortsNewlyBoundWorker(t *testing.T) {
	started := make(chan struct{})
	var startedOnce sync.Once
	var execCtxMu sync.Mutex
	var execCtx context.Context
	r := newStage15Rig(t, stage15RigConfig{maxConcurrency: 1, exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		execCtxMu.Lock()
		execCtx = ctx
		execCtxMu.Unlock()
		startedOnce.Do(func() { close(started) })
		<-ctx.Done()
		return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: "aborted"}, nil
	}})
	ctx := context.Background()
	owner := stage15Owner("run-cancel-race", "node-a")
	taskID := model.TaskID(owner, 1)
	r.submitTaskHTTP(owner, taskID, 1)
	var boundLease string
	var boundAttempt uint64
	r.router.setBeforeCancel(func(req *task.CancelTaskReq) {
		r.router.setBeforeCancel(nil)
		r.step(ctx)
		stage15WaitStarted(t, started)
		live := stage15RouterTask(t, r, taskID, 1)
		boundLease = live.LeaseID
		boundAttempt = live.Attempt
	})
	rec := stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskID+"/cancel", task.CancelTaskReq{TaskID: taskID, Generation: 1, Reason: "cancel-vs-dispatch"})
	require.Less(t, rec.Code, 300, "cancel body=%s", rec.Body.String())
	require.NotEmpty(t, boundLease, "dispatcher must bind a lease between cancel snapshot and transition")
	require.Equal(t, model.TaskStatusCanceled, stage15TaskHTTP(t, r, taskID, 1).Status)
	stage15AssertCancelAbortObserved(t, taskID, boundLease, boundAttempt, r.invoker.abortObservations())
	execCtxMu.Lock()
	gotCtx := execCtx
	execCtxMu.Unlock()
	require.NotNil(t, gotCtx)
	require.Eventually(t, func() bool { return gotCtx.Err() != nil }, 5*time.Second, 5*time.Millisecond)
	stage15WaitWorkerIdle(t, r)
	r.requireQuiescentRegistry()
}

func TestStage15E2E_GracefulPauseVsCancelAndDelayedCompleteRace(t *testing.T) {
	t.Run("TwoPhaseGracefulPauseAndResume", testStage15E2EPauseResume)
	t.Run("CancelVsDelayedCompleteIrreversible", testStage15E2ECancelDelayed)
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
	raw, err := os.ReadFile("../../verification/tla/generated/proofs.lock.json")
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
		"TaskWorker": 100000, "TaskWorkerCluster": 200000,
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
