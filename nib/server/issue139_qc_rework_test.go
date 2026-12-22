package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

func issue139ChannelClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func issue139RigLeaseOwnedBy(r *stage15Rig, taskID string) bool {
	resp, err := r.listProcessesErr()
	if err != nil || resp == nil {
		return false
	}
	for _, lease := range resp.Leases {
		if lease.OwnerActorID == taskID {
			return true
		}
	}
	return false
}

type issue139GateReleaser struct {
	inner task.ClaimReleaser

	mu       sync.Mutex
	fail     bool
	attempts int
}

func (g *issue139GateReleaser) ReleaseClaim(
	ctx context.Context, req task.ReleaseClaimReq,
) (task.ReleaseClaimResp, error) {
	g.mu.Lock()
	g.attempts++
	fail := g.fail
	g.mu.Unlock()
	if fail {
		return task.ReleaseClaimResp{}, errors.New("transient post-commit release failure")
	}
	return g.inner.ReleaseClaim(ctx, req)
}

func (g *issue139GateReleaser) setFail(fail bool) {
	g.mu.Lock()
	g.fail = fail
	g.mu.Unlock()
}

func (g *issue139GateReleaser) attemptCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.attempts
}

func TestIssue139QC1ReleaseWakeDrivenByConfirmedLeaseRemoval(t *testing.T) {
	ownerA := stage15Owner("run-qc1-a", "node-a")
	ownerB := stage15Owner("run-qc1-b", "node-b")
	taskA := model.TaskID(ownerA, 1)
	taskB := model.TaskID(ownerB, 1)
	startedA, startedB := make(chan struct{}), make(chan struct{})
	var startedAOnce, startedBOnce sync.Once
	var releaseOnce sync.Once
	releaseB := make(chan struct{})
	release := func() { releaseOnce.Do(func() { close(releaseB) }) }
	t.Cleanup(release)

	r := newStage15Rig(t, stage15RigConfig{
		maxConcurrency: 1,
		exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
			if assigned.TaskID == taskA {
				startedAOnce.Do(func() { close(startedA) })
				select {
				case <-rt.PauseRequested():
					if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "sha-pause", Data: []byte(`{"paused":true}`)}); err != nil {
						return executor.Outcome{}, err
					}
					return executor.Outcome{Status: model.TaskStatusFailed, OutcomeDigest: "sha-pause"}, nil
				case <-ctx.Done():
					return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: "fenced"}, nil
				}
			}
			startedBOnce.Do(func() { close(startedB) })
			select {
			case <-releaseB:
				if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "sha-b", Data: []byte(`{"step":1}`)}); err != nil {
					return executor.Outcome{}, err
				}
				return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-b"}, nil
			case <-ctx.Done():
				return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: "fenced"}, nil
			}
		},
	})
	ctx := context.Background()
	releaser := &issue139GateReleaser{inner: r.router.releaser, fail: true}
	r.router.releaser = releaser

	r.submitTaskHTTP(ownerA, taskA, 1)
	r.step(ctx)
	stage15WaitStarted(t, startedA)
	r.submitTaskHTTP(ownerB, taskB, 1)
	require.True(t, issue139PendingQueueHas(r, taskB), "B must be pending while A occupies the only slot")

	rec := stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskA+"/pause",
		task.PauseTaskReq{TaskID: taskA, Generation: 1, Reason: "qc1"})
	require.Less(t, rec.Code, 300, "pause body=%s", rec.Body.String())
	pausing := stage15WaitTask(t, r, taskA, 1, model.TaskStatusPausing)
	require.NotZero(t, releaser.attemptCount(), "the failed post-commit release must have been attempted")
	require.True(t, issue139RigLeaseOwnedBy(r, taskA), "PAUSING must not hide an unconfirmed live lease")

	r.advance(time.Second + time.Millisecond)
	r.step(ctx)
	require.False(t, issue139RigLeaseOwnedBy(r, taskB), "B must not be granted while A still holds the lease")
	require.False(t, issue139ChannelClosed(startedB), "B must stay queued while the registry lease is live")
	deadline := r.clock.Now().Add(time.Second)

	releaser.setFail(false)
	require.Eventually(t, func() bool {
		_, _ = r.router.PauseTask(ctx, &task.PauseTaskReq{
			TaskID: taskA, Generation: 1, ControlVersion: pausing.ControlVersion, Reason: "retry",
		})
		return !issue139RigLeaseOwnedBy(r, taskA)
	}, 10*time.Second, 10*time.Millisecond, "durable release retry did not remove A's lease")
	stage15WaitTask(t, r, taskA, 1, model.TaskStatusPaused)

	r.step(ctx)
	stage15WaitStarted(t, startedB)
	require.True(t, r.clock.Now().Before(deadline), "B must be woken before its clamped retry deadline")
	require.True(t, issue139RigLeaseOwnedBy(r, taskB))

	release()
	stage15WaitNoLeases(t, r)
	stage15WaitWorkerIdle(t, r)
	r.requireQuiescentRegistry()
}

