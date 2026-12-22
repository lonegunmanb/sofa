package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	common "github.com/dapr/go-sdk/service/common"
	chi "github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	registry "github.com/lonegunmanb/sofa/nib/actor/registry"
	task "github.com/lonegunmanb/sofa/nib/actor/task"
	actorrt "github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	stage15WorkerToken = "stage15-worker-token"
	stage15AppID       = "app-w1"
	stage15ProcessID   = "proc-1"
)

type stage15Clock struct {
	mu  sync.Mutex
	now time.Time
}

func newStage15Clock() *stage15Clock {
	return &stage15Clock{now: time.Date(2026, 6, 25, 10, 0, 0, 0, time.UTC)}
}

func (c *stage15Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *stage15Clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type stage15Prober struct {
	fail atomic.Bool
}

func (p *stage15Prober) Ping(_ context.Context, _, _ string) error {
	if p.fail.Load() {
		return errors.New("stage15 probe failure")
	}
	return nil
}

type stage15DeadNotifier struct {
	router *stage15TaskRouter
}

func (n *stage15DeadNotifier) NotifyWorkerDead(
	ctx context.Context, _, ownerID string, notice registry.WorkerDeadNotification,
) error {
	_, err := n.router.WorkerDead(ctx, ownerID, &task.WorkerDeadReq{
		LeaseID:   notice.LeaseID,
		LeaseKey:  notice.LeaseKey,
		ProcessID: notice.ProcessID,
		AppID:     notice.AppID,
		Reason:    notice.Reason,
	})
	return err
}

type stage15Releaser struct {
	actor *genregistry.ProcessRegistryActor
}

func (r *stage15Releaser) ReleaseClaim(ctx context.Context, req task.ReleaseClaimReq) (task.ReleaseClaimResp, error) {
	_, err := r.actor.ReleaseSlot(ctx, &registry.ReleaseSlotReq{
		LeaseID:  req.LeaseID,
		LeaseKey: req.LeaseKey,
	})
	if err != nil {
		return task.ReleaseClaimResp{}, err
	}
	return task.ReleaseClaimResp{Closed: true}, nil
}

type stage15ReminderScheduler struct{}

func (stage15ReminderScheduler) RegisterReminder(
	context.Context, string, string, string, time.Duration, time.Duration,
) error {
	return nil
}

func (stage15ReminderScheduler) UnregisterReminder(context.Context, string, string, string) error {
	return nil
}

func (stage15ReminderScheduler) EnsureProbeReminder(
	context.Context, string, string, string, time.Duration, time.Duration,
) error {
	return nil
}

type stage15TaskRouter struct {
	mu               sync.Mutex
	clock            func() time.Time
	releaser         task.ClaimReleaser
	actors           map[string]*gentask.TaskActor
	beforeComplete   func(*task.CompleteTaskReq)
	beforeCheckpoint func(*task.CheckpointReq)
	afterComplete    func(*task.CompleteTaskReq, *task.CompleteTaskResp, error)
	beforeCancel     func(*task.CancelTaskReq)
	afterCancel      func(*task.CancelTaskReq, *task.CancelTaskResp, error) (*task.CancelTaskResp, error)
}

func newStage15TaskRouter(clock func() time.Time) *stage15TaskRouter {
	return &stage15TaskRouter{
		clock:  clock,
		actors: make(map[string]*gentask.TaskActor),
	}
}

func (r *stage15TaskRouter) ensureActor(taskID string) *gentask.TaskActor {
	r.mu.Lock()
	defer r.mu.Unlock()
	if actor, ok := r.actors[taskID]; ok {
		return actor
	}
	actor := gentask.NewTaskActor(gentask.Options{
		Clock:             r.clock,
		Releaser:          r.releaser,
		ReminderScheduler: stage15ReminderScheduler{},
	})
	actor.SetID(taskID)
	actor.SetStateManager(actorrt.NewMemStateManager())
	r.actors[taskID] = actor
	return actor
}

func (r *stage15TaskRouter) setBeforeComplete(hook func(*task.CompleteTaskReq)) {
	r.mu.Lock()
	r.beforeComplete = hook
	r.mu.Unlock()
}

func (r *stage15TaskRouter) completeHook() func(*task.CompleteTaskReq) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.beforeComplete
}

func (r *stage15TaskRouter) setAfterComplete(
	hook func(*task.CompleteTaskReq, *task.CompleteTaskResp, error),
) {
	r.mu.Lock()
	r.afterComplete = hook
	r.mu.Unlock()
}

