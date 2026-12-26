package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	appcfg "github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	sofaserver "github.com/lonegunmanb/sofa/internal/server"
	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/model"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	stage16Token = "integration-fixture-token"
	stage16RunID = "stage16-live-run"
	stage16OldID = "worker-draining"
	stage16NewID = "worker-replacement"
)

const stage16Plan = `
source "project" {
  url = "https://github.com/example/sofa.git"
  branch = "main"
}
sandbox "go_env" {
  runtime = "podman"
  image = "ghcr.io/example/go:1.27"
}
harness "copilot" {}
worker "w1" {
  upstream = source.project
  model = "gpt-5"
  system_prompt = "Do the work"
}
`

type stage16PlanGit struct{ git.GitAdapter }

func (stage16PlanGit) ResolveBranchSHA(context.Context, string, string, git.AuthConfig) (string, error) {
	return strings.Repeat("a", 40), nil
}

func (stage16PlanGit) AnchorBranchAtCommit(context.Context, string, string, string, string, git.AuthConfig) error {
	return nil
}

type stage16ReminderScheduler struct{}

func (stage16ReminderScheduler) RegisterReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}
func (stage16ReminderScheduler) UnregisterReminder(context.Context, string, string, string) error {
	return nil
}

type stage16TaskBoundary struct{ *gentask.TaskActor }

func (a stage16TaskBoundary) WorkerDead(ctx context.Context, _ string, req *task.WorkerDeadReq) (*task.WorkerDeadResp, error) {
	return a.OnWorkerDead(ctx, req)
}

type stage16ReleaseBoundary struct {
	reg *genregistry.ProcessRegistryActor
}

func (r stage16ReleaseBoundary) ReleaseClaim(ctx context.Context, req task.ReleaseClaimReq) (task.ReleaseClaimResp, error) {
	_, err := r.reg.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: req.LeaseID, LeaseKey: req.LeaseKey})
	return task.ReleaseClaimResp{Closed: err == nil}, err
}

type stage16Events chan registry.WorkerShutdownEvent

