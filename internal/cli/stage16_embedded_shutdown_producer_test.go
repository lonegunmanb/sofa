package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	stage16ProducerAppToken     = "stage16-embedded-producer-token"
	stage16ProducerTaskID       = "task-stage16-α"
	stage16ProducerProcessID    = "worker-stage16-α"
	stage16ProducerLeaseID      = "lease/雪?#"
	stage16ProducerLeaseKey     = "claim/stage16"
	stage16ProducerExecutorName = "stage16.test.executor"
)

// stage16ProducerExecutor models one active task that cooperatively checkpoints on pause.
type stage16ProducerExecutor struct {
	started  sync.Once
	paused   atomic.Bool
	startedC chan struct{}
}

func (e *stage16ProducerExecutor) Execute(
	ctx context.Context,
	_ nibexecutor.AssignedTask,
	rt nibexecutor.Runtime,
) (nibexecutor.Outcome, error) {
	e.started.Do(func() { close(e.startedC) })
	select {
	case <-ctx.Done():
		return nibexecutor.Outcome{}, ctx.Err()
	case <-rt.PauseRequested():
		e.paused.Store(true)
	}
	if _, err := rt.Checkpoints().Save(ctx, nibexecutor.Checkpoint{
		Data: []byte(`{"stage16":"checkpoint-retained"}`),
	}); err != nil {
		return nibexecutor.Outcome{}, err
	}
	return nibexecutor.Outcome{Status: model.TaskStatusCanceled}, nil
}

type stage16ProducerRegistry struct {
	mu        sync.Mutex
	processID string
	appID     string
	taskID    string
	leaseID   string
	leaseKey  string
	observed  []string
}

func (r *stage16ProducerRegistry) snapshotObserved() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.observed)
}

func (r *stage16ProducerRegistry) RegisterProcess(_ context.Context, req *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	r.mu.Lock()
	r.processID = req.ProcessID
	r.appID = req.AppID
	r.mu.Unlock()
	return &registry.RegisterProcessResp{
		Registered:          true,
		Status:              registry.StatusHealthy,
		HeartbeatIntervalMs: 600000,
	}, nil
}

func (r *stage16ProducerRegistry) Heartbeat(context.Context, *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	return &registry.HeartbeatResp{Status: registry.StatusHealthy}, nil
}

func (r *stage16ProducerRegistry) ReportSuspect(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{Status: registry.StatusSuspect}, nil
}

func (r *stage16ProducerRegistry) ClaimSlot(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	return &registry.ClaimSlotResp{}, nil
}

func (r *stage16ProducerRegistry) ReleaseSlot(context.Context, *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	return &registry.ReleaseSlotResp{}, nil
}

func (r *stage16ProducerRegistry) ListProcesses(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return &registry.ListProcessesResp{
		Processes: []registry.ProcessRecord{{ProcessID: r.processID, AppID: r.appID, Status: registry.StatusHealthy}},
		Leases: []registry.SlotLease{{
			LeaseID: r.leaseID, LeaseKey: r.leaseKey, ProcessID: r.processID, AppID: r.appID,
			OwnerActorType: task.ActorType, OwnerActorID: r.taskID,
		}},
	}, nil
}

func (r *stage16ProducerRegistry) UpdateTaints(_ context.Context, req *registry.UpdateTaintsReq) (*registry.UpdateTaintsResp, error) {
	r.mu.Lock()
	if slices.Contains(req.Add, registry.TaintShuttingDown) {
		r.observed = append(r.observed, "requested")
	}
	r.mu.Unlock()
	return &registry.UpdateTaintsResp{
		ProcessID: req.ProcessID,
		Taints:    slices.Clone(req.Add),
		Tainted:   true,
		Updated:   true,
	}, nil
}

func (r *stage16ProducerRegistry) ArchiveShutdownWorker(_ context.Context, req *registry.ArchiveShutdownWorkerReq) (*registry.ArchiveShutdownWorkerResp, error) {
	r.mu.Lock()
	r.observed = append(r.observed, "completed")
	r.mu.Unlock()
	return &registry.ArchiveShutdownWorkerResp{ProcessID: req.ProcessID, Archived: true}, nil
}

func (r *stage16ProducerRegistry) SetAutoResumeBlocked(context.Context, *registry.SetAutoResumeBlockedReq) (*registry.SetAutoResumeBlockedResp, error) {
	return &registry.SetAutoResumeBlockedResp{}, nil
}

func (r *stage16ProducerRegistry) GetAutoResumeBlocked(context.Context, *registry.GetAutoResumeBlockedReq) (*registry.GetAutoResumeBlockedResp, error) {
	return &registry.GetAutoResumeBlockedResp{}, nil
}

