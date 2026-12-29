package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

type lifecycleRegistry struct {
	worker.RegistryClient
	registered      atomic.Bool
	registerStarted chan struct{}
	startOnce       sync.Once
	allowRegister   chan struct{}
	registerErr     error
}

func (r *lifecycleRegistry) RegisterProcess(ctx context.Context, _ *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	if r.registerStarted != nil {
		r.startOnce.Do(func() { close(r.registerStarted) })
	}
	if r.allowRegister != nil {
		select {
		case <-r.allowRegister:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if r.registerErr != nil {
		return nil, r.registerErr
	}
	r.registered.Store(true)
	return &registry.RegisterProcessResp{Registered: true}, nil
}

func (r *lifecycleRegistry) Heartbeat(context.Context, *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	return &registry.HeartbeatResp{Status: registry.StatusHealthy, TaintsKnown: true}, nil
}

type lifecyclePublisher struct {
	registry  *lifecycleRegistry
	early     atomic.Bool
	requested chan registry.WorkerShutdownEvent
	completed atomic.Int32
	mu        sync.Mutex
	events    []registry.WorkerShutdownEvent
}

func (p *lifecyclePublisher) PublishShutdownEvent(_ context.Context, event registry.WorkerShutdownEvent) error {
	if p.registry != nil && event.Kind == registry.WorkerEventShutdownRequested && !p.registry.registered.Load() {
		p.early.Store(true)
	}
	p.mu.Lock()
	p.events = append(p.events, event)
	p.mu.Unlock()
	switch event.Kind {
	case registry.WorkerEventShutdownRequested:
		if p.requested != nil {
			p.requested <- event
		}
	case registry.WorkerEventShutdownCompleted:
		p.completed.Add(1)
	}
	return nil
}

func (p *lifecyclePublisher) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.events)
}

type drainJoinPublisher struct {
	publishing chan struct{}
	canceled   chan struct{}
	returned   chan struct{}
	release    chan struct{}
	pubOnce    sync.Once
	retOnce    sync.Once
}

func newDrainJoinPublisher() *drainJoinPublisher {
	return &drainJoinPublisher{
		publishing: make(chan struct{}),
		canceled:   make(chan struct{}),
		returned:   make(chan struct{}),
		release:    make(chan struct{}),
	}
}

func (p *drainJoinPublisher) PublishShutdownEvent(ctx context.Context, event registry.WorkerShutdownEvent) error {
	if event.Kind != registry.WorkerEventShutdownRequested {
		return nil
	}
	p.pubOnce.Do(func() { close(p.publishing) })
	<-ctx.Done()
	close(p.canceled)
	<-p.release
	p.retOnce.Do(func() { close(p.returned) })
	return ctx.Err()
}

func lifecycleNewWorker(t *testing.T, reg worker.RegistryClient, tasks worker.TaskClient, pub worker.WorkerShutdownPublisher, exec executor.ExecutorRegistry) *worker.TaskWorker {
	t.Helper()
	w, err := worker.NewTaskWorker(worker.Options{
		Registry:          reg,
		Tasks:             tasks,
		Executors:         exec,
		ShutdownPublisher: pub,
		HeartbeatInterval: time.Hour,
		Capacity:          worker.Capacity{MaxConcurrency: 2},
	})
	require.NoError(t, err)
	return w
}

func waitSupervisorDone(t *testing.T, done <-chan error, timeout time.Duration) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		t.Fatal("supervisor did not return")
		return nil
	}
}

func TestSuperviseWorker_QueuesFirstSignalUntilRegistrationAck(t *testing.T) {
	reg := &lifecycleRegistry{
		registerStarted: make(chan struct{}),
		allowRegister:   make(chan struct{}),
	}
	pub := &lifecyclePublisher{
		registry:  reg,
		requested: make(chan registry.WorkerShutdownEvent, 1),
	}
	w := lifecycleNewWorker(t, reg, worker.DaprTaskClient{}, pub, nil)
	t.Cleanup(w.Stop)

	graceful, cancelGraceful := context.WithCancel(t.Context())
	cancelGraceful()
	forceCtx, cancelForce := context.WithCancel(t.Context())
	t.Cleanup(cancelForce)

	done := make(chan error, 1)
	go func() { done <- superviseWorker(graceful, forceCtx, nil, w, nil) }()
	<-reg.registerStarted

	select {
	case event := <-pub.requested:
		t.Fatalf("shutdown_requested published before initial registration ACK: %+v", event)
	case <-time.After(150 * time.Millisecond):
	}
	require.Zero(t, pub.count(), "no lifecycle event may be published before registration ACK")

	close(reg.allowRegister)
	requested := <-pub.requested
	require.Equal(t, registry.WorkerEventShutdownRequested, requested.Kind)
	require.True(t, reg.registered.Load(), "registration ACK must precede shutdown_requested")
	require.Eventually(t, func() bool { return pub.completed.Load() == 1 }, 2*time.Second, 10*time.Millisecond,
		"shutdown_completed must follow requested after registration")
	require.NoError(t, waitSupervisorDone(t, done, 2*time.Second))
	require.False(t, pub.early.Load())
}

