package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

// Issue #139 regression tests: queued tasks submitted at full worker capacity must
// be dispatched automatically once a slot is released, and persisted queued tasks
// must be re-hydrated across a control-plane restart.

func issue139StartDispatcher(t *testing.T, disp *server.Dispatcher) {
	t.Helper()
	if disp.Interval <= 0 {
		disp.Interval = 20 * time.Millisecond
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		disp.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("dispatcher run loop did not stop")
		}
	})
}

func issue139WaitPendingTask(t *testing.T, r *stage15Rig, taskID string) {
	t.Helper()
	require.Eventually(t, func() bool {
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
	}, 10*time.Second, 10*time.Millisecond, "task %s never entered the registry pending queue", taskID)
}

func issue139StartedIDs(mu *sync.Mutex, starts *[]string) []string {
	mu.Lock()
	defer mu.Unlock()
	return append([]string(nil), (*starts)...)
}

func TestIssue139QueuedTaskAutoDispatchedWhenSlotReleases(t *testing.T) {
	ownerA := stage15Owner("run-issue139-a", "node-a")
	ownerB := stage15Owner("run-issue139-b", "node-b")
	taskA := model.TaskID(ownerA, 1)
	taskB := model.TaskID(ownerB, 1)

	startedA := make(chan struct{})
	releaseA := make(chan struct{})
	var startedOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseA) }) }
	t.Cleanup(release)

	var mu sync.Mutex
	var starts []string
	r := newStage15Rig(t, stage15RigConfig{
		maxConcurrency: 1,
		exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
			mu.Lock()
			starts = append(starts, assigned.TaskID)
			mu.Unlock()
			if assigned.TaskID == taskA {
				startedOnce.Do(func() { close(startedA) })
				select {
				case <-releaseA:
				case <-ctx.Done():
					return executor.Outcome{}, ctx.Err()
				}
			}
			return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-issue139"}, nil
		},
	})
	base, start := r.clock.Now(), time.Now()
	r.disp.Clock = func() time.Time { return base.Add(time.Since(start)) }
	issue139StartDispatcher(t, r.disp)

	r.submitTaskHTTP(ownerA, taskA, 1)
	stage15WaitStarted(t, startedA)
	stage15WaitTask(t, r, taskA, 1, model.TaskStatusRunning)

	r.submitTaskHTTP(ownerB, taskB, 1)
	issue139WaitPendingTask(t, r, taskB)
	require.Equal(t, model.TaskStatusQueued, stage15RouterTask(t, r, taskB, 1).Status,
		"task B must stay QUEUED while max_slots is full")

	release()
	stage15WaitTask(t, r, taskA, 1, model.TaskStatusSucceeded)
	stage15WaitTask(t, r, taskB, 1, model.TaskStatusSucceeded)
	stage15WaitNoLeases(t, r)
	stage15WaitWorkerIdle(t, r)
	r.requireQuiescentRegistry()
	require.Equal(t, []string{taskA, taskB}, issue139StartedIDs(&mu, &starts),
		"task B must be dispatched without any manual pause/resume")
}

func TestIssue139ConcurrentTaskDoesNotStarveOlderQueuedTask(t *testing.T) {
	ownerA := stage15Owner("run-issue139-fifo-a", "node-a")
	ownerB := stage15Owner("run-issue139-fifo-b", "node-b")
	ownerC := stage15Owner("run-issue139-fifo-c", "node-c")
	taskA := model.TaskID(ownerA, 1)
	taskB := model.TaskID(ownerB, 1)
	taskC := model.TaskID(ownerC, 1)

	startedA := make(chan struct{})
	releaseA := make(chan struct{})
	var startedOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseA) }) }
	t.Cleanup(release)
	starts := make(chan string, 3)

	r := newStage15Rig(t, stage15RigConfig{
		maxConcurrency: 1,
		exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
			starts <- assigned.TaskID
			if assigned.TaskID == taskA {
				startedOnce.Do(func() { close(startedA) })
				select {
				case <-releaseA:
				case <-ctx.Done():
					return executor.Outcome{}, ctx.Err()
				}
			}
			return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-issue139"}, nil
		},
	})
	base, start := r.clock.Now(), time.Now()
	r.disp.Clock = func() time.Time { return base.Add(time.Since(start)) }
	issue139StartDispatcher(t, r.disp)

	r.submitTaskHTTP(ownerA, taskA, 1)
	stage15WaitStarted(t, startedA)
	stage15WaitTask(t, r, taskA, 1, model.TaskStatusRunning)

	r.submitTaskHTTP(ownerB, taskB, 1)
	issue139WaitPendingTask(t, r, taskB)
	r.submitTaskHTTP(ownerC, taskC, 1)
	issue139WaitPendingTask(t, r, taskC)
	require.Equal(t, model.TaskStatusQueued, stage15RouterTask(t, r, taskB, 1).Status)

	release()
	stage15WaitTask(t, r, taskA, 1, model.TaskStatusSucceeded)
	stage15WaitTask(t, r, taskB, 1, model.TaskStatusSucceeded)
	stage15WaitTask(t, r, taskC, 1, model.TaskStatusSucceeded)
	stage15WaitNoLeases(t, r)
	stage15WaitWorkerIdle(t, r)
	r.requireQuiescentRegistry()

	got := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		select {
		case id := <-starts:
			got = append(got, id)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out collecting executor start order")
		}
	}
	require.Equal(t, []string{taskA, taskB, taskC}, got,
		"older queued task B must dispatch before newer concurrent task C")
}

