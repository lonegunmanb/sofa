package server_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
)

func newPendingClaimDispatcher(t *testing.T, now *time.Time, registryClient *fakeRegistryClient, tasks *fakeTaskClient) *server.Dispatcher {
	t.Helper()
	dispatcher := &server.Dispatcher{
		Tasks:    tasks,
		Registry: registryClient,
		Workers:  &fakeWorkerInvoker{},
		Clock:    func() time.Time { return *now },
		Interval: 5 * time.Millisecond,
	}
	dispatcher.TrackTask("t1", 1)
	return dispatcher
}

func TestIssue137DispatcherRecordsPendingClaimBeforeClaimSlot(t *testing.T) {
	now := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)
	var order []string
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return queuedTaskResponse(req.Generation), nil
	}
	tasks.pendingFn = func(context.Context, *task.RecordPendingClaimReq) (*task.RecordPendingClaimResp, error) {
		order = append(order, "record")
		return &task.RecordPendingClaimResp{Accepted: true}, nil
	}
	registryClient := &fakeRegistryClient{}
	registryClient.claimFn = func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
		order = append(order, "claim")
		return &registry.ClaimSlotResp{Pending: true, RetryAfter: time.Second}, nil
	}
	dispatcher := newPendingClaimDispatcher(t, &now, registryClient, tasks)
	workers := &fakeWorkerInvoker{}
	dispatcher.Workers = workers

	require.NoError(t, dispatcher.Step(context.Background()))
	require.Equal(t, []string{"record", "claim"}, order,
		"the task must durably record the claim key before ClaimSlot")
	require.Len(t, registryClient.claims, 1)
	require.Len(t, tasks.pendingClaims, 1)
	assert.Equal(t, task.RecordPendingClaimReq{
		TaskID:     "t1",
		Generation: 1,
		LeaseKey:   "t1|g1|a0|c1",
	}, tasks.pendingClaims[0])
	assert.Equal(t, registryClient.claims[0].LeaseKey, tasks.pendingClaims[0].LeaseKey)
	assert.Empty(t, registryClient.releases, "an accepted pending claim must not be released")
	assert.Empty(t, workers.starts)

	// A retry of the same pending claim re-records the same key idempotently.
	now = now.Add(2 * time.Second)
	require.NoError(t, dispatcher.Step(context.Background()))
	require.Len(t, registryClient.claims, 2)
	require.Len(t, tasks.pendingClaims, 2)
	assert.Equal(t, "t1|g1|a0|c1", tasks.pendingClaims[1].LeaseKey)
	assert.Equal(t, registryClient.claims[1].LeaseKey, tasks.pendingClaims[1].LeaseKey)
}

func TestIssue137DispatcherRejectedRecordPendingClaimSkipsClaimSlot(t *testing.T) {
	now := time.Date(2026, 6, 11, 0, 0, 0, 0, time.UTC)
	reject := true
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return queuedTaskResponse(req.Generation), nil
	}
	tasks.pendingFn = func(context.Context, *task.RecordPendingClaimReq) (*task.RecordPendingClaimResp, error) {
		if reject {
			return &task.RecordPendingClaimResp{Accepted: false, Reason: "task paused"}, nil
		}
		return &task.RecordPendingClaimResp{Accepted: true}, nil
	}
	registryClient := &fakeRegistryClient{}
	registryClient.claimFn = func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
		return &registry.ClaimSlotResp{Pending: true, RetryAfter: time.Second}, nil
	}
	dispatcher := newPendingClaimDispatcher(t, &now, registryClient, tasks)

	err := dispatcher.Step(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "RecordPendingClaim")
	assert.Empty(t, registryClient.claims,
		"a rejected pending claim record must never reach ClaimSlot")
	assert.Empty(t, registryClient.releases,
		"nothing was admitted to the registry, so no compensating release is needed")
	assert.Empty(t, tasks.clears, "a rejected record must not clear another owner's key")

	// Once the record is accepted the dispatcher proceeds with the same key.
	reject = false
	now = now.Add(time.Second)
	require.NoError(t, dispatcher.Step(context.Background()))
	require.Len(t, registryClient.claims, 1)
	assert.Equal(t, "t1|g1|a0|c1", registryClient.claims[0].LeaseKey)
}

