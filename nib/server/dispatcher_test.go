package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
)

func queuedTaskResponse(generation uint64) *task.GetTaskResp {
	return &task.GetTaskResp{
		Found:      true,
		Generation: generation,
		Status:     model.TaskStatusQueued,
		Spec: model.TaskSpec{
			TaskID:     "t1",
			Generation: generation,
			Executor:   "demo.exec",
			Owner:      model.OwnerRef{ID: "run-1", SubID: "node-1"},
		},
	}
}

func TestDispatcherPendingClaimKeyStableAndFreshAfterRejection(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	originalIssuedAt := now

	claimCalls := 0
	registryClient := &fakeRegistryClient{}
	registryClient.claimFn = func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
		claimCalls++
		switch claimCalls {
		case 1, 2:
			return &registry.ClaimSlotResp{Pending: true, RetryAfter: 10 * time.Millisecond}, nil
		case 3:
			return &registry.ClaimSlotResp{}, nil
		default:
			return &registry.ClaimSlotResp{Pending: true}, nil
		}
	}
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return queuedTaskResponse(req.Generation), nil
	}
	dispatcher := &server.Dispatcher{
		Tasks:    tasks,
		Registry: registryClient,
		Workers:  &fakeWorkerInvoker{},
		Clock:    func() time.Time { return now },
		Interval: 5 * time.Millisecond,
	}
	dispatcher.TrackTask("t1", 1)

	require.NoError(t, dispatcher.Step(context.Background()))
	require.NoError(t, dispatcher.Step(context.Background()))
	now = now.Add(time.Second)
	require.NoError(t, dispatcher.Step(context.Background()))
	require.NoError(t, dispatcher.Step(context.Background()))
	now = now.Add(time.Second)
	require.NoError(t, dispatcher.Step(context.Background()))
	now = now.Add(time.Second)
	require.NoError(t, dispatcher.Step(context.Background()))

	require.Len(t, registryClient.claims, 4)
	assert.Equal(t, "t1|g1|a0|c1", registryClient.claims[0].LeaseKey)
	assert.Equal(t, "t1|g1|a0|c1", registryClient.claims[1].LeaseKey)
	assert.Equal(t, "t1|g1|a0|c1", registryClient.claims[2].LeaseKey)
	assert.Equal(t, "t1|g1|a0|c2", registryClient.claims[3].LeaseKey)
	assert.Equal(t, originalIssuedAt, registryClient.claims[0].IssuedAt)
	assert.Equal(t, originalIssuedAt, registryClient.claims[1].IssuedAt, "a pending retry must keep the same IssuedAt")
	assert.Equal(t, originalIssuedAt, registryClient.claims[2].IssuedAt, "a pending retry must keep the same IssuedAt")
	assert.Equal(t, now, registryClient.claims[3].IssuedAt, "a fresh ClaimKey must carry a fresh IssuedAt")
	for _, claim := range registryClient.claims {
		assert.Equal(t, task.ActorType, claim.OwnerActorType)
		assert.Equal(t, "t1", claim.OwnerActorID)
		assert.Equal(t, "demo.exec", claim.Executor)
		assert.Equal(t, "run-1", claim.RunID)
		assert.Equal(t, "node-1", claim.NodeAddr)
		assert.Equal(t, "task", claim.TaskKind)
	}
}

