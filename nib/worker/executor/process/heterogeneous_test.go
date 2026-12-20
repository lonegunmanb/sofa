package process

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry/domain"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

type mutableTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *mutableTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *mutableTestClock) Advance(duration time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(duration)
	c.mu.Unlock()
}

type domainRegistryClient struct {
	mu            sync.Mutex
	state         domain.State
	policy        domain.Policy
	clock         *mutableTestClock
	claims        []*registry.ClaimSlotReq
	responses     []*registry.ClaimSlotResp
	heartbeats    map[string]int
	registrations map[string]int
}

func (c *domainRegistryClient) ClaimSlot(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, resp, err := domain.Claim(&c.state, c.policy, req, c.clock.Now())
	c.claims = append(c.claims, cloneClaimRequest(req))
	if resp != nil {
		c.responses = append(c.responses, cloneClaimResponse(resp))
	}
	return resp, err
}

func (c *domainRegistryClient) ReleaseSlot(_ context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, resp, err := domain.Release(&c.state, c.policy, req, c.clock.Now())
	return resp, err
}

func (c *domainRegistryClient) RegisterProcess(_ context.Context, req *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.registrations == nil {
		c.registrations = make(map[string]int)
	}
	c.registrations[req.ProcessID]++
	_, resp, err := domain.Register(&c.state, req, c.clock.Now())
	return resp, err
}

func (c *domainRegistryClient) Heartbeat(_ context.Context, req *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.heartbeats == nil {
		c.heartbeats = make(map[string]int)
	}
	c.heartbeats[req.ProcessID]++
	_, resp, err := domain.Heartbeat(&c.state, req, c.clock.Now())
	return resp, err
}

func (c *domainRegistryClient) processRecord(processID string) (registry.ProcessRecord, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	proc, ok := c.state.Processes[processID]
	if !ok {
		return registry.ProcessRecord{}, false
	}
	proc.SupportedExecutors = append([]string(nil), proc.SupportedExecutors...)
	proc.Taints = append([]string(nil), proc.Taints...)
	return proc, true
}

func (c *domainRegistryClient) markDead(processID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	proc, ok := c.state.Processes[processID]
	if !ok {
		return false
	}
	deadAt := c.clock.Now()
	proc.Status = registry.StatusDead
	proc.DeadAt = &deadAt
	c.state.Processes[processID] = proc
	return true
}

func (c *domainRegistryClient) heartbeatCount(processID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.heartbeats[processID]
}

func (c *domainRegistryClient) registrationCount(processID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.registrations[processID]
}

func (c *domainRegistryClient) ReportSuspect(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{Status: registry.StatusSuspect}, nil
}

func (c *domainRegistryClient) ListProcesses(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	return &registry.ListProcessesResp{}, nil
}

func (c *domainRegistryClient) UpdateTaints(context.Context, *registry.UpdateTaintsReq) (*registry.UpdateTaintsResp, error) {
	return &registry.UpdateTaintsResp{}, nil
}

func cloneClaimRequest(req *registry.ClaimSlotReq) *registry.ClaimSlotReq {
	copied := *req
	copied.Tolerations = append([]string(nil), req.Tolerations...)
	copied.Constraints = append([]sched.Constraint(nil), req.Constraints...)
	copied.Affinities = append([]sched.Affinity(nil), req.Affinities...)
	copied.RequestedDevices = append([]sched.RequestedDevice(nil), req.RequestedDevices...)
	return &copied
}

func cloneClaimResponse(resp *registry.ClaimSlotResp) *registry.ClaimSlotResp {
	copied := *resp
	copied.DeviceIDs = append([]string(nil), resp.DeviceIDs...)
	copied.AllocatedDevices = append([]model.AllocatedDevice(nil), resp.AllocatedDevices...)
	return &copied
}

type dispatchTaskClient struct {
	mu          sync.Mutex
	generation  uint64
	status      model.TaskStatus
	attempt     uint64
	spec        model.TaskSpec
	binds       []task.BindLeaseReq
	checkpoints []task.CheckpointReq
	completes   []task.CompleteTaskReq
	completed   chan task.CompleteTaskReq
}

func (c *dispatchTaskClient) SubmitTask(context.Context, *task.SubmitTaskReq) (*task.SubmitTaskResp, error) {
	return &task.SubmitTaskResp{Accepted: true}, nil
}

