package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	"github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	nibspec "github.com/lonegunmanb/sofa/nib/spec"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

type pubSubRecord struct {
	pubsub string
	topic  string
	data   any
}

type recordedPubSub struct {
	mu      sync.Mutex
	pubsubs []string
	topics  []string
	events  []any
}

func (r *recordedPubSub) add(pubsubName, topic string, data any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pubsubs = append(r.pubsubs, pubsubName)
	r.topics = append(r.topics, topic)
	r.events = append(r.events, data)
}

func (r *recordedPubSub) snapshot() []pubSubRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]pubSubRecord, len(r.events))
	for i := range r.events {
		out[i] = pubSubRecord{pubsub: r.pubsubs[i], topic: r.topics[i], data: r.events[i]}
	}
	return out
}

type recordingDaprClient struct {
	daprclient.Client
	pubsub *recordedPubSub
}

func (c *recordingDaprClient) PublishEvent(_ context.Context, pubsubName, topic string, data interface{}, _ ...daprclient.PublishEventOption) error {
	if c.pubsub != nil {
		c.pubsub.add(pubsubName, topic, data)
	}
	return nil
}

func captureFactoryOptions(t *testing.T, run func() error) workerRuntimeOptions {
	t.Helper()
	var captured workerRuntimeOptions
	original := workerDaemonNew
	workerDaemonNew = func(opts workerRuntimeOptions) (*nibworker.TaskWorker, error) {
		captured = opts
		return nil, errDaemonCaptureStop
	}
	t.Cleanup(func() { workerDaemonNew = original })
	err := run()
	require.ErrorIs(t, err, errDaemonCaptureStop)
	return captured
}

type qcSidecarTaskClient struct{}

func (qcSidecarTaskClient) BindLease(context.Context, *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	return &task.BindLeaseResp{Accepted: true}, nil
}

func (qcSidecarTaskClient) StartExecution(context.Context, *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	return &task.StartExecutionResp{Accepted: true, Status: model.TaskStatusRunning}, nil
}

func (qcSidecarTaskClient) Checkpoint(context.Context, *task.CheckpointReq) (*task.CheckpointResp, error) {
	return &task.CheckpointResp{Accepted: true}, nil
}

func (qcSidecarTaskClient) CompleteTask(context.Context, *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	return &task.CompleteTaskResp{Accepted: true}, nil
}

func (qcSidecarTaskClient) WaitForHuman(context.Context, *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
	return &task.WaitForHumanResp{Accepted: true}, nil
}

func (qcSidecarTaskClient) SubmitDecision(context.Context, *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	return &task.SubmitDecisionResp{Accepted: true}, nil
}

func (qcSidecarTaskClient) GetTask(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
	return &task.GetTaskResp{}, nil
}

type cliInteractExec struct {
	entered chan struct{}
	release chan struct{}
}

func (e *cliInteractExec) Execute(ctx context.Context, _ nibexecutor.AssignedTask, _ nibexecutor.Runtime) (nibexecutor.Outcome, error) {
	close(e.entered)
	select {
	case <-e.release:
		return nibexecutor.Outcome{Status: model.TaskStatusSucceeded}, nil
	case <-ctx.Done():
		return nibexecutor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
	}
}

func (e *cliInteractExec) Interact(_ context.Context, req nibexecutor.InteractRequest, emit func(nibexecutor.InteractEvent) error) error {
	emitEvent := func(eventType string, terminal bool, payload string) error {
		return emit(nibexecutor.InteractEvent{
			InteractionID: req.InteractionID,
			EventType:     eventType,
			Terminal:      terminal,
			PayloadJSON:   []byte(payload),
		})
	}
	switch req.Method {
	case "ask":
		if err := emitEvent("turn_started", false, `{"response":{"turn_id":"sturn-1","sidecar_session_id":"fork-1"},"event":{"kind":"sidecar.turn_started","turn_id":"sturn-1"}}`); err != nil {
			return err
		}
		if err := emitEvent("delta", false, `{"kind":"sidecar.delta","text":"partial "}`); err != nil {
			return err
		}
		return emitEvent("completed", true, `{"kind":"sidecar.turn_completed","turn_id":"sturn-1","text":"full answer"}`)
	case "reset":
		if err := emitEvent("session_closed", false, `{"kind":"sidecar.session_closed","sidecar_session_id":"fork-1"}`); err != nil {
			return err
		}
		return emitEvent("completed", true, `{"closed":true}`)
	default:
		return emitEvent("completed", true, `{"running":false,"roles":[]}`)
	}
}

type interactWireEvent struct {
	InteractionID string          `json:"interaction_id"`
	EventType     string          `json:"event_type"`
	Payload       json.RawMessage `json:"payload,omitempty"`
	Terminal      bool            `json:"terminal"`
	ErrorCode     string          `json:"error_code,omitempty"`
	ErrorMessage  string          `json:"error_message,omitempty"`
}

func decodeInteractNDJSON(t *testing.T, raw []byte) []interactWireEvent {
	t.Helper()
	var events []interactWireEvent
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var event interactWireEvent
		require.NoError(t, json.Unmarshal([]byte(line), &event), line)
		events = append(events, event)
	}
	return events
}

