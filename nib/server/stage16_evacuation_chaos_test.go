package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/require"

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	stage16Old        = "worker-old"
	stage16New        = "worker-new"
	stage16Task       = "migration-task/雪"
	stage16Sibling    = "unrelated-task"
	stage16Checkpoint = `{"work_done":42}`
)

type stage16Events chan registry.WorkerShutdownEvent

func (c stage16Events) PublishShutdownEvent(ctx context.Context, ev registry.WorkerShutdownEvent) error {
	select {
	case c <- ev:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type stage16Death struct {
	actorType, taskID string
	notice            registry.WorkerDeadNotification
}

type stage16Notifier struct {
	stage15DeadNotifier
	notices chan stage16Death
}

func (n *stage16Notifier) NotifyWorkerDead(ctx context.Context, typ, id string, notice registry.WorkerDeadNotification) error {
	if err := n.stage15DeadNotifier.NotifyWorkerDead(ctx, typ, id, notice); err != nil {
		return err
	}
	select {
	case n.notices <- stage16Death{typ, id, notice}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type stage16MigrationRig struct {
	*stage15Rig
	events                        stage16Events
	probes                        chan []registry.ProbeTargetSnapshot
	deaths                        chan stage16Death
	pause, save, returnCheckpoint chan struct{}
	saved                         chan error
	oldStarts, newStarts          chan executor.AssignedTask
}

func newStage16MigrationRig(t *testing.T) *stage16MigrationRig {
	t.Helper()
	clock := newStage15Clock()
	router := newStage15TaskRouter(clock.Now)
	f := &stage16MigrationRig{
		stage15Rig: &stage15Rig{t: t, clock: clock, router: router, invoker: &stage15WorkerInvoker{token: stage15WorkerToken, handlers: make(map[string]http.Handler)}},
		events:     make(stage16Events, 4), probes: make(chan []registry.ProbeTargetSnapshot, 4), deaths: make(chan stage16Death, 4),
		pause: make(chan struct{}, 1), save: make(chan struct{}), returnCheckpoint: make(chan struct{}), saved: make(chan error, 1),
		oldStarts: make(chan executor.AssignedTask, 4), newStarts: make(chan executor.AssignedTask, 4),
	}
	f.regActor = genregistry.NewProcessRegistryActor(genregistry.Options{
		Clock: clock.Now, Now: clock.Now, HeartbeatInterval: 5 * time.Second, DeadThreshold: 1,
		ReminderScheduler: stage15ReminderScheduler{},
		ProbeDispatcher:   func(probes []registry.ProbeTargetSnapshot) { f.probes <- probes },
		DeadNotifier:      &stage16Notifier{stage15DeadNotifier{router: router}, f.deaths},
	})
	f.regActor.SetID(registry.GlobalActorID)
	f.regActor.SetStateManager(actorrt.NewMemStateManager())
	router.releaser = &stage15Releaser{actor: f.regActor}
	f.regAdapter = &stage15RegistryAdapter{actor: f.regActor}
	var err error
	f.store, err = blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	f.w = f.register(t, stage16Old, 1, &stage15ChaosExec{fn: f.executeOld})
	f.srv, f.disp = f.newServer(t)
	return f
}

func (f *stage16MigrationRig) newServer(t *testing.T) (*server.Server, *server.Dispatcher) {
	t.Helper()
	disp := &server.Dispatcher{Clock: f.clock.Now, Interval: 10 * time.Millisecond}
	srv := newTestServer(t, server.Config{Tasks: f.router, Registry: f.regActor, Workers: f.invoker,
		AppAPIToken: stage15WorkerToken, Dispatcher: disp, Clock: f.clock.Now})
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	return srv, disp
}

func (f *stage16MigrationRig) register(t *testing.T, id string, slots int, exec *stage15ChaosExec) *worker.TaskWorker {
	t.Helper()
	ex := executor.NewBuiltinExecutor()
	require.NoError(t, ex.Register("chaos.exec", exec))
	w, err := worker.NewTaskWorker(worker.Options{
		ProcessID: id, AppID: id, Capacity: stage15Capacity(slots), Executors: ex,
		Registry: f.regAdapter, Tasks: f.router, BlobStore: f.store, Clock: f.clock.Now,
		ShutdownPublisher: f.events, HeartbeatInterval: 5 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	f.invoker.Register(id, w.MuxWithAppToken(stage15WorkerToken))
	_, err = w.RegisterOnce(t.Context())
	require.NoError(t, err)
	return w
}

func (f *stage16MigrationRig) executeOld(ctx context.Context, a executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
	f.oldStarts <- a
	select {
	case <-ctx.Done():
		return executor.Outcome{}, ctx.Err()
	case <-rt.PauseRequested():
		f.pause <- struct{}{}
	}
	select {
	case <-ctx.Done():
		return executor.Outcome{}, ctx.Err()
	case <-f.save:
	}
	_, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{Data: []byte(stage16Checkpoint)})
	f.saved <- err
	select {
	case <-ctx.Done():
		return executor.Outcome{}, ctx.Err()
	case <-f.returnCheckpoint:
		return executor.Outcome{Status: model.TaskStatusCanceled}, err
	}
}

func (f *stage16MigrationRig) replacement(t *testing.T) *worker.TaskWorker {
	t.Helper()
	return f.register(t, stage16New, 2, &stage15ChaosExec{fn: func(ctx context.Context, a executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
		f.newStarts <- a
		<-ctx.Done()
		return executor.Outcome{}, ctx.Err()
	}})
}

func stage16Await[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out awaiting %s", what)
	}
	var zero T
	return zero
}

func stage16Deliver(t *testing.T, srv *server.Server, event registry.WorkerShutdownEvent, want common.SubscriptionResponseStatus) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"specversion": "1.0", "id": event.EventID, "source": "nib-worker", "type": "com.dapr.event.sent",
		"topic": registry.TopicWorkerShutdown, "pubsubname": daprhost.PubSubComponentName, "datacontenttype": "application/json", "data": event,
	})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/pubsub/nib-worker-shutdown", bytes.NewReader(raw))
	req.Header.Set(common.APITokenKey, stage15WorkerToken)
	req.Header.Set("Content-Type", "application/cloudevents+json")
	rec := httptest.NewRecorder()
	srv.InternalHandler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var ack common.SubscriptionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ack))
	require.Equal(t, want, ack.Status)
}