func (r *stage15TaskRouter) afterCompleteHook() func(
	*task.CompleteTaskReq, *task.CompleteTaskResp, error,
) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.afterComplete
}

func (r *stage15TaskRouter) checkpointHook() func(*task.CheckpointReq) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.beforeCheckpoint
}

func (r *stage15TaskRouter) setBeforeCancel(hook func(*task.CancelTaskReq)) {
	r.mu.Lock()
	r.beforeCancel = hook
	r.mu.Unlock()
}

func (r *stage15TaskRouter) setAfterCancel(
	hook func(*task.CancelTaskReq, *task.CancelTaskResp, error) (*task.CancelTaskResp, error),
) {
	r.mu.Lock()
	r.afterCancel = hook
	r.mu.Unlock()
}

func (r *stage15TaskRouter) afterCancelHook() func(
	*task.CancelTaskReq, *task.CancelTaskResp, error,
) (*task.CancelTaskResp, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.afterCancel
}

func (r *stage15TaskRouter) cancelHook() func(*task.CancelTaskReq) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.beforeCancel
}

func (r *stage15TaskRouter) SubmitTask(
	ctx context.Context, req *task.SubmitTaskReq,
) (*task.SubmitTaskResp, error) {
	return r.ensureActor(req.Spec.TaskID).SubmitTask(ctx, req)
}

func (r *stage15TaskRouter) GetTask(ctx context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
	return r.ensureActor(req.TaskID).GetTask(ctx, req)
}

func (r *stage15TaskRouter) PauseTask(ctx context.Context, req *task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return r.ensureActor(req.TaskID).PauseTask(ctx, req)
}

func (r *stage15TaskRouter) ResumeTask(
	ctx context.Context, req *task.ResumeTaskReq,
) (*task.ResumeTaskResp, error) {
	return r.ensureActor(req.TaskID).ResumeTask(ctx, req)
}

func (r *stage15TaskRouter) CancelTask(
	ctx context.Context, req *task.CancelTaskReq,
) (*task.CancelTaskResp, error) {
	actor := r.ensureActor(req.TaskID)
	if hook := r.cancelHook(); hook != nil {
		hook(req)
	}
	resp, err := actor.CancelTask(ctx, req)
	if hook := r.afterCancelHook(); hook != nil {
		return hook(req, resp, err)
	}
	return resp, err
}

func (r *stage15TaskRouter) AckTaskTerminal(
	ctx context.Context, req *task.AckTaskTerminalReq,
) (*task.AckTaskTerminalResp, error) {
	return r.ensureActor(req.TaskID).AckTaskTerminal(ctx, req)
}

func (r *stage15TaskRouter) SubmitDecision(
	ctx context.Context, req *task.SubmitDecisionReq,
) (*task.SubmitDecisionResp, error) {
	return r.ensureActor(req.TaskID).SubmitDecision(ctx, req)
}

func (r *stage15TaskRouter) WaitHuman(ctx context.Context, req *task.WaitHumanReq) (*task.WaitHumanResp, error) {
	return r.ensureActor(req.TaskID).WaitHuman(ctx, req)
}

func (r *stage15TaskRouter) BindLease(ctx context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	return r.ensureActor(req.TaskID).BindLease(ctx, req)
}

func (r *stage15TaskRouter) RecordPendingClaim(
	ctx context.Context, req *task.RecordPendingClaimReq,
) (*task.RecordPendingClaimResp, error) {
	return r.ensureActor(req.TaskID).RecordPendingClaim(ctx, req)
}

func (r *stage15TaskRouter) ClearPendingClaim(
	ctx context.Context, req *task.ClearPendingClaimReq,
) (*task.ClearPendingClaimResp, error) {
	return r.ensureActor(req.TaskID).ClearPendingClaim(ctx, req)
}

func (r *stage15TaskRouter) StartExecution(
	ctx context.Context, req *task.StartExecutionReq,
) (*task.StartExecutionResp, error) {
	return r.ensureActor(req.TaskID).StartExecution(ctx, req)
}

func (r *stage15TaskRouter) WaitForHuman(
	ctx context.Context, req *task.WaitForHumanReq,
) (*task.WaitForHumanResp, error) {
	return r.ensureActor(req.TaskID).WaitForHuman(ctx, req)
}