func unwrapSofaWorkerForTest(t *testing.T, exec nibexecutor.TaskExecutor) *runner.SofaWorkerExecutor {
	t.Helper()
	switch typed := exec.(type) {
	case *runner.SofaWorkerExecutor:
		require.NotNil(t, typed)
		return typed
	case *embeddedTempRootExecutor:
		require.NotNil(t, typed)
		return unwrapSofaWorkerForTest(t, typed.inner)
	default:
		t.Fatalf("unexpected sofa worker executor type %T", exec)
		return nil
	}
}

func assertSofaSidecarOpenerInjected(t *testing.T, executors nibexecutor.ExecutorRegistry) {
	t.Helper()
	raw, ok := executors.Lookup(runner.SofaWorkerExecutorName)
	require.True(t, ok)
	workerExec := unwrapSofaWorkerForTest(t, raw)
	opener, ok := workerExec.SidecarOpener.(*runner.SofaSidecarOpener)
	require.True(t, ok, "production factory must inject SofaSidecarOpener, got %T", workerExec.SidecarOpener)
	require.NotNil(t, opener.Executor, "SofaSidecarOpener must carry a live SidecarExecutor")
	require.NotNil(t, opener.Executor.Installer, "SofaSidecarOpener must carry a harness installer")
	require.NotNil(t, workerExec.SidecarEventSink, "production factory must inject the automatic sidecar lifecycle emitter")
}

func TestSlice285eProductionFactoriesInjectSidecarOpener(t *testing.T) {
	t.Run("standalone", func(t *testing.T) {
		opts := captureFactoryOptions(t, func() error {
			return startStandaloneWorker(context.Background(), &cobra.Command{},
				&workerCommandConfig{runtimeBin: "/nonexistent-podman-qc"},
				&workerStartup{listen: "127.0.0.1:0", tempDir: t.TempDir()}, nil,
				func() daprclient.Client { return &recordingDaprClient{} })
		})
		executors, err := buildSofaRuntimeExecutors(
			opts.SandboxEngine, opts.PluginDir, opts.TempDir, opts.ToolCacheDir, opts.SidecarEventSink)
		require.NoError(t, err)
		assertSofaSidecarOpenerInjected(t, executors)

		worker, err := NewTaskWorkerFromRuntimeOptions(opts)
		require.NoError(t, err)
		t.Cleanup(worker.Stop)
		assert.Contains(t, worker.SupportedExecutors(), runner.SofaWorkerExecutorName)
	})

	t.Run("embedded", func(t *testing.T) {
		opts := captureFactoryOptions(t, func() error {
			_, _, err := newEmbeddedNibWorkerWithRoutes(devServerConfig{AllowHostSandbox: true},
				&devEnvironment{maxConc: 2, tempDir: t.TempDir()},
				func() daprclient.Client { return &recordingDaprClient{} }, newWorkerStartupSignal())
			return err
		})
		require.NotNil(t, opts.Executors)
		assertSofaSidecarOpenerInjected(t, opts.Executors)
	})
}