func TestStage16EvacuationChaos(t *testing.T) {
	t.Run("multi_worker_server_restart", testStage16HotMigration)
	t.Run("single_worker_restart", testStage16SingleWorker)
	t.Run("crash_mid_drain", testStage16Crash)
}

func (f *stage16MigrationRig) start(t *testing.T, id string, observe <-chan executor.AssignedTask) executor.AssignedTask {
	t.Helper()
	owner := stage15Owner("stage16-run", id)
	require.True(t, f.submitTaskHTTP(owner, model.TaskID(owner, 17), 17).Accepted)
	f.step(t.Context())
	return stage16Await(t, observe, id+" execution")
}

func (f *stage16MigrationRig) get(t *testing.T, id string) *task.GetTaskResp {
	t.Helper()
	got, err := f.router.GetTask(t.Context(), &task.GetTaskReq{TaskID: id})
	require.NoError(t, err)
	require.True(t, got.Found)
	return got
}

func (f *stage16MigrationRig) requireLease(t *testing.T, id string) registry.SlotLease {
	t.Helper()
	for _, lease := range f.listProcesses().Leases {
		if lease.LeaseID == id {
			return lease
		}
	}
	t.Fatalf("lease %s not present", id)
	return registry.SlotLease{}
}

func (f *stage16MigrationRig) requireProcess(t *testing.T, id string) registry.ProcessRecord {
	t.Helper()
	for _, p := range f.listProcesses().Processes {
		if p.ProcessID == id {
			return p
		}
	}
	t.Fatalf("process %s not present", id)
	return registry.ProcessRecord{}
}

func (f *stage16MigrationRig) begin(t *testing.T, a executor.AssignedTask, reorder bool) (registry.WorkerShutdownEvent, <-chan error, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- f.w.BeginGracefulShutdown(ctx) }()
	req := stage16Await(t, f.events, "shutdown request publication")
	require.Equal(t, registry.WorkerShutdownEventRequested, req.Kind)
	require.Equal(t, stage16Old, req.ProcessID)
	require.Equal(t, []registry.ShutdownTaskRef{{TaskID: a.TaskID, Generation: a.Generation, Attempt: a.Attempt, LeaseID: a.LeaseID, LeaseKey: a.LeaseKey}}, req.ActiveTasks)
	if reorder {
		early := req
		early.Kind, early.EventID = registry.WorkerShutdownEventCompleted, req.EventID+"/early"
		stage16Deliver(t, f.srv, early, common.SubscriptionResponseStatusRetry)
	}
	stage16Deliver(t, f.srv, req, common.SubscriptionResponseStatusSuccess)
	stage16Await(t, f.pause, "cooperative pause request")
	stage16Deliver(t, f.srv, req, common.SubscriptionResponseStatusSuccess)
	proc := f.requireProcess(t, stage16Old)
	require.Equal(t, registry.StatusHealthy, proc.Status)
	require.Contains(t, proc.Taints, registry.TaintShuttingDown)
	require.Equal(t, 1, proc.ActiveSlots)
	f.requireLease(t, a.LeaseID)
	return req, done, cancel
}