func TestDispatcherBindRejectReleasesAndRetriesWithFreshKey(t *testing.T) {
	now := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return queuedTaskResponse(req.Generation), nil
	}
	tasks.bindFn = func(context.Context, *task.BindLeaseReq) (*task.BindLeaseResp, error) {
		return &task.BindLeaseResp{Accepted: false, Reason: "stale attempt"}, nil
	}
	registryClient := &fakeRegistryClient{}
	workers := &fakeWorkerInvoker{}
	dispatcher := &server.Dispatcher{
		Tasks:    tasks,
		Registry: registryClient,
		Workers:  workers,
		Clock:    func() time.Time { return now },
		Interval: 5 * time.Millisecond,
	}
	dispatcher.TrackTask("t1", 1)

	err := dispatcher.Step(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stale attempt")
	require.Len(t, registryClient.releases, 1)
	assert.Equal(t, "lease-1", registryClient.releases[0].LeaseID)
	assert.Equal(t, "t1|g1|a0|c1", registryClient.releases[0].LeaseKey)
	assert.Empty(t, workers.starts)

	now = now.Add(time.Second)
	retryIssuedAt := now
	err = dispatcher.Step(context.Background())
	require.Error(t, err)
	require.Len(t, registryClient.claims, 2)
	assert.Equal(t, "t1|g1|a0|c2", registryClient.claims[1].LeaseKey)
	assert.Equal(t, retryIssuedAt, registryClient.claims[1].IssuedAt)
	require.Len(t, registryClient.releases, 2)
}

func TestDispatcherStartTaskFailureReportsSuspectAndReleases(t *testing.T) {
	now := time.Date(2026, 6, 3, 0, 0, 0, 0, time.UTC)
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return queuedTaskResponse(req.Generation), nil
	}
	tasks.bindFn = func(context.Context, *task.BindLeaseReq) (*task.BindLeaseResp, error) {
		return &task.BindLeaseResp{Accepted: true, Attempt: 7}, nil
	}
	workers := &fakeWorkerInvoker{}
	workers.startFn = func(context.Context, string, *worker.StartTaskReq) (*worker.StartTaskResp, error) {
		return &worker.StartTaskResp{Accepted: false, Reason: "capacity exhausted"}, nil
	}
	registryClient := &fakeRegistryClient{}
	dispatcher := &server.Dispatcher{
		Tasks:    tasks,
		Registry: registryClient,
		Workers:  workers,
		Clock:    func() time.Time { return now },
		Interval: 5 * time.Millisecond,
	}
	dispatcher.TrackTask("t1", 1)

	err := dispatcher.Step(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "capacity exhausted")
	require.Len(t, workers.starts, 1)
	assert.Equal(t, uint64(7), workers.starts[0].req.Attempt)
	assert.Equal(t, "proc-1", workers.starts[0].req.ProcessID)
	require.Len(t, registryClient.suspects, 1)
	assert.Equal(t, "proc-1", registryClient.suspects[0].ProcessID)
	assert.Contains(t, registryClient.suspects[0].Reason, "capacity exhausted")
	require.Len(t, tasks.deads, 1)
	assert.Equal(t, "lease-1", tasks.deads[0].LeaseID)
	assert.Equal(t, "t1|g1|a0|c1", tasks.deads[0].LeaseKey)
	assert.Contains(t, tasks.deads[0].Reason, "capacity exhausted")
	require.Len(t, registryClient.releases, 1)
}

func TestDispatcherStartTaskErrorAlsoReportsSuspect(t *testing.T) {
	now := time.Date(2026, 6, 4, 0, 0, 0, 0, time.UTC)
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return queuedTaskResponse(req.Generation), nil
	}
	workers := &fakeWorkerInvoker{}
	workers.startFn = func(context.Context, string, *worker.StartTaskReq) (*worker.StartTaskResp, error) {
		return nil, errors.New("worker unreachable")
	}
	registryClient := &fakeRegistryClient{}
	dispatcher := &server.Dispatcher{
		Tasks:    tasks,
		Registry: registryClient,
		Workers:  workers,
		Clock:    fixedClock(now),
		Interval: 5 * time.Millisecond,
	}
	dispatcher.TrackTask("t1", 1)

	err := dispatcher.Step(context.Background())
	require.Error(t, err)
	require.Len(t, registryClient.suspects, 1)
	assert.Contains(t, registryClient.suspects[0].Reason, "worker unreachable")
	require.Len(t, registryClient.releases, 1)
}