func TestSlice285eInteractTaskStreamsNDJSON(t *testing.T) {
	exec := &cliInteractExec{entered: make(chan struct{}), release: make(chan struct{})}
	builtin := nibexecutor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("test.exec", exec))
	wd, err := newTaskWorkerFromRuntimeOptions(workerRuntimeOptions{
		ProcessID: "qc-worker",
		Executors: builtin,
		Registry:  &qcMatrixRegistry{},
		Tasks:     qcSidecarTaskClient{},
	})
	require.NoError(t, err)
	t.Cleanup(wd.Stop)

	mux := wd.MuxWithAppToken("local-fixture-token")
	post := func(path, token string, body any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set(common.APITokenKey, token)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	startRec := post("/start_task", "local-fixture-token", nibworker.StartTaskReq{
		TaskID: "task-sidecar", Generation: 1, Attempt: 1, LeaseID: "lease-1", LeaseKey: "claim-1",
		ProcessID: "qc-worker",
		Spec: model.TaskSpec{
			TaskID: "task-sidecar", Executor: "test.exec", Generation: 1,
		},
	})
	require.Equal(t, http.StatusOK, startRec.Code, startRec.Body.String())
	select {
	case <-exec.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("executor did not start")
	}

	base := map[string]any{
		"task_id": "task-sidecar", "generation": 1, "attempt": 1,
		"lease_id": "lease-1", "process_id": "qc-worker", "stream": true,
	}
	askBody := map[string]any{"method": "ask", "channel": "work", "payload": map[string]any{"question": "status?"}}
	for key, value := range base {
		askBody[key] = value
	}
	askRec := post("/interact_task", "local-fixture-token", askBody)
	require.Equal(t, http.StatusOK, askRec.Code, askRec.Body.String())
	assert.Contains(t, askRec.Header().Get("Content-Type"), "application/x-ndjson")
	askEvents := decodeInteractNDJSON(t, askRec.Body.Bytes())
	require.Len(t, askEvents, 3)
	assert.Equal(t, "turn_started", askEvents[0].EventType)
	assert.False(t, askEvents[0].Terminal)
	assert.Equal(t, "delta", askEvents[1].EventType)
	assert.False(t, askEvents[1].Terminal)
	assert.Equal(t, "completed", askEvents[2].EventType)
	assert.True(t, askEvents[2].Terminal)
	assert.Contains(t, string(askEvents[2].Payload), "full answer")

	getBody := map[string]any{"method": "get", "channel": "work"}
	for key, value := range base {
		getBody[key] = value
	}
	getRec := post("/interact_task", "local-fixture-token", getBody)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	getEvents := decodeInteractNDJSON(t, getRec.Body.Bytes())
	require.Len(t, getEvents, 1)
	assert.Equal(t, "completed", getEvents[0].EventType)
	assert.True(t, getEvents[0].Terminal)
	assert.Contains(t, string(getEvents[0].Payload), `"running":false`)

	resetBody := map[string]any{"method": "reset", "channel": "work"}
	for key, value := range base {
		resetBody[key] = value
	}
	resetRec := post("/interact_task", "local-fixture-token", resetBody)
	require.Equal(t, http.StatusOK, resetRec.Code, resetRec.Body.String())
	resetEvents := decodeInteractNDJSON(t, resetRec.Body.Bytes())
	require.Len(t, resetEvents, 2)
	assert.Equal(t, "session_closed", resetEvents[0].EventType)
	assert.False(t, resetEvents[0].Terminal)
	assert.Equal(t, "completed", resetEvents[1].EventType)
	assert.True(t, resetEvents[1].Terminal)
	assert.Contains(t, string(resetEvents[1].Payload), `"closed":true`)

	noToken := post("/interact_task", "", askBody)
	assert.Equal(t, http.StatusUnauthorized, noToken.Code)
	wrongToken := post("/interact_task", "wrong-token", askBody)
	assert.Equal(t, http.StatusUnauthorized, wrongToken.Code)

	close(exec.release)
}

type qc285eSidecarSession struct {
	id     string
	closes atomic.Int32
	turn   func(context.Context, string, func(harnessruntime.Event)) (harnessruntime.TurnSummary, error)
}

func (s *qc285eSidecarSession) ID() string { return s.id }

func (s *qc285eSidecarSession) RunTurn(ctx context.Context, prompt string, send func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
	if s.turn != nil {
		return s.turn(ctx, prompt, send)
	}
	if send != nil {
		send(harnessruntime.Event{Kind: harnessruntime.EventAssistantMessageDelta, Text: "fixture answer"})
	}
	return harnessruntime.TurnSummary{FinalContent: "fixture answer"}, nil
}

func (s *qc285eSidecarSession) Abort(context.Context) error  { return nil }
func (s *qc285eSidecarSession) Resume(context.Context) error { return nil }

func (s *qc285eSidecarSession) ReadMCPResource(context.Context, string, string) ([]harnessruntime.MCPResourceContent, error) {
	return nil, nil
}

func (s *qc285eSidecarSession) Close(context.Context) error {
	s.closes.Add(1)
	return nil
}

type qc285eHarnessOpener struct {
	mu      sync.Mutex
	session *qc285eSidecarSession
	opened  []harnessruntime.SessionConfig
}

func (o *qc285eHarnessOpener) Capabilities(context.Context) (harnessruntime.Capabilities, error) {
	return harnessruntime.Capabilities{
		HarnessName:         "claude",
		ProtocolVersion:     2,
		SupportsSessionFork: true,
		BuiltinTools:        []harnessruntime.BuiltinToolSpec{{Name: "bash", Category: harnessruntime.ToolCategoryExec}},
	}, nil
}

func (o *qc285eHarnessOpener) Open(_ context.Context, cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
	o.mu.Lock()
	o.opened = append(o.opened, cfg)
	o.mu.Unlock()
	return o.session, nil
}

func (o *qc285eHarnessOpener) config(idx int) harnessruntime.SessionConfig {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.opened[idx]
}

type qc285eSessionHandle struct {
	opener harnessruntime.Opener
}

func (h *qc285eSessionHandle) Opener() harnessruntime.Opener { return h.opener }
func (h *qc285eSessionHandle) ContainerID() string           { return "qc285e-sidecar" }
func (h *qc285eSessionHandle) Close() error                  { return nil }

type qc285eSidecarLauncher struct {
	mu       sync.Mutex
	sessions []*qc285eSidecarSession
	openers  []*qc285eHarnessOpener
	launches int
}

func (l *qc285eSidecarLauncher) Launch(context.Context, runner.SessionLaunchRequest) (runner.SessionHandle, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.launches++
	session := &qc285eSidecarSession{id: fmt.Sprintf("qc285e-fork-%d", l.launches)}
	opener := &qc285eHarnessOpener{session: session}
	l.sessions = append(l.sessions, session)
	l.openers = append(l.openers, opener)
	return &qc285eSessionHandle{opener: opener}, nil
}