func (c *dispatchTaskClient) GetTask(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return &task.GetTaskResp{
		Found:      true,
		Generation: c.generation,
		Status:     c.status,
		Attempt:    c.attempt,
		Spec:       c.spec,
	}, nil
}

func (c *dispatchTaskClient) PauseTask(context.Context, *task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return &task.PauseTaskResp{Accepted: true}, nil
}

func (c *dispatchTaskClient) ResumeTask(context.Context, *task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	return &task.ResumeTaskResp{Accepted: true}, nil
}

func (c *dispatchTaskClient) CancelTask(context.Context, *task.CancelTaskReq) (*task.CancelTaskResp, error) {
	return &task.CancelTaskResp{Accepted: true}, nil
}

func (c *dispatchTaskClient) AckTaskTerminal(context.Context, *task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
	return &task.AckTaskTerminalResp{Accepted: true}, nil
}

func (c *dispatchTaskClient) SubmitDecision(context.Context, *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	return &task.SubmitDecisionResp{Accepted: true}, nil
}

func (c *dispatchTaskClient) WaitHuman(context.Context, *task.WaitHumanReq) (*task.WaitHumanResp, error) {
	return &task.WaitHumanResp{Accepted: true}, nil
}

func (c *dispatchTaskClient) BindLease(_ context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.binds = append(c.binds, *req)
	c.attempt = req.Attempt + 1
	c.status = model.TaskStatusRunning
	return &task.BindLeaseResp{Accepted: true, Attempt: c.attempt}, nil
}

func (c *dispatchTaskClient) RecordPendingClaim(context.Context, *task.RecordPendingClaimReq) (*task.RecordPendingClaimResp, error) {
	return &task.RecordPendingClaimResp{Accepted: true}, nil
}

func (c *dispatchTaskClient) ClearPendingClaim(context.Context, *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
	return &task.ClearPendingClaimResp{Accepted: true}, nil
}

func (c *dispatchTaskClient) WorkerDead(context.Context, string, *task.WorkerDeadReq) (*task.WorkerDeadResp, error) {
	return &task.WorkerDeadResp{Accepted: true, Requeued: true}, nil
}

func (c *dispatchTaskClient) StartExecution(context.Context, *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	return &task.StartExecutionResp{Accepted: true, Status: model.TaskStatusRunning}, nil
}

func (c *dispatchTaskClient) Checkpoint(_ context.Context, req *task.CheckpointReq) (*task.CheckpointResp, error) {
	c.mu.Lock()
	c.checkpoints = append(c.checkpoints, *req)
	c.mu.Unlock()
	return &task.CheckpointResp{Accepted: true}, nil
}

func (c *dispatchTaskClient) CompleteTask(_ context.Context, req *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	copied := *req
	c.mu.Lock()
	c.completes = append(c.completes, copied)
	c.status = req.Status
	c.mu.Unlock()
	select {
	case c.completed <- copied:
	default:
	}
	return &task.CompleteTaskResp{Accepted: true, Terminal: true}, nil
}

func (c *dispatchTaskClient) WaitForHuman(context.Context, *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
	return &task.WaitForHumanResp{Accepted: true, Status: model.TaskStatusWaitingHuman}, nil
}

type httpWorkerInvoker struct {
	mu       sync.Mutex
	appB     string
	handlerB http.Handler
	apps     []string
	starts   []worker.StartTaskReq
}