func TestDispatcherDispatchesWithClaimMappingAndBindAttempt(t *testing.T) {
	now := time.Date(2026, 6, 5, 0, 0, 0, 0, time.UTC)
	taskResp := &task.GetTaskResp{
		Found:             true,
		Generation:        4,
		Status:            model.TaskStatusQueued,
		Attempt:           2,
		CheckpointSeq:     5,
		CheckpointDigest:  "checkpoint-digest",
		CheckpointBlobKey: "checkpoint-key",
		DecisionAnswer:    json.RawMessage(`{"choice":"yes"}`),
		Spec: model.TaskSpec{
			TaskID:     "t1",
			Generation: 4,
			Executor:   "demo.exec",
			Owner:      model.OwnerRef{ID: "run-9", SubID: "node-2"},
			Resources: model.ResourceRequest{
				MilliCPU:     1500,
				MemoryBytes:  2 << 30,
				GPUCount:     1,
				Architecture: "arm64",
				HostOnly:     true,
				Tolerations:  []string{"gpu:a100"},
				Affinities: []model.Affinity{
					{Attribute: "zone", Value: "us", Weight: 50},
					{Attribute: "gpu", Weight: 10},
					{Attribute: "ignored", Value: "x", Weight: 0},
				},
			},
		},
	}
	tasks := &fakeTaskClient{}
	tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return taskResp, nil
	}
	tasks.bindFn = func(context.Context, *task.BindLeaseReq) (*task.BindLeaseResp, error) {
		return &task.BindLeaseResp{Accepted: true, Attempt: 3}, nil
	}
	registryClient := &fakeRegistryClient{}
	registryClient.claimFn = func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
		return &registry.ClaimSlotResp{
			Granted:   true,
			LeaseID:   "lease-9",
			ProcessID: "proc-9",
			AppID:     "app-9",
		}, nil
	}
	workers := &fakeWorkerInvoker{}
	dispatcher := &server.Dispatcher{
		Tasks:    tasks,
		Registry: registryClient,
		Workers:  workers,
		Clock:    fixedClock(now),
		Interval: 5 * time.Millisecond,
	}
	dispatcher.TrackTask("t1", 4)

	require.NoError(t, dispatcher.Step(context.Background()))

	require.Len(t, registryClient.claims, 1)
	claim := registryClient.claims[0]
	assert.Equal(t, "t1|g4|a2|c1", claim.LeaseKey)
	assert.Equal(t, "arm64", claim.RequiredArch)
	assert.True(t, claim.RequireHostSandbox)
	assert.Equal(t, "demo.exec", claim.Executor)
	assert.Equal(t, "run-9", claim.RunID)
	assert.Equal(t, "node-2", claim.NodeAddr)
	assert.Equal(t, int64(1500), claim.MilliCPU)
	assert.Equal(t, uint64(2<<30), claim.MemoryBytes)
	assert.Equal(t, []string{"gpu:a100"}, claim.Tolerations)
	assert.Equal(t, "task", claim.TaskKind)
	require.Len(t, claim.RequestedDevices, 1)
	assert.Equal(t, "gpu", claim.RequestedDevices[0].Name)
	assert.Equal(t, 1, claim.RequestedDevices[0].Count)
	require.Len(t, claim.Affinities, 2)
	assert.Equal(t, "zone", claim.Affinities[0].LTarget)
	assert.Equal(t, "=", claim.Affinities[0].Operand)
	assert.Equal(t, "us", claim.Affinities[0].RTarget)
	assert.Equal(t, 50, claim.Affinities[0].Weight)
	assert.Equal(t, "gpu", claim.Affinities[1].LTarget)
	assert.Equal(t, "is_set", claim.Affinities[1].Operand)
	assert.Equal(t, 10, claim.Affinities[1].Weight)

	require.Len(t, tasks.binds, 1)
	bind := tasks.binds[0]
	assert.Equal(t, "t1", bind.TaskID)
	assert.Equal(t, uint64(4), bind.Generation)
	assert.Equal(t, uint64(2), bind.Attempt)
	assert.Equal(t, "lease-9", bind.LeaseID)
	assert.Equal(t, "t1|g4|a2|c1", bind.LeaseKey)
	assert.Equal(t, "proc-9", bind.ProcessID)
	assert.Equal(t, "app-9", bind.AppID)

	require.Len(t, workers.starts, 1)
	start := workers.starts[0]
	assert.Equal(t, "app-9", start.appID)
	assert.Equal(t, "t1", start.req.TaskID)
	assert.Equal(t, uint64(4), start.req.Generation)
	assert.Equal(t, uint64(3), start.req.Attempt)
	assert.Equal(t, "lease-9", start.req.LeaseID)
	assert.Equal(t, "t1|g4|a2|c1", start.req.LeaseKey)
	assert.Equal(t, "proc-9", start.req.ProcessID)
	assert.Equal(t, uint64(5), start.req.CheckpointSeq)
	assert.Equal(t, "checkpoint-digest", start.req.CheckpointDigest)
	assert.Equal(t, "checkpoint-key", start.req.CheckpointBlobKey)
	assert.JSONEq(t, `{"choice":"yes"}`, string(start.req.DecisionAnswer))
	assert.Empty(t, registryClient.suspects)
	assert.Empty(t, registryClient.releases)
}