func issue139PendingQueueHas(r *stage15Rig, taskID string) bool {
	resp, err := r.listProcessesErr()
	if err != nil || resp == nil {
		return false
	}
	for _, claim := range resp.PendingQueue {
		if claim.OwnerActorID == taskID {
			return true
		}
	}
	return false
}

func TestIssue139QC2RestartBeforeFirstClaimRehydratesDurableTask(t *testing.T) {
	ownerA := stage15Owner("run-qc2-a", "node-a")
	ownerB := stage15Owner("run-qc2-b", "node-b")
	taskA, taskB := model.TaskID(ownerA, 1), model.TaskID(ownerB, 1)
	startedA, startedB := make(chan struct{}), make(chan struct{})
	var startedAOnce, startedBOnce sync.Once
	releaseA, releaseB := make(chan struct{}), make(chan struct{})
	var releaseAOnce, releaseBOnce sync.Once
	release := func(ch chan struct{}, once *sync.Once) func() {
		return func() { once.Do(func() { close(ch) }) }
	}
	releaseACh, releaseBCh := release(releaseA, &releaseAOnce), release(releaseB, &releaseBOnce)
	t.Cleanup(releaseACh)
	t.Cleanup(releaseBCh)

	r := newStage15Rig(t, stage15RigConfig{
		maxConcurrency: 1,
		exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
			if assigned.TaskID == taskA {
				startedAOnce.Do(func() { close(startedA) })
				select {
				case <-releaseA:
					if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "sha-a", Data: []byte(`{"step":1}`)}); err != nil {
						return executor.Outcome{}, err
					}
					return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-a"}, nil
				case <-ctx.Done():
					return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: "fenced"}, nil
				}
			}
			startedBOnce.Do(func() { close(startedB) })
			select {
			case <-releaseB:
				if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "sha-b", Data: []byte(`{"step":1}`)}); err != nil {
					return executor.Outcome{}, err
				}
				return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-b"}, nil
			case <-ctx.Done():
				return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: "fenced"}, nil
			}
		},
	})
	ctx := context.Background()
	r.submitTaskHTTP(ownerA, taskA, 1)
	r.step(ctx)
	stage15WaitStarted(t, startedA)

	r.submitTaskHTTP(ownerB, taskB, 1)
	require.True(t, issue139PendingQueueHas(r, taskB),
		"an accepted QUEUED task must be durable in the registry before its first dispatcher pass")
	require.False(t, issue139ChannelClosed(startedB))

	restarted := &server.Dispatcher{
		Tasks:    r.router,
		Registry: r.regActor,
		Workers:  r.invoker,
		Clock:    r.clock.Now,
		Interval: r.disp.Interval,
	}
	restarted.Rehydrate(ctx)
	releaseACh()
	stage15WaitNoLeases(t, r)
	require.NoError(t, restarted.Step(ctx))
	stage15WaitStarted(t, startedB)
	require.True(t, issue139RigLeaseOwnedBy(r, taskB))

	releaseBCh()
	stage15WaitNoLeases(t, r)
	stage15WaitWorkerIdle(t, r)
	r.requireQuiescentRegistry()
}

func issue139QC3Dispatcher(reg *fakeRegistryClient, tasks *fakeTaskClient) (*server.Dispatcher, *fakeWorkerInvoker) {
	workers := &fakeWorkerInvoker{}
	disp := &server.Dispatcher{Tasks: tasks, Registry: reg, Workers: workers}
	return disp, workers
}

func issue139QC3TasksWithQueuedTask(getFn func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error)) *fakeTaskClient {
	tasks := &fakeTaskClient{getFn: getFn}
	tasks.bindFn = issue139AcceptingBind
	tasks.pendingFn = issue139AcceptingPendingClaim
	tasks.clearFn = issue139AcceptingClearPendingClaim
	return tasks
}