type stage16ProducerTasks struct {
	mu             sync.Mutex
	taskID         string
	processID      string
	appID          string
	leaseID        string
	leaseKey       string
	checkpoints    []*task.CheckpointReq
	pauseActorCall int
	resumeCalls    int
	queued         bool
	queuedAt       atomic.Int64
}

func (t *stage16ProducerTasks) checkpointsSnapshot() []*task.CheckpointReq {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.checkpoints)
}

func (t *stage16ProducerTasks) pauseActorCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pauseActorCall
}

func (t *stage16ProducerTasks) resumeCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.resumeCalls
}

func (t *stage16ProducerTasks) isQueued() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.queued
}

func (t *stage16ProducerTasks) BindLease(_ context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	return &task.BindLeaseResp{Accepted: true, Attempt: req.Attempt}, nil
}

func (t *stage16ProducerTasks) StartExecution(context.Context, *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	return &task.StartExecutionResp{Accepted: true, Status: model.TaskStatusRunning}, nil
}

func (t *stage16ProducerTasks) Checkpoint(_ context.Context, req *task.CheckpointReq) (*task.CheckpointResp, error) {
	t.mu.Lock()
	t.checkpoints = append(t.checkpoints, req)
	t.mu.Unlock()
	return &task.CheckpointResp{Accepted: true}, nil
}

func (t *stage16ProducerTasks) CompleteTask(context.Context, *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	return &task.CompleteTaskResp{Accepted: true, Terminal: true}, nil
}

func (t *stage16ProducerTasks) WaitForHuman(context.Context, *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
	return &task.WaitForHumanResp{Accepted: true, Status: model.TaskStatusWaitingHuman}, nil
}

func (t *stage16ProducerTasks) SubmitDecision(context.Context, *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	return &task.SubmitDecisionResp{Accepted: true}, nil
}

func (t *stage16ProducerTasks) GetTask(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
	t.mu.Lock()
	resp := &task.GetTaskResp{
		Found:               true,
		Spec:                model.TaskSpec{TaskID: t.taskID, Generation: 1, Executor: stage16ProducerExecutorName},
		Status:              model.TaskStatusRunning,
		Generation:          1,
		Attempt:             1,
		LeaseID:             t.leaseID,
		LeaseKey:            t.leaseKey,
		ProcessID:           t.processID,
		AppID:               t.appID,
		PauseSource:         task.PauseSourceEvacuation,
		EvacuationProcessID: t.processID,
	}
	if t.pauseActorCall > 0 {
		resp.Status = model.TaskStatusPaused
	}
	t.mu.Unlock()
	return resp, nil
}

func (t *stage16ProducerTasks) SubmitTask(context.Context, *task.SubmitTaskReq) (*task.SubmitTaskResp, error) {
	return &task.SubmitTaskResp{}, nil
}

func (t *stage16ProducerTasks) PauseTask(context.Context, *task.PauseTaskReq) (*task.PauseTaskResp, error) {
	t.mu.Lock()
	t.pauseActorCall++
	t.mu.Unlock()
	return &task.PauseTaskResp{Accepted: true, Status: model.TaskStatusPaused}, nil
}

func (t *stage16ProducerTasks) ResumeTask(context.Context, *task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	t.mu.Lock()
	t.resumeCalls++
	t.queued = true
	t.queuedAt.Store(time.Now().UnixNano())
	t.mu.Unlock()
	return &task.ResumeTaskResp{Accepted: true, Status: model.TaskStatusQueued}, nil
}

func (t *stage16ProducerTasks) CancelTask(context.Context, *task.CancelTaskReq) (*task.CancelTaskResp, error) {
	return &task.CancelTaskResp{}, nil
}

func (t *stage16ProducerTasks) AckTaskTerminal(context.Context, *task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
	return &task.AckTaskTerminalResp{}, nil
}

func (t *stage16ProducerTasks) WaitHuman(context.Context, *task.WaitHumanReq) (*task.WaitHumanResp, error) {
	return &task.WaitHumanResp{}, nil
}

func (t *stage16ProducerTasks) RecordPendingClaim(context.Context, *task.RecordPendingClaimReq) (*task.RecordPendingClaimResp, error) {
	return &task.RecordPendingClaimResp{}, nil
}

func (t *stage16ProducerTasks) ClearPendingClaim(context.Context, *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
	return &task.ClearPendingClaimResp{}, nil
}

func (t *stage16ProducerTasks) WorkerDead(context.Context, string, *task.WorkerDeadReq) (*task.WorkerDeadResp, error) {
	return &task.WorkerDeadResp{}, nil
}