func TestIssue139RestartRehydratesQueuedTaskAndWakesOnSlotRelease(t *testing.T) {
	ctx := context.Background()
	ownerA := stage15Owner("run-issue139-restart-a", "node-a")
	ownerB := stage15Owner("run-issue139-restart-b", "node-b")
	taskA := model.TaskID(ownerA, 1)
	taskB := model.TaskID(ownerB, 1)

	startedA := make(chan struct{})
	releaseA := make(chan struct{})
	var startedOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseA) }) }
	t.Cleanup(release)

	r := newStage15Rig(t, stage15RigConfig{
		maxConcurrency: 1,
		exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
			if assigned.TaskID == taskA {
				startedOnce.Do(func() { close(startedA) })
				select {
				case <-releaseA:
				case <-ctx.Done():
					return executor.Outcome{}, ctx.Err()
				}
			}
			return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-issue139"}, nil
		},
	})

	r.submitTaskHTTP(ownerA, taskA, 1)
	r.step(ctx)
	stage15WaitStarted(t, startedA)
	stage15WaitTask(t, r, taskA, 1, model.TaskStatusRunning)
	r.submitTaskHTTP(ownerB, taskB, 1)
	r.step(ctx)
	issue139WaitPendingTask(t, r, taskB)
	require.Equal(t, model.TaskStatusQueued, stage15RouterTask(t, r, taskB, 1).Status)

	restarted := &server.Dispatcher{
		Tasks:    r.router,
		Registry: r.regActor,
		Workers:  r.invoker,
		Clock:    r.clock.Now,
		Interval: 5 * time.Millisecond,
	}
	restarted.Rehydrate(ctx)
	require.NoError(t, restarted.Step(ctx))

	release()
	stage15WaitTask(t, r, taskA, 1, model.TaskStatusSucceeded)
	stage15WaitNoLeases(t, r)
	stage15WaitWorkerIdle(t, r)

	// Advance less than the clamped pending retry delay: the restarted
	// dispatcher must observe A's released lease and wake B immediately.
	r.advance(10 * time.Millisecond)
	require.NoError(t, restarted.Step(ctx))
	stage15WaitTask(t, r, taskB, 1, model.TaskStatusSucceeded)
	stage15WaitNoLeases(t, r)
	stage15WaitWorkerIdle(t, r)
	r.requireQuiescentRegistry()
}

func TestIssue139RestartGetTaskRehydratesPersistedQueuedTask(t *testing.T) {
	ctx := context.Background()
	ownerA := stage15Owner("run-issue139-get-a", "node-a")
	ownerB := stage15Owner("run-issue139-get-b", "node-b")
	taskA := model.TaskID(ownerA, 1)
	taskB := model.TaskID(ownerB, 1)

	startedA := make(chan struct{})
	releaseA := make(chan struct{})
	var startedOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseA) }) }
	t.Cleanup(release)

	r := newStage15Rig(t, stage15RigConfig{
		maxConcurrency: 1,
		exec: func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
			if assigned.TaskID == taskA {
				startedOnce.Do(func() { close(startedA) })
				select {
				case <-releaseA:
				case <-ctx.Done():
					return executor.Outcome{}, ctx.Err()
				}
			}
			return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-issue139"}, nil
		},
	})

	r.submitTaskHTTP(ownerA, taskA, 1)
	r.step(ctx)
	stage15WaitStarted(t, startedA)
	stage15WaitTask(t, r, taskA, 1, model.TaskStatusRunning)
	r.submitTaskHTTP(ownerB, taskB, 1)
	r.step(ctx)
	issue139WaitPendingTask(t, r, taskB)

	release()
	stage15WaitTask(t, r, taskA, 1, model.TaskStatusSucceeded)
	stage15WaitNoLeases(t, r)
	stage15WaitWorkerIdle(t, r)

	restarted := &server.Dispatcher{
		Tasks:    r.router,
		Registry: r.regActor,
		Workers:  r.invoker,
		Clock:    r.clock.Now,
		Interval: 5 * time.Millisecond,
	}
	srv2 := newTestServer(t, server.Config{
		Tasks:      r.router,
		Registry:   r.regActor,
		Workers:    r.invoker,
		Dispatcher: restarted,
		Clock:      r.clock.Now,
		Decisions:  r.decisions,
	})
	rec := doJSONRequest(t, srv2.PublicHandler(), http.MethodGet,
		fmt.Sprintf("/api/v1/tasks/%s?generation=%d", taskB, 1), testAPIToken, nil, nil)
	require.Less(t, rec.Code, http.StatusMultipleChoices, rec.Body.String())
	var wire task.GetTaskResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &wire))
	require.True(t, wire.Found)
	require.Equal(t, model.TaskStatusQueued, wire.Status)

	require.NoError(t, restarted.Step(ctx))
	stage15WaitTask(t, r, taskB, 1, model.TaskStatusSucceeded)
	stage15WaitNoLeases(t, r)
	stage15WaitWorkerIdle(t, r)
	r.requireQuiescentRegistry()
}