func (l *qc285eSidecarLauncher) session(idx int) *qc285eSidecarSession {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sessions[idx]
}

func (l *qc285eSidecarLauncher) forkedConfig(idx int) harnessruntime.SessionConfig {
	l.mu.Lock()
	opener := l.openers[idx]
	l.mu.Unlock()
	return opener.config(0)
}

type qc285eFactory struct {
	name  string
	build func(*testing.T, daprclient.Client) *runner.SofaWorkerExecutor
}

func qc285eFactories() []qc285eFactory {
	return []qc285eFactory{
		{name: "standalone", build: qc285eStandaloneExecutor},
		{name: "embedded", build: qc285eEmbeddedExecutor},
	}
}

func qc285eStandaloneExecutor(t *testing.T, client daprclient.Client) *runner.SofaWorkerExecutor {
	t.Helper()
	opts := captureFactoryOptions(t, func() error {
		return startStandaloneWorker(context.Background(), &cobra.Command{},
			&workerCommandConfig{runtimeBin: "/nonexistent-podman-qc"},
			&workerStartup{listen: "127.0.0.1:0", tempDir: t.TempDir()}, nil,
			func() daprclient.Client { return client })
	})
	require.NotNil(t, opts.SidecarEventSink, "standalone factory must inject the automatic sidecar lifecycle emitter")
	executors, err := buildSofaRuntimeExecutors(
		opts.SandboxEngine, opts.PluginDir, opts.TempDir, opts.ToolCacheDir, opts.SidecarEventSink)
	require.NoError(t, err)
	raw, ok := executors.Lookup(runner.SofaWorkerExecutorName)
	require.True(t, ok)
	return unwrapSofaWorkerForTest(t, raw)
}

func qc285eEmbeddedExecutor(t *testing.T, client daprclient.Client) *runner.SofaWorkerExecutor {
	t.Helper()
	opts := captureFactoryOptions(t, func() error {
		_, _, err := newEmbeddedNibWorkerWithRoutes(devServerConfig{AllowHostSandbox: true},
			&devEnvironment{maxConc: 2, tempDir: t.TempDir()},
			func() daprclient.Client { return client }, newWorkerStartupSignal())
		return err
	})
	require.NotNil(t, opts.Executors)
	raw, ok := opts.Executors.Lookup(runner.SofaWorkerExecutorName)
	require.True(t, ok)
	return unwrapSofaWorkerForTest(t, raw)
}

func qc285eInjectLauncher(t *testing.T, exec *runner.SofaWorkerExecutor, launcher *qc285eSidecarLauncher) {
	t.Helper()
	opener, ok := exec.SidecarOpener.(*runner.SofaSidecarOpener)
	require.True(t, ok, "factory must inject SofaSidecarOpener, got %T", exec.SidecarOpener)
	require.NotNil(t, opener.Executor)
	opener.Executor.ContainerLauncher = launcher
	opener.Executor.HostLauncher = launcher
}

func qc285eLiveSessions(t *testing.T) *runner.LiveSessionRegistry {
	t.Helper()
	registry := runner.NewLiveSessionRegistry()
	require.True(t, registry.Register(runner.LiveSessionRecord{
		Role: runner.SidecarRoleWork, SessionID: "source-work", SupportsSessionFork: true,
		HarnessName: "claude", Sandbox: sandboxspec.SandboxConfig{Runtime: "podman"},
	}))
	require.True(t, registry.Register(runner.LiveSessionRecord{
		Role: runner.SidecarRoleQC, SessionID: "source-qc", SupportsSessionFork: true,
		HarnessName: "claude", Sandbox: sandboxspec.SandboxConfig{Runtime: "podman"},
	}))
	return registry
}

func qc285eReceive[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-ctx.Done():
		t.Fatal("timed out waiting for sidecar synchronization")
	}
	var zero T
	return zero
}

func qc285eInteract(
	t *testing.T,
	ctx context.Context,
	exec *runner.SofaWorkerExecutor,
	taskID, method string,
	payload []byte,
	interactionID string,
) []nibexecutor.InteractEvent {
	t.Helper()
	var events []nibexecutor.InteractEvent
	err := exec.Interact(ctx, nibexecutor.InteractRequest{
		TaskID: taskID, Method: method, InteractionID: interactionID,
		Channel: "work", PayloadJSON: payload,
	}, func(ev nibexecutor.InteractEvent) error {
		events = append(events, ev)
		return nil
	})
	require.NoError(t, err)
	return events
}

func qc285eAskTurn(
	t *testing.T,
	ctx context.Context,
	exec *runner.SofaWorkerExecutor,
	taskID, interactionID string,
) string {
	t.Helper()
	raw, err := json.Marshal(runner.SidecarAskRequest{
		RunID: "run-qc001", NodeAddr: "worker.qc001", Epoch: 71,
		SessionRole: runner.SidecarRoleWork, Question: "status?",
	})
	require.NoError(t, err)
	events := qc285eInteract(t, ctx, exec, taskID, "ask", raw, interactionID)
	require.NotEmpty(t, events)
	assert.Equal(t, "turn_started", events[0].EventType)
	var started runner.SidecarTurnStartedPayload
	require.NoError(t, json.Unmarshal(events[0].PayloadJSON, &started))
	assert.Equal(t, runner.SidecarRoleWork, started.Response.SourceRole)
	assert.Equal(t, "source-work", started.Response.SourceSessionID)
	assert.Equal(t, "completed", events[len(events)-1].EventType)
	assert.True(t, events[len(events)-1].Terminal)
	return started.Response.SidecarSessionID
}