func TestIssue139QC3RehydrateRetriesTransientListFailure(t *testing.T) {
	now := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	interval := 5 * time.Millisecond
	listCalls := 0
	reg := &fakeRegistryClient{}
	reg.listFn = func(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
		listCalls++
		if listCalls <= 2 {
			return nil, errors.New("startup placement unavailable")
		}
		return &registry.ListProcessesResp{
			PendingQueue: []registry.PendingClaim{{OwnerActorType: task.ActorType, OwnerActorID: "t1"}},
		}, nil
	}
	tasks := issue139QC3TasksWithQueuedTask(func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return issue139TaskResp("t1", 1, model.TaskStatusQueued), nil
	})
	disp, workers := issue139QC3Dispatcher(reg, tasks)
	disp.Clock = func() time.Time { return now }
	disp.Interval = interval

	disp.Rehydrate(context.Background())
	require.Equal(t, 1, listCalls)
	require.NoError(t, disp.Step(context.Background()))
	require.Equal(t, 1, listCalls, "retry must wait for its bounded backoff window")
	now = now.Add(interval)
	require.NoError(t, disp.Step(context.Background()))
	require.Equal(t, 2, listCalls, "a still-failing recovery must retry")
	now = now.Add(interval)
	require.NoError(t, disp.Step(context.Background()))
	require.Equal(t, 2, listCalls, "doubled backoff window must not fire early")
	now = now.Add(interval)
	require.NoError(t, disp.Step(context.Background()))
	require.Equal(t, 3, listCalls)
	require.Len(t, reg.claims, 1)
	require.Len(t, workers.starts, 1)
}

func TestIssue139QC3RehydrateRetriesTransientTaskLookupFailure(t *testing.T) {
	now := time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
	interval := 5 * time.Millisecond
	listCalls, getCalls := 0, 0
	reg := &fakeRegistryClient{}
	reg.listFn = func(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
		listCalls++
		return &registry.ListProcessesResp{
			PendingQueue: []registry.PendingClaim{{OwnerActorType: task.ActorType, OwnerActorID: "t1"}},
		}, nil
	}
	tasks := issue139QC3TasksWithQueuedTask(func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		getCalls++
		if getCalls == 1 {
			return nil, errors.New("task lookup warming up")
		}
		return issue139TaskResp("t1", 1, model.TaskStatusQueued), nil
	})
	disp, workers := issue139QC3Dispatcher(reg, tasks)
	disp.Clock = func() time.Time { return now }
	disp.Interval = interval

	disp.Rehydrate(context.Background())
	require.Equal(t, 1, listCalls)
	require.Equal(t, 1, getCalls)
	require.NoError(t, disp.Step(context.Background()))
	require.Equal(t, 1, getCalls, "failed per-task lookup must not be dropped")
	now = now.Add(interval)
	require.NoError(t, disp.Step(context.Background()))
	require.GreaterOrEqual(t, getCalls, 3, "recovery must retry the failed task lookup")
	require.Len(t, reg.claims, 1)
	require.Len(t, workers.starts, 1)
}

