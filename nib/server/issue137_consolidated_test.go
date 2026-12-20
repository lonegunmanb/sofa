package server_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/model"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/stretchr/testify/require"
)

type qc137Releaser struct {
	mu       sync.Mutex
	actor    *genregistry.ProcessRegistryActor
	failNext int
	failAll  bool
	calls    int
}

func (r *qc137Releaser) callsCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func (r *qc137Releaser) ReleaseClaim(ctx context.Context, req tasktypes.ReleaseClaimReq) (tasktypes.ReleaseClaimResp, error) {
	r.mu.Lock()
	r.calls++
	fail := r.failAll || r.failNext > 0
	if r.failNext > 0 {
		r.failNext--
	}
	r.mu.Unlock()
	if fail {
		return tasktypes.ReleaseClaimResp{}, errors.New("transient release unavailable")
	}
	resp, err := r.actor.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: req.LeaseID, LeaseKey: req.LeaseKey})
	if err != nil {
		return tasktypes.ReleaseClaimResp{}, err
	}
	if resp == nil {
		return tasktypes.ReleaseClaimResp{}, errors.New("nil release reply")
	}
	return tasktypes.ReleaseClaimResp{Closed: true}, nil
}

type qc137TaskClient struct {
	*gentask.TaskActor
	mu sync.Mutex

	recordHook func(context.Context, *tasktypes.RecordPendingClaimReq) (*tasktypes.RecordPendingClaimResp, error)
	clearHook  func(context.Context, *tasktypes.ClearPendingClaimReq) (*tasktypes.ClearPendingClaimResp, error)
	bindHook   func(context.Context, *tasktypes.BindLeaseReq) (*tasktypes.BindLeaseResp, error)

	recordCalls int
	clearCalls  int
	bindCalls   int
}

func (c *qc137TaskClient) RecordPendingClaim(ctx context.Context, req *tasktypes.RecordPendingClaimReq) (*tasktypes.RecordPendingClaimResp, error) {
	c.mu.Lock()
	c.recordCalls++
	hook := c.recordHook
	c.mu.Unlock()
	if hook != nil {
		return hook(ctx, req)
	}
	return c.TaskActor.RecordPendingClaim(ctx, req)
}

func (c *qc137TaskClient) ClearPendingClaim(ctx context.Context, req *tasktypes.ClearPendingClaimReq) (*tasktypes.ClearPendingClaimResp, error) {
	c.mu.Lock()
	c.clearCalls++
	hook := c.clearHook
	c.mu.Unlock()
	if hook != nil {
		return hook(ctx, req)
	}
	return c.TaskActor.ClearPendingClaim(ctx, req)
}

func (c *qc137TaskClient) BindLease(ctx context.Context, req *tasktypes.BindLeaseReq) (*tasktypes.BindLeaseResp, error) {
	c.mu.Lock()
	c.bindCalls++
	hook := c.bindHook
	c.mu.Unlock()
	if hook != nil {
		return hook(ctx, req)
	}
	return c.TaskActor.BindLease(ctx, req)
}

func (c *qc137TaskClient) WorkerDead(ctx context.Context, _ string, req *tasktypes.WorkerDeadReq) (*tasktypes.WorkerDeadResp, error) {
	return c.OnWorkerDead(ctx, req)
}

type qc137RegistryClient struct {
	*genregistry.ProcessRegistryActor
	mu sync.Mutex

	claimHook   func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error)
	releaseHook func(context.Context, *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error)

	claimCalls   int
	releaseCalls int
}

func (c *qc137RegistryClient) ClaimSlot(ctx context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	c.mu.Lock()
	c.claimCalls++
	hook := c.claimHook
	c.mu.Unlock()
	if hook != nil {
		return hook(ctx, req)
	}
	return c.ProcessRegistryActor.ClaimSlot(ctx, req)
}