func qc285eAssertPublishedClosed(t *testing.T, rec pubSubRecord, forkID string) {
	t.Helper()
	assert.Equal(t, daprhost.PubSubComponentName, rec.pubsub)
	assert.Equal(t, runner.SidecarEventsTopic, rec.topic)
	event, ok := rec.data.(runner.SidecarEvent)
	require.True(t, ok, "publication payload must be runner.SidecarEvent, got %T", rec.data)
	assert.Equal(t, runner.SidecarEventSessionClosed, event.Kind)
	assert.Equal(t, "run-qc001", event.RunID)
	assert.Equal(t, "worker.qc001", event.NodeAddr)
	assert.EqualValues(t, 71, event.Epoch)
	assert.Equal(t, forkID, event.SidecarSessionID)
	assert.Equal(t, runner.SidecarRoleWork, event.SourceRole)
	assert.Equal(t, "source-work", event.SourceSessionID)
	assert.False(t, event.Timestamp.IsZero())
}

func TestSlice285eFactorySidecarAutomaticCloseEvents(t *testing.T) {
	for _, factory := range qc285eFactories() {
		t.Run(factory.name, func(t *testing.T) {
			qc285eRunFactoryLifecycleCase(t, factory)
		})
	}
}

func qc285eRunFactoryLifecycleCase(t *testing.T, factory qc285eFactory) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	rec := &recordingDaprClient{pubsub: &recordedPubSub{}}
	exec := factory.build(t, rec)
	launcher := &qc285eSidecarLauncher{}
	qc285eInjectLauncher(t, exec, launcher)
	idle := make(chan func(), 8)
	exec.SidecarIdleAfter = func(_ time.Duration, fire func()) *time.Timer {
		idle <- fire
		return time.NewTimer(time.Hour)
	}
	manager := exec.SidecarManager()
	registry := qc285eLiveSessions(t)
	const taskID = "task-qc001"
	t.Cleanup(func() { manager.UnregisterTask(taskID) })
	qc285eAssertIdleCloseEvent(t, ctx, exec, manager, launcher, rec, idle, registry, taskID)
	qc285eAssertResetClosureFrame(t, ctx, exec, manager, launcher, rec, idle, registry, taskID)
	qc285eAssertTeardownCloseEvent(t, ctx, exec, manager, launcher, rec, registry, taskID)
}

func qc285eAssertIdleCloseEvent(
	t *testing.T,
	ctx context.Context,
	exec *runner.SofaWorkerExecutor,
	manager *runner.SidecarManager,
	launcher *qc285eSidecarLauncher,
	rec *recordingDaprClient,
	idle <-chan func(),
	registry *runner.LiveSessionRegistry,
	taskID string,
) {
	t.Helper()
	manager.RegisterTask(taskID, "run-qc001", "worker.qc001", 71, ctx, registry, secrets.NewEmpty())
	forkID := qc285eAskTurn(t, ctx, exec, taskID, "qc001-ask-idle")
	require.Equal(t, launcher.session(0).ID(), forkID)
	assert.Equal(t, "source-work", launcher.forkedConfig(0).ForkFromSessionID)
	assertSidecarGetRunning(t, ctx, exec, taskID, forkID, "source-work")
	reclaim := qc285eReceive(t, ctx, idle)
	reclaim()
	published := rec.pubsub.snapshot()
	require.Len(t, published, 1)
	qc285eAssertPublishedClosed(t, published[0], forkID)
	assert.Equal(t, int32(1), launcher.session(0).closes.Load(), "idle timer must close the fork once")
	status, err := manager.Get(ctx, taskID)
	require.NoError(t, err)
	assert.False(t, status.Running)
	assert.Empty(t, status.SessionID)
	manager.UnregisterTask(taskID)
	assert.Len(t, rec.pubsub.snapshot(), 1, "teardown after idle close must not duplicate session_closed")
	assert.Equal(t, int32(1), launcher.session(0).closes.Load())
}

func assertSidecarGetRunning(
	t *testing.T,
	ctx context.Context,
	exec *runner.SofaWorkerExecutor,
	taskID, forkID, sourceSessionID string,
) {
	t.Helper()
	frames := qc285eInteract(t, ctx, exec, taskID, "get", nil, "qc001-get")
	require.Len(t, frames, 1)
	assert.Equal(t, "completed", frames[0].EventType)
	assert.True(t, frames[0].Terminal)
	var status runner.SidecarGetResponse
	require.NoError(t, json.Unmarshal(frames[0].PayloadJSON, &status))
	assert.True(t, status.Running)
	assert.True(t, status.Supported)
	assert.Equal(t, forkID, status.SessionID)
	assert.Equal(t, runner.SidecarRoleWork, status.ActiveRole)
	var activeSource string
	for _, role := range status.Roles {
		if role.Active {
			activeSource = role.SessionID
		}
	}
	assert.Equal(t, sourceSessionID, activeSource)
}