func (f *stage16MigrationRig) finish(t *testing.T, a executor.AssignedTask, req registry.WorkerShutdownEvent, done <-chan error) (registry.WorkerShutdownEvent, *task.GetTaskResp) {
	t.Helper()
	close(f.save)
	require.NoError(t, stage16Await(t, f.saved, "accepted checkpoint"))
	checkpoint := f.get(t, a.TaskID)
	require.Equal(t, model.TaskStatusRunning, checkpoint.Status)
	require.Positive(t, checkpoint.CheckpointSeq)
	require.NotEmpty(t, checkpoint.CheckpointBlobKey)
	f.requireLease(t, a.LeaseID)
	close(f.returnCheckpoint)
	completed := stage16Await(t, f.events, "shutdown completion publication")
	require.NoError(t, stage16Await(t, done, "graceful worker exit"))
	require.Equal(t, registry.WorkerShutdownEventCompleted, completed.Kind)
	require.Equal(t, req.ProcessID, completed.ProcessID)
	require.Equal(t, req.ActiveTasks, completed.ActiveTasks)
	stage15PollUntil(t, 5*time.Second, "evacuation did not retire the old lease and pause the task", func() (bool, error) {
		return f.get(t, a.TaskID).Status == model.TaskStatusPaused && f.requireProcess(t, stage16Old).ActiveSlots == 0, nil
	})
	paused := f.get(t, a.TaskID)
	require.Equal(t, task.PauseSourceEvacuation, paused.PauseSource)
	require.Equal(t, stage16Old, paused.EvacuationProcessID)
	require.Equal(t, a.Attempt, paused.Attempt)
	require.Empty(t, paused.LeaseID)
	require.Equal(t, checkpoint.CheckpointBlobKey, paused.CheckpointBlobKey)
	f.w.Stop()
	return completed, paused
}

func (f *stage16MigrationRig) checkReplacement(t *testing.T, old, next executor.AssignedTask, checkpoint *task.GetTaskResp) {
	t.Helper()
	require.Equal(t, old.TaskID, next.TaskID)
	require.Equal(t, old.Generation, next.Generation)
	require.Equal(t, old.Attempt+1, next.Attempt)
	require.Equal(t, stage16New, next.ProcessID)
	require.NotEmpty(t, next.LeaseID)
	require.NotEqual(t, old.LeaseID, next.LeaseID)
	require.NotEqual(t, old.LeaseKey, next.LeaseKey)
	f.requireLease(t, next.LeaseID)
	if checkpoint != nil {
		require.Equal(t, checkpoint.CheckpointSeq, next.CheckpointSeq)
		require.Equal(t, checkpoint.CheckpointDigest, next.CheckpointDigest)
		require.Equal(t, checkpoint.CheckpointBlobKey, next.CheckpointBlobKey)
		r, _, err := f.store.Get(t.Context(), next.CheckpointBlobKey, "")
		require.NoError(t, err)
		defer r.Close()
		raw, err := io.ReadAll(r)
		require.NoError(t, err)
		require.NotEmpty(t, raw)
	}
}

func (f *stage16MigrationRig) runDispatcher(t *testing.T, d *server.Dispatcher) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); d.Run(ctx) }()
	t.Cleanup(func() { cancel(); stage16Await(t, done, "dispatcher stop") })
}

func testStage16HotMigration(t *testing.T) {
	f := newStage16MigrationRig(t)
	a := f.start(t, stage16Task, f.oldStarts)
	f.replacement(t)
	sibling := f.start(t, stage16Sibling, f.newStarts)
	siblingLease := f.requireLease(t, sibling.LeaseID)
	req, done, _ := f.begin(t, a, true)
	completed, paused := f.finish(t, a, req, done)
	require.NoError(t, f.srv.Stop(t.Context()))
	restarted, d := f.newServer(t)
	for range 2 {
		stage16Deliver(t, restarted, completed, common.SubscriptionResponseStatusSuccess)
	}
	view := f.listProcesses()
	require.Len(t, view.Processes, 1, "graceful exit must archive rather than retain as DEAD")
	require.Equal(t, stage16New, view.Processes[0].ProcessID)
	require.Empty(t, f.deaths)
	require.NoError(t, d.Step(t.Context()))
	next := stage16Await(t, f.newStarts, "migrated task execution")
	f.checkReplacement(t, a, next, paused)
	stage16Deliver(t, restarted, completed, common.SubscriptionResponseStatusSuccess)
	require.NoError(t, d.Step(t.Context()))
	require.Equal(t, next.Attempt, f.get(t, a.TaskID).Attempt)
	require.Empty(t, f.newStarts, "completion replay must not start either task again")
	require.Equal(t, siblingLease, f.requireLease(t, sibling.LeaseID))
	other := f.get(t, sibling.TaskID)
	require.Equal(t, model.TaskStatusRunning, other.Status)
	require.Equal(t, sibling.Attempt, other.Attempt)
	require.Equal(t, sibling.LeaseID, other.LeaseID)
}