func (c *qc137RegistryClient) ReleaseSlot(ctx context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	c.mu.Lock()
	c.releaseCalls++
	hook := c.releaseHook
	c.mu.Unlock()
	if hook != nil {
		return hook(ctx, req)
	}
	return c.ProcessRegistryActor.ReleaseSlot(ctx, req)
}

func (c *qc137RegistryClient) counts() (claim, release int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.claimCalls, c.releaseCalls
}

type qc137Prober struct{}

func (qc137Prober) Ping(context.Context, string, string) error { return nil }

type qc137ReminderScheduler struct{}

func (qc137ReminderScheduler) RegisterReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}

func (qc137ReminderScheduler) UnregisterReminder(context.Context, string, string, string) error {
	return nil
}

type qc137DeadNotifier struct{}

func (qc137DeadNotifier) NotifyWorkerDead(context.Context, string, string, registry.WorkerDeadNotification) error {
	return nil
}

type qc137Rig struct {
	t        *testing.T
	now      time.Time
	regActor *genregistry.ProcessRegistryActor
	task     *gentask.TaskActor
	releaser *qc137Releaser
	tasks    *qc137TaskClient
	regs     *qc137RegistryClient
	disp     *server.Dispatcher
	workers  *fakeWorkerInvoker
	taskID   string
	key      string
}

