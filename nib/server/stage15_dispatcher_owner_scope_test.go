package server_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
)

func newStage15RealRegistryRig(
	t *testing.T, clock func() time.Time, maxConcurrency int,
) (*genregistry.ProcessRegistryActor, *actorrt.MemStateManager) {
	t.Helper()
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	reg := genregistry.NewProcessRegistryActor(genregistry.Options{
		Clock: clock,
		Now:   clock,
	})
	reg.SetID(registry.GlobalActorID)
	reg.SetStateManager(sm)
	_, err := reg.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:              "w1",
		AppID:                  "app-w1",
		MaxConcurrency:         maxConcurrency,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 << 30,
		SupportedExecutors:     []string{"demo.exec"},
	})
	require.NoError(t, err)
	return reg, sm
}

func stage15QueuedTaskState(
	t *testing.T, owner model.OwnerRef, taskID string, generation uint64, now time.Time,
) *taskdomain.State {
	t.Helper()
	state := taskdomain.NewState()
	verdict, resp := taskdomain.Submit(&state, &task.SubmitTaskReq{
		Spec: model.TaskSpec{
			TaskID:     taskID,
			Owner:      owner,
			Executor:   "demo.exec",
			Generation: generation,
		},
		IssuedAt:       now.Add(-time.Minute),
		SubmitDeadline: now.Add(10 * time.Minute),
	}, now)
	require.Equal(t, taskdomain.SubmitAccepted, verdict, "%+v", resp)
	return &state
}

func stage15DispatcherForTask(
	t *testing.T, reg server.RegistryClient, state *taskdomain.State,
	taskID string, generation uint64, now *time.Time, workers *fakeWorkerInvoker,
) (*server.Dispatcher, *fakeTaskClient) {
	t.Helper()
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		if req.TaskID != taskID {
			return &task.GetTaskResp{Found: false}, nil
		}
		return taskdomain.Project(*state, *req), nil
	}
	dispatcher := &server.Dispatcher{
		Tasks:    tasks,
		Registry: reg,
		Workers:  workers,
		Clock:    func() time.Time { return *now },
		Interval: 5 * time.Millisecond,
	}
	dispatcher.TrackTask(taskID, generation)
	return dispatcher, tasks
}

func loadStage15ServerEnvelope(
	t *testing.T, ctx context.Context, sm *actorrt.MemStateManager,
) actorrt.PersistedEnvelope[genregistry.RegistryCtrl, genregistry.RegistryDomain] {
	t.Helper()
	var env actorrt.PersistedEnvelope[genregistry.RegistryCtrl, genregistry.RegistryDomain]
	require.NoError(t, sm.Get(ctx, actorrt.KeyActorEnvelope, &env))
	return env
}