func (c stage16Events) PublishShutdownEvent(ctx context.Context, ev registry.WorkerShutdownEvent) error {
	select {
	case c <- ev:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type stage16Executor struct {
	starts chan executor.AssignedTask
	drain  bool
}

func (e stage16Executor) Execute(ctx context.Context, a executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
	e.starts <- a
	if !e.drain {
		<-ctx.Done()
		return executor.Outcome{}, ctx.Err()
	}
	select {
	case <-rt.PauseRequested():
		_, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{Data: []byte(`{"progress":7}`)})
		return executor.Outcome{Status: model.TaskStatusCanceled}, err
	case <-ctx.Done():
		return executor.Outcome{}, ctx.Err()
	}
}

type stage16WorkerWire map[string]http.Handler

func stage16Invoke[Response any](ctx context.Context, h http.Handler, path string, request any) (*Response, error) {
	raw, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	if h == nil {
		return nil, fmt.Errorf("worker route missing: %s", path)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set(common.APITokenKey, stage16Token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code >= http.StatusBadRequest {
		return nil, fmt.Errorf("%s: HTTP %d: %s", path, rec.Code, rec.Body)
	}
	var resp Response
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (w stage16WorkerWire) StartTask(ctx context.Context, app string, req *worker.StartTaskReq) (*worker.StartTaskResp, error) {
	return stage16Invoke[worker.StartTaskResp](ctx, w[app], "/start_task", req)
}

func (w stage16WorkerWire) PauseTask(ctx context.Context, app string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	return stage16Invoke[worker.ControlTaskResp](ctx, w[app], "/pause_task", req)
}

func (w stage16WorkerWire) AbortTask(ctx context.Context, app string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	return stage16Invoke[worker.ControlTaskResp](ctx, w[app], "/abort_task", req)
}

func (w stage16WorkerWire) EnqueueDecision(ctx context.Context, app string, req *worker.EnqueueDecisionReq) (*worker.EnqueueDecisionResp, error) {
	return stage16Invoke[worker.EnqueueDecisionResp](ctx, w[app], "/enqueue_decision", req)
}

type stage16RunGate struct{ *run.OperatorActor }

func (g stage16RunGate) GetSystemPauseStatus(ctx context.Context) (*run.SystemPauseResp, error) {
	return g.GetSystemPause(ctx, &run.GetSystemPauseReq{})
}

// Hold per-run fanout to expose the window where only the global latch can
// prevent a late shutdown callback from resuming a task.
type stage16RunController struct {
	run.SystemRunController
	actor    *run.RunActor
	gate     <-chan struct{}
	arrived  chan string
	finished chan error
}

func (c *stage16RunController) PauseRun(ctx context.Context, id string, req *run.PauseRunReq) (*run.PauseRunResp, error) {
	c.arrived <- id
	<-c.gate
	resp, err := c.actor.PauseRun(ctx, req)
	if err == nil && resp.ErrorCode != "" {
		err = fmt.Errorf("PauseRun: %s: %s", resp.ErrorCode, resp.ErrorMessage)
	}
	c.finished <- err
	return resp, err
}

type stage16Migration struct {
	registry             *genregistry.ProcessRegistryActor
	store                *blob.LocalStore
	task                 stage16TaskBoundary
	old                  *worker.TaskWorker
	events               stage16Events
	oldStarts, newStarts chan executor.AssignedTask
	dispatcher           *nibserver.Dispatcher
	callback             string
	client               *nibclient.Client
	operator             *run.OperatorActor
	run                  *run.RunActor
	controller           *stage16RunController
	fanout               chan struct{}
}

func newStage16Migration(t *testing.T, embedded bool) *stage16Migration {
	t.Helper()
	ctx := t.Context()
	f := &stage16Migration{
		events: make(stage16Events, 4), oldStarts: make(chan executor.AssignedTask, 4), newStarts: make(chan executor.AssignedTask, 4),
		dispatcher: &nibserver.Dispatcher{}, fanout: make(chan struct{}),
	}
	t.Cleanup(func() {
		select {
		case <-f.fanout:
		default:
			close(f.fanout)
		}
	})
	f.registry = genregistry.NewProcessRegistryActor(genregistry.Options{})
	f.registry.SetID(registry.GlobalActorID)
	f.registry.SetStateManager(actorrt.NewMemStateManager())
	f.task = stage16TaskBoundary{gentask.NewTaskActor(gentask.Options{Releaser: stage16ReleaseBoundary{f.registry}, ReminderScheduler: stage16ReminderScheduler{}})}
	f.task.SetID(model.TaskID(model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: stage16RunID, SubID: "worker.w1"}, 1))
	f.task.SetStateManager(actorrt.NewMemStateManager())
	var err error
	f.store, err = blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	f.old = f.makeWorker(t, stage16OldID, stage16Executor{f.oldStarts, true})
	replacement := f.makeWorker(t, stage16NewID, stage16Executor{f.newStarts, false})
	w := stage16WorkerWire{stage16OldID: f.old.MuxWithAppToken(stage16Token), stage16NewID: replacement.MuxWithAppToken(stage16Token)}
	_, err = f.old.RegisterOnce(ctx)
	require.NoError(t, err)
	f.mountServers(t, embedded, w)
	f.startRun(t)
	require.NoError(t, f.dispatcher.Step(ctx))
	_, err = replacement.RegisterOnce(ctx)
	require.NoError(t, err)
	return f
}

func (f *stage16Migration) makeWorker(t *testing.T, id string, e stage16Executor) *worker.TaskWorker {
	t.Helper()
	ex := executor.NewBuiltinExecutor()
	require.NoError(t, ex.Register(run.NibWorkerExecutor, e))
	w, err := worker.NewTaskWorker(worker.Options{ProcessID: id, AppID: id, Registry: f.registry, Tasks: f.task,
		Executors: ex, BlobStore: f.store, ShutdownPublisher: f.events,
		Capacity: worker.Capacity{Arch: "amd64", MaxConcurrency: 1, TotalMilliCPU: 10000, AllocatableMilliCPU: 10000, TotalMemoryBytes: 16 << 30, AllocatableMemoryBytes: 16 << 30},
	})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	return w
}

func (f *stage16Migration) mountServers(t *testing.T, embedded bool, w stage16WorkerWire) {
	t.Helper()
	s, err := nibserver.New(nibserver.Config{DevMode: embedded, APIToken: stage16Token, AppAPIToken: stage16Token,
		Registry: f.registry, Tasks: f.task, Workers: w, Dispatcher: f.dispatcher})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Stop(context.Background())) })
	public := httptest.NewServer(s.PublicHandler())
	t.Cleanup(public.Close)
	f.client = nibclient.New(public.URL, stage16Token)
	if !embedded {
		internal := httptest.NewServer(s.InternalHandler())
		t.Cleanup(internal.Close)
		f.callback = internal.URL
	} else {
		sofa, err := sofaserver.New(sofaserver.Config{DevMode: true, PublicAddr: "127.0.0.1:0", InternalAddr: "127.0.0.1:0",
			APIToken: stage16Token, AppAPIToken: stage16Token, WorkerShutdownHandler: s.HandleWorkerShutdownEvent})
		require.NoError(t, err)
		require.NoError(t, sofa.Start(t.Context()))
		t.Cleanup(func() { require.NoError(t, sofa.Stop(context.Background())) })
		f.callback = "http://" + sofa.InternalAddr()
	}
}

