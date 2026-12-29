package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	common "github.com/dapr/go-sdk/service/common"
	"github.com/go-chi/chi/v5"
	"github.com/lonegunmanb/sofa/nib/actor/depgate"
	gateruntime "github.com/lonegunmanb/sofa/nib/actor/depgate/runtime"
	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	sandbox "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/webui"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/executor/container"
	"github.com/stretchr/testify/require"
)

const (
	stage17Agent    = "agent.session"
	stage17App      = "stage17-worker"
	stage17Process  = "stage17-process"
	stage17AppToken = "stage17-fixture-app-token"
	stage17HTML     = "<!doctype html><html><title>Stage 17 nib fixture</title></html>"
)

func stage17Now() time.Time         { return time.Date(2026, 6, 25, 10, 0, 0, 0, time.UTC) }
func stage17Token(id string) string { return "stage17-fixture-" + id }

func stage17Principals() []server.AuthPrincipal {
	return []server.AuthPrincipal{
		{ID: "admin", Token: stage17Token("admin"), Role: server.RoleAdmin, Namespaces: []string{"*"}},
		{ID: "sofa", Token: stage17Token("sofa"), Role: server.RoleController, Namespaces: []string{"sofa"}},
		{ID: "batch", Token: stage17Token("batch"), Role: server.RoleController, Namespaces: []string{"batch"}},
		{ID: "nerv", Token: stage17Token("nerv"), Role: server.RoleController, Namespaces: []string{"nerv"}},
		{ID: "reader", Token: stage17Token("reader"), Role: server.RoleReadOnly, Namespaces: []string{"batch"}},
	}
}

type stage17Rig struct {
	t        *testing.T
	ctx      context.Context
	srv      *server.Server
	registry *genregistry.ProcessRegistryActor
	tasks    *stage17Tasks
	disp     *server.Dispatcher
	store    *blob.LocalStore
	invoker  *stage17Invoker
	clock    atomic.Int64 // registry and dispatcher clock offset in nanoseconds
}

type stage17RigOptions struct {
	plugin          *stage17Plugin
	observeUpstream func(*depgate.EvaluateUpstreamReq)
}

func newStage17Rig(t *testing.T, capacity int, engine *stage17Engine, opts stage17RigOptions) *stage17Rig {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	rig := &stage17Rig{t: t, ctx: ctx}
	tasks := &stage17Tasks{base: ctx}
	schedulerNow := func() time.Time { return stage17Now().Add(time.Duration(rig.clock.Load())) }
	reg := genregistry.NewProcessRegistryActor(genregistry.Options{
		Clock: schedulerNow, Now: schedulerNow, ReminderScheduler: stage17Reminders{},
		SuspectTimeout: time.Minute, DeadThreshold: 1, Prober: stage17LostWorkerProbe{},
		DeadNotifier: tasks, BaseContext: func() context.Context { return ctx },
	})
	reg.SetID(registry.GlobalActorID)
	reg.SetStateManager(actorrt.NewMemStateManager())
	tasks.registry = reg
	invoker := &stage17Invoker{}
	disp := &server.Dispatcher{Tasks: tasks, Registry: reg, Workers: invoker, Clock: schedulerNow}
	dir := t.TempDir()
	journal, err := server.NewFileEventJournalStore(filepath.Join(dir, "events.jsonl"), server.EventJournalConfig{MaxEvents: 8, Clock: stage17Now})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, journal.Close()) })
	runs, err := server.NewFileRunStore(filepath.Join(dir, "runs.json"), server.RunStoreConfig{Clock: stage17Now})
	require.NoError(t, err)
	schemas, err := server.NewFileSchemaStore(filepath.Join(dir, "schemas.json"), server.SchemaStoreConfig{Clock: stage17Now})
	require.NoError(t, err)
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	srv, err := server.New(server.Config{
		AuthPrincipals: stage17Principals(), AppAPIToken: stage17AppToken, Clock: stage17Now, BlobSigningKey: bytes.Repeat([]byte{7}, 32),
		Tasks: tasks, DepGate: &stage17Gate{observe: opts.observeUpstream}, Registry: reg, Workers: invoker, Dispatcher: disp,
		BlobStore: store, Decisions: server.NewMemoryDecisionStore(stage17Now), EventJournal: journal, Runs: runs, Schemas: schemas,
		WebUI: webui.NewHandlerFromFS(fstest.MapFS{"index.html": {Data: []byte(stage17HTML)}}),
	})
	require.NoError(t, err)
	tasks.srv = srv
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	rig.srv, rig.registry, rig.tasks, rig.disp, rig.store, rig.invoker = srv, reg, tasks, disp, store, invoker
	handler := rig.addWorker(stage17App, stage17Process, capacity, engine, opts.plugin)
	if opts.plugin != nil {
		invoker.DaprWorkerInvoker = rig.interactAdapter(handler)
	}
	return rig
}