func newQC137Rig(t *testing.T, capacity int) *qc137Rig {
	t.Helper()
	rig := &qc137Rig{t: t, now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	clock := func() time.Time { return rig.now }

	regSM := actorrt.NewMemStateManager()
	regActor := genregistry.NewProcessRegistryActor(genregistry.Options{
		Prober:       qc137Prober{},
		DeadNotifier: qc137DeadNotifier{},
		Clock:        clock,
		Now:          clock,
		SchedulerAlg: wontonsched.ScoringSpread,
	})
	regActor.SetID(registry.GlobalActorID)
	regActor.SetStateManager(regSM)

	regResp, err := regActor.RegisterProcess(context.Background(), &registry.RegisterProcessReq{
		ProcessID:              "w1",
		AppID:                  "app-w1",
		MaxConcurrency:         capacity,
		AllocatableMilliCPU:    4000,
		TotalMilliCPU:          4000,
		AllocatableMemoryBytes: 8 << 30,
		TotalMemoryBytes:       8 << 30,
		SupportedExecutors:     []string{"demo.exec"},
	})
	require.NoError(t, err)
	require.True(t, regResp.Registered)

	now := rig.now
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-137", SubID: "node.s025"}
	taskID := model.TaskID(owner, 3)
	rig.taskID = taskID
	rig.key = taskID + "|g3|a0|c1"

	releaser := &qc137Releaser{actor: regActor}
	taskSM := actorrt.NewMemStateManager()
	taskActor := gentask.NewTaskActor(gentask.Options{
		Clock:             clock,
		Releaser:          releaser,
		ReminderScheduler: qc137ReminderScheduler{},
	})
	taskActor.SetID(taskID)
	taskActor.SetStateManager(taskSM)

	rig.regActor = regActor
	rig.task = taskActor
	rig.releaser = releaser
	rig.tasks = &qc137TaskClient{TaskActor: taskActor}
	rig.regs = &qc137RegistryClient{ProcessRegistryActor: regActor}
	rig.workers = &fakeWorkerInvoker{}
	// Rebind the actor ID before any turn touches persisted identity.
	submitResp, err := rig.tasks.SubmitTask(context.Background(), &tasktypes.SubmitTaskReq{
		Spec: model.TaskSpec{
			TaskID:     taskID,
			Owner:      owner,
			Generation: 3,
			Executor:   "demo.exec",
			Payload:    []byte(`{}`),
		},
		IssuedAt:       now,
		SubmitDeadline: now.Add(10 * time.Minute),
	})
	require.NoError(t, err)
	require.True(t, submitResp.Accepted, "submit rejected: %s", submitResp.Reason)

	rig.disp = &server.Dispatcher{
		Tasks:    rig.tasks,
		Registry: rig.regs,
		Workers:  rig.workers,
		Clock:    clock,
		Interval: 200 * time.Millisecond,
	}
	rig.disp.TrackTask(taskID, 3)
	return rig
}

func (r *qc137Rig) occupyAll(t *testing.T) {
	t.Helper()
	if r.regActor == nil {
		t.Fatal("rig not initialized")
	}
	// Warm claim through the real actor so the only worker is full.
	resp, err := r.regActor.ClaimSlot(context.Background(), &registry.ClaimSlotReq{
		LeaseKey:       "warm|g1|a0|c1",
		OwnerActorType: tasktypes.ActorType,
		OwnerActorID:   "warm-owner",
		Executor:       "demo.exec",
		IssuedAt:       r.now,
		RunID:          "run-warm",
		NodeAddr:       "node.warm",
		MilliCPU:       1000,
		MemoryBytes:    1 << 30,
	})
	require.NoError(t, err)
	require.True(t, resp.Granted, "warm claim failed: %+v", resp)
}

func (r *qc137Rig) advance(d time.Duration) {
	r.now = r.now.Add(d)
}

func (r *qc137Rig) snapshot(t *testing.T) *registry.ListProcessesResp {
	t.Helper()
	resp, err := r.regs.ListProcesses(context.Background(), &registry.ListProcessesReq{})
	require.NoError(t, err)
	return resp
}

func (r *qc137Rig) assertKeyReleased(t *testing.T, key string) {
	t.Helper()
	snap := r.snapshot(t)
	for _, pending := range snap.PendingQueue {
		require.NotEqual(t, key, pending.LeaseKey, "pending queue still holds abandoned key")
	}
	if snap.ActiveDrain != nil {
		require.NotEqual(t, key, snap.ActiveDrain.LeaseKey, "active drain still held by abandoned key")
	}
	for _, lease := range snap.Leases {
		require.NotEqual(t, key, lease.LeaseKey, "lease still held by abandoned key")
	}
}

func (r *qc137Rig) assertKeyQueuedAndDraining(t *testing.T, key string) {
	t.Helper()
	snap := r.snapshot(t)
	queued := false
	for _, pending := range snap.PendingQueue {
		if pending.LeaseKey == key {
			queued = true
		}
	}
	require.True(t, queued, "expected key %q in pending queue, got %+v", key, snap.PendingQueue)
	require.NotNil(t, snap.ActiveDrain)
	require.Equal(t, key, snap.ActiveDrain.LeaseKey)
}

func (r *qc137Rig) taskState(t *testing.T) *tasktypes.GetTaskResp {
	t.Helper()
	resp, err := r.tasks.GetTask(context.Background(), &tasktypes.GetTaskReq{TaskID: r.taskID})
	require.NoError(t, err)
	require.True(t, resp.Found)
	return resp
}

func (r *qc137Rig) pause(t *testing.T) {
	t.Helper()
	resp, err := r.tasks.PauseTask(context.Background(), &tasktypes.PauseTaskReq{
		TaskID: r.taskID, Generation: 3, ControlVersion: 1, Reason: "operator pause",
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted, "pause rejected: %s", resp.Reason)
}

func (r *qc137Rig) cancel(t *testing.T) {
	t.Helper()
	resp, err := r.tasks.CancelTask(context.Background(), &tasktypes.CancelTaskReq{
		TaskID: r.taskID, Generation: 3, ControlVersion: 2, Reason: "operator cancel",
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted, "cancel rejected: %s", resp.Reason)
}

func (r *qc137Rig) stepUntilKeyReleased(t *testing.T, maxTicks int) {
	t.Helper()
	for i := 0; i < maxTicks; i++ {
		_ = r.disp.Step(context.Background())
		r.advance(time.Second)
		_ = r.disp.Step(context.Background())
	}
	r.assertKeyReleased(t, r.key)
}

func TestQC137Consolidated(t *testing.T) {
	ctx := context.Background()

	t.Run("lost-claimslot-reply-pause-converges", func(t *testing.T) {
		rig := newQC137Rig(t, 1)
		rig.occupyAll(t)
		lost := true
		rig.regs.claimHook = func(ctx context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
			if lost {
				lost = false
				resp, err := rig.regActor.ClaimSlot(ctx, req)
				require.NoError(t, err)
				require.True(t, resp.Pending)
				return nil, errors.New("transient claim reply lost")
			}
			return rig.regActor.ClaimSlot(ctx, req)
		}
		_ = rig.disp.Step(ctx)
		rig.assertKeyQueuedAndDraining(t, rig.key)
		st := rig.taskState(t)
		require.Equal(t, model.TaskStatusQueued, st.Status)
		require.Equal(t, rig.key, st.PendingClaimKey)

		rig.pause(t)
		st = rig.taskState(t)
		require.Equal(t, model.TaskStatusPaused, st.Status)
		rig.assertKeyReleased(t, rig.key)
		rig.stepUntilKeyReleased(t, 3)
	})

	t.Run("lost-claimslot-reply-cancel-converges", func(t *testing.T) {
		rig := newQC137Rig(t, 1)
		rig.occupyAll(t)
		lost := true
		rig.regs.claimHook = func(ctx context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
			if lost {
				lost = false
				resp, err := rig.regActor.ClaimSlot(ctx, req)
				require.NoError(t, err)
				require.True(t, resp.Pending)
				return nil, errors.New("transient claim reply lost")
			}
			return rig.regActor.ClaimSlot(ctx, req)
		}
		_ = rig.disp.Step(ctx)
		rig.assertKeyQueuedAndDraining(t, rig.key)

		rig.cancel(t)
		st := rig.taskState(t)
		require.Equal(t, model.TaskStatusCanceled, st.Status)
		rig.assertKeyReleased(t, rig.key)
		rig.stepUntilKeyReleased(t, 3)
	})

	t.Run("record-pending-claim-unavailable-never-claims", func(t *testing.T) {
		rig := newQC137Rig(t, 1)
		rig.tasks.recordHook = func(context.Context, *tasktypes.RecordPendingClaimReq) (*tasktypes.RecordPendingClaimResp, error) {
			return nil, errors.New("task actor unavailable")
		}
		err := rig.disp.Step(ctx)
		require.Error(t, err)
		claimCalls, _ := rig.regs.counts()
		require.Zero(t, claimCalls, "ClaimSlot must not run when RecordPendingClaim failed")
		rig.assertKeyReleased(t, rig.key)

		rig.pause(t)
		st := rig.taskState(t)
		require.Equal(t, model.TaskStatusPaused, st.Status)
		rig.advance(time.Second)
		_ = rig.disp.Step(ctx)
		claimCalls, _ = rig.regs.counts()
		require.Zero(t, claimCalls)
		rig.assertKeyReleased(t, rig.key)
	})

	t.Run("pause-before-record-rejects-without-admission", func(t *testing.T) {
		rig := newQC137Rig(t, 1)
		rig.tasks.recordHook = func(ctx context.Context, req *tasktypes.RecordPendingClaimReq) (*tasktypes.RecordPendingClaimResp, error) {
			rig.pause(t)
			return rig.tasks.TaskActor.RecordPendingClaim(ctx, req)
		}
		err := rig.disp.Step(ctx)
		require.Error(t, err)
		claimCalls, _ := rig.regs.counts()
		require.Zero(t, claimCalls, "ClaimSlot must not run after pause won before recording")
		require.False(t, rig.taskState(t).PendingClaimKey != "")
		rig.assertKeyReleased(t, rig.key)
		rig.stepUntilKeyReleased(t, 3)
	})

	t.Run("cancel-before-record-rejects-without-admission", func(t *testing.T) {
		rig := newQC137Rig(t, 1)
		rig.tasks.recordHook = func(ctx context.Context, req *tasktypes.RecordPendingClaimReq) (*tasktypes.RecordPendingClaimResp, error) {
			rig.cancel(t)
			return rig.tasks.TaskActor.RecordPendingClaim(ctx, req)
		}
		err := rig.disp.Step(ctx)
		require.Error(t, err)
		claimCalls, _ := rig.regs.counts()
		require.Zero(t, claimCalls, "ClaimSlot must not run after cancel won before recording")
		require.Empty(t, rig.taskState(t).PendingClaimKey)
		rig.assertKeyReleased(t, rig.key)
		rig.stepUntilKeyReleased(t, 3)
	})

	t.Run("record-accepted-pause-before-claimslot-with-release-failure-converges", func(t *testing.T) {
		rig := newQC137Rig(t, 1)
		rig.occupyAll(t)
		rig.releaser.mu.Lock()
		rig.releaser.failNext = 1
		rig.releaser.mu.Unlock()
		rig.tasks.recordHook = func(ctx context.Context, req *tasktypes.RecordPendingClaimReq) (*tasktypes.RecordPendingClaimResp, error) {
			resp, err := rig.tasks.TaskActor.RecordPendingClaim(ctx, req)
			if err != nil {
				return resp, err
			}
			rig.pause(t)
			return resp, nil
		}
		_ = rig.disp.Step(ctx)
		st := rig.taskState(t)
		require.Equal(t, model.TaskStatusPausing, st.Status, "failed release must keep PAUSING durable")
		require.Equal(t, 1, rig.releaser.callsCount())
		rig.assertKeyQueuedAndDraining(t, rig.key)

		rig.advance(time.Second)
		_, err := rig.tasks.RetryQueues(ctx, &tasktypes.RetryQueuesReq{})
		require.NoError(t, err)
		st = rig.taskState(t)
		require.Equal(t, model.TaskStatusPaused, st.Status)
		require.Equal(t, 2, rig.releaser.callsCount())
		rig.assertKeyReleased(t, rig.key)
		rig.stepUntilKeyReleased(t, 3)
	})

	t.Run("record-accepted-cancel-before-claimslot-with-release-failure-converges", func(t *testing.T) {
		rig := newQC137Rig(t, 1)
		rig.occupyAll(t)
		rig.releaser.mu.Lock()
		rig.releaser.failNext = 1
		rig.releaser.mu.Unlock()
		rig.tasks.recordHook = func(ctx context.Context, req *tasktypes.RecordPendingClaimReq) (*tasktypes.RecordPendingClaimResp, error) {
			resp, err := rig.tasks.TaskActor.RecordPendingClaim(ctx, req)
			if err != nil {
				return resp, err
			}
			rig.cancel(t)
			return resp, nil
		}
		_ = rig.disp.Step(ctx)
		st := rig.taskState(t)
		require.Equal(t, model.TaskStatusCanceled, st.Status)
		require.Equal(t, 1, rig.releaser.callsCount(), "failed release must stay durable after CANCELED")
		rig.assertKeyQueuedAndDraining(t, rig.key)

		rig.advance(time.Second)
		_, err := rig.tasks.RetryQueues(ctx, &tasktypes.RetryQueuesReq{})
		require.NoError(t, err)
		st = rig.taskState(t)
		require.Equal(t, model.TaskStatusCanceled, st.Status)
		require.Equal(t, 2, rig.releaser.callsCount())
		rig.assertKeyReleased(t, rig.key)
		rig.stepUntilKeyReleased(t, 3)
	})

	t.Run("bind-rejection-with-release-failure-pause-clears-orphan", func(t *testing.T) {
		rig := newQC137Rig(t, 1)
		rig.tasks.bindHook = func(context.Context, *tasktypes.BindLeaseReq) (*tasktypes.BindLeaseResp, error) {
			return &tasktypes.BindLeaseResp{Accepted: false, Reason: "stale lease generation"}, nil
		}
		rig.regs.releaseHook = func(ctx context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
			rig.regs.releaseHook = nil
			return nil, errors.New("registry unavailable on compensating release")
		}
		err := rig.disp.Step(ctx)
		require.Error(t, err)
		// The granted lease still exists until the task-owned release runs.
		snap := rig.snapshot(t)
		require.Len(t, snap.Leases, 1)
		require.Equal(t, rig.key, snap.Leases[0].LeaseKey)
		st := rig.taskState(t)
		require.Equal(t, model.TaskStatusQueued, st.Status)
		require.Equal(t, rig.key, st.PendingClaimKey)

		rig.pause(t)
		st = rig.taskState(t)
		require.Equal(t, model.TaskStatusPaused, st.Status)
		rig.assertKeyReleased(t, rig.key)
		rig.stepUntilKeyReleased(t, 3)
	})

	t.Run("rejected-claim-with-clear-transient-pause-clears-orphan", func(t *testing.T) {
		rig := newQC137Rig(t, 1)
		rig.regs.claimHook = func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
			return &registry.ClaimSlotResp{Reason: "definitively rejected"}, nil
		}
		rig.tasks.clearHook = func(context.Context, *tasktypes.ClearPendingClaimReq) (*tasktypes.ClearPendingClaimResp, error) {
			return nil, errors.New("task actor unavailable on clear")
		}
		err := rig.disp.Step(ctx)
		require.Error(t, err)
		st := rig.taskState(t)
		require.Equal(t, rig.key, st.PendingClaimKey, "transient clear must preserve durable pending key")

		rig.pause(t)
		st = rig.taskState(t)
		require.Equal(t, model.TaskStatusPaused, st.Status)
		rig.assertKeyReleased(t, rig.key)
		rig.stepUntilKeyReleased(t, 3)
	})

	t.Run("rejected-claim-clear-recovers-without-orphan", func(t *testing.T) {
		rig := newQC137Rig(t, 1)
		reject := true
		rig.regs.claimHook = func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
			if reject {
				return &registry.ClaimSlotResp{Reason: "definitively rejected"}, nil
			}
			return rig.regActor.ClaimSlot(context.Background(), &registry.ClaimSlotReq{})
		}
		failed := false
		rig.tasks.clearHook = func(ctx context.Context, req *tasktypes.ClearPendingClaimReq) (*tasktypes.ClearPendingClaimResp, error) {
			if !failed {
				failed = true
				return nil, errors.New("transient clear unavailable")
			}
			return rig.tasks.TaskActor.ClearPendingClaim(ctx, req)
		}
		err := rig.disp.Step(ctx)
		require.Error(t, err)
		require.Equal(t, rig.key, rig.taskState(t).PendingClaimKey)

		rig.advance(time.Second)
		require.NoError(t, rig.disp.Step(ctx))
		require.Empty(t, rig.taskState(t).PendingClaimKey)
		// The clear succeeded and rotated the claim key, so the old rejected key
		// is never reused or leased.
		rig.assertKeyReleased(t, rig.key)

		// Next tick issues a fresh c2 key that the real registry can grant.
		rig.regs.mu.Lock()
		rig.regs.claimHook = nil
		rig.regs.mu.Unlock()
		rig.advance(time.Second)
		require.NoError(t, rig.disp.Step(ctx))
		st := rig.taskState(t)
		require.Equal(t, model.TaskStatusLaunching, st.Status)
		require.Empty(t, st.PendingClaimKey)
		rig.assertKeyReleased(t, rig.key)
	})

}

var _ server.TaskClient = (*qc137TaskClient)(nil)
var _ server.RegistryClient = (*qc137RegistryClient)(nil)
var _ tasktypes.ClaimReleaser = (*qc137Releaser)(nil)
var _ = worker.StartTaskReq{}