func (i *httpWorkerInvoker) StartTask(ctx context.Context, appID string, req *worker.StartTaskReq) (*worker.StartTaskResp, error) {
	i.mu.Lock()
	i.apps = append(i.apps, appID)
	i.starts = append(i.starts, *req)
	i.mu.Unlock()
	if appID != i.appB {
		return &worker.StartTaskResp{Accepted: false, Reason: "task routed to unexpected worker"}, nil
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq := httptest.NewRequest(http.MethodPost, "/start_task", bytes.NewReader(raw)).WithContext(ctx)
	recorder := httptest.NewRecorder()
	i.handlerB.ServeHTTP(recorder, httpReq)
	if recorder.Code != http.StatusOK {
		return nil, fmt.Errorf("worker start_task returned %d: %s", recorder.Code, recorder.Body.String())
	}
	var resp worker.StartTaskResp
	if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (i *httpWorkerInvoker) PauseTask(context.Context, string, *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	return &worker.ControlTaskResp{Accepted: true}, nil
}

func (i *httpWorkerInvoker) AbortTask(context.Context, string, *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	return &worker.ControlTaskResp{Accepted: true}, nil
}

func (i *httpWorkerInvoker) EnqueueDecision(context.Context, string, *worker.EnqueueDecisionReq) (*worker.EnqueueDecisionResp, error) {
	return &worker.EnqueueDecisionResp{Accepted: true, Found: true}, nil
}

func TestHeterogeneousWorkersRouteByHandshakeSupportedExecutors(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clock := &mutableTestClock{now: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)}
	registryClient := &domainRegistryClient{
		state:  domain.NewState(),
		policy: domain.Policy{}.Normalized(),
		clock:  clock,
	}
	_, err := registryClient.RegisterProcess(ctx, workerRegistration("worker-a", "app-a", []string{"r42.demo.v1"}))
	require.NoError(t, err)

	payloadJSON, err := json.Marshal(helperPayload{
		Mode:          "reverse",
		OutcomeDigest: "heterogeneous-digest",
		CheckpointKey: "checkpoints/task-1/1.json",
		EventType:     "helper.reverse",
	})
	require.NoError(t, err)
	tasks := &dispatchTaskClient{
		generation: 1,
		status:     model.TaskStatusQueued,
		spec: model.TaskSpec{
			TaskID:     "task-1",
			Owner:      model.OwnerRef{Namespace: "default", Kind: "Run", ID: "run-1", SubID: "node-1"},
			Executor:   "sofa.worker.v1",
			Generation: 1,
			Payload:    payloadJSON,
			Resources:  model.ResourceRequest{MilliCPU: 1000, MemoryBytes: 64 << 20},
		},
		completed: make(chan task.CompleteTaskReq, 1),
	}
	workers := &httpWorkerInvoker{appB: "app-b"}
	dispatcher := &server.Dispatcher{
		Tasks:    tasks,
		Registry: registryClient,
		Workers:  workers,
		Clock:    clock.Now,
		Interval: time.Millisecond,
	}
	dispatcher.TrackTask("task-1", 1)

	require.NoError(t, dispatcher.Step(ctx))
	require.Len(t, registryClient.responses, 1)
	assert.False(t, registryClient.responses[0].Granted)
	assert.True(t, registryClient.responses[0].Pending)
	assert.Equal(t, 1, registryClient.responses[0].Rejections.UnsupportedExecutor)
	assert.Empty(t, workers.apps, "r42-only worker must not receive a sofa.worker.v1 start_task")

	plugin := helperPluginConfig(t, "heterogeneous-plugin", nil)
	pe, err := New(Config{Plugins: []PluginConfig{plugin}, SocketDir: filepath.Join(t.TempDir(), "sockets"), ShutdownTimeout: 250 * time.Millisecond})
	require.NoError(t, err)
	require.NoError(t, pe.Start(ctx))
	defer func() { _ = pe.Close(context.Background()) }()
	require.Equal(t, []string{"sofa.worker.v1"}, pe.SupportedExecutors())

	clock.Advance(registry.DefaultClaimRetryInterval + time.Second)
	_, err = registryClient.RegisterProcess(ctx, workerRegistration("worker-b", "app-b", pe.SupportedExecutors()))
	require.NoError(t, err)
	events := &fakeEventSink{}
	workerB, err := worker.NewTaskWorker(worker.Options{
		ProcessID: "worker-b",
		AppID:     "app-b",
		Executors: pe,
		Capacity:  worker.Capacity{MaxConcurrency: 1, AllocatableMilliCPU: 8000, AllocatableMemoryBytes: 16 << 30},
		Registry:  registryClient,
		Tasks:     tasks,
		EventSink: events,
		Clock:     clock.Now,
	})
	require.NoError(t, err)
	defer workerB.Stop()
	workers.handlerB = workerB.Handler()

	require.NoError(t, dispatcher.Step(ctx))
	require.Len(t, registryClient.responses, 2)
	assert.True(t, registryClient.responses[1].Granted)
	assert.Equal(t, "worker-b", registryClient.responses[1].ProcessID)
	assert.Equal(t, "app-b", registryClient.responses[1].AppID)
	require.Len(t, workers.apps, 1)
	assert.Equal(t, "app-b", workers.apps[0])
	assert.Equal(t, "sofa.worker.v1", workers.starts[0].Spec.Executor)
	assert.Equal(t, registryClient.responses[1].LeaseID, workers.starts[0].LeaseID)

	select {
	case completed := <-tasks.completed:
		assert.Equal(t, "task-1", completed.TaskID)
		assert.Equal(t, model.TaskStatusSucceeded, completed.Status)
		assert.Equal(t, "heterogeneous-digest", completed.OutcomeDigest)
		assert.Equal(t, registryClient.responses[1].LeaseID, completed.LeaseID)
	case <-time.After(10 * time.Second):
		t.Fatal("plugin-backed worker did not complete the task")
	}
	waitForCondition(t, "worker b active task release", func() bool {
		return workerB.ActiveTasks() == 0
	})

	require.Len(t, tasks.checkpoints, 1)
	assert.Equal(t, uint64(1), tasks.checkpoints[0].CheckpointSeq)
	assert.Equal(t, "checkpoint-digest", tasks.checkpoints[0].OutcomeDigest)
	assert.Equal(t, "checkpoints/task-1/1.json", tasks.checkpoints[0].BlobKey)
	assert.True(t, containsEventType(events.snapshots(), "helper.reverse"))
}

type staticTestExecutor struct{}

func (staticTestExecutor) Execute(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
	return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
}

func TestTaskWorkerFencesDeadIdentityWhenPluginDisappears(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	clock := &mutableTestClock{now: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)}
	registryClient := &domainRegistryClient{
		state:  domain.NewState(),
		policy: domain.Policy{}.Normalized(),
		clock:  clock,
	}

	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("r42.demo.v1", staticTestExecutor{}))
	plugin := helperPluginConfig(t, "retire-plugin", nil)
	pe, err := New(Config{Plugins: []PluginConfig{plugin}, SocketDir: filepath.Join(t.TempDir(), "sockets"), ShutdownTimeout: 250 * time.Millisecond})
	require.NoError(t, err)
	require.NoError(t, pe.Start(ctx))
	executors := executor.NewCompositeExecutor(builtin, pe)

	w, err := worker.NewTaskWorker(worker.Options{
		ProcessID:         "retired-worker",
		AppID:             "app-retired",
		Executors:         executors,
		HeartbeatInterval: 250 * time.Millisecond,
		Registry:          registryClient,
		Tasks:             &dispatchTaskClient{},
		Clock:             clock.Now,
	})
	require.NoError(t, err)
	startDone := make(chan error, 1)
	go func() { startDone <- w.Start(ctx) }()
	defer func() {
		w.Stop()
		select {
		case err := <-startDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not stop")
		}
	}()

	waitForCondition(t, "initial worker registration", func() bool {
		proc, ok := registryClient.processRecord("retired-worker")
		return ok && slices.Equal(proc.SupportedExecutors, []string{"r42.demo.v1", "sofa.worker.v1"})
	})

	require.True(t, registryClient.markDead("retired-worker"))
	require.NoError(t, pe.Close(ctx))

	waitForCondition(t, "fenced registration with only live executors", func() bool {
		newID := w.ProcessID()
		if newID == "retired-worker" {
			return false
		}
		proc, ok := registryClient.processRecord(newID)
		return ok && proc.Status == registry.StatusHealthy &&
			slices.Equal(proc.SupportedExecutors, []string{"r42.demo.v1"})
	})
	assert.GreaterOrEqual(t, registryClient.heartbeatCount("retired-worker"), 1,
		"a retired identity must be probed via Heartbeat so it can self-fence")
	assert.Equal(t, 1, registryClient.registrationCount("retired-worker"),
		"the worker must not keep re-registering the retired identity")
}

func workerRegistration(processID, appID string, executors []string) *registry.RegisterProcessReq {
	return &registry.RegisterProcessReq{
		ProcessID:              processID,
		AppID:                  appID,
		MaxConcurrency:         1,
		TotalMilliCPU:          8000,
		AllocatableMilliCPU:    8000,
		TotalMemoryBytes:       16 << 30,
		AllocatableMemoryBytes: 16 << 30,
		SupportedExecutors:     append([]string(nil), executors...),
	}
}

var _ server.RegistryClient = (*domainRegistryClient)(nil)
var _ server.TaskClient = (*dispatchTaskClient)(nil)
var _ server.WorkerInvoker = (*httpWorkerInvoker)(nil)
var _ worker.RegistryClient = (*domainRegistryClient)(nil)
var _ worker.TaskClient = (*dispatchTaskClient)(nil)
var _ executor.ExecutorRegistry = (*ProcessExecutor)(nil)