func (r *stage17Rig) addWorker(app, process string, capacity int, engine *stage17Engine, plugin *stage17Plugin) http.Handler {
	r.t.Helper()
	containers := executor.NewBuiltinExecutor()
	require.NoError(r.t, containers.Register(container.ExecutorName, container.New()))
	plugins := executor.NewBuiltinExecutor()
	if plugin != nil {
		require.NoError(r.t, plugins.Register(stage17Agent, plugin))
	}
	synced := make(chan error, 1)
	w, err := worker.NewTaskWorker(worker.Options{
		Clock: stage17Now, ProcessID: process, AppID: app, Registry: r.registry, Tasks: r.tasks,
		Executors: executor.NewCompositeExecutor(containers, plugins), SchemaSyncer: stage17SchemaSync{handler: r.srv.PublicHandler(), done: synced},
		Capacity:  worker.Capacity{MaxConcurrency: capacity, TotalMilliCPU: 4000, AllocatableMilliCPU: 4000, TotalMemoryBytes: 1 << 30, AllocatableMemoryBytes: 1 << 30, Attributes: map[string]string{"runtime": "podman"}},
		BlobStore: r.store, BlobGrantSigner: r.srv.BlobGrantSigner(), EnforceNamespaceBlobKeys: true, TaskEventSink: r.srv,
		SandboxEngine: engine, SandboxPolicy: worker.WorkerSandboxPolicy{ScratchRoot: r.t.TempDir()},
	})
	require.NoError(r.t, err)
	r.t.Cleanup(w.Stop)
	_, err = w.RegisterOnce(r.ctx)
	require.NoError(r.t, err)
	require.NoError(r.t, stage17Receive(r, synced))
	handler := w.MuxWithAppToken(stage17AppToken)
	r.invoker.handlers.Store(app, handler)
	return handler
}

func stage17Receive[T any](r *stage17Rig, ch <-chan T) T {
	r.t.Helper()
	select {
	case value := <-ch:
		return value
	case <-r.ctx.Done():
		r.t.Fatal(r.ctx.Err())
		var zero T
		return zero
	}
}

func (r *stage17Rig) step() {
	r.t.Helper()
	require.NoError(r.t, r.disp.Step(r.ctx))
}

type stage17Gate struct {
	actors  sync.Map
	observe func(*depgate.EvaluateUpstreamReq)
}

func (g *stage17Gate) actor(ns string) *gateruntime.DependencyGateActor {
	if a, ok := g.actors.Load(ns); ok {
		return a.(*gateruntime.DependencyGateActor)
	}
	a := gateruntime.NewDependencyGateActor(gateruntime.Options{Clock: stage17Now})
	a.SetID(ns)
	a.SetStateManager(actorrt.NewMemStateManager())
	current, _ := g.actors.LoadOrStore(ns, a)
	return current.(*gateruntime.DependencyGateActor)
}

func (g *stage17Gate) RegisterBatch(ctx context.Context, req *depgate.RegisterBatchReq) (*depgate.RegisterBatchResp, error) {
	return g.actor(req.Namespace).RegisterBatch(ctx, req)
}
func (g *stage17Gate) EvaluateUpstream(ctx context.Context, req *depgate.EvaluateUpstreamReq) (*depgate.EvaluateUpstreamResp, error) {
	resp, err := g.actor(req.Namespace).EvaluateUpstream(ctx, req)
	if err == nil && resp != nil && resp.Accepted && g.observe != nil {
		g.observe(req)
	}
	return resp, err
}