func issue139TaskResp(taskID string, generation uint64, status model.TaskStatus) *task.GetTaskResp {
	return &task.GetTaskResp{
		Found:      true,
		Generation: generation,
		Status:     status,
		Spec: model.TaskSpec{
			TaskID:     taskID,
			Generation: generation,
			Executor:   "demo.exec",
			Owner:      model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-" + taskID, SubID: "node-" + taskID},
		},
	}
}

func issue139AcceptingBind(context.Context, *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	return &task.BindLeaseResp{Accepted: true, Attempt: 1}, nil
}

func issue139AcceptingPendingClaim(context.Context, *task.RecordPendingClaimReq) (*task.RecordPendingClaimResp, error) {
	return &task.RecordPendingClaimResp{Accepted: true}, nil
}

func issue139AcceptingClearPendingClaim(context.Context, *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
	return &task.ClearPendingClaimResp{Accepted: true}, nil
}

func TestIssue139AdversarialPendingRetryClampedAndKeepsTracking(t *testing.T) {
	now := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	claimCalls := 0
	reg := &fakeRegistryClient{}
	reg.claimFn = func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
		claimCalls++
		switch claimCalls {
		case 1, 2:
			return &registry.ClaimSlotResp{Pending: true, RetryAfter: 25 * time.Second}, nil
		default:
			return &registry.ClaimSlotResp{Granted: true, LeaseID: "lease-1", ProcessID: "proc-1", AppID: "app-1"}, nil
		}
	}
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return issue139TaskResp("t1", req.Generation, model.TaskStatusQueued), nil
	}
	tasks.bindFn = issue139AcceptingBind
	tasks.pendingFn = issue139AcceptingPendingClaim
	tasks.clearFn = issue139AcceptingClearPendingClaim
	workers := &fakeWorkerInvoker{}
	disp := &server.Dispatcher{
		Tasks:    tasks,
		Registry: reg,
		Workers:  workers,
		Clock:    func() time.Time { return now },
		Interval: 5 * time.Millisecond,
	}
	disp.TrackTask("t1", 1)

	require.NoError(t, disp.Step(context.Background()))
	require.Equal(t, 1, claimCalls)
	require.NoError(t, disp.Step(context.Background()))
	require.Equal(t, 1, claimCalls, "pending retry must stay deferred before the clamped delay")
	now = now.Add(time.Second)
	require.NoError(t, disp.Step(context.Background()))
	require.Equal(t, 2, claimCalls, "25s RetryAfter must be clamped to 1s so retries stay live")
	now = now.Add(time.Second)
	require.NoError(t, disp.Step(context.Background()))
	require.Equal(t, 3, claimCalls)
	require.Len(t, workers.starts, 1)
	require.Len(t, reg.claims, 3)
}

func TestIssue139AdversarialClaimingStatusIsDispatchable(t *testing.T) {
	now := time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC)
	reg := &fakeRegistryClient{}
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return issue139TaskResp("t1", req.Generation, model.TaskStatusClaiming), nil
	}
	tasks.bindFn = issue139AcceptingBind
	tasks.pendingFn = issue139AcceptingPendingClaim
	tasks.clearFn = issue139AcceptingClearPendingClaim
	workers := &fakeWorkerInvoker{}
	disp := &server.Dispatcher{
		Tasks:    tasks,
		Registry: reg,
		Workers:  workers,
		Clock:    func() time.Time { return now },
		Interval: 5 * time.Millisecond,
	}
	disp.TrackTask("t1", 1)
	require.NoError(t, disp.Step(context.Background()))
	require.Len(t, reg.claims, 1)
	require.Len(t, workers.starts, 1, "CLAIMING tasks must dispatch rather than defer forever")
}

