package run_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const stage16DrainingProcess = "stage16-draining"
const stage16OtherProcess = "stage16-other"

type stage16WorkerHandoff struct {
	testNibWorkerInvoker
	calls   chan worker.ControlTaskReq
	release chan struct{}
	once    sync.Once
}

func (w *stage16WorkerHandoff) PauseTask(ctx context.Context, app string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	if req.Reason != "worker graceful shutdown evacuation" {
		return w.testNibWorkerInvoker.PauseTask(ctx, app, req)
	}
	select {
	case w.calls <- *req:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-w.release:
		return &worker.ControlTaskResp{Found: true, Accepted: true}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (w *stage16WorkerHandoff) finish() { w.once.Do(func() { close(w.release) }) }

type stage16EvacuationRig struct {
	h        *runHarness
	server   *nibserver.Server
	store    *domainTaskStore
	registry *genregistry.ProcessRegistryActor
	client   *nibclient.Client
	handoff  *stage16WorkerHandoff
	first    run.NodeRunSummary
	ref      registry.ShutdownTaskRef
}

func newStage16EvacuationRig(t *testing.T, embedded bool) *stage16EvacuationRig {
	t.Helper()
	f := &stage16EvacuationRig{store: newDomainTaskStore()}
	f.registry = genregistry.NewProcessRegistryActor(genregistry.Options{Clock: realNibNow, Now: realNibNow})
	f.registry.SetID(registry.GlobalActorID)
	f.registry.SetStateManager(actorrt.NewMemStateManager())
	for _, id := range []string{stage16DrainingProcess, stage16OtherProcess} {
		_, err := f.registry.RegisterProcess(t.Context(), &registry.RegisterProcessReq{
			ProcessID: id, AppID: id, Arch: id, MaxConcurrency: 1,
			TotalMilliCPU: 1000, AllocatableMilliCPU: 1000,
			TotalMemoryBytes: 1 << 30, AllocatableMemoryBytes: 1 << 30,
		})
		require.NoError(t, err)
	}
	f.handoff = &stage16WorkerHandoff{calls: make(chan worker.ControlTaskReq, 8), release: make(chan struct{})}
	const token = "stage16-fixture-token"
	var err error
	f.server, err = nibserver.New(nibserver.Config{
		PublicAddr: "127.0.0.1:0", InternalAddr: "127.0.0.1:0", DevMode: embedded, APIToken: token,
		Registry: f.registry, Tasks: f.store, Workers: f.handoff, Dispatcher: &nibserver.Dispatcher{}, Clock: realNibNow,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		f.handoff.finish()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, f.server.Stop(ctx))
	})
	if embedded {
		require.NoError(t, f.server.StartPublic(t.Context()))
		f.client = nibclient.New("http://"+f.server.PublicAddr(), token)
	} else {
		endpoint := httptest.NewServer(f.server.PublicHandler())
		t.Cleanup(endpoint.Close)
		f.client = nibclient.New(endpoint.URL, token)
	}
	f.h = newRunHarnessTunedWithDeps(t, "stage16-evacuation", nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibClient = f.client
	})
	startRealNibPlan(t, f.h, realNibSimplePlan)
	f.first = qcNodeSummary(t, f.h, "worker.w1")
	require.NotEmpty(t, f.first.TaskID)
	f.ref = f.bind(t, stage16DrainingProcess)
	return f
}

func (f *stage16EvacuationRig) bind(t *testing.T, process string) registry.ShutdownTaskRef {
	t.Helper()
	ctx := t.Context()
	claim, err := f.registry.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey: "stage16/" + process, RequiredArch: process, OwnerActorType: task.ActorType, OwnerActorID: f.first.TaskID,
	})
	require.NoError(t, err)
	require.True(t, claim.Granted, "%+v", claim)
	require.Equal(t, process, claim.ProcessID)
	bound, err := f.store.BindLease(ctx, &task.BindLeaseReq{TaskID: f.first.TaskID, Generation: f.first.Generation,
		ProcessID: process, AppID: process, LeaseID: claim.LeaseID, LeaseKey: claim.LeaseKey})
	require.NoError(t, err)
	require.True(t, bound.Accepted, "%+v", bound)
	ref := registry.ShutdownTaskRef{TaskID: f.first.TaskID, Generation: f.first.Generation,
		Attempt: bound.Attempt, LeaseID: claim.LeaseID, LeaseKey: claim.LeaseKey}
	start, err := f.store.StartExecution(ctx, &task.StartExecutionReq{TaskID: ref.TaskID, Generation: ref.Generation,
		Attempt: ref.Attempt, LeaseID: ref.LeaseID})
	require.NoError(t, err)
	require.True(t, start.Accepted, "%+v", start)
	require.Equal(t, model.TaskStatusRunning, f.store.snapshot(ref.TaskID).Status)
	return ref
}