type stage17LostWorkerProbe struct{}

func (stage17LostWorkerProbe) Ping(_ context.Context, app, process string) error {
	if app == stage17App && process == stage17Process {
		return fmt.Errorf("fixture worker is unreachable")
	}
	return nil
}

type stage17Reminders struct{}

func (stage17Reminders) RegisterReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}
func (stage17Reminders) UnregisterReminder(context.Context, string, string, string) error { return nil }
func (stage17Reminders) EnsureProbeReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}

type stage17Tasks struct {
	actors   sync.Map
	registry *genregistry.ProcessRegistryActor
	srv      *server.Server
	base     context.Context
}

func (r *stage17Tasks) actor(id string) *gentask.TaskActor {
	if a, ok := r.actors.Load(id); ok {
		return a.(*gentask.TaskActor)
	}
	a := gentask.NewTaskActor(gentask.Options{Clock: stage17Now, ReminderScheduler: stage17Reminders{}, Releaser: r,
		TerminalNotifier: r.srv.TaskTerminalNotifier(), ReadinessNotifier: r.srv.TaskReadinessNotifier(), JournalNotifier: r.srv.TaskJournalNotifier(),
		BaseContext: func() context.Context { return r.base },
	})
	a.SetID(id)
	a.SetStateManager(actorrt.NewMemStateManager())
	current, _ := r.actors.LoadOrStore(id, a)
	return current.(*gentask.TaskActor)
}

func (r *stage17Tasks) ReleaseClaim(ctx context.Context, req task.ReleaseClaimReq) (task.ReleaseClaimResp, error) {
	_, err := r.registry.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: req.LeaseID, LeaseKey: req.LeaseKey})
	return task.ReleaseClaimResp{Closed: err == nil}, err
}

func (r *stage17Tasks) WorkerDead(ctx context.Context, id string, req *task.WorkerDeadReq) (*task.WorkerDeadResp, error) {
	return r.actor(id).OnWorkerDead(ctx, req)
}

func (r *stage17Tasks) NotifyWorkerDead(ctx context.Context, actorType, id string, notice registry.WorkerDeadNotification) error {
	if actorType != task.ActorType {
		return fmt.Errorf("unexpected death notification target %q", actorType)
	}
	resp, err := r.WorkerDead(ctx, id, &task.WorkerDeadReq{
		LeaseID: notice.LeaseID, LeaseKey: notice.LeaseKey, ProcessID: notice.ProcessID, AppID: notice.AppID, Reason: notice.Reason,
	})
	if err == nil && (resp == nil || !resp.Accepted) {
		return fmt.Errorf("death notification rejected for %s", id)
	}
	return err
}

func (r *stage17Tasks) SubmitTask(ctx context.Context, req *task.SubmitTaskReq) (*task.SubmitTaskResp, error) {
	return r.actor(req.Spec.TaskID).SubmitTask(ctx, req)
}

func (r *stage17Tasks) GetTask(ctx context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
	return r.actor(req.TaskID).GetTask(ctx, req)
}

func (r *stage17Tasks) PauseTask(ctx context.Context, req *task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return r.actor(req.TaskID).PauseTask(ctx, req)
}

func (r *stage17Tasks) ResumeTask(ctx context.Context, req *task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	return r.actor(req.TaskID).ResumeTask(ctx, req)
}

func (r *stage17Tasks) CancelTask(ctx context.Context, req *task.CancelTaskReq) (*task.CancelTaskResp, error) {
	return r.actor(req.TaskID).CancelTask(ctx, req)
}

func (r *stage17Tasks) AckTaskTerminal(ctx context.Context, req *task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
	return r.actor(req.TaskID).AckTaskTerminal(ctx, req)
}

func (r *stage17Tasks) SubmitDecision(ctx context.Context, req *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	return r.actor(req.TaskID).SubmitDecision(ctx, req)
}

func (r *stage17Tasks) WaitHuman(ctx context.Context, req *task.WaitHumanReq) (*task.WaitHumanResp, error) {
	return r.actor(req.TaskID).WaitHuman(ctx, req)
}

func (r *stage17Tasks) BindLease(ctx context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	return r.actor(req.TaskID).BindLease(ctx, req)
}