// stage16ProducerWorkers forwards the coordinator's pause RPC across the real worker HTTP boundary.
type stage16ProducerWorkers struct {
	workerURL string
	token     string
	pauses    atomic.Int64
}

func (w *stage16ProducerWorkers) StartTask(context.Context, string, *worker.StartTaskReq) (*worker.StartTaskResp, error) {
	return &worker.StartTaskResp{}, nil
}

func (w *stage16ProducerWorkers) PauseTask(ctx context.Context, _ string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, w.workerURL+"/pause_task", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set(common.APITokenKey, w.token)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("worker pause_task returned %d: %s", resp.StatusCode, body)
	}
	var out worker.ControlTaskResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	w.pauses.Add(1)
	return &out, nil
}

func (w *stage16ProducerWorkers) AbortTask(context.Context, string, *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	return &worker.ControlTaskResp{}, nil
}

func (w *stage16ProducerWorkers) EnqueueDecision(context.Context, string, *worker.EnqueueDecisionReq) (*worker.EnqueueDecisionResp, error) {
	return &worker.EnqueueDecisionResp{}, nil
}

// stage16RecordingShutdownPublisher observes events while delegating to the production
// embeddedShutdownPublisher that delivers directly to the embedded nib server receiver.
type stage16RecordingShutdownPublisher struct {
	inner worker.WorkerShutdownPublisher
	mu    sync.Mutex
	kinds []string
}

func (p *stage16RecordingShutdownPublisher) PublishShutdownEvent(ctx context.Context, event registry.WorkerShutdownEvent) error {
	p.mu.Lock()
	p.kinds = append(p.kinds, event.Kind)
	p.mu.Unlock()
	return p.inner.PublishShutdownEvent(ctx, event)
}

func (p *stage16RecordingShutdownPublisher) publishedKinds() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.kinds)
}

func TestStage16EmbeddedShutdownProducer(t *testing.T) {
	t.Run("embedded normal shutdown drains active task and queues before teardown", testStage16EmbeddedShutdownProducer)
	t.Run("external endpoint has no embedded worker or producer", func(t *testing.T) {
		plane, err := newDevNibWorkPlane(t.Context(), devServerConfig{NibEndpoint: "http://127.0.0.1:18080"}, &devEnvironment{absStateDir: t.TempDir()}, func() daprclient.Client { return nil })
		require.NoError(t, err)
		require.Nil(t, plane.server, "external nib owns its worker and shutdown subscription")
		require.Nil(t, plane.worker, "sofa must not launch a co-located worker for --nib-endpoint")
		require.NoError(t, plane.gracefulDrain(t.Context()), "external mode has no local worker to drain")
	})
}