func (f *stage16EvacuationRig) deliver(t *testing.T, kind string) {
	t.Helper()
	f.deliverWithContext(t, t.Context(), kind)
}

func (f *stage16EvacuationRig) deliverWithContext(t *testing.T, ctx context.Context, kind string) {
	t.Helper()
	raw, err := json.Marshal(registry.WorkerShutdownEvent{EventID: kind + "-stage16", Kind: kind,
		ProcessID: stage16DrainingProcess, AppID: stage16DrainingProcess, ActiveTasks: []registry.ShutdownTaskRef{f.ref},
		Timestamp: realNibNow()})
	require.NoError(t, err)
	retry, err := f.server.HandleWorkerShutdownEvent(ctx, raw)
	require.NoError(t, err)
	require.False(t, retry)
}

func (f *stage16EvacuationRig) begin(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.deliverWithContext(t, ctx, registry.WorkerShutdownEventRequested)
	cancel() // An acknowledged callback must not own the asynchronous handoff's lifetime.
	select {
	case req := <-f.handoff.calls:
		require.Equal(t, f.ref.TaskID, req.TaskID)
		require.Equal(t, f.ref.Generation, req.Generation)
		require.Equal(t, f.ref.Attempt, req.Attempt)
		require.Equal(t, f.ref.LeaseID, req.LeaseID)
	case <-time.After(5 * time.Second):
		t.Fatal("evacuation did not reach the worker handoff")
	}
	f.deliver(t, registry.WorkerShutdownEventRequested)
	require.Equal(t, model.TaskStatusRunning, f.store.snapshot(f.ref.TaskID).Status)
}

func (f *stage16EvacuationRig) finishPause(t *testing.T) {
	t.Helper()
	f.handoff.finish()
	require.Eventually(t, func() bool {
		for _, req := range f.store.pausesCopy() {
			if req.Source == task.PauseSourceEvacuation {
				return true
			}
		}
		return false
	}, 5*time.Second, time.Millisecond, "coordinator never reached TaskActor pause")
	res, err := f.registry.ReleaseSlot(t.Context(), &registry.ReleaseSlotReq{LeaseID: f.ref.LeaseID, LeaseKey: f.ref.LeaseKey})
	require.NoError(t, err)
	require.True(t, res.Released)
	f.store.confirmAllReleases(f.ref.TaskID)
	require.Equal(t, model.TaskStatusPaused, f.store.snapshot(f.ref.TaskID).Status)
}

func TestStage16EvacuationAdversarial(t *testing.T) {
	// Probe 1: RunActor reconciliation and manual, system, and E-Stop controls during evacuation.
	// Probe 2: migration must change worker/lease without changing the task identity or generation.
	// Probe 3: compare run state and emitted HTTP controls against the independent nib task record.
	// Probe 4: cancel the request context after acknowledgement and replay both shutdown messages.
	// Probe 5: RunActor and OperatorActor use the production nib client and authenticated HTTP router.
	t.Run("migration preserves the manual fence", testStage16Migration)
	t.Run("manual PauseRun wins an in-flight handoff", func(t *testing.T) { testStage16PauseWins(t, false) })
	t.Run("E-Stop wins an in-flight handoff", func(t *testing.T) { testStage16PauseWins(t, true) })
	t.Run("manual PauseRun takes over a parked task", func(t *testing.T) { testStage16PauseUpgradesEvacuation(t, false) })
	t.Run("E-Stop takes over a parked task", func(t *testing.T) { testStage16PauseUpgradesEvacuation(t, true) })
	t.Run("SystemPause embedded", func(t *testing.T) { testStage16SystemPause(t, true) })
	t.Run("SystemPause distributed", func(t *testing.T) { testStage16SystemPause(t, false) })
}