func (r *stage17Tasks) RecordPendingClaim(ctx context.Context, req *task.RecordPendingClaimReq) (*task.RecordPendingClaimResp, error) {
	return r.actor(req.TaskID).RecordPendingClaim(ctx, req)
}

func (r *stage17Tasks) ClearPendingClaim(ctx context.Context, req *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
	return r.actor(req.TaskID).ClearPendingClaim(ctx, req)
}

func (r *stage17Tasks) StartExecution(ctx context.Context, req *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	return r.actor(req.TaskID).StartExecution(ctx, req)
}

func (r *stage17Tasks) Checkpoint(ctx context.Context, req *task.CheckpointReq) (*task.CheckpointResp, error) {
	return r.actor(req.TaskID).Checkpoint(ctx, req)
}

func (r *stage17Tasks) CompleteTask(ctx context.Context, req *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	return r.actor(req.TaskID).CompleteTask(ctx, req)
}

func (r *stage17Tasks) WaitForHuman(ctx context.Context, req *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
	return r.actor(req.TaskID).WaitForHuman(ctx, req)
}

func (r *stage17Tasks) ReportReadiness(ctx context.Context, req *task.ReportReadinessReq) (*task.ReportReadinessResp, error) {
	return r.actor(req.TaskID).ReportReadiness(ctx, req)
}

func (r *stage17Tasks) DependenciesSatisfied(ctx context.Context, req *task.DependenciesSatisfiedReq) (*task.DependenciesSatisfiedResp, error) {
	return r.actor(req.TaskID).DependenciesSatisfied(ctx, req)
}

func (r *stage17Tasks) DependencyFailed(ctx context.Context, req *task.DependencyFailedReq) (*task.DependencyFailedResp, error) {
	return r.actor(req.TaskID).DependencyFailed(ctx, req)
}

type stage17Invoker struct {
	server.DaprWorkerInvoker // InteractTask uses the production streaming decoder.
	handlers                 sync.Map
	mu                       sync.Mutex
	starts                   []stage17Start
}

type stage17Start struct {
	taskID, app, process string
}

func (i *stage17Invoker) startCalls() []stage17Start {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]stage17Start(nil), i.starts...)
}

// interactAdapter replaces only the sidecar hop. Both ends still encode,
// decode, and flush the production wire formats over loopback.
func (r *stage17Rig) interactAdapter(workerHandler http.Handler) server.DaprWorkerInvoker {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1.0/invoke/"+stage17App+"/method/interact_task", func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("dapr-api-token") != stage17AppToken {
			http.Error(w, "missing fixture sidecar token", http.StatusUnauthorized)
			return
		}
		req.URL.Path = "/interact_task"
		req.Header.Set(common.APITokenKey, stage17AppToken)
		workerHandler.ServeHTTP(w, req)
	})
	sidecar := httptest.NewServer(mux)
	r.t.Cleanup(sidecar.Close)
	return server.DaprWorkerInvoker{
		HTTPPort: sidecar.Listener.Addr().(*net.TCPAddr).Port, HTTPClient: sidecar.Client(), APIToken: stage17AppToken,
	}
}