func TestDispatcherDropsTerminalTasksAndDefersNonQueued(t *testing.T) {
	now := time.Date(2026, 6, 6, 0, 0, 0, 0, time.UTC)
	status := model.TaskStatusSucceeded
	tasks := &fakeTaskClient{}
	tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{
			Found:      true,
			Generation: 1,
			Status:     status,
			Spec:       model.TaskSpec{TaskID: "t1", Executor: "demo.exec"},
		}, nil
	}
	registryClient := &fakeRegistryClient{}
	dispatcher := &server.Dispatcher{
		Tasks:    tasks,
		Registry: registryClient,
		Workers:  &fakeWorkerInvoker{},
		Clock:    fixedClock(now),
		Interval: 5 * time.Millisecond,
	}
	dispatcher.TrackTask("t1", 1)
	require.NoError(t, dispatcher.Step(context.Background()))
	assert.Empty(t, registryClient.claims)

	status = model.TaskStatusRunning
	dispatcher.TrackTask("t2", 1)
	require.NoError(t, dispatcher.Step(context.Background()))
	assert.Empty(t, registryClient.claims)
}

func TestDispatcherValidationErrors(t *testing.T) {
	dispatcher := &server.Dispatcher{}
	err := dispatcher.Step(context.Background())
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "task client"))

	dispatcher.Tasks = &fakeTaskClient{}
	err = dispatcher.Step(context.Background())
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "registry client"))
}