func testStage16SingleWorker(t *testing.T) {
	f := newStage16MigrationRig(t)
	a := f.start(t, stage16Task, f.oldStarts)
	req, done, _ := f.begin(t, a, false)
	completed, paused := f.finish(t, a, req, done)
	stage16Deliver(t, f.srv, completed, common.SubscriptionResponseStatusSuccess)
	require.NoError(t, f.disp.Step(t.Context()))
	queued := f.get(t, a.TaskID)
	require.Equal(t, model.TaskStatusQueued, queued.Status)
	require.Empty(t, queued.LeaseID)
	require.NotEmpty(t, queued.PendingClaimKey)
	view := f.listProcesses()
	require.Empty(t, view.Processes)
	require.Empty(t, view.Leases)
	require.Len(t, view.PendingQueue, 1)
	require.Equal(t, queued.PendingClaimKey, view.PendingQueue[0].LeaseKey)
	f.runDispatcher(t, f.disp)
	f.replacement(t)
	f.advance(time.Second) // Let the ordinary dispatcher retry deadline elapse.
	next := stage16Await(t, f.newStarts, "queued task pickup after ordinary registration")
	f.checkReplacement(t, a, next, paused)
	stage16Deliver(t, f.srv, completed, common.SubscriptionResponseStatusSuccess)
	require.NoError(t, f.disp.Step(t.Context()))
	require.Equal(t, next.Attempt, f.get(t, a.TaskID).Attempt)
	require.Empty(t, f.newStarts)
}

func testStage16Crash(t *testing.T) {
	f := newStage16MigrationRig(t)
	a := f.start(t, stage16Task, f.oldStarts)
	_, done, force := f.begin(t, a, false)
	f.invoker.Register(stage16Old, nil)
	force()
	require.ErrorIs(t, stage16Await(t, done, "worker shutdown interruption"), context.Canceled)
	f.w.Stop()
	require.Empty(t, f.events)
	f.requireLease(t, a.LeaseID)
	f.advance(20 * time.Second)
	f.replacement(t)
	f.regActor.ReminderCall(registry.DefaultReminderName, nil, "5s", "5s")
	probes := stage16Await(t, f.probes, "liveness probe")
	require.Len(t, probes, 1)
	p := probes[0]
	require.Equal(t, stage16Old, p.ProcessID)
	require.Equal(t, registry.StatusSuspect, f.requireProcess(t, stage16Old).Status)
	f.requireLease(t, a.LeaseID)
	_, err := f.regActor.ReportProbeResults(t.Context(), &registry.ReportProbeResultsReq{Results: []registry.ProbeResultItem{{
		ProcessID: p.ProcessID, ProbeNonce: p.ProbeNonce, SnapshotHeartbeated: p.SnapshotHeartbeated, ErrorMessage: "worker transport down",
	}}})
	require.NoError(t, err)
	require.Equal(t, registry.StatusDead, f.requireProcess(t, stage16Old).Status)
	f.regActor.ReminderCall(registry.DefaultReminderName, nil, "5s", "5s")
	death := stage16Await(t, f.deaths, "task worker-death delivery")
	require.Equal(t, task.ActorType, death.actorType)
	require.Equal(t, a.TaskID, death.taskID)
	require.Equal(t, a.LeaseID, death.notice.LeaseID)
	require.Equal(t, a.LeaseKey, death.notice.LeaseKey)
	require.Equal(t, stage16Old, death.notice.ProcessID)
	require.Empty(t, f.listProcesses().Leases)
	f.runDispatcher(t, f.disp)
	next := stage16Await(t, f.newStarts, "replacement execution after liveness failure")
	f.checkReplacement(t, a, next, nil)
	require.Empty(t, f.events)
}