func TestIssue139QC4ConcurrentIntakeKeepsOlderPendingEligible(t *testing.T) {
	now := time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC)
	var disp *server.Dispatcher
	bClaims := 0
	claimOrder := []string{}
	listCalls := 0
	reg := &fakeRegistryClient{}
	reg.listFn = func(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
		listCalls++
		if listCalls == 1 {
			return &registry.ListProcessesResp{
				PendingQueue: []registry.PendingClaim{{OwnerActorType: task.ActorType, OwnerActorID: "task-b"}},
				Leases:       []registry.SlotLease{{LeaseID: "lease-a", OwnerActorType: task.ActorType, OwnerActorID: "task-a"}},
			}, nil
		}
		resp := &registry.ListProcessesResp{}
		if bClaims >= 2 {
			resp.Leases = append(resp.Leases, registry.SlotLease{
				LeaseID: "lease-b", OwnerActorType: task.ActorType, OwnerActorID: "task-b",
			})
		} else {
			resp.PendingQueue = append(resp.PendingQueue, registry.PendingClaim{
				OwnerActorType: task.ActorType, OwnerActorID: "task-b",
			})
		}
		return resp, nil
	}
	reg.claimFn = func(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
		switch req.OwnerActorID {
		case "task-b":
			bClaims++
			claimOrder = append(claimOrder, "B")
			if bClaims == 1 {
				disp.TrackTask("task-c", 1)
				return &registry.ClaimSlotResp{Pending: true, RetryAfter: 25 * time.Second}, nil
			}
			return &registry.ClaimSlotResp{Granted: true, LeaseID: "lease-b", ProcessID: "proc-n", AppID: "app-1"}, nil
		case "task-c":
			claimOrder = append(claimOrder, "C")
			return &registry.ClaimSlotResp{Pending: true, RetryAfter: 25 * time.Second}, nil
		default:
			return &registry.ClaimSlotResp{Pending: true, RetryAfter: 25 * time.Second}, nil
		}
	}
	tasks := issue139QC3TasksWithQueuedTask(func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		if req.TaskID == "task-a" {
			resp := issue139TaskResp("task-a", 1, model.TaskStatusSucceeded)
			resp.LeaseID, resp.LeaseKey = "lease-a", "key-a"
			return resp, nil
		}
		return issue139TaskResp(req.TaskID, 1, model.TaskStatusQueued), nil
	})
	workers := &fakeWorkerInvoker{}
	disp = &server.Dispatcher{Tasks: tasks, Registry: reg, Workers: workers, Clock: func() time.Time { return now }, Interval: 5 * time.Millisecond}

	disp.Rehydrate(context.Background())
	require.NoError(t, disp.Step(context.Background()))
	require.Equal(t, []string{"B", "B", "C"}, claimOrder,
		"older pending task B must be reconsidered before newer intake C claims the freed worker")
	require.Len(t, workers.starts, 1)
	require.Equal(t, "task-b", workers.starts[0].req.TaskID)
}

type issue139BindGateTaskClient struct {
	server.TaskClient
	entered chan struct{}
	proceed chan struct{}
	once    sync.Once
}

func (c *issue139BindGateTaskClient) BindLease(
	ctx context.Context, req *task.BindLeaseReq,
) (*task.BindLeaseResp, error) {
	c.once.Do(func() { close(c.entered) })
	select {
	case <-c.proceed:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return c.TaskClient.BindLease(ctx, req)
}

func TestIssue139QC4TwoWorkerOverlapOlderPendingClaimsReleasedSlotFirst(t *testing.T) {
	now := time.Date(2026, 8, 3, 1, 0, 0, 0, time.UTC)
	var disp *server.Dispatcher
	bClaims := 0
	cClaims := 0
	nFree := false
	bSlotOwner := ""
	claimOrder := []string{}
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var enteredOnce, proceedOnce sync.Once
	doProceed := func() { proceedOnce.Do(func() { close(proceed) }) }
	t.Cleanup(doProceed)
	reg := &fakeRegistryClient{}
	reg.claimFn = func(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
		switch req.OwnerActorID {
		case "task-b":
			bClaims++
			claimOrder = append(claimOrder, "B")
			if bClaims == 1 {
				return &registry.ClaimSlotResp{Pending: true, RetryAfter: 25 * time.Second}, nil
			}
			if bClaims == 2 {
				enteredOnce.Do(func() { close(entered) })
				select {
				case <-proceed:
				case <-time.After(5 * time.Second):
					return nil, errors.New("timed out waiting for overlap")
				}
				return &registry.ClaimSlotResp{Pending: true, RetryAfter: 25 * time.Second}, nil
			}
			if !nFree {
				return &registry.ClaimSlotResp{Pending: true, RetryAfter: 25 * time.Second}, nil
			}
			nFree = false
			bSlotOwner = "task-b"
			return &registry.ClaimSlotResp{Granted: true, LeaseID: "lease-b", ProcessID: "proc-n", AppID: "app-1"}, nil
		case "task-c":
			cClaims++
			claimOrder = append(claimOrder, "C")
			if nFree {
				nFree = false
				return &registry.ClaimSlotResp{Granted: true, LeaseID: "lease-c", ProcessID: "proc-n", AppID: "app-1"}, nil
			}
			return &registry.ClaimSlotResp{Pending: true, RetryAfter: 25 * time.Second}, nil
		default:
			return &registry.ClaimSlotResp{Pending: true, RetryAfter: 25 * time.Second}, nil
		}
	}
	workers := &fakeWorkerInvoker{}
	disp = &server.Dispatcher{
		Tasks: issue139QC3TasksWithQueuedTask(func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
			return issue139TaskResp(req.TaskID, 1, model.TaskStatusQueued), nil
		}),
		Registry: reg, Workers: workers, Clock: func() time.Time { return now }, Interval: 5 * time.Millisecond,
	}
	disp.TrackTask("task-b", 1)
	require.NoError(t, disp.Step(context.Background()))
	require.Equal(t, []string{"B"}, claimOrder)
	now = now.Add(maxPendingRetryForTest)
	done := make(chan error, 1)
	go func() { done <- disp.Step(context.Background()) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("older task claim did not enter overlap")
	}
	disp.TrackTask("task-c", 1)
	nFree = true
	doProceed()
	require.NoError(t, <-done)
	require.Equal(t, []string{"B", "B", "B", "C"}, claimOrder,
		"freed worker N must be reconsidered for older pending B before newer C can claim it")
	require.Equal(t, "task-b", bSlotOwner)
	require.Equal(t, 1, cClaims)
	require.Len(t, workers.starts, 1)
	require.Equal(t, "task-b", workers.starts[0].req.TaskID)
}

