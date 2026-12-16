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
		assert.Equal(t, registry.TaskKindWorker, claim.TaskKind)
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
	assert.Equal(t, registry.TaskKindWorker, claim.TaskKind)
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