func testStage16EmbeddedShutdownProducer(t *testing.T) {
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)

	reg := &stage16ProducerRegistry{
		taskID: stage16ProducerTaskID, leaseID: stage16ProducerLeaseID, leaseKey: stage16ProducerLeaseKey,
	}
	tasks := &stage16ProducerTasks{
		taskID: stage16ProducerTaskID, processID: stage16ProducerProcessID, appID: "sofa-dev",
		leaseID: stage16ProducerLeaseID, leaseKey: stage16ProducerLeaseKey,
	}

	dispatcher := &nibserver.Dispatcher{Interval: 10 * time.Millisecond, Clock: func() time.Time { return time.Now().UTC() }}
	workers := &stage16ProducerWorkers{token: stage16ProducerAppToken}
	tracker := newEmbeddedEvacuationTracker()
	nibSrv, err := nibserver.New(nibserver.Config{
		DevMode:    true,
		PublicAddr: "127.0.0.1:0",
		Registry:   reg,
		Tasks:      embeddedTrackedTaskClient{TaskClient: tasks, tracker: tracker},
		Workers:    workers,
		Dispatcher: dispatcher,
	})
	require.NoError(t, err, "embedded nib server must mount the production evacuation coordinator")
	require.NoError(t, nibSrv.StartPublic(t.Context()))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = nibSrv.Stop(ctx)
	})

	publisher := &stage16RecordingShutdownPublisher{
		inner: embeddedShutdownPublisher{server: nibSrv, tracker: tracker},
	}
	executor := &stage16ProducerExecutor{startedC: make(chan struct{})}
	executors := nibexecutor.NewBuiltinExecutor()
	require.NoError(t, executors.Register(stage16ProducerExecutorName, executor))

	w, err := newEmbeddedTaskWorkerWithShutdownPublisher(workerRuntimeOptions{
		ProcessID:              stage16ProducerProcessID,
		AppID:                  "sofa-dev",
		DevMode:                true,
		AllowHostSandbox:       true,
		MaxConcurrency:         1,
		Arch:                   "amd64",
		TotalMilliCPU:          4000,
		AllocatableMilliCPU:    4000,
		TotalMemoryBytes:       8 << 30,
		AllocatableMemoryBytes: 8 << 30,
		BlobStore:              store,
		Executors:              executors,
		Registry:               reg,
		Tasks:                  tasks,
	}, publisher)
	require.NoError(t, err, "production embedded worker wiring must install the shutdown publisher")

	workerHTTP := httptest.NewServer(w.MuxWithAppToken(stage16ProducerAppToken))
	t.Cleanup(workerHTTP.Close)
	workers.workerURL = workerHTTP.URL

	resp, err := w.RegisterOnce(t.Context())
	require.NoError(t, err)
	require.True(t, resp.Registered)

	start := worker.StartTaskReq{
		TaskID:     stage16ProducerTaskID,
		Generation: 1,
		Attempt:    1,
		LeaseID:    stage16ProducerLeaseID,
		LeaseKey:   stage16ProducerLeaseKey,
		ProcessID:  stage16ProducerProcessID,
		Spec: model.TaskSpec{
			TaskID:     stage16ProducerTaskID,
			Owner:      model.OwnerRef{Namespace: "default", Kind: "Run", ID: "run-stage16"},
			Executor:   stage16ProducerExecutorName,
			Generation: 1,
			Payload:    json.RawMessage(`{"run_id":"run-stage16","node_addr":"worker","epoch":1}`),
		},
	}
	rawStart, err := json.Marshal(start)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, workerHTTP.URL+"/start_task", bytes.NewReader(rawStart))
	require.NoError(t, err)
	req.Header.Set(common.APITokenKey, stage16ProducerAppToken)
	req.Header.Set("Content-Type", "application/json")
	startResp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	startBody, err := io.ReadAll(startResp.Body)
	require.NoError(t, err)
	require.NoError(t, startResp.Body.Close())
	require.Equal(t, http.StatusOK, startResp.StatusCode, string(startBody))
	select {
	case <-executor.startedC:
	case <-time.After(5 * time.Second):
		t.Fatal("active task did not start executing")
	}
	require.Equal(t, 1, w.ActiveTasks())

	plane := &nibWorkPlane{server: nibSrv, worker: w}
	drainCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, plane.gracefulDrain(drainCtx), "normal embedded shutdown must complete graceful drain")
	require.True(t, executor.paused.Load(), "embedded drain must deliver the cooperative pause to the active task")

	require.Equal(t, []string{registry.WorkerEventShutdownRequested, registry.WorkerEventShutdownCompleted}, publisher.publishedKinds())
	require.Equal(t, []string{"requested", "completed"}, reg.snapshotObserved(),
		"requested then completed must reach the embedded evacuation coordinator in order")
	require.Eventually(t, func() bool {
		return workers.pauses.Load() >= 1 && tasks.pauseActorCount() == 1
	}, 5*time.Second, 5*time.Millisecond,
		"coordinator must invoke the worker pause RPC and pause the task actor after the worker handoff")

	checkpoints := tasks.checkpointsSnapshot()
	require.Len(t, checkpoints, 1, "cooperative pause must persist the task checkpoint before teardown")
	cp := checkpoints[0]
	require.Equal(t, stage16ProducerTaskID, cp.TaskID)
	require.EqualValues(t, 1, cp.Generation)
	require.EqualValues(t, 1, cp.Attempt)
	require.Equal(t, stage16ProducerLeaseID, cp.LeaseID)
	require.Equal(t, uint64(1), cp.CheckpointSeq)
	require.NotEmpty(t, cp.OutcomeDigest)
	require.NotEmpty(t, cp.BlobKey)
	meta, err := store.Stat(t.Context(), cp.BlobKey)
	require.NoError(t, err, "checkpoint blob must be retained in the shared blob store")
	require.NotZero(t, meta.SizeBytes)

	require.True(t, tasks.isQueued(), "evacuated task must be queued before teardown")
	require.Equal(t, 1, tasks.resumeCount(), "completion handling must resume the evacuated task exactly once")

	// Teardown happens only after completion handling, and must not produce another queue.
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopCancel()
	require.NoError(t, plane.stop(stopCtx))
	require.Equal(t, 1, tasks.resumeCount(), "teardown must not re-resume or duplicate the queued task")
	require.Equal(t, []string{"requested", "completed"}, reg.snapshotObserved())
}