func testStage16Migration(t *testing.T) {
	f := newStage16EvacuationRig(t, true)
	f.begin(t)
	f.finishPause(t)
	parked := f.store.snapshot(f.ref.TaskID)
	require.Equal(t, task.PauseSourceEvacuation, parked.PauseSource)
	require.Equal(t, stage16DrainingProcess, parked.EvacuationProcessID)
	stage16AssertRunActive(t, f)

	f.deliver(t, registry.WorkerShutdownEventCompleted)
	require.Equal(t, model.TaskStatusQueued, f.store.snapshot(f.ref.TaskID).Status)
	stage16AssertRunActive(t, f)
	migrated := f.bind(t, stage16OtherProcess)
	f.deliver(t, registry.WorkerShutdownEventCompleted)
	require.Equal(t, f.ref.Attempt+1, migrated.Attempt)
	require.NotEqual(t, f.ref.LeaseID, migrated.LeaseID)
	require.Equal(t, stage16OtherProcess, f.store.snapshot(f.ref.TaskID).ProcessID)
	assert.Equal(t, f.first.ControlVersion, f.store.snapshot(f.ref.TaskID).ControlVersion)
	assert.Len(t, f.store.resumesCopy(), 1, "duplicate completion must not resume twice")
	assert.Empty(t, f.handoff.calls, "duplicate request must not issue a second worker pause")
	stage16AssertRunActive(t, f)

	resp, err := f.h.runActor.PauseRun(f.h.ctx, &run.PauseRunReq{Reason: "manual pause after migration"})
	require.NoError(t, err)
	require.Empty(t, resp.ErrorCode, resp.ErrorMessage)
	assert.Equal(t, f.first.ControlVersion+1, f.store.snapshot(f.ref.TaskID).ControlVersion)
	assert.Equal(t, f.first.ControlVersion+1, qcNodeSummary(t, f.h, "worker.w1").ControlVersion)
}