const maxPendingRetryForTest = time.Second

func TestIssue139QC7PolicyRejectionRetainsPreclaimedLeaseUntilRelease(t *testing.T) {
	started := make(chan struct{})
	var startedOnce sync.Once
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCh := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseCh)
	r := newStage15Rig(t, stage15RigConfig{maxConcurrency: 1, exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		startedOnce.Do(func() { close(started) })
		select {
		case <-release:
			return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-qc7"}, nil
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusFailed}, nil
		}
	}})
	ctx := context.Background()
	owner := stage15Owner("run-qc7", "node-a")
	taskID := model.TaskID(owner, 1)
	r.submitTaskHTTP(owner, taskID, 1)
	require.True(t, issue139RigLeaseOwnedBy(r, taskID), "HTTP preclaim must hold a registry lease before bind")
	before := stage15RouterTask(t, r, taskID, 1)
	require.NotEmpty(t, before.PendingClaimKey)
	require.False(t, issue139ChannelClosed(started))

	_, err := r.regActor.SetEmergencyStop(ctx, &registry.SetEmergencyStopReq{Enabled: true, Reason: "qc7", Generation: 1})
	require.NoError(t, err)
	for i := 0; i < 2; i++ {
		r.advance(r.disp.Interval + time.Millisecond)
		r.step(ctx)
		require.False(t, issue139ChannelClosed(started))
		after := stage15RouterTask(t, r, taskID, 1)
		require.Equal(t, before.PendingClaimKey, after.PendingClaimKey,
			"policy rejection must retain the pending key while the granted lease exists")
		require.True(t, issue139RigLeaseOwnedBy(r, taskID),
			"temporary rejection must not orphan the preclaimed registry lease")
	}

	_, err = r.regActor.SetEmergencyStop(ctx, &registry.SetEmergencyStopReq{Enabled: false, Reason: "qc7 clear", Generation: 2})
	require.NoError(t, err)
	r.advance(r.disp.Interval + time.Millisecond)
	r.step(ctx)
	stage15WaitStarted(t, started)
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusRunning)
	releaseCh()
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusSucceeded)
	r.requireQuiescentRegistry()
}

type issue139FailOnceClaimRegistry struct {
	server.RegistryClient
	mu        sync.Mutex
	remaining int
}

func (f *issue139FailOnceClaimRegistry) armClaimFailure() {
	f.mu.Lock()
	f.remaining = 1
	f.mu.Unlock()
}

func (f *issue139FailOnceClaimRegistry) ClaimSlot(
	ctx context.Context, req *registry.ClaimSlotReq,
) (*registry.ClaimSlotResp, error) {
	f.mu.Lock()
	if f.remaining > 0 {
		f.remaining--
		f.mu.Unlock()
		return nil, errors.New("transient registry placement unavailable")
	}
	f.mu.Unlock()
	return f.RegistryClient.ClaimSlot(ctx, req)
}