func TestIssue137DispatcherPendingClaimErrorDefersWithoutClaimSlot(t *testing.T) {
	now := time.Date(2026, 6, 12, 0, 0, 0, 0, time.UTC)
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return queuedTaskResponse(req.Generation), nil
	}
	pendingCalls := 0
	tasks.pendingFn = func(context.Context, *task.RecordPendingClaimReq) (*task.RecordPendingClaimResp, error) {
		pendingCalls++
		if pendingCalls == 1 {
			return nil, errors.New("task actor unavailable")
		}
		return &task.RecordPendingClaimResp{Accepted: true}, nil
	}
	registryClient := &fakeRegistryClient{}
	registryClient.claimFn = func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
		return &registry.ClaimSlotResp{Pending: true, RetryAfter: time.Second}, nil
	}
	dispatcher := newPendingClaimDispatcher(t, &now, registryClient, tasks)

	err := dispatcher.Step(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "RecordPendingClaim")
	assert.Empty(t, registryClient.claims, "no ClaimSlot may run while recording failed")
	assert.Empty(t, registryClient.releases)

	// The retry keeps the same lease key so recording can still succeed.
	now = now.Add(time.Second)
	require.NoError(t, dispatcher.Step(context.Background()))
	require.Len(t, registryClient.claims, 1)
	assert.Equal(t, "t1|g1|a0|c1", registryClient.claims[0].LeaseKey)
	require.Len(t, tasks.pendingClaims, 2)
	assert.Equal(t, tasks.pendingClaims[0].LeaseKey, tasks.pendingClaims[1].LeaseKey)
}

func TestIssue137DispatcherAmbiguousClaimSlotKeepsDurableTaskKey(t *testing.T) {
	now := time.Date(2026, 6, 13, 0, 0, 0, 0, time.UTC)
	const key = "t1|g1|a0|c1"
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		resp := queuedTaskResponse(req.Generation)
		resp.PendingClaimKey = key
		return resp, nil
	}
	claimCalls := 0
	registryClient := &fakeRegistryClient{}
	registryClient.claimFn = func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
		claimCalls++
		if claimCalls == 1 {
			return nil, errors.New("grpc unavailable after commit")
		}
		return &registry.ClaimSlotResp{Pending: true, RetryAfter: time.Second}, nil
	}
	dispatcher := newPendingClaimDispatcher(t, &now, registryClient, tasks)

	err := dispatcher.Step(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ClaimSlot")
	require.Len(t, tasks.pendingClaims, 1)
	assert.Equal(t, key, tasks.pendingClaims[0].LeaseKey)
	assert.Empty(t, registryClient.releases,
		"an ambiguous ClaimSlot reply must keep the task-owned durable key, not release or rotate")

	now = now.Add(time.Second)
	require.NoError(t, dispatcher.Step(context.Background()))
	require.Len(t, registryClient.claims, 2)
	assert.Equal(t, key, registryClient.claims[0].LeaseKey)
	assert.Equal(t, key, registryClient.claims[1].LeaseKey)
	assert.Equal(t, key, tasks.pendingClaims[1].LeaseKey)
	assert.Empty(t, tasks.clears)
}