func qc285eAssertResetClosureFrame(
	t *testing.T,
	ctx context.Context,
	exec *runner.SofaWorkerExecutor,
	manager *runner.SidecarManager,
	launcher *qc285eSidecarLauncher,
	rec *recordingDaprClient,
	idle <-chan func(),
	registry *runner.LiveSessionRegistry,
	taskID string,
) {
	t.Helper()
	manager.RegisterTask(taskID, "run-qc001", "worker.qc001", 71, ctx, registry, secrets.NewEmpty())
	forkID := qc285eAskTurn(t, ctx, exec, taskID, "qc001-ask-reset")
	require.Equal(t, launcher.session(1).ID(), forkID)
	staleIdle := qc285eReceive(t, ctx, idle)
	resetFrames := qc285eInteract(t, ctx, exec, taskID, "reset", nil, "qc001-reset")
	require.Len(t, resetFrames, 2)
	assert.Equal(t, "session_closed", resetFrames[0].EventType)
	assert.False(t, resetFrames[0].Terminal)
	var closed runner.SidecarEvent
	require.NoError(t, json.Unmarshal(resetFrames[0].PayloadJSON, &closed))
	assert.Equal(t, runner.SidecarEventSessionClosed, closed.Kind)
	assert.Equal(t, "run-qc001", closed.RunID)
	assert.Equal(t, "worker.qc001", closed.NodeAddr)
	assert.EqualValues(t, 71, closed.Epoch)
	assert.Equal(t, forkID, closed.SidecarSessionID)
	assert.Equal(t, "completed", resetFrames[1].EventType)
	assert.True(t, resetFrames[1].Terminal)
	var resp runner.SidecarResetResponse
	require.NoError(t, json.Unmarshal(resetFrames[1].PayloadJSON, &resp))
	assert.True(t, resp.Closed)
	assert.Len(t, rec.pubsub.snapshot(), 1, "explicit reset must not automatically republish session_closed")
	assert.Equal(t, int32(1), launcher.session(1).closes.Load())
	staleIdle()
	assert.Len(t, rec.pubsub.snapshot(), 1, "stale idle callback must not duplicate explicit reset")
	assert.Equal(t, int32(1), launcher.session(1).closes.Load())
	manager.UnregisterTask(taskID)
	assert.Len(t, rec.pubsub.snapshot(), 1)
}

func qc285eAssertTeardownCloseEvent(
	t *testing.T,
	ctx context.Context,
	exec *runner.SofaWorkerExecutor,
	manager *runner.SidecarManager,
	launcher *qc285eSidecarLauncher,
	rec *recordingDaprClient,
	registry *runner.LiveSessionRegistry,
	taskID string,
) {
	t.Helper()
	manager.RegisterTask(taskID, "run-qc001", "worker.qc001", 71, ctx, registry, secrets.NewEmpty())
	forkID := qc285eAskTurn(t, ctx, exec, taskID, "qc001-ask-teardown")
	require.Equal(t, launcher.session(2).ID(), forkID)
	manager.UnregisterTask(taskID)
	published := rec.pubsub.snapshot()
	require.Len(t, published, 2)
	qc285eAssertPublishedClosed(t, published[1], forkID)
	assert.Equal(t, int32(1), launcher.session(2).closes.Load(), "task teardown must close the fork once")
	manager.UnregisterTask(taskID)
	assert.Len(t, rec.pubsub.snapshot(), 2)
	assert.Equal(t, int32(1), launcher.session(2).closes.Load())
}

type qc285eGitAdapter struct {
	git.Adapter
}

func (g *qc285eGitAdapter) ResolveBranchSHA(context.Context, string, string, git.AuthConfig) (string, error) {
	return "1111111111111111111111111111111111111111", nil
}

func (g *qc285eGitAdapter) PrepareWorkspace(_ context.Context, _, _, _, destDir string, _ git.AuthConfig) error {
	return os.MkdirAll(destDir, 0o755)
}

func (g *qc285eGitAdapter) HeadSHA(context.Context, string) (string, error) {
	return "1111111111111111111111111111111111111111", nil
}

func (g *qc285eGitAdapter) StatusPaths(context.Context, string) ([]nibspec.ChangedPath, error) {
	return nil, nil
}

func (g *qc285eGitAdapter) CommitAllAndPush(context.Context, string, string, string, string, git.AuthConfig) (string, bool, error) {
	return "3333333333333333333333333333333333333333", false, nil
}

func (g *qc285eGitAdapter) SquashCommitsSinceBase(_ context.Context, _ string, _ string, finalSHA string, _ string) (string, bool, error) {
	return finalSHA, true, nil
}

func (g *qc285eGitAdapter) PushCommit(context.Context, string, string, string, string, string, git.AuthConfig) error {
	return nil
}