// TestDispatcherStartTaskFailureUnbindsLaunchingTaskAndRequeues verifies issue #123:
// when StartTask fails after BindLease succeeds, Dispatcher notifies TaskActor via WorkerDead
// so the real TaskActor domain transitions LAUNCHING -> PAUSING -> QUEUED (Attempt++) and
// re-dispatches on the next step instead of remaining stranded in LAUNCHING.
func TestDispatcherStartTaskFailureUnbindsLaunchingTaskAndRequeues(t *testing.T) {
	now := time.Date(2026, 6, 7, 0, 0, 0, 0, time.UTC)
	st := taskdomain.NewState()
	owner := model.OwnerRef{Namespace: "sofa", Kind: "run", ID: "run-1", SubID: "worker.s002"}
	taskID := model.TaskID(owner, 1)
	submitVerdict, submitResp := taskdomain.Submit(&st, &task.SubmitTaskReq{
		Spec: model.TaskSpec{
			TaskID:     taskID,
			Generation: 1,
			Executor:   "demo.exec",
			Owner:      owner,
		},
		IssuedAt:       now,
		SubmitDeadline: now.Add(time.Minute),
	}, now)
	require.Equal(t, taskdomain.SubmitAccepted, submitVerdict, "submit reason: %+v", submitResp)

	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return taskdomain.Project(st, *req), nil
	}
	tasks.bindFn = func(_ context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error) {
		_, resp := taskdomain.BindLease(&st, req, now)
		return resp, nil
	}
	tasks.deadFn = func(_ context.Context, _ string, req *task.WorkerDeadReq) (*task.WorkerDeadResp, error) {
		_, resp, _ := taskdomain.WorkerDead(&st, req, now)
		return resp, nil
	}

	registryClient := &fakeRegistryClient{}
	claimCount := 0
	registryClient.claimFn = func(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
		claimCount++
		return &registry.ClaimSlotResp{
			Granted:   true,
			LeaseID:   "lease-" + string(rune('0'+claimCount)),
			ProcessID: "proc-1",
			AppID:     "worker-1",
		}, nil
	}
	registryClient.releaseFn = func(_ context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
		// Simulate ProcessRegistryActor ClosedClaims confirmation back to TaskActor.
		if len(st.PendingReleases) > 0 {
			_, _ = taskdomain.ConfirmRelease(&st, &task.ConfirmReleaseReq{
				TaskID:      taskID,
				Generation:  1,
				LeaseID:     req.LeaseID,
				LeaseKey:    req.LeaseKey,
				Closed:      true,
				ConfirmedAt: now,
			}, now)
		}
		return &registry.ReleaseSlotResp{Released: true}, nil
	}

	workers := &fakeWorkerInvoker{}
	startAttempt := 0
	workers.startFn = func(context.Context, string, *worker.StartTaskReq) (*worker.StartTaskResp, error) {
		startAttempt++
		if startAttempt == 1 {
			return &worker.StartTaskResp{Accepted: false, Reason: "worker at max concurrency"}, nil
		}
		return &worker.StartTaskResp{Accepted: true, ProcessID: "proc-1"}, nil
	}

	dispatcher := &server.Dispatcher{
		Tasks:    tasks,
		Registry: registryClient,
		Workers:  workers,
		Clock:    func() time.Time { return now },
		Interval: 5 * time.Millisecond,
	}
	dispatcher.TrackTask(taskID, 1)

	// Step 1: BindLease succeeds (LAUNCHING), StartTask fails -> WorkerDead + ReleaseSlot -> QUEUED (Attempt 2).
	err := dispatcher.Step(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "max concurrency")
	require.Equal(t, model.TaskStatusQueued, st.Task.Status, "TaskActor must not remain stuck in LAUNCHING")
	assert.Equal(t, uint64(2), st.Task.Attempt)
	assert.Empty(t, st.Task.LeaseID)

	// Step 2: After retry interval, Dispatcher claims a new lease and StartTask succeeds on Attempt 2.
	now = now.Add(10 * time.Millisecond)
	require.NoError(t, dispatcher.Step(context.Background()))
	require.Equal(t, model.TaskStatusLaunching, st.Task.Status)
	assert.Equal(t, uint64(2), st.Task.Attempt)
	assert.Equal(t, "lease-2", st.Task.LeaseID)
	require.Len(t, workers.starts, 2)
	assert.Equal(t, uint64(2), workers.starts[1].req.Attempt)
}