func (i *stage17Invoker) call(ctx context.Context, app, path string, body any) (*httptest.ResponseRecorder, error) {
	handler, ok := i.handlers.Load(app)
	if !ok {
		return nil, fmt.Errorf("unexpected worker app %q", app)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req := httptest.NewRequestWithContext(context.WithValue(ctx, chi.RouteCtxKey, nil), http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set(common.APITokenKey, stage17AppToken)
	rec := httptest.NewRecorder()
	handler.(http.Handler).ServeHTTP(rec, req)
	if rec.Code >= 400 {
		return nil, fmt.Errorf("worker %s: %d %s", path, rec.Code, rec.Body)
	}
	return rec, nil
}

func stage17Invoke[T any](ctx context.Context, i *stage17Invoker, app, path string, body any) (*T, error) {
	rec, err := i.call(ctx, app, path, body)
	if err != nil {
		return nil, err
	}
	var result T
	return &result, json.Unmarshal(rec.Body.Bytes(), &result)
}

func (i *stage17Invoker) StartTask(ctx context.Context, app string, req *worker.StartTaskReq) (*worker.StartTaskResp, error) {
	i.mu.Lock()
	i.starts = append(i.starts, stage17Start{taskID: req.TaskID, app: app, process: req.ProcessID})
	i.mu.Unlock()
	return stage17Invoke[worker.StartTaskResp](ctx, i, app, "/start_task", req)
}
func (i *stage17Invoker) PauseTask(ctx context.Context, app string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	return stage17Invoke[worker.ControlTaskResp](ctx, i, app, "/pause_task", req)
}
func (i *stage17Invoker) AbortTask(ctx context.Context, app string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	return stage17Invoke[worker.ControlTaskResp](ctx, i, app, "/abort_task", req)
}
func (i *stage17Invoker) EnqueueDecision(ctx context.Context, app string, req *worker.EnqueueDecisionReq) (*worker.EnqueueDecisionResp, error) {
	return stage17Invoke[worker.EnqueueDecisionResp](ctx, i, app, "/enqueue_decision", req)
}

type stage17SchemaSync struct {
	handler http.Handler
	done    chan<- error
}

func (s stage17SchemaSync) SyncSchemas(ctx context.Context, schemas []executor.ExecutorSchema) (err error) {
	defer func() { s.done <- err }()
	for _, schema := range schemas {
		rec, err := stage17Request(ctx, s.handler, "admin", http.MethodPut, "/api/v1/schemas/"+schema.Service+"/"+schema.Executor, schema, nil)
		if err != nil {
			return err
		}
		if rec.Code != http.StatusOK {
			return fmt.Errorf("schema sync: %d %s", rec.Code, rec.Body)
		}
	}
	return nil
}

func stage17Request(ctx context.Context, h http.Handler, principal, method, path string, body any, headers http.Header) (*httptest.ResponseRecorder, error) {
	var input []byte
	if body != nil {
		var err error
		input, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}
	req := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(input))
	if headers != nil {
		req.Header = headers.Clone()
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if principal != "" {
		req.Header.Set("Authorization", "Bearer "+stage17Token(principal))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, nil
}

func (r *stage17Rig) request(principal, method, path string, body any, status int) *httptest.ResponseRecorder {
	r.t.Helper()
	return r.requestFor(r.t, principal, method, path, body, status)
}

func (r *stage17Rig) requestFor(t *testing.T, principal, method, path string, body any, status int) *httptest.ResponseRecorder {
	t.Helper()
	rec, err := stage17Request(r.ctx, r.srv.PublicHandler(), principal, method, path, body, nil)
	require.NoError(t, err)
	require.Equal(t, status, rec.Code, "%s %s: %s", method, path, rec.Body)
	return rec
}

func stage17Decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &v), rec.Body.String())
	return v
}

func stage17SSE(scan *bufio.Scanner) (kind, id, data string, err error) {
	for scan.Scan() {
		line := scan.Text()
		switch {
		case line == "" && data != "":
			return kind, id, data, nil
		case len(line) >= 7 && line[:7] == "event: ":
			kind = line[7:]
		case len(line) >= 4 && line[:4] == "id: ":
			id = line[4:]
		case len(line) >= 6 && line[:6] == "data: ":
			data = line[6:]
		}
	}
	if err := scan.Err(); err != nil {
		return "", "", "", err
	}
	return "", "", "", io.EOF
}

func (r *stage17Rig) getTask(ns, id string) task.GetTaskResp {
	r.t.Helper()
	return stage17Decode[task.GetTaskResp](r.t, r.request(ns, http.MethodGet, "/api/v1/tasks/"+id, nil, http.StatusOK))
}

func (r *stage17Rig) awaitTask(ns, id string, match func(task.GetTaskResp) bool) task.GetTaskResp {
	r.t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		current := r.getTask(ns, id)
		if match(current) {
			return current
		}
		select {
		case <-r.ctx.Done():
			r.t.Fatalf("%s last state: status=%s ready=%t attempt=%d terminal=%+v", id, current.Status, current.Ready, current.Attempt, current.Terminal)
			return current
		case <-tick.C:
		}
	}
}

func (r *stage17Rig) awaitStatus(ns, id string, status model.TaskStatus) task.GetTaskResp {
	r.t.Helper()
	return r.awaitTask(ns, id, func(v task.GetTaskResp) bool { return v.Status == status })
}