func (r *stage15TaskRouter) Checkpoint(ctx context.Context, req *task.CheckpointReq) (*task.CheckpointResp, error) {
	actor := r.ensureActor(req.TaskID)
	if hook := r.checkpointHook(); hook != nil {
		hook(req)
	}
	return actor.Checkpoint(ctx, req)
}

func (r *stage15TaskRouter) CompleteTask(
	ctx context.Context, req *task.CompleteTaskReq,
) (*task.CompleteTaskResp, error) {
	actor := r.ensureActor(req.TaskID)
	if hook := r.completeHook(); hook != nil {
		hook(req)
	}
	resp, err := actor.CompleteTask(ctx, req)
	if hook := r.afterCompleteHook(); hook != nil {
		hook(req, resp, err)
	}
	return resp, err
}

func (r *stage15TaskRouter) WorkerDead(
	ctx context.Context, taskID string, req *task.WorkerDeadReq,
) (*task.WorkerDeadResp, error) {
	return r.ensureActor(taskID).OnWorkerDead(ctx, req)
}

func (r *stage15TaskRouter) RetryQueues(ctx context.Context, taskID string) (*task.RetryQueuesResp, error) {
	return r.ensureActor(taskID).RetryQueues(ctx, &task.RetryQueuesReq{})
}

type stage15RegistryAdapter struct {
	actor *genregistry.ProcessRegistryActor

	mu            sync.Mutex
	heartbeatGate func(context.Context, *registry.HeartbeatReq) error
}

type stage15DelayedListRegistry struct {
	server.RegistryClient
	delay time.Duration
	calls atomic.Int32
}