// TestDispatcherRecoversStuckLaunchingTaskAfterLaunchTimeout proves that even if a task is
// already stranded in LAUNCHING (e.g. dispatcher crash between BindLease and StartTask),
// Dispatcher rolls back the lease once LaunchTimeout elapses without StartExecution.
func TestDispatcherRecoversStuckLaunchingTaskAfterLaunchTimeout(t *testing.T) {
	now := time.Date(2026, 6, 8, 0, 0, 0, 0, time.UTC)
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{
			Found:      true,
			Generation: req.Generation,
			Attempt:    1,
			Status:     model.TaskStatusLaunching,
			LeaseID:    "lease-stuck",
			LeaseKey:   "t1|g1|a0|c1",
			ProcessID:  "proc-1",
			AppID:      "worker-1",
			Spec:       model.TaskSpec{TaskID: "t1", Generation: req.Generation, Executor: "demo.exec"},
		}, nil
	}
	registryClient := &fakeRegistryClient{}
	dispatcher := &server.Dispatcher{
		Tasks:         tasks,
		Registry:      registryClient,
		Workers:       &fakeWorkerInvoker{},
		Clock:         func() time.Time { return now },
		Interval:      5 * time.Millisecond,
		LaunchTimeout: 30 * time.Second,
	}
	dispatcher.TrackTask("t1", 1)

	// First observation starts the launch timer; no rollback yet.
	require.NoError(t, dispatcher.Step(context.Background()))
	assert.Empty(t, tasks.deads)
	assert.Empty(t, registryClient.releases)

	// Before LaunchTimeout elapses, still no rollback.
	now = now.Add(29 * time.Second)
	require.NoError(t, dispatcher.Step(context.Background()))
	assert.Empty(t, tasks.deads)
	assert.Empty(t, registryClient.releases)

	// Once LaunchTimeout elapses, Dispatcher rolls back via WorkerDead + ReleaseSlot.
	now = now.Add(2 * time.Second)
	require.NoError(t, dispatcher.Step(context.Background()))
	require.Len(t, tasks.deads, 1)
	assert.Equal(t, "lease-stuck", tasks.deads[0].LeaseID)
	assert.Equal(t, "t1|g1|a0|c1", tasks.deads[0].LeaseKey)
	assert.Contains(t, tasks.deads[0].Reason, "launch timeout exceeded")
	require.Len(t, registryClient.releases, 1)
	assert.Equal(t, "lease-stuck", registryClient.releases[0].LeaseID)
}

func TestDispatcherDoesNotLaunchQueuedTaskWhileGlobalEstopLatchActive(t *testing.T) {
	now := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return queuedTaskResponse(req.Generation), nil
	}
	tasks.clearFn = func(_ context.Context, req *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
		return &task.ClearPendingClaimResp{Accepted: true}, nil
	}
	registryClient := &fakeRegistryClient{}
	registryClient.claimFn = func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
		return &registry.ClaimSlotResp{Granted: false, Reason: "global emergency stop active"}, nil
	}
	workers := &fakeWorkerInvoker{}
	dispatcher := &server.Dispatcher{
		Tasks:    tasks,
		Registry: registryClient,
		Workers:  workers,
		Clock:    func() time.Time { return now },
		Interval: 5 * time.Millisecond,
	}
	dispatcher.TrackTask("t1", 1)

	require.NoError(t, dispatcher.Step(context.Background()))
	require.Len(t, registryClient.claims, 1)
	assert.Empty(t, workers.starts, "a queued task must not launch after the registry E-Stop latch rejects its claim")
	require.Len(t, tasks.clears, 1, "the rejected claim's pending key must be cleared so no lease stays owned")
	assert.Equal(t, "t1|g1|a0|c1", tasks.clears[0].LeaseKey)
}

func TestDispatcherForwardsExecutorSourceOnClaimAndRetry(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, source string }{
		{name: "static"},
		{name: "dynamic", source: "plugins.example.org/team/executor"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
			tasks := &fakeTaskClient{getFn: func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
				response := queuedTaskResponse(req.Generation)
				if tc.source != "" {
					ref := slice303bServerPluginRef(tc.source)
					response.Spec.ExecutorRef = &ref
				}
				return response, nil
			}}
			workers := &fakeWorkerInvoker{}
			registryClient := &fakeRegistryClient{claimFn: func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
				return &registry.ClaimSlotResp{Pending: true, RetryAfter: 10 * time.Millisecond}, nil
			}}
			dispatcher := &server.Dispatcher{
				Tasks: tasks, Registry: registryClient, Workers: workers,
				Clock: func() time.Time { return now }, Interval: 5 * time.Millisecond,
			}
			dispatcher.TrackTask("t1", 1)
			require.NoError(t, dispatcher.Step(context.Background()))
			now = now.Add(time.Second)
			require.NoError(t, dispatcher.Step(context.Background()))

			require.Len(t, registryClient.claims, 2)
			first, retry := registryClient.claims[0], registryClient.claims[1]
			require.Equal(t, "t1|g1|a0|c1", first.LeaseKey)
			require.Equal(t, first.LeaseKey, retry.LeaseKey)
			require.Equal(t, "demo.exec", first.Executor)
			require.Equal(t, first.Executor, retry.Executor)
			require.Equal(t, tc.source, first.ExecutorSource)
			require.Equal(t, tc.source, retry.ExecutorSource)
		})
	}
}