func TestIssue137DispatcherDefinitiveClaimRejectionClearsPendingClaim(t *testing.T) {
	now := time.Date(2026, 6, 14, 0, 0, 0, 0, time.UTC)
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return queuedTaskResponse(req.Generation), nil
	}
	rejected := true
	registryClient := &fakeRegistryClient{}
	registryClient.claimFn = func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
		if rejected {
			return &registry.ClaimSlotResp{}, nil
		}
		return &registry.ClaimSlotResp{Pending: true, RetryAfter: time.Second}, nil
	}
	dispatcher := newPendingClaimDispatcher(t, &now, registryClient, tasks)

	require.NoError(t, dispatcher.Step(context.Background()))
	require.Len(t, tasks.clears, 1)
	assert.Equal(t, task.ClearPendingClaimReq{
		TaskID:     "t1",
		Generation: 1,
		LeaseKey:   "t1|g1|a0|c1",
	}, tasks.clears[0])
	assert.Empty(t, registryClient.releases,
		"a definitive non-pending verdict needs no ReleaseSlot")

	// After a successful clear the dispatcher rotates to a fresh claim key.
	now = now.Add(time.Second)
	require.NoError(t, dispatcher.Step(context.Background()))
	require.Len(t, tasks.pendingClaims, 2)
	assert.Equal(t, "t1|g1|a0|c2", tasks.pendingClaims[1].LeaseKey)
	assert.Equal(t, "t1|g1|a0|c2", registryClient.claims[1].LeaseKey)
}

func TestIssue137DispatcherClearPendingClaimTransientErrorDefersSameKey(t *testing.T) {
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	taskPendingKey := "t1|g1|a0|c1"
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		resp := queuedTaskResponse(req.Generation)
		resp.PendingClaimKey = taskPendingKey
		return resp, nil
	}
	clearCalls := 0
	tasks.clearFn = func(context.Context, *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
		clearCalls++
		if clearCalls == 1 {
			return nil, errors.New("task actor unavailable")
		}
		taskPendingKey = ""
		return &task.ClearPendingClaimResp{Accepted: true}, nil
	}
	registryClient := &fakeRegistryClient{}
	registryClient.claimFn = func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
		return &registry.ClaimSlotResp{}, nil
	}
	dispatcher := newPendingClaimDispatcher(t, &now, registryClient, tasks)

	err := dispatcher.Step(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ClearPendingClaim")

	now = now.Add(time.Second)
	require.NoError(t, dispatcher.Step(context.Background()))
	require.Len(t, tasks.clears, 2)
	require.Len(t, registryClient.claims, 2)
	assert.Equal(t, "t1|g1|a0|c1", registryClient.claims[1].LeaseKey,
		"the claim key must not rotate until the task clears the old pending key")

	now = now.Add(time.Second)
	require.NoError(t, dispatcher.Step(context.Background()))
	require.Len(t, registryClient.claims, 3)
	assert.Equal(t, "t1|g1|a0|c2", registryClient.claims[2].LeaseKey)
	assert.Empty(t, registryClient.releases)
}

func TestIssue137DispatcherBindTransportErrorKeepsPendingKey(t *testing.T) {
	now := time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC)
	const key = "t1|g1|a0|c1"
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		resp := queuedTaskResponse(req.Generation)
		resp.PendingClaimKey = key
		return resp, nil
	}
	bindCalls := 0
	tasks.bindFn = func(_ context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error) {
		bindCalls++
		if bindCalls == 1 {
			return nil, errors.New("grpc unavailable")
		}
		return &task.BindLeaseResp{Accepted: true, Attempt: req.Attempt}, nil
	}
	registryClient := &fakeRegistryClient{}
	workers := &fakeWorkerInvoker{}
	dispatcher := newPendingClaimDispatcher(t, &now, registryClient, tasks)
	dispatcher.Workers = workers

	err := dispatcher.Step(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "BindLease")
	assert.Empty(t, registryClient.releases,
		"an ambiguous bind outcome must defer instead of releasing a possibly committed lease")
	assert.Empty(t, tasks.clears)
	assert.Empty(t, workers.starts)

	now = now.Add(time.Second)
	require.NoError(t, dispatcher.Step(context.Background()))
	require.Len(t, registryClient.claims, 2)
	assert.Equal(t, key, registryClient.claims[1].LeaseKey)
	require.Len(t, workers.starts, 1)
	assert.Equal(t, key, workers.starts[0].req.LeaseKey)
}