func (f *stage16Migration) startRun(t *testing.T) {
	t.Helper()
	f.controller = &stage16RunController{gate: f.fanout, arrived: make(chan string, 4), finished: make(chan error, 4)}
	f.operator = run.NewOperatorActor(run.OperatorOptions{NibClient: f.client, SystemRunController: f.controller})
	f.operator.SetID(run.GlobalOperatorActorID)
	f.operator.SetStateManager(actorrt.NewMemStateManager())
	f.run = run.NewRunActor(run.RunOptions{OperatorIndex: stage16RunGate{f.operator}, NibClient: f.client,
		BlobStore: f.store, BundleCacheRoot: t.TempDir(), GitAdapter: stage16PlanGit{}, Hooks: sofahooks.SofaRunHooks{}})
	f.run.SetID(stage16RunID)
	f.run.SetStateManager(actorrt.NewMemStateManager())
	f.controller.actor = f.run
	meta := stage16SavePlan(t, f.store)
	resp, err := f.run.StartRun(t.Context(), &run.StartRunReq{RunID: stage16RunID, Namespace: "dev", PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256})
	require.NoError(t, err)
	require.True(t, resp.Accepted, "%+v", resp)
}

func stage16SavePlan(t *testing.T, store blob.Store) blob.ObjectMeta {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.sofa.hcl"), []byte(stage16Plan), 0o600))
	loaded, diags, err := appcfg.LoadDirectoryContext(t.Context(), root)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())
	cfg := planner.NewSofaConfig(planner.ConfigArgs{Context: t.Context(), Directory: root, BundlePath: "config"})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())
	p, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)
	archive := filepath.Join(t.TempDir(), "plan.sofaplan")
	require.NoError(t, plan.SaveArchive(archive, p, plan.ArchiveSource{ConfigDir: root}))
	file, err := os.Open(archive)
	require.NoError(t, err)
	defer func() { require.NoError(t, file.Close()) }()
	meta, err := store.Put(t.Context(), "runs/"+stage16RunID+"/plan/plan.sofaplan", file, "")
	require.NoError(t, err)
	return meta
}

func stage16Receive[T any](t *testing.T, ch <-chan T, label string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
	var zero T
	return zero
}