// Keep legacy runtime coverage outside the pure registry domain package.
func TestLegacyRegistryDynamicExecutorPlacement(t *testing.T) {
	const sourcePrefix = "plugins.example.org/team"
	for _, tc := range []struct{ name, source, wantWorker string }{
		{name: "matching source", source: sourcePrefix + "/executor", wantWorker: "B"},
		{name: "wrong source", source: sourcePrefix + "-other/executor"},
		{name: "static fallback", wantWorker: "A"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
			a := registry.NewProcessRegistryActor(registry.Options{
				Clock: func() time.Time { return now },
				Now:   func() time.Time { return now },
			})
			sm := actorrt.NewMemStateManager()
			a.SetID(registry.GlobalActorID)
			a.SetStateManager(sm)
			for _, req := range []*registry.RegisterProcessReq{
				{ProcessID: "A", AppID: "app-A", SupportedExecutors: []string{"legacy.exec"}},
				{ProcessID: "B", AppID: "app-B", SupportedExecutors: []string{"warmup.exec"}, AllowedExecutorSources: []string{sourcePrefix}},
			} {
				req.MaxConcurrency = 1
				req.TotalMilliCPU, req.AllocatableMilliCPU = 8000, 8000
				req.TotalMemoryBytes, req.AllocatableMemoryBytes = 16<<30, 16<<30
				resp, err := a.RegisterProcess(ctx, req)
				require.NoError(t, err)
				require.True(t, resp.Registered)
				require.Equal(t, registry.StatusHealthy, resp.Status)
			}
			a.SetStateManager(sm.SimulateDeactivate())
			before, err := a.ListProcesses(ctx, &registry.ListProcessesReq{})
			require.NoError(t, err)
			require.Len(t, before.Processes, 2)
			require.Empty(t, before.Leases)
			require.Equal(t, []string{"legacy.exec"}, before.Processes[0].SupportedExecutors)
			require.Equal(t, []string{"warmup.exec"}, before.Processes[1].SupportedExecutors)

			req := &registry.ClaimSlotReq{
				LeaseKey: "legacy-actor-claim", OwnerActorType: "TaskActor", OwnerActorID: "task-1",
				RunID: "run-1", MilliCPU: 1000, MemoryBytes: 64 << 20,
				Executor: "legacy.exec", ExecutorSource: tc.source, IssuedAt: now,
			}
			resp, err := a.ClaimSlot(ctx, req)
			require.NoError(t, err)
			require.NotNil(t, resp)
			a.SetStateManager(sm.SimulateDeactivate())
			after, err := a.ListProcesses(ctx, &registry.ListProcessesReq{})
			require.NoError(t, err)
			if tc.wantWorker == "" {
				require.False(t, resp.Granted)
				require.Equal(t, registry.PlacementRejections{UnsupportedExecutor: 2}, resp.Rejections)
				require.Empty(t, after.Leases)
				return
			}
			require.True(t, resp.Granted)
			require.Equal(t, tc.wantWorker, resp.ProcessID)
			require.Len(t, after.Leases, 1)
			require.Equal(t, resp.LeaseID, after.Leases[0].LeaseID)
			require.Equal(t, req.LeaseKey, after.Leases[0].LeaseKey)
			require.Equal(t, tc.wantWorker, after.Leases[0].ProcessID)
		})
	}
}