func TestIssue139AdversarialRejectedClaimRetainsTrackingAndRetries(t *testing.T) {
	now := time.Date(2026, 7, 3, 0, 0, 0, 0, time.UTC)
	claimCalls := 0
	reg := &fakeRegistryClient{}
	reg.claimFn = func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
		claimCalls++
		if claimCalls == 1 {
			return &registry.ClaimSlotResp{}, nil
		}
		return &registry.ClaimSlotResp{Granted: true, LeaseID: "lease-2", ProcessID: "proc-1", AppID: "app-1"}, nil
	}
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return issue139TaskResp("t1", req.Generation, model.TaskStatusQueued), nil
	}
	tasks.bindFn = issue139AcceptingBind
	tasks.pendingFn = issue139AcceptingPendingClaim
	tasks.clearFn = issue139AcceptingClearPendingClaim
	workers := &fakeWorkerInvoker{}
	disp := &server.Dispatcher{
		Tasks:    tasks,
		Registry: reg,
		Workers:  workers,
		Clock:    func() time.Time { return now },
		Interval: 5 * time.Millisecond,
	}
	disp.TrackTask("t1", 1)
	require.NoError(t, disp.Step(context.Background()))
	require.Len(t, reg.claims, 1)
	require.Empty(t, workers.starts)

	now = now.Add(time.Second)
	require.NoError(t, disp.Step(context.Background()))
	require.Len(t, reg.claims, 2)
	require.NotEqual(t, reg.claims[0].LeaseKey, reg.claims[1].LeaseKey,
		"a rejected claim must rotate to a fresh claim key and keep tracking")
	require.Len(t, workers.starts, 1)
}

func TestIssue139AdversarialSlotReleaseStatusesWakeDeferredTask(t *testing.T) {
	statuses := []model.TaskStatus{
		model.TaskStatusSucceeded,
		model.TaskStatusFailed,
		model.TaskStatusCanceled,
		model.TaskStatusPaused,
		model.TaskStatusWaitingHuman,
		model.TaskStatusDecisionAnswered,
		model.TaskStatusPausing,
	}
	for _, releaseStatus := range statuses {
		t.Run(fmt.Sprint(releaseStatus), func(t *testing.T) {
			now := time.Date(2026, 7, 4, 0, 0, 0, 0, time.UTC)
			statusA := model.TaskStatusQueued
			bClaims := 0
			held := map[string]bool{}
			reg := &fakeRegistryClient{}
			reg.claimFn = func(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
				if req.OwnerActorID == "task-a" {
					held["task-a"] = true
					return &registry.ClaimSlotResp{Granted: true, LeaseID: "lease-a", ProcessID: "proc-1", AppID: "app-1"}, nil
				}
				bClaims++
				if bClaims == 1 {
					return &registry.ClaimSlotResp{Pending: true, RetryAfter: 25 * time.Second}, nil
				}
				held["task-b"] = true
				return &registry.ClaimSlotResp{Granted: true, LeaseID: "lease-b", ProcessID: "proc-1", AppID: "app-1"}, nil
			}
			reg.listFn = func(_ context.Context, _ *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
				resp := &registry.ListProcessesResp{}
				for taskID := range held {
					resp.Leases = append(resp.Leases, registry.SlotLease{
						LeaseID:        "lease-" + taskID,
						OwnerActorType: task.ActorType,
						OwnerActorID:   taskID,
					})
				}
				return resp, nil
			}
			tasks := &fakeTaskClient{}
			tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
				if req.TaskID == "task-a" {
					return issue139TaskResp("task-a", req.Generation, statusA), nil
				}
				return issue139TaskResp("task-b", req.Generation, model.TaskStatusQueued), nil
			}
			tasks.bindFn = issue139AcceptingBind
			tasks.pendingFn = issue139AcceptingPendingClaim
			tasks.clearFn = issue139AcceptingClearPendingClaim
			workers := &fakeWorkerInvoker{}
			disp := &server.Dispatcher{
				Tasks:    tasks,
				Registry: reg,
				Workers:  workers,
				Clock:    func() time.Time { return now },
				Interval: 5 * time.Millisecond,
			}
			disp.TrackTask("task-a", 1)
			require.NoError(t, disp.Step(context.Background()))
			require.Len(t, workers.starts, 1)
			statusA = model.TaskStatusRunning

			disp.TrackTask("task-b", 1)
			require.NoError(t, disp.Step(context.Background()))
			require.Equal(t, 1, bClaims)

			statusA = releaseStatus
			delete(held, "task-a")
			now = now.Add(5 * time.Millisecond)
			require.NoError(t, disp.Step(context.Background()))
			require.Equal(t, 2, bClaims, "slot release via %s must wake deferred queued task before retry delay", releaseStatus)
			require.Len(t, workers.starts, 2)
		})
	}
}