func TestSuperviseWorker_ForceBeforeRegistrationExitsWithoutLifecycleEvents(t *testing.T) {
	reg := &lifecycleRegistry{
		registerStarted: make(chan struct{}),
		allowRegister:   make(chan struct{}),
	}
	pub := &lifecyclePublisher{registry: reg}
	w := lifecycleNewWorker(t, reg, worker.DaprTaskClient{}, pub, nil)
	t.Cleanup(w.Stop)

	graceful, cancelGraceful := context.WithCancel(t.Context())
	cancelGraceful()
	forceCtx, cancelForce := context.WithCancel(t.Context())
	t.Cleanup(cancelForce)

	done := make(chan error, 1)
	go func() { done <- superviseWorker(graceful, forceCtx, nil, w, nil) }()
	<-reg.registerStarted
	require.Zero(t, pub.count())

	cancelForce()
	err := waitSupervisorDone(t, done, 1500*time.Millisecond)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, pub.count(), "second signal before registration must publish no lifecycle events")
	require.False(t, pub.early.Load())
	require.False(t, reg.registered.Load())
}

func TestSuperviseWorker_JoinsCanceledDrainOnSchedulerFailure(t *testing.T) {
	reg := &lifecycleRegistry{}
	pub := newDrainJoinPublisher()
	w := lifecycleNewWorker(t, reg, worker.DaprTaskClient{}, pub, nil)
	t.Cleanup(w.Stop)

	graceful, cancelGraceful := context.WithCancel(t.Context())
	t.Cleanup(cancelGraceful)
	forceCtx, cancelForce := context.WithCancel(t.Context())
	t.Cleanup(cancelForce)
	watch := make(chan error, 1)
	done := make(chan error, 1)
	go func() { done <- superviseWorker(graceful, forceCtx, watch, w, nil) }()

	<-w.Ready()
	cancelGraceful()
	<-pub.publishing
	watch <- errors.New("managed scheduler exited")
	<-pub.canceled

	select {
	case err := <-done:
		t.Fatalf("supervisor returned before canceled drain joined: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	close(pub.release)
	<-pub.returned
	err := waitSupervisorDone(t, done, 2*time.Second)
	require.ErrorContains(t, err, "managed scheduler exited")
	require.ErrorContains(t, err, "dapr child process exited unexpectedly")
}

type activeTaskRegistry struct {
	worker.RegistryClient
}

func (*activeTaskRegistry) RegisterProcess(context.Context, *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	return &registry.RegisterProcessResp{Registered: true}, nil
}

func (*activeTaskRegistry) Heartbeat(context.Context, *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	return &registry.HeartbeatResp{Status: registry.StatusHealthy, TaintsKnown: true}, nil
}

type activeTaskClient struct {
	worker.TaskClient
	completions atomic.Int32
}

func (*activeTaskClient) StartExecution(context.Context, *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	return &task.StartExecutionResp{Accepted: true}, nil
}

func (c *activeTaskClient) CompleteTask(context.Context, *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	c.completions.Add(1)
	return &task.CompleteTaskResp{Accepted: true, Terminal: true}, nil
}

type cancellationSettlingExecutor struct {
	started chan struct{}
	settled chan struct{}
	once    sync.Once
}

func (e *cancellationSettlingExecutor) Execute(ctx context.Context, _ executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
	e.once.Do(func() { close(e.started) })
	<-ctx.Done()
	close(e.settled)
	return executor.Outcome{Status: model.TaskStatusCanceled}, nil
}

type singleExecutorRegistry struct {
	exec executor.TaskExecutor
}

func (r *singleExecutorRegistry) SupportedExecutors() []string { return []string{"test.exec"} }

func (r *singleExecutorRegistry) Lookup(name string) (executor.TaskExecutor, bool) {
	if name == "test.exec" {
		return r.exec, true
	}
	return nil, false
}

func (r *singleExecutorRegistry) Execute(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
	return r.exec.Execute(ctx, assigned, rt)
}

func TestSuperviseWorker_SecondSignalDoesNotPublishCompletedWhenLastTaskSettles(t *testing.T) {
	exec := &cancellationSettlingExecutor{started: make(chan struct{}), settled: make(chan struct{})}
	reg := &activeTaskRegistry{}
	tasks := &activeTaskClient{}
	pub := &lifecyclePublisher{requested: make(chan registry.WorkerShutdownEvent, 1)}
	w := lifecycleNewWorker(t, reg, tasks, pub, &singleExecutorRegistry{exec: exec})
	t.Cleanup(w.Stop)

	graceful, cancelGraceful := context.WithCancel(t.Context())
	t.Cleanup(cancelGraceful)
	forceCtx, cancelForce := context.WithCancel(t.Context())
	t.Cleanup(cancelForce)
	done := make(chan error, 1)
	go func() { done <- superviseWorker(graceful, forceCtx, nil, w, nil) }()
	<-w.Ready()

	req := worker.StartTaskReq{
		TaskID: "task-1", ProcessID: w.ProcessID(), LeaseID: "lease-1", LeaseKey: "lease:lease-1",
		Generation: 1, Attempt: 1,
		Spec: model.TaskSpec{TaskID: "task-1", Generation: 1, Executor: "test.exec"},
	}
	raw, err := json.Marshal(req)
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	w.Mux().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/start_task", bytes.NewReader(raw)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	<-exec.started

	cancelGraceful()
	requested := <-pub.requested
	require.Equal(t, registry.WorkerEventShutdownRequested, requested.Kind)
	require.Zero(t, pub.completed.Load())

	cancelForce()
	err = waitSupervisorDone(t, done, 2*time.Second)
	require.ErrorIs(t, err, context.Canceled)
	select {
	case <-exec.settled:
	case <-time.After(2 * time.Second):
		t.Fatal("last active task did not settle on cancellation")
	}
	require.Zero(t, pub.completed.Load(), "forced shutdown must not publish shutdown_completed")
}

type forceOnRequestedPublisher struct {
	force     context.CancelFunc
	completed atomic.Bool
}

func (p *forceOnRequestedPublisher) PublishShutdownEvent(ctx context.Context, event registry.WorkerShutdownEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch event.Kind {
	case registry.WorkerEventShutdownRequested:
		// Model a second signal at the successful shutdown_requested ACK boundary.
		p.force()
	case registry.WorkerEventShutdownCompleted:
		p.completed.Store(true)
	}
	return nil
}

func TestSuperviseWorker_ForceCancellationDisarmsDrainPublicationImmediately(t *testing.T) {
	prev := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prev)

	graceful, cancelGraceful := context.WithCancel(t.Context())
	forceCtx, cancelForce := context.WithCancel(t.Context())
	t.Cleanup(cancelForce)
	pub := &forceOnRequestedPublisher{force: cancelForce}
	w := lifecycleNewWorker(t, &lifecycleRegistry{}, worker.DaprTaskClient{}, pub, nil)
	t.Cleanup(w.Stop)

	cancelGraceful()
	err := superviseWorker(graceful, forceCtx, nil, w, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Error(t, forceCtx.Err(), "fixture did not reach the second signal")
	require.False(t, pub.completed.Load(),
		"shutdown_completed must not be published after force cancellation")
}

func TestSuperviseWorker_WorkerLoopExitSkipsExitWait(t *testing.T) {
	reg := &lifecycleRegistry{registerErr: errors.New("registration rejected")}
	pub := &lifecyclePublisher{}
	w := lifecycleNewWorker(t, reg, worker.DaprTaskClient{}, pub, nil)
	t.Cleanup(w.Stop)

	start := time.Now()
	err := superviseWorker(t.Context(), t.Context(), nil, w, nil)
	require.ErrorContains(t, err, "registration rejected")
	require.Less(t, time.Since(start), 1500*time.Millisecond,
		"worker loop exit must not incur the 2s exit wait")
	require.Zero(t, pub.count())
}