func TestSlice303bNoQueueProbeAfterSourceRefreshKeepsDrainParity(t *testing.T) {
	r := newStage15Rig(t, stage15RigConfig{})
	ctx := t.Context()
	worker := &registry.RegisterProcessReq{
		ProcessID: "dynamic-worker", AppID: "dynamic-app", MaxConcurrency: 1,
		TotalMilliCPU: 8000, AllocatableMilliCPU: 8000,
		TotalMemoryBytes: 8 << 30, AllocatableMemoryBytes: 8 << 30,
		SupportedExecutors:     []string{"legacy.exec"},
		AllowedExecutorSources: []string{"plugins.example.org/team"},
	}
	_, err := r.regActor.RegisterProcess(ctx, worker)
	require.NoError(t, err)
	claim := func(key string) *registry.ClaimSlotReq {
		return &registry.ClaimSlotReq{
			LeaseKey: key, OwnerActorType: "TaskActor", OwnerActorID: key,
			RunID: key, IssuedAt: r.now(), Executor: "legacy.exec",
		}
	}
	filled, err := r.regActor.ClaimSlot(ctx, claim("fill"))
	require.NoError(t, err)
	require.True(t, filled.Granted)
	waiting := claim("dynamic-waiter")
	waiting.ExecutorSource = "plugins.example.org/team/executor"
	queued, err := r.regActor.ClaimSlot(ctx, waiting)
	require.NoError(t, err)
	require.True(t, queued.Pending)
	require.Equal(t, worker.ProcessID, r.listProcesses().ActiveDrain.TargetProcessID)
	worker.AllowedExecutorSources = []string{"plugins.example.org/other"}
	_, err = r.regActor.RegisterProcess(ctx, worker)
	require.NoError(t, err)
	probe := claim("poll")
	probe.NoQueue = true
	probe.TaskKind = "poll_trap"
	result, err := r.regActor.ClaimSlot(ctx, probe)
	require.NoError(t, err, "a busy worker should return ordinary no fit after the refresh")
	require.False(t, result.Granted)
	require.False(t, result.Pending)
	require.Len(t, r.listProcesses().PendingQueue, 1)
}

func TestSlice303bPendingDynamicDrainRetargetsAfterRefresh(t *testing.T) {
	r := newStage15Rig(t, stage15RigConfig{})
	ctx := t.Context()
	prefix := "plugins.example.org/team"
	register := func(id string, allow []string) {
		t.Helper()
		_, err := r.regActor.RegisterProcess(ctx, &registry.RegisterProcessReq{
			ProcessID: id, AppID: "app-" + id, MaxConcurrency: 1,
			TotalMilliCPU: 8000, AllocatableMilliCPU: 8000,
			TotalMemoryBytes: 8 << 30, AllocatableMemoryBytes: 8 << 30,
			SupportedExecutors: []string{"exec." + id}, AllowedExecutorSources: allow,
		})
		require.NoError(t, err)
	}
	request := func(key, exec string) *registry.ClaimSlotReq {
		return &registry.ClaimSlotReq{LeaseKey: key, OwnerActorType: "TaskActor",
			OwnerActorID: key, RunID: key, IssuedAt: r.now(), Executor: exec}
	}
	register("A", []string{prefix})
	register("B", []string{prefix})
	for _, id := range []string{"A", "B"} {
		got, err := r.regActor.ClaimSlot(ctx, request("fill-"+id, "exec."+id))
		require.NoError(t, err)
		require.True(t, got.Granted)
		require.Equal(t, id, got.ProcessID)
	}
	job := request("waiting", "logical.exec")
	job.ExecutorSource = prefix + "/executor"
	got, err := r.regActor.ClaimSlot(ctx, job)
	require.NoError(t, err)
	require.True(t, got.Pending)
	before := r.listProcesses().ActiveDrain
	require.NotNil(t, before)
	remain := "A"
	if before.TargetProcessID == remain {
		remain = "B"
	}
	register(before.TargetProcessID, []string{"plugins.example.org/other"})
	got, err = r.regActor.ClaimSlot(ctx, job)
	require.NoError(t, err, "retry should keep waiting without a domain/control parity failure")
	require.True(t, got.Pending)
	after := r.listProcesses().ActiveDrain
	if after == nil {
		got, err = r.regActor.ClaimSlot(ctx, job)
		require.NoError(t, err)
		require.True(t, got.Pending)
		after = r.listProcesses().ActiveDrain
	}
	require.NotNil(t, after)
	require.Equal(t, remain, after.TargetProcessID)
}