func issue139QC8Executor(
	started1 chan struct{}, startedOnce *sync.Once, starts *atomic.Int32,
) func(
	context.Context, executor.AssignedTask, executor.Runtime,
) (executor.Outcome, error) {
	return func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		starts.Add(1)
		if assigned.Attempt == 1 {
			startedOnce.Do(func() { close(started1) })
			select {
			case <-rt.PauseRequested():
				if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "sha-qc8-pause", Data: []byte(`{"paused":true}`)}); err != nil {
					return executor.Outcome{}, err
				}
				return executor.Outcome{Status: model.TaskStatusFailed, OutcomeDigest: "sha-qc8-pause"}, nil
			case <-ctx.Done():
				return executor.Outcome{Status: model.TaskStatusFailed}, nil
			}
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-qc8-resume"}, nil
	}
}

func TestIssue139QC8CommittedResumeRetryRepairsPreclaimAfterPlacementFailure(t *testing.T) {
	started1 := make(chan struct{})
	var startedOnce sync.Once
	var starts atomic.Int32
	r := newStage15Rig(t, stage15RigConfig{exec: issue139QC8Executor(started1, &startedOnce, &starts)})
	ctx := context.Background()
	owner := stage15Owner("run-qc8", "node-a")
	taskID := model.TaskID(owner, 1)
	r.submitTaskHTTP(owner, taskID, 1)
	r.step(ctx)
	stage15WaitStarted(t, started1)
	rec := stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskID+"/pause", task.PauseTaskReq{TaskID: taskID, Generation: 1, Reason: "qc8"})
	require.Less(t, rec.Code, 300, "pause body=%s", rec.Body.String())
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusPaused)
	stage15WaitNoLeases(t, r)
	paused := stage15RouterTask(t, r, taskID, 1)
	resumeReq := task.ResumeTaskReq{TaskID: taskID, Generation: 1, ControlVersion: paused.ControlVersion + 1, ResumedAt: r.now()}

	wrapper := &issue139FailOnceClaimRegistry{RegistryClient: r.regActor}
	r.disp.Registry = wrapper
	wrapper.armClaimFailure()
	rec = stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskID+"/resume", resumeReq)
	require.Equal(t, http.StatusBadGateway, rec.Code, "body=%s", rec.Body.String())
	committed := stage15RouterTask(t, r, taskID, 1)
	require.Equal(t, model.TaskStatusQueued, committed.Status)
	require.Equal(t, resumeReq.ControlVersion, committed.ControlVersion)
	require.Equal(t, uint64(2), committed.Attempt)

	staleReq := resumeReq
	staleReq.ControlVersion--
	staleRec := stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskID+"/resume", staleReq)
	require.Equal(t, http.StatusConflict, staleRec.Code, "stale retry body=%s", staleRec.Body.String())

	retryRec := stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskID+"/resume", resumeReq)
	require.Less(t, retryRec.Code, 300, "exact retry body=%s", retryRec.Body.String())
	var accepted task.ResumeTaskResp
	require.NoError(t, json.Unmarshal(retryRec.Body.Bytes(), &accepted))
	require.True(t, accepted.Accepted)
	require.Equal(t, model.TaskStatusQueued, accepted.Status)
	stage15WaitWorkerIdle(t, r)
	r.advance(r.disp.Interval + time.Millisecond)
	r.step(ctx)
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusSucceeded)
	require.Equal(t, int32(2), starts.Load())
	r.requireQuiescentRegistry()
}