func (f *stage16Migration) deliver(t *testing.T, ev registry.WorkerShutdownEvent) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"id": ev.EventID, "source": "/nib/worker", "specversion": "1.0", "type": "com.dapr.event.sent",
		"datacontenttype": "application/json", "pubsubname": daprhost.PubSubComponentName,
		"topic": registry.TopicWorkerShutdown, "data": ev,
	})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.callback+"/pubsub/nib-worker-shutdown", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set(common.APITokenKey, stage16Token)
	req.Header.Set("Content-Type", "application/cloudevents+json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var ack common.SubscriptionResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&ack))
	require.Equal(t, common.SubscriptionResponseStatusSuccess, ack.Status)
}

func (f *stage16Migration) get(t *testing.T, a executor.AssignedTask) *task.GetTaskResp {
	t.Helper()
	got, err := f.client.GetTask(t.Context(), a.TaskID, a.Generation)
	require.NoError(t, err)
	require.True(t, got.Found)
	return got
}

func (f *stage16Migration) park(t *testing.T, a executor.AssignedTask) registry.WorkerShutdownEvent {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.old.BeginGracefulShutdown(ctx) }()
	requested := stage16Receive(t, f.events, "shutdown_requested")
	require.Equal(t, registry.WorkerShutdownEventRequested, requested.Kind)
	require.Equal(t, []registry.ShutdownTaskRef{{TaskID: a.TaskID, Generation: a.Generation, Attempt: a.Attempt, LeaseID: a.LeaseID, LeaseKey: a.LeaseKey}}, requested.ActiveTasks)
	f.deliver(t, requested)
	completed := stage16Receive(t, f.events, "shutdown_completed")
	require.NoError(t, stage16Receive(t, done, "worker shutdown"))
	require.Equal(t, registry.WorkerShutdownEventCompleted, completed.Kind)
	require.Equal(t, requested.ActiveTasks, completed.ActiveTasks)
	require.Eventually(t, func() bool {
		got, err := f.client.GetTask(ctx, a.TaskID, a.Generation)
		return err == nil && got.Status == model.TaskStatusPaused && got.LeaseID == ""
	}, 5*time.Second, 5*time.Millisecond)
	return completed
}

func TestStage16WorkerShutdownMigrationWireRecovery(t *testing.T) {
	for _, mode := range []string{"embedded", "standalone"} {
		t.Run(mode, func(t *testing.T) {
			for _, control := range []string{"none", "system_pause", "estop", "manual"} {
				t.Run(control, func(t *testing.T) { testStage16MigrationControl(t, mode == "embedded", control) })
			}
		})
	}
}

func testStage16MigrationControl(t *testing.T, embedded bool, control string) {
	f := newStage16Migration(t, embedded)
	state, err := f.run.GetRunState(t.Context(), &run.GetRunStateReq{})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusRunning, state.Status, "state: %+v", state)
	require.Len(t, state.Nodes, 1)
	require.NotEmpty(t, state.Nodes[0].TaskID, "%+v", state.Nodes[0])
	before := stage16Receive(t, f.oldStarts, "RunActor task execution")
	require.Equal(t, before.TaskID, state.Nodes[0].TaskID)
	require.Equal(t, before.Generation, state.Nodes[0].Generation)
	active := f.get(t, before)
	require.Equal(t, model.TaskStatusRunning, active.Status)
	require.Equal(t, stage16RunID, active.Spec.Owner.ID)
	require.Equal(t, "worker.w1", active.Spec.Owner.SubID)
	f.checkLatch(t, false)
	completed := f.park(t, before)
	parked := f.get(t, before)
	require.Equal(t, task.PauseSourceEvacuation, parked.PauseSource)
	require.Equal(t, before.ProcessID, parked.EvacuationProcessID)
	require.Equal(t, before.Attempt, parked.Attempt)
	require.Positive(t, parked.CheckpointSeq)
	f.apply(t, control)
	fenced := f.get(t, before)
	f.deliver(t, completed)
	require.NoError(t, f.dispatcher.Step(t.Context()))
	f.deliver(t, completed)
	require.NoError(t, f.dispatcher.Step(t.Context()))
	if control == "none" {
		f.checkMigration(t, before, parked)
		return
	}
	f.checkPaused(t, before, parked, fenced, control)
}