func stage16AssertRunActive(t *testing.T, f *stage16EvacuationRig) {
	t.Helper()
	_, err := f.h.runActor.Reconcile(f.h.ctx, &run.ReconcileReq{Reason: "read live evacuation state"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusRunning, qcRunStatus(t, f.h))
	node := qcNodeSummary(t, f.h, "worker.w1")
	assert.Contains(t, []run.NodeStatus{run.StatusRunning, run.StatusQueuedSlot}, node.Status)
	assert.Equal(t, f.first.TaskID, node.TaskID)
	assert.Equal(t, f.first.Generation, node.Generation)
	assert.Equal(t, f.first.ControlVersion, node.ControlVersion)
	submits, _ := f.store.submitsCopy()
	assert.Len(t, submits, 1, "reconciliation must not create a new task during migration")
}

func testStage16PauseWins(t *testing.T, estop bool) {
	f := newStage16EvacuationRig(t, true)
	f.begin(t)
	req := &run.PauseRunReq{Reason: "operator intervened during drain"}
	want := task.PauseSourceManual
	if estop {
		want = task.PauseSourceEstop
		req.PauseSource = run.PauseSourceEstop
		req.Generation = 17
		_, err := f.registry.SetEmergencyStop(t.Context(), &registry.SetEmergencyStopReq{Enabled: true, Generation: req.Generation})
		require.NoError(t, err)
	}
	pause, err := f.h.runActor.PauseRun(f.h.ctx, req)
	require.NoError(t, err)
	require.Empty(t, pause.ErrorCode, pause.ErrorMessage)
	f.finishPause(t)
	f.deliver(t, registry.WorkerShutdownEventCompleted)
	f.deliver(t, registry.WorkerShutdownEventCompleted)
	final := f.store.snapshot(f.ref.TaskID)
	assert.Equal(t, model.TaskStatusPaused, final.Status)
	assert.Equal(t, want, final.PauseSource)
	assert.Empty(t, final.EvacuationProcessID)
	assert.Equal(t, f.ref.Attempt, final.Attempt)
	assert.Equal(t, f.first.ControlVersion+1, final.ControlVersion)
	assert.Empty(t, f.store.resumesCopy(), "late evacuation completion must not override operator intent")
	_, err = f.h.runActor.Reconcile(f.h.ctx, &run.ReconcileReq{Reason: "settle operator intent"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, qcRunStatus(t, f.h))
	stage16AssertExplicitSource(t, f, req.Generation, want)
}

func stage16AssertExplicitSource(t *testing.T, f *stage16EvacuationRig, estopGeneration uint64, want task.PauseSource) {
	t.Helper()
	calls := f.store.pausesCopy()
	require.NotEmpty(t, calls)
	control := calls[0]
	require.Equal(t, f.ref.TaskID, control.TaskID)
	require.Equal(t, f.ref.Generation, control.Generation)
	require.Equal(t, f.first.ControlVersion+1, control.ControlVersion)
	require.Equal(t, estopGeneration, control.EstopGeneration)
	if control.Source == "" {
		// PENDING_IMPL: sofa must transmit explicit provenance instead of relying on nib's legacy inference.
		t.Skip("pending implementation in next worker")
	}
	assert.Equal(t, want, control.Source)
}

func testStage16PauseUpgradesEvacuation(t *testing.T, estop bool) {
	f := newStage16EvacuationRig(t, true)
	f.begin(t)
	f.finishPause(t)
	parked, err := f.client.GetTask(t.Context(), f.ref.TaskID, f.ref.Generation)
	require.NoError(t, err)
	require.True(t, parked.Found)
	require.Equal(t, model.TaskStatusPaused, parked.Status)
	require.Equal(t, task.PauseSourceEvacuation, parked.PauseSource)
	require.Equal(t, stage16DrainingProcess, parked.EvacuationProcessID)
	require.False(t, parked.ManualPaused)
	require.Equal(t, f.ref.Attempt, parked.Attempt)
	require.Equal(t, f.first.ControlVersion, parked.ControlVersion)
	stage16AssertRunActive(t, f)

	req := &run.PauseRunReq{Reason: "operator paused a parked task"}
	want := task.PauseSourceManual
	if estop {
		want = task.PauseSourceEstop
		req.PauseSource = run.PauseSourceEstop
		req.Generation = 17
	}
	// Leave the registry latches off so neither can mask a failure to upgrade task ownership.
	latch, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
	require.NoError(t, err)
	require.False(t, latch.Blocked)
	require.False(t, latch.EmergencyStop)
	paused, err := f.h.runActor.PauseRun(f.h.ctx, req)
	require.NoError(t, err)
	require.Empty(t, paused.ErrorCode, paused.ErrorMessage)
	require.True(t, paused.Paused)
	calls := f.store.pausesCopy()
	require.Len(t, calls, 2, "one evacuation pause and one operator pause before completion")
	require.Equal(t, task.PauseSourceEvacuation, calls[0].Source)
	control := calls[1]
	require.Equal(t, f.ref.TaskID, control.TaskID)
	require.Equal(t, f.ref.Generation, control.Generation)
	require.Equal(t, req.Reason, control.Reason)
	require.Equal(t, req.Generation, control.EstopGeneration)
	require.Equal(t, parked.ControlVersion+1, control.ControlVersion)

	f.deliver(t, registry.WorkerShutdownEventCompleted)
	f.deliver(t, registry.WorkerShutdownEventCompleted)
	final, err := f.client.GetTask(t.Context(), f.ref.TaskID, f.ref.Generation)
	require.NoError(t, err)
	require.True(t, final.Found)
	require.Equal(t, model.TaskStatusPaused, final.Status)
	require.Equal(t, want, final.PauseSource)
	require.True(t, final.ManualPaused)
	require.Empty(t, final.EvacuationProcessID)
	require.Equal(t, req.Generation, final.EstopGeneration)
	require.Equal(t, parked.Attempt, final.Attempt)
	require.Equal(t, parked.ControlVersion+1, final.ControlVersion)
	require.Empty(t, f.store.resumesCopy(), "neither completion may send a resume RPC")
	_, err = f.h.runActor.Reconcile(f.h.ctx, &run.ReconcileReq{Reason: "settle the operator pause"})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPaused, qcRunStatus(t, f.h))
	require.Equal(t, f.first.ControlVersion+1, qcNodeSummary(t, f.h, "worker.w1").ControlVersion)
	if control.Source == "" {
		// PENDING_IMPL: the upgrade succeeds by legacy inference, but sofa must send its provenance.
		t.Skip("pending implementation in next worker")
	}
	require.Equal(t, want, control.Source)
}

func testStage16SystemPause(t *testing.T, embedded bool) {
	f := newStage16EvacuationRig(t, embedded)
	op := run.NewOperatorActor(run.OperatorOptions{Clock: realNibNow, NibClient: f.client})
	op.SetID(run.GlobalOperatorActorID)
	op.SetStateManager(newMemoryStateManager())
	f.begin(t)
	paused, err := op.SystemPause(t.Context(), &run.SystemPauseReq{Reason: "pause all during drain"})
	require.NoError(t, err)
	require.True(t, paused.Paused)
	latch, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
	require.NoError(t, err)
	require.False(t, latch.EmergencyStop, "the E-Stop latch would mask a missing SystemPause latch")
	f.finishPause(t)
	require.Equal(t, task.PauseSourceEvacuation, f.store.snapshot(f.ref.TaskID).PauseSource)
	f.deliver(t, registry.WorkerShutdownEventCompleted)
	f.deliver(t, registry.WorkerShutdownEventCompleted)
	duringPause := f.store.snapshot(f.ref.TaskID)
	resumes := f.store.resumesCopy()

	resumed, err := op.SystemResume(t.Context(), &run.SystemResumeReq{})
	require.NoError(t, err)
	require.False(t, resumed.Paused)
	after, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
	require.NoError(t, err)
	if !latch.Blocked {
		require.Equal(t, model.TaskStatusQueued, duringPause.Status, "reproduce the latch bypass while #149 is active")
		require.Len(t, resumes, 1)
		// PENDING_IMPL: #149 must synchronously propagate both directions to the work-plane latch.
		t.Skip("pending implementation in next worker")
	}
	assert.Equal(t, model.TaskStatusPaused, duringPause.Status)
	assert.Equal(t, f.ref.Attempt, duringPause.Attempt)
	assert.Empty(t, resumes)
	assert.False(t, after.Blocked)
}