func (g *qc285eGitAdapter) RevertPaths(context.Context, string, []string) error { return nil }

type qc285eHTTPLauncher struct {
	mainOpener    *qc285eHarnessOpener
	sidecarOpener *qc285eHarnessOpener
}

func (l *qc285eHTTPLauncher) Launch(_ context.Context, req runner.SessionLaunchRequest) (runner.SessionHandle, error) {
	if strings.HasPrefix(req.Phase, "sidecar-") {
		return &qc285eSessionHandle{opener: l.sidecarOpener}, nil
	}
	return &qc285eSessionHandle{opener: l.mainOpener}, nil
}

func qc285eCaptureFactoryOptions(t *testing.T, name string) (workerRuntimeOptions, *recordingDaprClient) {
	t.Helper()
	rec := &recordingDaprClient{pubsub: &recordedPubSub{}}
	switch name {
	case "standalone":
		return captureFactoryOptions(t, func() error {
			return startStandaloneWorker(context.Background(), &cobra.Command{},
				&workerCommandConfig{runtimeBin: "/nonexistent-podman-qc"},
				&workerStartup{listen: "127.0.0.1:0", tempDir: t.TempDir()}, nil,
				func() daprclient.Client { return rec })
		}), rec
	case "embedded":
		return captureFactoryOptions(t, func() error {
			_, _, err := newEmbeddedNibWorkerWithRoutes(devServerConfig{AllowHostSandbox: true},
				&devEnvironment{maxConc: 2, tempDir: t.TempDir()},
				func() daprclient.Client { return rec }, newWorkerStartupSignal())
			return err
		}), rec
	default:
		t.Fatalf("unknown factory %q", name)
		return workerRuntimeOptions{}, rec
	}
}

func qc285eTaskPayload(t *testing.T, taskID string) []byte {
	t.Helper()
	assigned := nibexecutor.AssignedTask{
		TaskID: taskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		Spec: model.TaskSpec{TaskID: taskID, Executor: runner.SofaWorkerExecutorName, Generation: 1},
	}
	req := runner.NodeExecutionRequest{
		RunID: "run-qc002", NodeAddr: "worker.qc002", Epoch: 7,
		RepoURL: "https://example.invalid/repo.git", BasedSource: "main", TempRoot: t.TempDir(),
		Sandboxes: map[string]sandboxspec.SandboxConfig{"sandbox.local": {Runtime: sandboxspec.HostRuntime}},
		Harnesses: map[string]harnessspec.HarnessConfig{"harness.h": {Name: "claude"}},
		Worker: workerspec.Config{
			Sandbox: cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("sandbox.local")}),
			Harness: cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("harness.h")}),
			Model:   "test-model", SystemPrompt: cty.StringVal("system"), Prompt: cty.StringVal("work"),
		},
	}
	raw, err := runner.EncodeSofaWorkerTaskPayload(runner.NewSofaWorkerTaskPayload(assigned, req))
	require.NoError(t, err)
	return raw
}

func TestSlice285eFactoryInteractTaskStreamsProductionSidecar(t *testing.T) {
	for _, factory := range qc285eFactories() {
		t.Run(factory.name, func(t *testing.T) {
			qc285eRunFactoryInteractCase(t, factory)
		})
	}
}