func TestStage15Server_DispatcherRealRegistryEmptySubIDOwnerRetiresDelayedGeneration(t *testing.T) {
	now := time.Date(2026, 6, 24, 1, 0, 0, 0, time.UTC)
	ctx := context.Background()
	clock := func() time.Time { return now }
	reg, sm := newStage15RealRegistryRig(t, clock, 1)

	owner := model.OwnerRef{Namespace: "nib", Kind: "demo", ID: "obj-empty-sub"}
	require.NoError(t, owner.Validate())
	g6ID := model.TaskID(owner, 6)
	g3ID := model.TaskID(owner, 3)
	require.NotEqual(t, g6ID, g3ID)

	g6State := stage15QueuedTaskState(t, owner, g6ID, 6, now)
	g6Workers := &fakeWorkerInvoker{}
	g6Dispatcher, _ := stage15DispatcherForTask(t, reg, g6State, g6ID, 6, &now, g6Workers)
	require.NoError(t, g6Dispatcher.Step(ctx))
	require.Len(t, g6Workers.starts, 1, "generation-6 must launch through the real registry")

	list, err := reg.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, list.Leases, 1)
	_, err = reg.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: list.Leases[0].LeaseID})
	require.NoError(t, err)

	list, err = reg.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Empty(t, list.Leases, "generation-6 must release before generation-3 first reaches the registry")

	registryClient := &failFirstClaimRegistryClient{
		ProcessRegistryActor: reg,
		failOwnerID:          g3ID,
		failOnce:             true,
	}
	g3State := stage15QueuedTaskState(t, owner, g3ID, 3, now)
	g3Workers := &fakeWorkerInvoker{}
	g3Dispatcher, g3Tasks := stage15DispatcherForTask(t, registryClient, g3State, g3ID, 3, &now, g3Workers)

	require.ErrorIs(t, g3Dispatcher.Step(ctx), context.DeadlineExceeded)
	assert.Equal(t, 0, registryClient.delegated, "the first generation-3 claim must fail before admission")
	assert.Empty(t, g3Workers.starts)

	now = now.Add(time.Second)
	require.NoError(t, g3Dispatcher.Step(ctx))
	require.Equal(t, 1, registryClient.delegated)
	require.NotNil(t, registryClient.lastResp)
	assert.True(t, registryClient.lastResp.Superseded,
		"the registry must reject the delayed generation-3 claim for an owner without SubID")
	assert.False(t, registryClient.lastResp.Granted)
	require.Len(t, g3Tasks.clears, 1, "retiring generation-3 must durably clear its pending key")
	assert.Equal(t, g3ID+"|g3|a0|c1", g3Tasks.clears[0].LeaseKey)
	assert.Empty(t, g3Workers.starts, "the superseded generation must never launch")

	g3Key := g3ID + "|g3|a0|c1"
	g6Key := g6ID + "|g6|a0|c1"
	var env actorrt.PersistedEnvelope[genregistry.RegistryCtrl, genregistry.RegistryDomain]
	require.NoError(t, sm.Get(ctx, actorrt.KeyActorEnvelope, &env))
	assert.Contains(t, env.Domain.ClosedClaims, g3Key)
	assert.Contains(t, env.Domain.ClaimIssuances, g6Key)
	assert.Empty(t, env.Domain.Leases)
	assert.Empty(t, env.Domain.PendingQueue)

	attemptsBefore := registryClient.attempts
	getsBefore := len(g3Tasks.gets)
	now = now.Add(time.Second)
	require.NoError(t, g3Dispatcher.Step(ctx))
	assert.Equal(t, getsBefore, len(g3Tasks.gets), "the retired generation must stop polling")
	assert.Equal(t, attemptsBefore, registryClient.attempts, "the retired generation must stop claiming")
}

func TestStage15Server_DispatcherRealRegistryDistinctWhitespaceOwnersDoNotCollide(t *testing.T) {
	now := time.Date(2026, 6, 24, 2, 0, 0, 0, time.UTC)
	ctx := context.Background()
	clock := func() time.Time { return now }
	reg, sm := newStage15RealRegistryRig(t, clock, 1)

	padded := model.OwnerRef{Namespace: "team-a", Kind: "sofa.node", ID: " obj-1 ", SubID: "node.a"}
	plain := model.OwnerRef{Namespace: "team-a", Kind: "sofa.node", ID: "obj-1", SubID: "node.a"}
	require.NoError(t, padded.Validate())
	require.NoError(t, plain.Validate())

	g6ID := model.TaskID(padded, 6)
	g3ID := model.TaskID(plain, 3)
	require.NotEqual(t, g6ID, g3ID)

	g6State := stage15QueuedTaskState(t, padded, g6ID, 6, now)
	g6Workers := &fakeWorkerInvoker{}
	g6Dispatcher, _ := stage15DispatcherForTask(t, reg, g6State, g6ID, 6, &now, g6Workers)
	require.NoError(t, g6Dispatcher.Step(ctx))
	require.Len(t, g6Workers.starts, 1)

	list, err := reg.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, list.Leases, 1)
	_, err = reg.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: list.Leases[0].LeaseID})
	require.NoError(t, err)

	g3State := stage15QueuedTaskState(t, plain, g3ID, 3, now)
	g3Workers := &fakeWorkerInvoker{}
	g3Dispatcher, g3Tasks := stage15DispatcherForTask(t, reg, g3State, g3ID, 3, &now, g3Workers)
	require.NoError(t, g3Dispatcher.Step(ctx))
	require.Len(t, g3Workers.starts, 1,
		"an unrelated owner differing only by surrounding whitespace must still launch")
	assert.Empty(t, g3Tasks.clears, "the distinct owner must not be retired as superseded")

	env := loadStage15ServerEnvelope(t, ctx, sm)
	g3Key := g3ID + "|g3|a0|c1"
	assert.NotContains(t, env.Domain.ClosedClaims, g3Key)
	list, err = reg.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, list.Leases, 1)
	assert.Equal(t, "obj-1", list.Leases[0].RunID)
	assert.Equal(t, "node.a", list.Leases[0].NodeAddr)
	assert.Equal(t, "team-a", list.Leases[0].OwnerNamespace)
	assert.Equal(t, "sofa.node", list.Leases[0].OwnerKind)
}