func (r *stage15DelayedListRegistry) ListProcesses(
	ctx context.Context, req *registry.ListProcessesReq,
) (*registry.ListProcessesResp, error) {
	r.calls.Add(1)
	if r.delay > 0 {
		timer := time.NewTimer(r.delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return r.RegistryClient.ListProcesses(ctx, req)
}

func (a *stage15RegistryAdapter) setHeartbeatGate(
	gate func(context.Context, *registry.HeartbeatReq) error,
) {
	a.mu.Lock()
	a.heartbeatGate = gate
	a.mu.Unlock()
}

func (a *stage15RegistryAdapter) RegisterProcess(
	ctx context.Context, req *registry.RegisterProcessReq,
) (*registry.RegisterProcessResp, error) {
	return a.actor.RegisterProcess(ctx, req)
}

func (a *stage15RegistryAdapter) Heartbeat(
	ctx context.Context, req *registry.HeartbeatReq,
) (*registry.HeartbeatResp, error) {
	a.mu.Lock()
	gate := a.heartbeatGate
	a.mu.Unlock()
	if gate != nil {
		if err := gate(ctx, req); err != nil {
			return nil, err
		}
	}
	return a.actor.Heartbeat(ctx, req)
}

func (a *stage15RegistryAdapter) ReportSuspect(
	ctx context.Context, req *registry.ReportSuspectReq,
) (*registry.ReportSuspectResp, error) {
	return a.actor.ReportSuspect(ctx, req)
}

type stage15ChaosExec struct {
	fn func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error)
}

func (e *stage15ChaosExec) Execute(
	ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime,
) (executor.Outcome, error) {
	if e.fn == nil {
		return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-ok"}, nil
	}
	return e.fn(ctx, assigned, rt)
}

type stage15WorkerHTTPError struct {
	Status  int
	Code    string
	Message string
	Body    string
}

func (e *stage15WorkerHTTPError) Error() string {
	return fmt.Sprintf("worker http %d %s: %s %s", e.Status, e.Code, e.Message, e.Body)
}

type stage15AbortObservation struct {
	Req  worker.ControlTaskReq
	Resp *worker.ControlTaskResp
	Err  error
}

type stage15WorkerInvoker struct {
	mu       sync.RWMutex
	handlers map[string]http.Handler
	token    string
	abortMu  sync.Mutex
	aborts   []stage15AbortObservation
}

func (v *stage15WorkerInvoker) recordAbort(obs stage15AbortObservation) {
	v.abortMu.Lock()
	v.aborts = append(v.aborts, obs)
	v.abortMu.Unlock()
}

func (v *stage15WorkerInvoker) abortObservations() []stage15AbortObservation {
	v.abortMu.Lock()
	defer v.abortMu.Unlock()
	return append([]stage15AbortObservation(nil), v.aborts...)
}

func (v *stage15WorkerInvoker) Register(appID string, handler http.Handler) {
	v.mu.Lock()
	v.handlers[appID] = handler
	v.mu.Unlock()
}

func (v *stage15WorkerInvoker) handlerFor(appID string) (http.Handler, error) {
	v.mu.RLock()
	h := v.handlers[appID]
	v.mu.RUnlock()
	if h == nil {
		return nil, &stage15WorkerHTTPError{Status: http.StatusNotFound, Code: "UNKNOWN_APP", Message: appID}
	}
	return h, nil
}

func (v *stage15WorkerInvoker) do(
	ctx context.Context, appID, path string, body any,
) (int, []byte, error) {
	h, err := v.handlerFor(appID)
	if err != nil {
		return 0, nil, err
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req = req.WithContext(context.WithValue(ctx, chi.RouteCtxKey, nil))
	if v.token != "" {
		req.Header.Set(common.APITokenKey, v.token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	payload := append([]byte(nil), rec.Body.Bytes()...)
	if rec.Code >= http.StatusBadRequest {
		var bodyErr struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Error   string `json:"error"`
		}
		_ = json.Unmarshal(payload, &bodyErr)
		code := bodyErr.Code
		if code == "" {
			code = bodyErr.Error
		}
		return rec.Code, payload, &stage15WorkerHTTPError{
			Status:  rec.Code,
			Code:    code,
			Message: bodyErr.Message,
			Body:    string(payload),
		}
	}
	return rec.Code, payload, nil
}

func (v *stage15WorkerInvoker) StartTask(
	ctx context.Context, appID string, req *worker.StartTaskReq,
) (*worker.StartTaskResp, error) {
	_, raw, err := v.do(ctx, appID, "/start_task", req)
	if err != nil {
		return nil, err
	}
	var resp worker.StartTaskResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (v *stage15WorkerInvoker) PauseTask(
	ctx context.Context, appID string, req *worker.ControlTaskReq,
) (*worker.ControlTaskResp, error) {
	_, raw, err := v.do(ctx, appID, "/pause_task", req)
	if err != nil {
		return nil, err
	}
	var resp worker.ControlTaskResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (v *stage15WorkerInvoker) AbortTask(
	ctx context.Context, appID string, req *worker.ControlTaskReq,
) (*worker.ControlTaskResp, error) {
	_, raw, err := v.do(ctx, appID, "/abort_task", req)
	var resp *worker.ControlTaskResp
	if err == nil {
		var parsed worker.ControlTaskResp
		if decodeErr := json.Unmarshal(raw, &parsed); decodeErr != nil {
			err = decodeErr
		} else {
			resp = &parsed
		}
	}
	if req != nil {
		v.recordAbort(stage15AbortObservation{Req: *req, Resp: resp, Err: err})
	}
	return resp, err
}

func (v *stage15WorkerInvoker) EnqueueDecision(
	ctx context.Context, appID string, req *worker.EnqueueDecisionReq,
) (*worker.EnqueueDecisionResp, error) {
	_, raw, err := v.do(ctx, appID, "/enqueue_decision", req)
	if err != nil {
		return nil, err
	}
	var resp worker.EnqueueDecisionResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

type stage15RigConfig struct {
	maxConcurrency     int
	heartbeatInterval  time.Duration
	deadThreshold      int
	workerToken        string
	workerOnly         bool
	exec               func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error)
	onProcessIDChanged func(oldID, newID string)
	serverRegistry     func(server.RegistryClient) server.RegistryClient
	serverTasks        func(server.TaskClient) server.TaskClient
}

type stage15Rig struct {
	t            *testing.T
	clock        *stage15Clock
	prober       *stage15Prober
	regActor     *genregistry.ProcessRegistryActor
	regSM        *actorrt.MemStateManager
	router       *stage15TaskRouter
	regAdapter   *stage15RegistryAdapter
	w            *worker.TaskWorker
	workerMux    http.Handler
	workerToken  string
	invoker      *stage15WorkerInvoker
	disp         *server.Dispatcher
	decisions    *server.MemoryDecisionStore
	srv          *server.Server
	execRegistry *executor.BuiltinExecutor
	store        *blob.LocalStore
}

type stage15Fixture struct {
	clock        *stage15Clock
	prober       *stage15Prober
	regActor     *genregistry.ProcessRegistryActor
	regSM        *actorrt.MemStateManager
	router       *stage15TaskRouter
	regAdapter   *stage15RegistryAdapter
	execRegistry *executor.BuiltinExecutor
	store        *blob.LocalStore
	w            *worker.TaskWorker
	workerMux    http.Handler
}

func normalizeStage15Config(cfg stage15RigConfig) stage15RigConfig {
	if cfg.maxConcurrency == 0 {
		cfg.maxConcurrency = 1
	}
	if cfg.heartbeatInterval == 0 {
		cfg.heartbeatInterval = 5 * time.Second
	}
	if cfg.deadThreshold == 0 {
		cfg.deadThreshold = 1
	}
	if cfg.workerToken == "" {
		cfg.workerToken = stage15WorkerToken
	}
	return cfg
}

func newStage15Rig(t *testing.T, cfg stage15RigConfig) *stage15Rig {
	t.Helper()
	cfg = normalizeStage15Config(cfg)
	f := newStage15Fixture(t, cfg)
	invoker := &stage15WorkerInvoker{handlers: map[string]http.Handler{}, token: cfg.workerToken}
	invoker.Register(stage15AppID, f.workerMux)
	disp := &server.Dispatcher{
		Tasks:    f.router,
		Registry: f.regActor,
		Workers:  invoker,
		Clock:    f.clock.Now,
		Interval: 50 * time.Millisecond,
	}
	decisions := server.NewMemoryDecisionStore(f.clock.Now)
	var registryClient server.RegistryClient = f.regActor
	if cfg.serverRegistry != nil {
		registryClient = cfg.serverRegistry(registryClient)
	}
	var tasksClient server.TaskClient = f.router
	if cfg.serverTasks != nil {
		tasksClient = cfg.serverTasks(tasksClient)
	}
	srv := newTestServer(t, server.Config{
		Tasks:      tasksClient,
		Registry:   registryClient,
		Workers:    invoker,
		Dispatcher: disp,
		Clock:      f.clock.Now,
		Decisions:  decisions,
	})
	return &stage15Rig{
		t:            t,
		clock:        f.clock,
		prober:       f.prober,
		regActor:     f.regActor,
		regSM:        f.regSM,
		router:       f.router,
		regAdapter:   f.regAdapter,
		w:            f.w,
		workerMux:    f.workerMux,
		workerToken:  cfg.workerToken,
		invoker:      invoker,
		disp:         disp,
		decisions:    decisions,
		srv:          srv,
		execRegistry: f.execRegistry,
		store:        f.store,
	}
}

func newStage15Fixture(t *testing.T, cfg stage15RigConfig) *stage15Fixture {
	t.Helper()
	clock := newStage15Clock()
	prober := &stage15Prober{}
	router := newStage15TaskRouter(clock.Now)
	regActor := genregistry.NewProcessRegistryActor(genregistry.Options{
		Prober:            prober,
		DeadNotifier:      &stage15DeadNotifier{router: router},
		Clock:             clock.Now,
		Now:               clock.Now,
		ReminderScheduler: stage15ReminderScheduler{},
		HeartbeatInterval: cfg.heartbeatInterval,
		DeadThreshold:     cfg.deadThreshold,
	})
	regActor.SetID(registry.GlobalActorID)
	regSM := actorrt.NewMemStateManager()
	regActor.SetStateManager(regSM)
	router.releaser = &stage15Releaser{actor: regActor}
	execRegistry := executor.NewBuiltinExecutor()
	require.NoError(t, execRegistry.Register("chaos.exec", &stage15ChaosExec{fn: cfg.exec}))
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	regAdapter := &stage15RegistryAdapter{actor: regActor}
	w := newStage15Worker(t, cfg, clock, router, regAdapter, execRegistry, store)
	return &stage15Fixture{
		clock: clock, prober: prober, regActor: regActor, regSM: regSM,
		router: router, regAdapter: regAdapter, execRegistry: execRegistry,
		store: store, w: w, workerMux: w.MuxWithAppToken(cfg.workerToken),
	}
}

func newStage15Worker(
	t *testing.T,
	cfg stage15RigConfig,
	clock *stage15Clock,
	router *stage15TaskRouter,
	regAdapter *stage15RegistryAdapter,
	execRegistry *executor.BuiltinExecutor,
	store *blob.LocalStore,
) *worker.TaskWorker {
	t.Helper()
	w, err := worker.NewTaskWorker(worker.Options{
		ProcessID:          stage15ProcessID,
		AppID:              stage15AppID,
		Executors:          execRegistry,
		Capacity:           stage15Capacity(cfg.maxConcurrency),
		HeartbeatInterval:  cfg.heartbeatInterval,
		Registry:           regAdapter,
		Tasks:              router,
		BlobStore:          store,
		Clock:              clock.Now,
		OnProcessIDChanged: cfg.onProcessIDChanged,
	})
	require.NoError(t, err)
	if !cfg.workerOnly {
		_, err = w.RegisterOnce(context.Background())
		require.NoError(t, err)
		t.Cleanup(w.Stop)
	}
	return w
}

func stage15Capacity(maxConcurrency int) worker.Capacity {
	return worker.Capacity{
		MaxConcurrency:         maxConcurrency,
		AllocatableMilliCPU:    4000,
		TotalMilliCPU:          4000,
		AllocatableMemoryBytes: 8 << 30,
		TotalMemoryBytes:       8 << 30,
	}
}

func (r *stage15Rig) handler() http.Handler {
	return r.srv.PublicHandler()
}

func (r *stage15Rig) now() time.Time { return r.clock.Now() }

func (r *stage15Rig) advance(d time.Duration) { r.clock.Advance(d) }

func (r *stage15Rig) step(ctx context.Context) {
	r.t.Helper()
	require.NoError(r.t, r.disp.Step(ctx))
}

func (r *stage15Rig) submitTaskHTTP(
	owner model.OwnerRef, taskID string, generation uint64,
) *task.SubmitTaskResp {
	r.t.Helper()
	req := &task.SubmitTaskReq{
		Spec: model.TaskSpec{
			TaskID:     taskID,
			Owner:      owner,
			Generation: generation,
			Executor:   "chaos.exec",
			Payload:    json.RawMessage(`{}`),
		},
		IssuedAt:       r.now(),
		SubmitDeadline: r.now().Add(10 * time.Minute),
	}
	rec := doJSONRequest(r.t, r.handler(), http.MethodPost, "/api/v1/tasks", testAPIToken, req, nil)
	require.Less(r.t, rec.Code, http.StatusMultipleChoices, rec.Body.String())
	var resp task.SubmitTaskResp
	require.NoError(r.t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return &resp
}

func (r *stage15Rig) listProcessesErr() (*registry.ListProcessesResp, error) {
	return r.regActor.ListProcesses(context.Background(), &registry.ListProcessesReq{})
}

func (r *stage15Rig) listProcesses() *registry.ListProcessesResp {
	r.t.Helper()
	resp, err := r.listProcessesErr()
	require.NoError(r.t, err)
	return resp
}

func (r *stage15Rig) workerRequest(
	path string, body any, token string,
) *httptest.ResponseRecorder {
	return r.workerRequestCtx(context.Background(), path, body, token)
}

func (r *stage15Rig) workerRequestCtx(
	ctx context.Context, path string, body any, token string,
) *httptest.ResponseRecorder {
	return r.workerRequestCtxWithHandler(r.workerMux, ctx, path, body, token)
}

func (r *stage15Rig) workerRequestCtxWithHandler(
	handler http.Handler, ctx context.Context, path string, body any, token string,
) *httptest.ResponseRecorder {
	r.t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(r.t, err)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req = req.WithContext(context.WithValue(ctx, chi.RouteCtxKey, nil))
	if token != "" {
		req.Header.Set(common.APITokenKey, token)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// stage15PollUntil runs cond on the test goroutine so helpers that fail the
// test never run on testify's polling goroutine. It reports the last error.
func stage15PollUntil(
	t *testing.T,
	timeout time.Duration,
	desc string,
	cond func() (bool, error),
) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		ok, err := cond()
		if err == nil && ok {
			return
		}
		if err != nil {
			lastErr = err
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				t.Fatalf("%s: %v", desc, lastErr)
			}
			t.Fatalf("%s", desc)
		}
		<-ticker.C
	}
}

func (r *stage15Rig) requireQuiescentRegistry() {
	r.t.Helper()
	stage15PollUntil(r.t, 5*time.Second, "registry did not become quiescent", func() (bool, error) {
		resp, err := r.listProcessesErr()
		if err != nil {
			return false, err
		}
		return len(resp.Leases) == 0 && len(resp.PendingQueue) == 0 && resp.ActiveDrain == nil, nil
	})
}

func stage15Owner(runID, nodeAddr string) model.OwnerRef {
	return model.OwnerRef{
		Namespace: "sofa",
		Kind:      "sofa.node",
		ID:        runID,
		SubID:     nodeAddr,
	}
}