func TestIssue139QC8CommittedResumeRetryAfterBackgroundCompletion(t *testing.T) {
	started1 := make(chan struct{})
	var startedOnce sync.Once
	var starts atomic.Int32
	r := newStage15Rig(t, stage15RigConfig{exec: issue139QC8Executor(started1, &startedOnce, &starts)})
	ctx := context.Background()
	owner := stage15Owner("run-qc8-completed", "node-a")
	taskID := model.TaskID(owner, 1)
	r.submitTaskHTTP(owner, taskID, 1)
	r.step(ctx)
	stage15WaitStarted(t, started1)
	rec := stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskID+"/pause",
		task.PauseTaskReq{TaskID: taskID, Generation: 1, Reason: "qc8-completed"})
	require.Less(t, rec.Code, 300, "pause body=%s", rec.Body.String())
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusPaused)
	stage15WaitNoLeases(t, r)
	paused := stage15RouterTask(t, r, taskID, 1)
	resumeReq := task.ResumeTaskReq{
		TaskID: taskID, Generation: 1,
		ControlVersion: paused.ControlVersion + 1, ResumedAt: r.now(),
	}

	wrapper := &issue139FailOnceClaimRegistry{RegistryClient: r.regActor}
	r.disp.Registry = wrapper
	wrapper.armClaimFailure()
	rec = stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskID+"/resume", resumeReq)
	require.Equal(t, http.StatusBadGateway, rec.Code, "body=%s", rec.Body.String())

	// The recovered dispatcher claims and completes the committed attempt
	// before the client's identical fenced retry arrives.
	r.advance(r.disp.Interval + time.Millisecond)
	r.step(ctx)
	stage15WaitWorkerIdle(t, r)
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusSucceeded)
	r.requireQuiescentRegistry()
	require.Equal(t, int32(2), starts.Load())

	completed := stage15RouterTask(t, r, taskID, 1)
	require.Equal(t, resumeReq.ControlVersion, completed.ControlVersion)
	require.Equal(t, model.TaskStatusSucceeded, completed.Status)

	staleReq := resumeReq
	staleReq.ControlVersion--
	staleRec := stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskID+"/resume", staleReq)
	require.Equal(t, http.StatusConflict, staleRec.Code, "stale retry body=%s", staleRec.Body.String())

	retryRec := stage15DoHTTP(r, http.MethodPost, "/api/v1/tasks/"+taskID+"/resume", resumeReq)
	require.Less(t, retryRec.Code, 300, "exact retry body=%s", retryRec.Body.String())
	var accepted task.ResumeTaskResp
	require.NoError(t, json.Unmarshal(retryRec.Body.Bytes(), &accepted))
	require.True(t, accepted.Accepted)
	require.Equal(t, model.TaskStatusSucceeded, accepted.Status)

	after := stage15RouterTask(t, r, taskID, 1)
	require.Equal(t, model.TaskStatusSucceeded, after.Status)
	require.Equal(t, resumeReq.ControlVersion, after.ControlVersion)
	require.Equal(t, uint64(2), after.Attempt)
	r.step(ctx)
	require.Equal(t, int32(2), starts.Load(), "terminal replay must not re-run the task")
	r.requireQuiescentRegistry()
}

func TestIssue139QC5DuplicateDispatcherAdoptsLiveLeaseWithoutReleasing(t *testing.T) {
	owner := stage15Owner("run-qc5", "node-a")
	taskID := model.TaskID(owner, 1)
	started := make(chan struct{})
	var startedOnce sync.Once
	var starts atomic.Int32
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCh := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseCh)
	r := newStage15Rig(t, stage15RigConfig{
		maxConcurrency: 1,
		exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
			starts.Add(1)
			startedOnce.Do(func() { close(started) })
			select {
			case <-release:
				if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "sha-qc5", Data: []byte(`{"step":1}`)}); err != nil {
					return executor.Outcome{}, err
				}
				return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-qc5"}, nil
			case <-ctx.Done():
				return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: "fenced"}, nil
			}
		},
	})
	ctx := context.Background()
	r.submitTaskHTTP(owner, taskID, 1)
	require.False(t, issue139ChannelClosed(started))

	gate := &issue139BindGateTaskClient{TaskClient: r.router, entered: make(chan struct{}), proceed: make(chan struct{})}
	var proceedOnce sync.Once
	proceed := func() { proceedOnce.Do(func() { close(gate.proceed) }) }
	t.Cleanup(proceed)
	disp2 := &server.Dispatcher{
		Tasks:    gate,
		Registry: r.regActor,
		Workers:  r.invoker,
		Clock:    r.clock.Now,
		Interval: r.disp.Interval,
	}
	disp2.Rehydrate(ctx)
	done := make(chan error, 1)
	go func() { done <- disp2.Step(ctx) }()
	stage15WaitStarted(t, gate.entered)

	r.step(ctx)
	stage15WaitStarted(t, started)
	stage15WaitTask(t, r, taskID, 1, model.TaskStatusRunning)
	proceed()
	require.NoError(t, <-done, "duplicate dispatcher must adopt the already running lease")
	require.True(t, issue139RigLeaseOwnedBy(r, taskID),
		"losing dispatcher must not release the already running lease")
	require.Equal(t, model.TaskStatusRunning, stage15RouterTask(t, r, taskID, 1).Status)
	require.Equal(t, int32(1), starts.Load(), "adopted replay must not start a second execution")

	releaseCh()
	stage15WaitNoLeases(t, r)
	stage15WaitWorkerIdle(t, r)
	r.requireQuiescentRegistry()
}