func TestIssue137DispatcherBindRejectionReleaseErrorKeepsTaskKey(t *testing.T) {
	now := time.Date(2026, 6, 17, 0, 0, 0, 0, time.UTC)
	const key = "t1|g1|a0|c1"
	taskPendingKey := key
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		resp := queuedTaskResponse(req.Generation)
		resp.PendingClaimKey = taskPendingKey
		return resp, nil
	}
	tasks.bindFn = func(context.Context, *task.BindLeaseReq) (*task.BindLeaseResp, error) {
		return &task.BindLeaseResp{Accepted: false, Reason: "stale attempt"}, nil
	}
	tasks.clearFn = func(context.Context, *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
		taskPendingKey = ""
		return &task.ClearPendingClaimResp{Accepted: true}, nil
	}
	releaseCalls := 0
	registryClient := &fakeRegistryClient{}
	registryClient.releaseFn = func(context.Context, *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
		releaseCalls++
		if releaseCalls == 1 {
			return nil, errors.New("registry unavailable")
		}
		return &registry.ReleaseSlotResp{Released: true}, nil
	}
	dispatcher := newPendingClaimDispatcher(t, &now, registryClient, tasks)

	err := dispatcher.Step(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stale attempt")
	assert.Contains(t, err.Error(), "ReleaseSlot")
	assert.Empty(t, tasks.clears,
		"a failed release must keep the task-owned pending key for durable pause/cancel release")

	now = now.Add(time.Second)
	err = dispatcher.Step(context.Background())
	require.Error(t, err)
	require.Len(t, registryClient.claims, 2)
	assert.Equal(t, key, registryClient.claims[1].LeaseKey,
		"the key must not rotate while the registry lease is still unreleased")
	require.Len(t, registryClient.releases, 2)
	require.Len(t, tasks.clears, 1)
	assert.Equal(t, key, tasks.clears[0].LeaseKey)

	now = now.Add(time.Second)
	err = dispatcher.Step(context.Background())
	require.Error(t, err)
	require.Len(t, registryClient.claims, 3)
	assert.Equal(t, "t1|g1|a0|c2", registryClient.claims[2].LeaseKey,
		"after release and clear succeed the dispatcher rotates to a fresh key")
}

func TestIssue137DispatcherBindRejectionClearErrorDefersSameKey(t *testing.T) {
	now := time.Date(2026, 6, 18, 0, 0, 0, 0, time.UTC)
	const key = "t1|g1|a0|c1"
	taskPendingKey := key
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		resp := queuedTaskResponse(req.Generation)
		resp.PendingClaimKey = taskPendingKey
		return resp, nil
	}
	tasks.bindFn = func(context.Context, *task.BindLeaseReq) (*task.BindLeaseResp, error) {
		return &task.BindLeaseResp{Accepted: false, Reason: "stale attempt"}, nil
	}
	clearCalls := 0
	tasks.clearFn = func(context.Context, *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
		clearCalls++
		if clearCalls == 1 {
			return nil, errors.New("task actor unavailable")
		}
		taskPendingKey = ""
		return &task.ClearPendingClaimResp{Accepted: true}, nil
	}
	registryClient := &fakeRegistryClient{}
	dispatcher := newPendingClaimDispatcher(t, &now, registryClient, tasks)

	err := dispatcher.Step(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ClearPendingClaim")
	require.Len(t, registryClient.releases, 1)

	now = now.Add(time.Second)
	err = dispatcher.Step(context.Background())
	require.Error(t, err)
	require.Len(t, registryClient.claims, 2)
	assert.Equal(t, key, registryClient.claims[1].LeaseKey)

	now = now.Add(time.Second)
	err = dispatcher.Step(context.Background())
	require.Error(t, err)
	require.Len(t, registryClient.claims, 3)
	assert.Equal(t, "t1|g1|a0|c2", registryClient.claims[2].LeaseKey)
	assert.Equal(t, model.TaskStatusQueued, queuedTaskResponse(1).Status)
}