func TestStage15Server_DispatcherRealRegistryLegacyActiveLeaseBlocksScopedLowerGeneration(t *testing.T) {
	now := time.Date(2026, 6, 24, 3, 0, 0, 0, time.UTC)
	ctx := context.Background()
	clock := func() time.Time { return now }
	reg, sm := newStage15RealRegistryRig(t, clock, 2)

	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-legacy", SubID: "node.a"}
	g6ID := model.TaskID(owner, 6)
	g3ID := model.TaskID(owner, 3)
	g6Key := g6ID + "|g6|a0|c1"

	legacyResp, err := reg.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       g6Key,
		OwnerActorType: task.ActorType,
		OwnerActorID:   g6ID,
		RunID:          owner.ID,
		NodeAddr:       owner.SubID,
		Executor:       "demo.exec",
		MilliCPU:       1000,
		MemoryBytes:    1 << 30,
		IssuedAt:       now,
	})
	require.NoError(t, err)
	require.True(t, legacyResp.Granted, "%+v", legacyResp)
	env := loadStage15ServerEnvelope(t, ctx, sm)
	require.Len(t, env.Domain.Leases, 1)
	for _, lease := range env.Domain.Leases {
		require.Empty(t, lease.OwnerNamespace, "fixture must persist a pre-upgrade legacy active lease")
		require.Empty(t, lease.OwnerKind, "fixture must persist a pre-upgrade legacy active lease")
	}

	g3State := stage15QueuedTaskState(t, owner, g3ID, 3, now)
	g3Workers := &fakeWorkerInvoker{}
	g3Dispatcher, g3Tasks := stage15DispatcherForTask(t, reg, g3State, g3ID, 3, &now, g3Workers)
	require.NoError(t, g3Dispatcher.Step(ctx))

	g3Key := g3ID + "|g3|a0|c1"
	require.Len(t, g3Tasks.clears, 1, "the superseded scoped generation must durably clear its pending key")
	assert.Equal(t, g3Key, g3Tasks.clears[0].LeaseKey)
	assert.Empty(t, g3Workers.starts, "the lower generation must never launch against the legacy active lease")
	env = loadStage15ServerEnvelope(t, ctx, sm)
	assert.Contains(t, env.Domain.ClosedClaims, g3Key)
	assert.Len(t, env.Domain.Leases, 1, "the legacy active lease must stay intact")

	list, err := reg.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	assert.Equal(t, 1, list.Processes[0].ActiveSlots,
		"the lower generation must not take the spare worker slot")

	getsBefore := len(g3Tasks.gets)
	now = now.Add(time.Second)
	require.NoError(t, g3Dispatcher.Step(ctx))
	assert.Equal(t, getsBefore, len(g3Tasks.gets), "the retired scoped generation must stop polling")
}