func (f *stage16Migration) apply(t *testing.T, control string) {
	t.Helper()
	ctx := t.Context()
	switch control {
	case "system_pause":
		resp, err := f.operator.SystemPause(ctx, &run.SystemPauseReq{Reason: "system pause during evacuation"})
		require.NoError(t, err)
		require.True(t, resp.Paused)
		require.False(t, resp.EStop)
	case "estop":
		resp, err := f.operator.SystemEmergencyStop(ctx, &run.SystemEmergencyStopReq{Reason: "emergency stop during evacuation"})
		require.NoError(t, err)
		require.True(t, resp.Paused)
		require.True(t, resp.EStop)
	case "manual":
		resp, err := f.run.PauseRun(ctx, &run.PauseRunReq{Reason: "operator owns this task pause"})
		require.NoError(t, err)
		require.Empty(t, resp.ErrorCode, resp.ErrorMessage)
		require.True(t, resp.Paused)
	}
	global := control == "system_pause" || control == "estop"
	f.checkLatch(t, global)
	if global {
		require.Equal(t, stage16RunID, stage16Receive(t, f.controller.arrived, "operator pause fanout"))
	}
}

func (f *stage16Migration) checkLatch(t *testing.T, want bool) {
	t.Helper()
	latch, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
	require.NoError(t, err)
	require.Equal(t, want, latch.Blocked)
	require.False(t, latch.EmergencyStop, "a separate registry emergency flag must not mask the OperatorActor latch")
}

func (f *stage16Migration) checkMigration(t *testing.T, before executor.AssignedTask, parked *task.GetTaskResp) {
	t.Helper()
	next := stage16Receive(t, f.newStarts, "replacement execution")
	require.Equal(t, stage16NewID, next.ProcessID)
	require.Equal(t, before.TaskID, next.TaskID)
	require.Equal(t, before.Generation, next.Generation)
	require.Equal(t, before.Attempt+1, next.Attempt)
	require.NotEqual(t, before.LeaseID, next.LeaseID)
	require.Equal(t, parked.CheckpointBlobKey, next.CheckpointBlobKey)
	require.Equal(t, parked.CheckpointSeq, next.CheckpointSeq)
	require.Equal(t, next.Attempt, f.get(t, before).Attempt)
	require.Empty(t, f.newStarts)
}

func (f *stage16Migration) checkPaused(t *testing.T, a executor.AssignedTask, parked, fenced *task.GetTaskResp, control string) {
	t.Helper()
	final := f.get(t, a)
	want := task.PauseSourceEvacuation
	if control == "manual" {
		want = task.PauseSourceManual
		require.True(t, final.ManualPaused)
		require.Empty(t, final.EvacuationProcessID)
		require.Equal(t, parked.ControlVersion+1, final.ControlVersion)
	} else {
		require.Equal(t, a.ProcessID, final.EvacuationProcessID)
		require.Equal(t, parked.ControlVersion, final.ControlVersion)
	}
	require.Equal(t, want, final.PauseSource)
	require.Equal(t, fenced.PauseSource, final.PauseSource)
	require.Equal(t, model.TaskStatusPaused, final.Status)
	require.Equal(t, a.Attempt, final.Attempt)
	require.Equal(t, a.Generation, final.Generation)
	require.Equal(t, parked.CheckpointBlobKey, final.CheckpointBlobKey)
	require.Equal(t, parked.CheckpointSeq, final.CheckpointSeq)
	require.Equal(t, parked.CheckpointDigest, final.CheckpointDigest)
	require.Equal(t, fenced.Spec.Owner, final.Spec.Owner)
	require.Empty(t, final.LeaseID)
	require.Empty(t, f.newStarts)
	if control != "manual" {
		close(f.fanout)
		require.NoError(t, stage16Receive(t, f.controller.finished, "operator RunActor transition"))
	}
}