// The fake only implements the engine boundary. The real worker still owns
// scratch mounts, artifact verification, probe scheduling, and cleanup.
type stage17Engine struct {
	mounts sync.Map
	exec   func(context.Context, []string, sandbox.GenericContainerSpec) (int, error)
}

func (*stage17Engine) CreateSandboxNetwork(context.Context, sandbox.ContainerBackend, string) error {
	return fmt.Errorf("unexpected network creation")
}
func (*stage17Engine) RemoveSandboxNetwork(context.Context, sandbox.ContainerBackend, string) error {
	return fmt.Errorf("unexpected network removal")
}
func (*stage17Engine) StartSandboxDinDSidecar(context.Context, sandbox.GenericDinDSpec) (sandbox.GenericDinDHandle, error) {
	return sandbox.GenericDinDHandle{}, fmt.Errorf("unexpected DinD")
}
func (*stage17Engine) StopSandboxDinDSidecar(context.Context, sandbox.GenericDinDHandle) error {
	return fmt.Errorf("unexpected DinD cleanup")
}
func (e *stage17Engine) StartGenericContainer(_ context.Context, spec sandbox.GenericContainerSpec) (sandbox.GenericContainerResult, error) {
	e.mounts.Store(spec.ContainerName, spec)
	return sandbox.GenericContainerResult{ContainerName: spec.ContainerName}, nil
}
func (e *stage17Engine) RemoveContainer(_ context.Context, name string) error {
	e.mounts.Delete(name)
	return nil
}
func (e *stage17Engine) ExecStreamRaw(ctx context.Context, name, _ string, argv []string, _ map[string]string, _ io.Reader, _, _ io.Writer) (sandbox.ExecResult, error) {
	spec, found := e.mounts.Load(name)
	if !found || len(argv) == 0 || e.exec == nil {
		return sandbox.ExecResult{}, fmt.Errorf("unexpected exec %q in %s", argv, name)
	}
	exit, err := e.exec(ctx, argv, spec.(sandbox.GenericContainerSpec))
	return sandbox.ExecResult{ExitCode: exit}, err
}

func stage17ReadInput(spec sandbox.GenericContainerSpec, name string) ([]byte, error) {
	for _, mount := range spec.Mounts {
		if mount.Target == "/inputs" && mount.ReadOnly {
			return os.ReadFile(filepath.Join(mount.Source, name))
		}
	}
	return nil, fmt.Errorf("read-only /inputs mount is missing")
}

type stage17Plugin struct {
	execute          func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error)
	completeInteract <-chan struct{}
}

func (p *stage17Plugin) Execute(ctx context.Context, task executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
	return p.execute(ctx, task, rt)
}

func (p *stage17Plugin) Interact(ctx context.Context, req executor.InteractRequest, emit func(executor.InteractEvent) error) error {
	if req.Method != "ask" || req.Channel != "work" || req.LeaseID == "" {
		return fmt.Errorf("unexpected interaction: %+v", req)
	}
	if err := emit(executor.InteractEvent{InteractionID: req.InteractionID, EventType: "delta", PayloadJSON: []byte(`{"text":"agent reply"}`)}); err != nil {
		return err
	}
	if p.completeInteract != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.completeInteract:
		}
	}
	return emit(executor.InteractEvent{InteractionID: req.InteractionID, EventType: "completed", Terminal: true})
}

func (*stage17Plugin) ExecutorSchemas() []executor.ExecutorSchema {
	return []executor.ExecutorSchema{{Service: "sofa", Executor: stage17Agent, DisplayName: "Agent Session", Version: "v1",
		TaskKinds: []executor.TaskKindSchema{{Kind: "agent", DisplayName: "Agent", PayloadSchema: json.RawMessage(`{"type":"object"}`),
			Stages:       []executor.StageDefinition{{ID: "plan", Label: "Plan"}, {ID: "work", Label: "Work"}, {ID: "verify", Label: "Verify"}},
			Capabilities: executor.TaskCapabilities{Checkpoint: true, Pause: true, Decision: true, LiveQuery: true},
		}},
	}}
}