func qc285eRunFactoryInteractCase(t *testing.T, factory qc285eFactory) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	opts, rec := qc285eCaptureFactoryOptions(t, factory.name)
	executors := opts.Executors
	if executors == nil {
		var err error
		executors, err = buildSofaRuntimeExecutors(
			opts.SandboxEngine, opts.PluginDir, opts.TempDir, opts.ToolCacheDir, opts.SidecarEventSink)
		require.NoError(t, err)
	}
	opts.Executors = executors
	opts.ProcessID = "qc285e-http-worker"
	opts.Registry = &qcMatrixRegistry{}
	opts.Tasks = qcSidecarTaskClient{}
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	opts.BlobStore = store
	opts.TaskBlobStore = func(context.Context, string, string, uint64) (blob.Store, error) { return store, nil }

	raw, ok := executors.Lookup(runner.SofaWorkerExecutorName)
	require.True(t, ok)
	exec := unwrapSofaWorkerForTest(t, raw)
	exec.GitAdapter = &qc285eGitAdapter{}
	exec.BlobStore = store

	mainEntered := make(chan struct{})
	mainSession := &qc285eSidecarSession{id: "source-work"}
	mainSession.turn = func(turnCtx context.Context, _ string, _ func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
		close(mainEntered)
		<-turnCtx.Done()
		return harnessruntime.TurnSummary{}, turnCtx.Err()
	}
	forkSession := &qc285eSidecarSession{id: "qc285e-http-fork"}
	launcher := &qc285eHTTPLauncher{
		mainOpener:    &qc285eHarnessOpener{session: mainSession},
		sidecarOpener: &qc285eHarnessOpener{session: forkSession},
	}
	exec.SessionLauncher = launcher
	opener, ok := exec.SidecarOpener.(*runner.SofaSidecarOpener)
	require.True(t, ok)
	require.NotNil(t, opener.Executor)
	opener.Executor.ContainerLauncher = launcher
	opener.Executor.HostLauncher = launcher

	wd, err := NewTaskWorkerFromRuntimeOptions(opts)
	require.NoError(t, err)
	t.Cleanup(wd.Stop)

	taskID := "task-qc002-" + factory.name
	mux := wd.MuxWithAppToken("local-fixture-token")
	post := func(path, token string, body any) *httptest.ResponseRecorder {
		t.Helper()
		rawBody, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(rawBody))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set(common.APITokenKey, token)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	startRec := post("/start_task", "local-fixture-token", nibworker.StartTaskReq{
		TaskID: taskID, Generation: 1, Attempt: 1, LeaseID: "lease-1", LeaseKey: "claim-1",
		ProcessID: "qc285e-http-worker",
		Spec:      model.TaskSpec{TaskID: taskID, Executor: runner.SofaWorkerExecutorName, Generation: 1, Payload: qc285eTaskPayload(t, taskID)},
	})
	require.Equal(t, http.StatusOK, startRec.Code, startRec.Body.String())
	qc285eReceive(t, ctx, mainEntered)

	base := map[string]any{
		"task_id": taskID, "generation": 1, "attempt": 1,
		"lease_id": "lease-1", "process_id": "qc285e-http-worker", "stream": true,
	}
	askBody := map[string]any{"method": "ask", "channel": "work", "payload": map[string]any{"question": "status?"}}
	for key, value := range base {
		askBody[key] = value
	}
	askRec := post("/interact_task", "local-fixture-token", askBody)
	require.Equal(t, http.StatusOK, askRec.Code, askRec.Body.String())
	askEvents := decodeInteractNDJSON(t, askRec.Body.Bytes())
	require.GreaterOrEqual(t, len(askEvents), 2)
	assert.Equal(t, "turn_started", askEvents[0].EventType)
	var started runner.SidecarTurnStartedPayload
	require.NoError(t, json.Unmarshal(askEvents[0].Payload, &started))
	assert.Equal(t, forkSession.ID(), started.Response.SidecarSessionID)
	assert.Equal(t, "source-work", started.Response.SourceSessionID)
	assert.Equal(t, runner.SidecarRoleWork, started.Response.SourceRole)
	assert.Equal(t, "completed", askEvents[len(askEvents)-1].EventType)
	assert.True(t, askEvents[len(askEvents)-1].Terminal)
	assert.Equal(t, "source-work", launcher.sidecarOpener.config(0).ForkFromSessionID)

	getBody := map[string]any{"method": "get", "channel": "work"}
	for key, value := range base {
		getBody[key] = value
	}
	getRec := post("/interact_task", "local-fixture-token", getBody)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	getEvents := decodeInteractNDJSON(t, getRec.Body.Bytes())
	require.Len(t, getEvents, 1)
	assert.Equal(t, "completed", getEvents[0].EventType)
	var status runner.SidecarGetResponse
	require.NoError(t, json.Unmarshal(getEvents[0].Payload, &status))
	assert.True(t, status.Running)
	assert.Equal(t, forkSession.ID(), status.SessionID)
	assert.Equal(t, runner.SidecarRoleWork, status.ActiveRole)
	var activeSource string
	for _, role := range status.Roles {
		if role.Active {
			activeSource = role.SessionID
		}
	}
	assert.Equal(t, "source-work", activeSource)

	resetBody := map[string]any{"method": "reset", "channel": "work"}
	for key, value := range base {
		resetBody[key] = value
	}
	resetRec := post("/interact_task", "local-fixture-token", resetBody)
	require.Equal(t, http.StatusOK, resetRec.Code, resetRec.Body.String())
	resetEvents := decodeInteractNDJSON(t, resetRec.Body.Bytes())
	require.Len(t, resetEvents, 2)
	assert.Equal(t, "session_closed", resetEvents[0].EventType)
	assert.False(t, resetEvents[0].Terminal)
	var closed runner.SidecarEvent
	require.NoError(t, json.Unmarshal(resetEvents[0].Payload, &closed))
	assert.Equal(t, runner.SidecarEventSessionClosed, closed.Kind)
	assert.Equal(t, "run-qc002", closed.RunID)
	assert.Equal(t, "worker.qc002", closed.NodeAddr)
	assert.EqualValues(t, 7, closed.Epoch)
	assert.Equal(t, forkSession.ID(), closed.SidecarSessionID)
	assert.Equal(t, runner.SidecarRoleWork, closed.SourceRole)
	assert.Equal(t, "source-work", closed.SourceSessionID)
	assert.Equal(t, "completed", resetEvents[1].EventType)
	assert.True(t, resetEvents[1].Terminal)
	assert.Equal(t, int32(1), forkSession.closes.Load())
	assert.Empty(t, rec.pubsub.snapshot(), "explicit reset must not automatically publish session_closed")

	wd.Stop()
	require.Eventually(t, func() bool { return mainSession.closes.Load() >= 1 }, 5*time.Second, 10*time.Millisecond)
}
