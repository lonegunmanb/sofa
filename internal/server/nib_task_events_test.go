package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
)

type nibTaskTestClient struct {
	mu            sync.Mutex
	tasks         map[string]*task.GetTaskResp
	events        map[string][]task.TaskEvent
	eventResponse map[string]*task.ListTaskEventsResp
	taskErrors    map[string]error
	eventErrors   map[string]error
	getTaskCalls  map[string]int
	watch         func(context.Context) (nibclient.TaskEventStream, error)
}

func newNibTaskTestClient() *nibTaskTestClient {
	return &nibTaskTestClient{
		tasks:         make(map[string]*task.GetTaskResp),
		events:        make(map[string][]task.TaskEvent),
		eventResponse: make(map[string]*task.ListTaskEventsResp),
		taskErrors:    make(map[string]error),
		eventErrors:   make(map[string]error),
		getTaskCalls:  make(map[string]int),
	}
}

func (c *nibTaskTestClient) ListWorkers(context.Context, bool) (*nibclient.WorkersResponse, error) {
	return &nibclient.WorkersResponse{Workers: []nibclient.WorkerView{}}, nil
}

func (c *nibTaskTestClient) UpdateWorkerTaints(context.Context, string, nibclient.UpdateWorkerTaintsRequest) (*nibclient.WorkerTaintsResponse, error) {
	return &nibclient.WorkerTaintsResponse{}, nil
}

func (c *nibTaskTestClient) ListDecisions(context.Context, ...nibclient.DecisionFilter) (*nibclient.ListDecisionsResponse, error) {
	return &nibclient.ListDecisionsResponse{Decisions: []nibclient.Decision{}}, nil
}

func (c *nibTaskTestClient) CreateDecision(context.Context, nibclient.CreateDecisionRequest) (*nibclient.Decision, error) {
	return &nibclient.Decision{}, nil
}

func (c *nibTaskTestClient) AnswerDecision(context.Context, string, nibclient.AnswerDecisionRequest) (*nibclient.AnswerDecisionResponse, error) {
	return &nibclient.AnswerDecisionResponse{}, nil
}

func (c *nibTaskTestClient) GetTask(_ context.Context, taskID string, generation uint64) (*task.GetTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.getTaskCalls[taskID]++
	if err := c.taskErrors[taskID]; err != nil {
		return nil, err
	}
	resp, ok := c.tasks[taskID]
	if !ok {
		return nil, &nibclient.APIError{StatusCode: http.StatusNotFound, Code: "TASK_NOT_FOUND", Message: "task missing"}
	}
	if resp == nil {
		return &task.GetTaskResp{}, nil
	}
	if generation != 0 && resp.Generation != 0 && resp.Generation != generation {
		return &task.GetTaskResp{Found: false, Generation: resp.Generation}, nil
	}
	cp := *resp
	return &cp, nil
}

func (c *nibTaskTestClient) ListTaskEvents(_ context.Context, taskID string, generation uint64, tailLines int) (*task.ListTaskEventsResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.eventErrors[taskID]; err != nil {
		return nil, err
	}
	if resp := c.eventResponse[taskID]; resp != nil {
		cp := *resp
		cp.Events = append([]task.TaskEvent(nil), resp.Events...)
		return &cp, nil
	}
	events := append([]task.TaskEvent(nil), c.events[taskID]...)
	gen := taskGenerationForEvents(events)
	if gen == 0 {
		if resp := c.tasks[taskID]; resp != nil {
			gen = resp.Generation
		}
	}
	if generation != 0 && gen != 0 && generation != gen {
		return &task.ListTaskEventsResp{TaskID: taskID, Generation: gen, Events: []task.TaskEvent{}}, nil
	}
	truncated := false
	if tailLines > 0 && len(events) > tailLines {
		events = events[len(events)-tailLines:]
		truncated = true
	}
	return &task.ListTaskEventsResp{TaskID: taskID, Generation: gen, Events: events, Truncated: truncated}, nil
}

func (c *nibTaskTestClient) WatchTaskEvents(ctx context.Context) (nibclient.TaskEventStream, error) {
	c.mu.Lock()
	watch := c.watch
	c.mu.Unlock()
	if watch == nil {
		return nil, errors.New("watch not configured")
	}
	return watch(ctx)
}

func taskGenerationForEvents(events []task.TaskEvent) uint64 {
	var generation uint64
	for _, event := range events {
		if event.Generation > generation {
			generation = event.Generation
		}
	}
	return generation
}

func (c *nibTaskTestClient) setTask(taskID string, resp *task.GetTaskResp) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tasks[taskID] = resp
}

func (c *nibTaskTestClient) taskCallCount(taskID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.getTaskCalls[taskID]
}

func (c *nibTaskTestClient) setEvents(taskID string, events ...task.TaskEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events[taskID] = append([]task.TaskEvent(nil), events...)
}

func (c *nibTaskTestClient) setEventResponse(taskID string, resp *task.ListTaskEventsResp) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if resp == nil {
		delete(c.eventResponse, taskID)
		return
	}
	cp := *resp
	cp.Events = append([]task.TaskEvent(nil), resp.Events...)
	c.eventResponse[taskID] = &cp
}

type nibTaskTestStream struct {
	ch     chan nibclient.WSEvent
	closed chan struct{}
	once   sync.Once
}

func newNibTaskTestStream() *nibTaskTestStream {
	return &nibTaskTestStream{
		ch:     make(chan nibclient.WSEvent, 16),
		closed: make(chan struct{}),
	}
}

func (s *nibTaskTestStream) push(ev nibclient.WSEvent) {
	select {
	case s.ch <- ev:
	case <-s.closed:
	}
}

func (s *nibTaskTestStream) Next(ctx context.Context) (nibclient.WSEvent, error) {
	select {
	case <-ctx.Done():
		return nibclient.WSEvent{}, ctx.Err()
	case <-s.closed:
		return nibclient.WSEvent{}, io.EOF
	case ev, ok := <-s.ch:
		if !ok {
			return nibclient.WSEvent{}, io.EOF
		}
		return ev, nil
	}
}

func (s *nibTaskTestStream) CloseNow() {
	s.once.Do(func() { close(s.closed) })
}

func newNibTaskTestServer(t *testing.T, client *nibTaskTestClient, backend Backend, store blob.Store) *Server {
	t.Helper()
	srv, err := New(Config{
		PublicAddr:            "127.0.0.1:0",
		DevMode:               true,
		NibClient:             client,
		Backend:               backend,
		BlobStore:             store,
		WorkerShutdownHandler: func(context.Context, json.RawMessage) (bool, error) { return false, nil },
		Clock:                 func() time.Time { return time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC) },
	})
	require.NoError(t, err)
	return srv
}

func nibTaskEventFixture(
	id, taskID string,
	generation, attempt uint64,
	leaseID, runID, nodeAddr string,
	epoch uint64,
	typ, payload string,
	at time.Time,
) task.TaskEvent {
	return task.TaskEvent{
		EventID:    id,
		TaskID:     taskID,
		Generation: generation,
		Attempt:    attempt,
		LeaseID:    leaseID,
		RunID:      runID,
		NodeAddr:   nodeAddr,
		Epoch:      epoch,
		Type:       typ,
		Payload:    json.RawMessage(payload),
		CreatedAt:  at,
	}
}

func TestNibTaskStartedEventInvalidatesTaskCacheAndPublishesRunning(t *testing.T) {
	client := newNibTaskTestClient()
	client.setTask("task-1", &task.GetTaskResp{Found: true, Generation: 2, Status: model.TaskStatusLaunching})
	client.setTask("task-2", &task.GetTaskResp{Found: true, Generation: 2, Status: model.TaskStatusRunning})
	srv := newNibTaskTestServer(t, client, nil, nil)
	ctx := context.Background()

	first, apiErr := srv.nibProxy().getTask(ctx, "task-1", 2)
	require.Nil(t, apiErr)
	assert.Equal(t, model.TaskStatusLaunching, first.Status)
	other, apiErr := srv.nibProxy().getTask(ctx, "task-2", 2)
	require.Nil(t, apiErr)
	assert.Equal(t, model.TaskStatusRunning, other.Status)
	require.Equal(t, 1, client.taskCallCount("task-1"))
	require.Equal(t, 1, client.taskCallCount("task-2"))

	runSub, runCh, subscribed := srv.hub.subscribe("run-1", map[string]struct{}{run.DefaultRunEventsTopic: {}}, func() {})
	require.True(t, subscribed)
	defer srv.hub.unsubscribe(runSub)
	logSub, logCh, subscribed := srv.hub.subscribe("run-1", map[string]struct{}{runner.EventsTopic: {}}, func() {})
	require.True(t, subscribed)
	defer srv.hub.unsubscribe(logSub)

	client.setTask("task-1", &task.GetTaskResp{Found: true, Generation: 2, Status: model.TaskStatusRunning})
	started := nibTaskEventFixture("started-1", "task-1", 2, 1, "lease-2", "run-1", "worker.a", 1,
		task.TaskEventTaskStarted, `{"status":"RUNNING"}`, time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC))
	require.NoError(t, srv.handleNibTaskEvent(ctx, started))

	fresh, apiErr := srv.nibProxy().getTask(ctx, "task-1", 2)
	require.Nil(t, apiErr)
	assert.Equal(t, model.TaskStatusRunning, fresh.Status, "task event must invalidate the cached LAUNCHING snapshot")
	assert.Equal(t, 2, client.taskCallCount("task-1"))

	stillCached, apiErr := srv.nibProxy().getTask(ctx, "task-2", 2)
	require.Nil(t, apiErr)
	assert.Equal(t, model.TaskStatusRunning, stillCached.Status)
	assert.Equal(t, 1, client.taskCallCount("task-2"), "an unrelated task cache must stay hot")

	select {
	case raw := <-runCh:
		var frame WSEvent
		require.NoError(t, json.Unmarshal(raw, &frame))
		assert.Equal(t, run.DefaultRunEventsTopic, frame.Topic)
		assert.Equal(t, "node_status", frame.Type)
		assert.Equal(t, "run-1", frame.RunID)
		assert.Equal(t, "worker.a", frame.NodeAddr)
		var payload struct {
			Kind     string `json:"kind"`
			RunID    string `json:"run_id"`
			NodeAddr string `json:"node_addr"`
			Status   string `json:"status"`
			Epoch    uint64 `json:"epoch"`
		}
		require.NoError(t, json.Unmarshal(frame.Payload, &payload))
		assert.Equal(t, "node_status", payload.Kind)
		assert.Equal(t, "run-1", payload.RunID)
		assert.Equal(t, "worker.a", payload.NodeAddr)
		assert.Equal(t, string(run.StatusRunning), payload.Status)
		assert.Equal(t, uint64(1), payload.Epoch)
	case <-time.After(2 * time.Second):
		t.Fatal("expected a node_status WebSocket frame")
	}

	select {
	case raw := <-logCh:
		var frame WSEvent
		require.NoError(t, json.Unmarshal(raw, &frame))
		assert.Equal(t, runner.EventsTopic, frame.Topic)
		assert.Equal(t, task.TaskEventTaskStarted, frame.Type)
		var logEvent runner.LogEvent
		require.NoError(t, json.Unmarshal(frame.Payload, &logEvent))
		assert.Equal(t, "task_started", logEvent.Kind)
		assert.Equal(t, "run-1", logEvent.RunID)
	case <-time.After(2 * time.Second):
		t.Fatal("expected a live node log WebSocket frame")
	}
}

func TestGetNodeLogsProjectsNibTaskEventsWithTailAndIsolation(t *testing.T) {
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	client := newNibTaskTestClient()
	client.setTask("task-log", &task.GetTaskResp{Found: true, Generation: 2, Status: model.TaskStatusRunning})
	client.setTask("task-other", &task.GetTaskResp{Found: true, Generation: 1, Status: model.TaskStatusRunning})
	client.setEvents("task-log",
		nibTaskEventFixture("e1", "task-log", 2, 2, "lease-2", "run-1", "worker.a", 1, "harness.assistant_message", `{"kind":"assistant_message","text":"one"}`, at),
		nibTaskEventFixture("e2", "task-log", 2, 2, "lease-2", "run-1", "worker.a", 1, "harness.assistant_message", `{"kind":"assistant_message","text":"two"}`, at.Add(time.Second)),
		nibTaskEventFixture("e3", "task-log", 2, 2, "lease-2", "run-1", "worker.a", 2, "harness.assistant_message", `{"kind":"assistant_message","text":"three"}`, at.Add(2*time.Second)),
		nibTaskEventFixture("e4", "task-log", 2, 2, "lease-2", "run-1", "worker.b", 2, "harness.assistant_message", `{"kind":"assistant_message","text":"other-node"}`, at.Add(3*time.Second)),
		nibTaskEventFixture("e5", "task-log", 1, 2, "lease-1", "run-1", "worker.a", 1, "harness.assistant_message", `{"kind":"assistant_message","text":"stale-gen"}`, at.Add(4*time.Second)),
	)
	client.setEvents("task-other",
		nibTaskEventFixture("b1", "task-other", 1, 1, "lease-b", "run-1", "worker.b", 2, "harness.assistant_message", `{"kind":"assistant_message","text":"b-one"}`, at),
		nibTaskEventFixture("b2", "task-other", 1, 1, "lease-b", "run-1", "worker.a", 2, "harness.assistant_message", `{"kind":"assistant_message","text":"a-leak"}`, at.Add(time.Second)),
	)

	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-1": {
				RunID:     "run-1",
				Namespace: "default",
				Status:    run.RunStatusRunning,
				Nodes: []run.NodeRunSummary{
					{Address: "worker.a", CanonicalAddress: "worker.a", Kind: "worker", Status: run.StatusQueuedSlot, CurrentEpoch: 2, TaskID: "task-log", Generation: 2},
					{Address: "worker.b", CanonicalAddress: "worker.b", Kind: "worker", Status: run.StatusQueuedSlot, CurrentEpoch: 2, TaskID: "task-other", Generation: 1},
				},
			},
		},
		nodeStates: map[string]*run.GetNodeStateResp{
			"run-1|worker.a": {RunID: "run-1", NodeAddr: "worker.a", CurrentEpoch: 2},
			"run-1|worker.b": {RunID: "run-1", NodeAddr: "worker.b", CurrentEpoch: 2},
		},
	}
	srv := newNibTaskTestServer(t, client, backend, nil)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a/logs", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "application/x-ndjson; charset=utf-8", rec.Header().Get("Content-Type"))
	lines := nibNonEmptyLines(rec.Body.String())
	require.Len(t, lines, 3, rec.Body.String())
	for index, want := range []string{"one", "two", "three"} {
		var event runner.LogEvent
		require.NoError(t, json.Unmarshal([]byte(lines[index]), &event))
		assert.Equal(t, want, event.Text)
		assert.Equal(t, "run-1", event.RunID)
		assert.Equal(t, "worker.a", event.NodeAddr)
		assert.Equal(t, "assistant_message", event.Kind)
	}

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a/logs?tail_lines=2", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "true", rec.Header().Get("X-Sofa-Logs-Truncated"))
	lines = nibNonEmptyLines(rec.Body.String())
	require.Len(t, lines, 2)
	assert.Contains(t, lines[0], `"two"`)
	assert.Contains(t, lines[1], `"three"`)

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a/logs?tail_lines=5", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, rec.Header().Get("X-Sofa-Logs-Truncated"))
	assert.Len(t, nibNonEmptyLines(rec.Body.String()), 3)

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a/logs?epoch=2", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	lines = nibNonEmptyLines(rec.Body.String())
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0], `"three"`)

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a/logs?epoch=9", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a/logs?tail_lines=0", "")
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.b/logs", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	lines = nibNonEmptyLines(rec.Body.String())
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0], `"b-one"`)
	assert.NotContains(t, rec.Body.String(), "a-leak")
}

func TestGetNodeLogsFallsBackToLegacyShardWhenNibTaskMissing(t *testing.T) {
	client := newNibTaskTestClient()
	client.setTask("task-missing", nil)
	delete(client.tasks, "task-missing")
	client.taskErrors["task-missing"] = &nibclient.APIError{StatusCode: http.StatusNotFound, Code: "TASK_NOT_FOUND", Message: "missing"}
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-1": {
				RunID: "run-1",
				Nodes: []run.NodeRunSummary{{
					Address: "worker.c", CanonicalAddress: "worker.c", Kind: "worker", Status: run.StatusRunning,
					CurrentEpoch: 1, TaskID: "task-missing", Generation: 1,
				}},
			},
		},
		nodeStates: map[string]*run.GetNodeStateResp{
			"run-1|worker.c": {RunID: "run-1", NodeAddr: "worker.c", CurrentEpoch: 1},
		},
	}
	store, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	_, err = store.Put(context.Background(), runner.NodeLogBlobKey("run-1", "worker.c", 1),
		strings.NewReader(`{"kind":"assistant_message","text":"legacy-line"}`+"\n"), "")
	require.NoError(t, err)
	srv := newNibTaskTestServer(t, client, backend, store)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.c/logs", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "legacy-line")

	noblob := newNibTaskTestServer(t, client, backend, nil)
	rec = doNibProxyRequest(t, noblob, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.c/logs", "")
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
}

func TestMCPNodeLogsProjectsNibAndFallsBackToLegacy(t *testing.T) {
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	client := newNibTaskTestClient()
	client.setTask("task-mcp", &task.GetTaskResp{Found: true, Generation: 1, Status: model.TaskStatusRunning})
	client.setEvents("task-mcp",
		nibTaskEventFixture("m1", "task-mcp", 1, 1, "lease", "run-1", "worker.a", 1, "harness.assistant_message", `{"kind":"assistant_message","text":"m-one"}`, at),
		nibTaskEventFixture("m2", "task-mcp", 1, 1, "lease", "run-1", "worker.a", 2, "harness.assistant_message", `{"kind":"assistant_message","text":"m-two"}`, at.Add(time.Second)),
	)
	client.taskErrors["task-legacy-missing"] = &nibclient.APIError{StatusCode: http.StatusNotFound, Code: "TASK_NOT_FOUND", Message: "missing"}
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-1": {
				RunID: "run-1",
				Nodes: []run.NodeRunSummary{
					{Address: "worker.a", CanonicalAddress: "worker.a", Kind: "worker", Status: run.StatusRunning, CurrentEpoch: 2, TaskID: "task-mcp", Generation: 1},
					{Address: "worker.c", CanonicalAddress: "worker.c", Kind: "worker", Status: run.StatusRunning, CurrentEpoch: 1, TaskID: "task-legacy-missing", Generation: 1},
				},
			},
		},
		nodeStates: map[string]*run.GetNodeStateResp{
			"run-1|worker.a": {RunID: "run-1", NodeAddr: "worker.a", CurrentEpoch: 2},
			"run-1|worker.c": {RunID: "run-1", NodeAddr: "worker.c", CurrentEpoch: 1},
		},
	}
	store, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	_, err = store.Put(context.Background(), runner.NodeLogBlobKey("run-1", "worker.c", 1),
		strings.NewReader(`{"kind":"assistant_message","text":"mcp-legacy"}`+"\n"), "")
	require.NoError(t, err)
	srv := newNibTaskTestServer(t, client, backend, store)
	ctx := context.Background()

	page, err := srv.MCPNodeLogs(ctx, mcpserver.NodeLogsQuery{RunID: "run-1", NodeAddr: "worker.a", TailLines: 1})
	require.NoError(t, err)
	require.Len(t, page.Lines, 1)
	assert.True(t, page.Truncated)
	assert.Equal(t, "worker.a", page.NodeAddr)
	assert.Equal(t, uint64(2), page.Epoch)
	assert.Contains(t, page.Lines[0], `"m-two"`)

	page, err = srv.MCPNodeLogs(ctx, mcpserver.NodeLogsQuery{RunID: "run-1", NodeAddr: "worker.a", Epoch: 2, TailLines: 10})
	require.NoError(t, err)
	require.Len(t, page.Lines, 1)
	assert.Contains(t, page.Lines[0], `"m-two"`)

	_, err = srv.MCPNodeLogs(ctx, mcpserver.NodeLogsQuery{RunID: "run-1", NodeAddr: "worker.a", Epoch: 9, TailLines: 10})
	require.Error(t, err)
	assert.True(t, errors.Is(err, blob.ErrNotFound))

	page, err = srv.MCPNodeLogs(ctx, mcpserver.NodeLogsQuery{RunID: "run-1", NodeAddr: "worker.c", TailLines: 10})
	require.NoError(t, err)
	require.Len(t, page.Lines, 1)
	assert.Contains(t, page.Lines[0], "mcp-legacy")
}

func TestNibTaskEventBridgeStreamsLiveLogsOnce(t *testing.T) {
	stream := newNibTaskTestStream()
	client := newNibTaskTestClient()
	client.watch = func(context.Context) (nibclient.TaskEventStream, error) {
		return stream, nil
	}
	srv := newNibTaskTestServer(t, client, nil, nil)
	ctx := context.Background()

	logSub, logCh, ok := srv.hub.subscribe("run-1", map[string]struct{}{runner.EventsTopic: {}}, func() {})
	require.True(t, ok)
	defer srv.hub.unsubscribe(logSub)
	runSub, runCh, ok := srv.hub.subscribe("run-1", map[string]struct{}{run.DefaultRunEventsTopic: {}}, func() {})
	require.True(t, ok)
	defer srv.hub.unsubscribe(runSub)
	otherSub, otherCh, ok := srv.hub.subscribe("run-2", nil, func() {})
	require.True(t, ok)
	defer srv.hub.unsubscribe(otherSub)

	srv.mu.Lock()
	srv.startNibTaskEventBridgeLocked()
	srv.mu.Unlock()
	defer srv.stopNibTaskEventBridge()

	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	started := nibTaskEventFixture("started-live", "task-live", 1, 1, "lease-live", "run-1", "worker.a", 1,
		task.TaskEventTaskStarted, `{"status":"RUNNING"}`, at)
	first := nibTaskEventFixture("live-1", "task-live", 1, 1, "lease-live", "run-1", "worker.a", 1,
		"harness.assistant_message", `{"kind":"assistant_message","text":"live-one"}`, at.Add(time.Second))
	second := nibTaskEventFixture("live-2", "task-live", 1, 1, "lease-live", "run-1", "worker.a", 1,
		"harness.assistant_message", `{"kind":"assistant_message","text":"live-two"}`, at.Add(2*time.Second))

	pushTaskFrame(t, stream, started)
	select {
	case raw := <-runCh:
		assert.Contains(t, string(raw), `"status":"RUNNING"`)
	case <-time.After(2 * time.Second):
		t.Fatal("expected running status frame from the live bridge")
	}
	startedLog := readWSFrame(t, logCh)
	assert.Equal(t, task.TaskEventTaskStarted, startedLog.Type)

	pushTaskFrame(t, stream, first)
	firstRaw, err := json.Marshal(first)
	require.NoError(t, err)
	require.NoError(t, srv.HandlePubSubEvent(ctx, task.TopicTaskLogs, firstRaw))
	pushTaskFrame(t, stream, second)

	firstLog := readWSText(t, logCh)
	secondLog := readWSText(t, logCh)
	assert.Equal(t, "live-one", firstLog)
	assert.Equal(t, "live-two", secondLog, "a duplicate PubSub replay must not emit live-one twice")

	select {
	case raw := <-otherCh:
		t.Fatalf("run-2 subscriber must not receive run-1 events: %s", raw)
	case <-time.After(50 * time.Millisecond):
	}

	_, events, _ := srv.nibTaskEventLog().List("task-live", 0, 0)
	assert.Len(t, events, 3, "duplicate event id must be stored once")

	err = srv.HandlePubSubEvent(ctx, task.TopicTaskLogs, []byte(`not-json`))
	require.Error(t, err)
}

func pushTaskFrame(t *testing.T, stream *nibTaskTestStream, event task.TaskEvent) {
	t.Helper()
	raw, err := json.Marshal(event)
	require.NoError(t, err)
	stream.push(nibclient.WSEvent{
		Topic:     task.TopicTaskLogs,
		Type:      event.Type,
		RunID:     event.RunID,
		NodeAddr:  event.NodeAddr,
		Epoch:     event.Epoch,
		Timestamp: event.CreatedAt,
		Payload:   raw,
	})
}

func readWSText(t *testing.T, ch <-chan []byte) string {
	t.Helper()
	frame := readWSFrame(t, ch)
	var logEvent runner.LogEvent
	require.NoError(t, json.Unmarshal(frame.Payload, &logEvent))
	return logEvent.Text
}

func readWSFrame(t *testing.T, ch <-chan []byte) WSEvent {
	t.Helper()
	select {
	case raw := <-ch:
		var frame WSEvent
		require.NoError(t, json.Unmarshal(raw, &frame))
		return frame
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for a WebSocket event")
		return WSEvent{}
	}
}

func nibNonEmptyLines(body string) []string {
	lines := make([]string, 0)
	for _, line := range strings.Split(body, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

func TestGetNodeDetailProjectsNibRuntimeAndUsage(t *testing.T) {
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	client := newNibTaskTestClient()
	client.setTask("task-detail", &task.GetTaskResp{Found: true, Generation: 2, Status: model.TaskStatusRunning})
	client.setEvents("task-detail",
		nibTaskEventFixture("started", "task-detail", 2, 2, "lease-2", "run-1", "worker.a", 2, task.TaskEventTaskStarted, `{"status":"RUNNING"}`, at),
		nibTaskEventFixture("worker-usage", "task-detail", 2, 2, "lease-2", "run-1", "worker.a", 2,
			"harness.assistant_usage",
			`{"kind":"assistant_usage","session_role":"worker","session_id":"sess-w","model":"gpt-w","round":1,"usage":{"input_tokens":10,"output_tokens":5}}`,
			at.Add(time.Second)),
		nibTaskEventFixture("gatekeeper", "task-detail", 2, 2, "lease-2", "run-1", "worker.a", 2,
			"harness.gatekeeper_result",
			`{"kind":"gatekeeper_result","session_role":"gatekeeper","session_id":"sess-g"}`,
			at.Add(2*time.Second)),
		nibTaskEventFixture("qc-usage", "task-detail", 2, 2, "lease-2", "run-1", "worker.a", 2,
			"harness.assistant_usage",
			`{"kind":"assistant_usage","session_role":"qc","session_id":"sess-q","round":2,"usage":{"input_tokens":20,"output_tokens":7}}`,
			at.Add(3*time.Second)),
		nibTaskEventFixture("qc-usage", "task-detail", 2, 2, "lease-2", "run-1", "worker.a", 2,
			"harness.assistant_usage",
			`{"kind":"assistant_usage","session_role":"qc","session_id":"sess-q","round":2,"usage":{"input_tokens":20,"output_tokens":7}}`,
			at.Add(3*time.Second)),
		nibTaskEventFixture("stale-attempt", "task-detail", 2, 1, "lease-1", "run-1", "worker.a", 2,
			"harness.assistant_usage",
			`{"kind":"assistant_usage","session_role":"worker","session_id":"stale","usage":{"input_tokens":999}}`,
			at.Add(4*time.Second)),
		nibTaskEventFixture("stale-generation", "task-detail", 1, 2, "lease-0", "run-1", "worker.a", 2,
			"harness.assistant_usage",
			`{"kind":"assistant_usage","session_role":"qc","session_id":"stale-gen","usage":{"input_tokens":777}}`,
			at.Add(5*time.Second)),
		nibTaskEventFixture("other-node", "task-detail", 2, 2, "lease-2", "run-1", "worker.other", 2,
			"harness.assistant_usage",
			`{"kind":"assistant_usage","session_role":"qc","session_id":"other-node","usage":{"input_tokens":888}}`,
			at.Add(6*time.Second)),
	)
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-1": {
				RunID: "run-1",
				Nodes: []run.NodeRunSummary{{
					Address: "worker.a", CanonicalAddress: "worker.a", Kind: "worker", Status: run.StatusQueuedSlot,
					CurrentEpoch: 2, TaskID: "task-detail", Generation: 2,
				}},
			},
		},
		nodeStates: map[string]*run.GetNodeStateResp{
			"run-1|worker.a": {
				RunID: "run-1", NodeAddr: "worker.a", CurrentEpoch: 2, Status: run.StatusQueuedSlot,
				WorkerSession: &run.SessionConfigSummary{Model: "gpt-w", Harness: "copilot"},
				QCSession:     &run.SessionConfigSummary{Model: "gpt-q"},
			},
		},
	}
	srv := newNibTaskTestServer(t, client, backend, nil)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail NodeDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	assert.Equal(t, run.StatusRunning, detail.Status)
	assert.Equal(t, SessionPhaseQC, detail.ActivePhase)
	require.NotNil(t, detail.WorkerSession)
	assert.True(t, detail.WorkerSession.Configured)
	assert.Equal(t, "gpt-w", detail.WorkerSession.Model)
	require.NotNil(t, detail.WorkerSession.Runtime)
	assert.Equal(t, "sess-w", detail.WorkerSession.Runtime.SessionID)
	assert.Equal(t, 1, detail.WorkerSession.Runtime.Round)
	require.NotNil(t, detail.WorkerSession.Runtime.Usage)
	assert.Equal(t, int64(10), detail.WorkerSession.Runtime.Usage.InputTokens)
	assert.Equal(t, int64(5), detail.WorkerSession.Runtime.Usage.OutputTokens)

	require.NotNil(t, detail.QCSession)
	require.NotNil(t, detail.QCSession.Runtime)
	assert.Equal(t, "sess-q", detail.QCSession.Runtime.SessionID)
	assert.Equal(t, 2, detail.QCSession.Runtime.Round)
	require.NotNil(t, detail.QCSession.Runtime.Usage)
	assert.Equal(t, int64(20), detail.QCSession.Runtime.Usage.InputTokens, "duplicate event must not double count")
	assert.Equal(t, int64(7), detail.QCSession.Runtime.Usage.OutputTokens)
}

func TestNibTaskStartedOnlySetsActivePhaseWithoutEmptyRuntime(t *testing.T) {
	client := newNibTaskTestClient()
	client.setTask("task-start", &task.GetTaskResp{Found: true, Generation: 1, Status: model.TaskStatusRunning})
	client.setEvents("task-start",
		nibTaskEventFixture("started", "task-start", 1, 1, "lease", "run-1", "worker.a", 1, task.TaskEventTaskStarted, `{"status":"RUNNING"}`, time.Now().UTC()),
	)
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-1": {RunID: "run-1", Nodes: []run.NodeRunSummary{{
				Address: "worker.a", CanonicalAddress: "worker.a", Kind: "worker", Status: run.StatusQueuedSlot,
				CurrentEpoch: 1, TaskID: "task-start", Generation: 1,
			}}},
		},
		nodeStates: map[string]*run.GetNodeStateResp{
			"run-1|worker.a": {RunID: "run-1", NodeAddr: "worker.a", CurrentEpoch: 1, WorkerSession: &run.SessionConfigSummary{Model: "m"}},
		},
	}
	srv := newNibTaskTestServer(t, client, backend, nil)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail NodeDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	assert.Equal(t, SessionPhaseWork, detail.ActivePhase)
	require.NotNil(t, detail.WorkerSession)
	assert.Nil(t, detail.WorkerSession.Runtime, "task_started alone must not fabricate an empty runtime object")
}

func TestRuntimeDigestFromTaskEventsAccumulatesOnlyCurrentAttempt(t *testing.T) {
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	events := []task.TaskEvent{
		nibTaskEventFixture("s", "t", 1, 2, "l2", "r", "n", 1, task.TaskEventTaskStarted, `{"status":"RUNNING"}`, at),
		nibTaskEventFixture("w", "t", 1, 2, "l2", "r", "n", 1, "harness.assistant_usage",
			`{"kind":"assistant_usage","session_role":"worker","session_id":"sess-w","round":2,"usage":{"input_tokens":3,"output_tokens":4,"reasoning_tokens":1,"cache_read_tokens":2}}`, at),
		nibTaskEventFixture("stale", "t", 1, 1, "l1", "r", "n", 1, "harness.assistant_usage",
			`{"kind":"assistant_usage","session_role":"worker","session_id":"old","usage":{"input_tokens":100}}`, at),
	}
	digest := runtimeDigestFromTaskEvents(events)
	require.NotNil(t, digest)
	assert.Equal(t, string(SessionPhaseWork), digest.activePhase)
	require.NotNil(t, digest.roles["worker"])
	assert.Equal(t, "sess-w", digest.roles["worker"].sessionID)
	assert.Equal(t, 2, digest.roles["worker"].round)
	assert.Equal(t, &harnessruntime.TokenUsage{
		InputTokens: 3, OutputTokens: 4, ReasoningTokens: 1, CacheReadTokens: 2,
	}, digest.roles["worker"].usage)
}

func TestTaskEventToDaemonLogNormalizesZeroCreatedAt(t *testing.T) {
	logEvent := taskEventToDaemonLog(task.TaskEvent{
		EventID: "remote-zero-time", TaskID: "task-1", Generation: 1, Attempt: 1,
		RunID: "run-1", NodeAddr: "worker.a", Type: "harness.assistant_message",
		Payload: json.RawMessage(`{"kind":"assistant_message","text":"hello"}`),
	})
	assert.False(t, logEvent.Timestamp.IsZero(), "remote events with zero timestamps must still serialize a valid time")
	assert.Equal(t, "hello", logEvent.Text)
}

func TestNibLogsAndRuntimeMergeLiveLocalEventsWithRemoteHistoryOnce(t *testing.T) {
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	client := newNibTaskTestClient()
	client.setTask("task-merge", &task.GetTaskResp{Found: true, Generation: 2, Status: model.TaskStatusRunning})
	remoteOne := nibTaskEventFixture("merge-1", "task-merge", 2, 1, "lease-merge", "run-merge", "worker.a", 1,
		"harness.assistant_usage", `{"kind":"assistant_usage","text":"one","session_role":"worker","usage":{"input_tokens":10,"output_tokens":5}}`, at)
	shared := nibTaskEventFixture("merge-2", "task-merge", 2, 1, "lease-merge", "run-merge", "worker.a", 1,
		"harness.assistant_usage", `{"kind":"assistant_usage","text":"two","session_role":"worker","usage":{"input_tokens":10,"output_tokens":5}}`, at.Add(time.Second))
	client.setEvents("task-merge", remoteOne, shared)
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-merge": {RunID: "run-merge", Nodes: []run.NodeRunSummary{{
				Address: "worker.a", CanonicalAddress: "worker.a", Kind: "worker", Status: run.StatusRunning,
				CurrentEpoch: 1, TaskID: "task-merge", Generation: 2,
			}}},
		},
		nodeStates: map[string]*run.GetNodeStateResp{
			"run-merge|worker.a": {
				RunID: "run-merge", NodeAddr: "worker.a", CurrentEpoch: 1,
				WorkerSession: &run.SessionConfigSummary{Model: "gpt-w"},
			},
		},
	}
	srv := newNibTaskTestServer(t, client, backend, nil)
	ctx := context.Background()
	live := nibTaskEventFixture("merge-3", "task-merge", 2, 1, "lease-merge", "run-merge", "worker.a", 1,
		"harness.assistant_usage", `{"kind":"assistant_usage","text":"three","session_role":"worker","usage":{"input_tokens":5,"output_tokens":2}}`, at.Add(2*time.Second))
	require.NoError(t, srv.handleNibTaskEvent(ctx, shared))
	require.NoError(t, srv.handleNibTaskEvent(ctx, live))

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/run-merge/nodes/worker.a/logs", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	lines := nibNonEmptyLines(rec.Body.String())
	require.Len(t, lines, 3, "local live cache must augment, not replace, remote history")
	assert.Contains(t, lines[0], `"one"`)
	assert.Contains(t, lines[1], `"two"`)
	assert.Contains(t, lines[2], `"three"`)

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/run-merge/nodes/worker.a", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail NodeDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	require.NotNil(t, detail.WorkerSession)
	require.NotNil(t, detail.WorkerSession.Runtime)
	require.NotNil(t, detail.WorkerSession.Runtime.Usage)
	assert.Equal(t, int64(25), detail.WorkerSession.Runtime.Usage.InputTokens)
	assert.Equal(t, int64(12), detail.WorkerSession.Runtime.Usage.OutputTokens,
		"events present in both remote history and the live cache must count once")
}

func TestNibTaskEventReaderResponseIsFencedAndDeduplicated(t *testing.T) {
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	client := newNibTaskTestClient()
	client.setTask("task-a", &task.GetTaskResp{Found: true, Generation: 2, Status: model.TaskStatusRunning})
	usagePayload := `{"kind":"assistant_usage","session_role":"worker","session_id":"sess-1","round":1,"usage":{"input_tokens":7,"output_tokens":2}}`
	client.setEvents("task-a",
		nibTaskEventFixture("valid-current", "task-a", 2, 2, "lease-2", "run-a", "worker.a", 1,
			"harness.assistant_message", `{"kind":"assistant_message","text":"current"}`, at),
		nibTaskEventFixture("cross-task", "task-b", 2, 2, "lease-2", "run-a", "worker.a", 1,
			"harness.assistant_message", `{"kind":"assistant_message","text":"cross-task-secret"}`, at.Add(time.Second)),
		nibTaskEventFixture("stale-attempt", "task-a", 2, 1, "lease-1", "run-a", "worker.a", 1,
			"harness.assistant_message", `{"kind":"assistant_message","text":"stale"}`, at.Add(2*time.Second)),
		nibTaskEventFixture("replay", "task-a", 2, 2, "lease-2", "run-a", "worker.a", 1,
			"harness.assistant_message", `{"kind":"assistant_message","text":"replayed"}`, at.Add(3*time.Second)),
		nibTaskEventFixture("replay", "task-a", 2, 2, "lease-2", "run-a", "worker.a", 1,
			"harness.assistant_message", `{"kind":"assistant_message","text":"replayed"}`, at.Add(3*time.Second)),
		nibTaskEventFixture("usage-replay", "task-a", 2, 2, "lease-2", "run-a", "worker.a", 1,
			"harness.assistant_usage", usagePayload, at.Add(4*time.Second)),
		nibTaskEventFixture("usage-replay", "task-a", 2, 2, "lease-2", "run-a", "worker.a", 1,
			"harness.assistant_usage", usagePayload, at.Add(4*time.Second)),
		nibTaskEventFixture("stale-usage", "task-a", 2, 1, "lease-1", "run-a", "worker.a", 1,
			"harness.assistant_usage", `{"kind":"assistant_usage","session_role":"worker","session_id":"sess-old","usage":{"input_tokens":99}}`, at.Add(5*time.Second)),
		nibTaskEventFixture("wrong-lease", "task-a", 2, 2, "lease-other", "run-a", "worker.a", 1,
			"harness.assistant_message", `{"kind":"assistant_message","text":"wrong-lease"}`, at.Add(6*time.Second)),
	)
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-a": {
				RunID: "run-a",
				Nodes: []run.NodeRunSummary{{
					Address: "worker.a", CanonicalAddress: "worker.a", Kind: "worker", Status: run.StatusRunning,
					CurrentEpoch: 1, TaskID: "task-a", Generation: 2,
				}},
			},
		},
	}
	srv := newNibTaskTestServer(t, client, backend, nil)
	ctx := context.Background()
	sum := &run.NodeRunSummary{
		Address: "worker.a", CanonicalAddress: "worker.a", Kind: "worker", Status: run.StatusRunning,
		CurrentEpoch: 1, TaskID: "task-a", Generation: 2,
	}

	page, found, err := srv.projectNibNodeLogs(ctx, "run-a", "worker.a", "worker.a", sum, 0, 0)
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, page.Lines, 3, "only current task/attempt/lease events must remain")
	replayCount := 0
	for _, line := range page.Lines {
		var event runner.LogEvent
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		assert.NotContains(t, line, "cross-task-secret")
		assert.NotContains(t, line, "stale")
		assert.NotContains(t, line, "wrong-lease")
		if event.EventID == "replay" {
			replayCount++
		}
	}
	assert.Equal(t, 1, replayCount, "replayed event IDs must be projected once")

	detail := &NodeDetailResponse{}
	srv.applyNibTaskRuntime(ctx, "run-a", "worker.a", sum, detail)
	require.NotNil(t, detail.WorkerSession)
	require.NotNil(t, detail.WorkerSession.Runtime)
	require.NotNil(t, detail.WorkerSession.Runtime.Usage)
	assert.Equal(t, int64(7), detail.WorkerSession.Runtime.Usage.InputTokens,
		"stale attempts and duplicate usage events must not be counted")
}

func TestNibTaskQueryRejectsMismatchedResponseTaskID(t *testing.T) {
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	resp := &task.ListTaskEventsResp{
		TaskID:     "task-b",
		Generation: 2,
		Events: []task.TaskEvent{
			nibTaskEventFixture("valid", "task-a", 2, 2, "lease-2", "run-a", "worker.a", 1,
				"harness.assistant_message", `{"kind":"assistant_message","text":"must-not-project"}`, at),
		},
	}

	query := nibTaskQueryFromResponse(resp, "task-a", 2, 0, false, 0, nil)
	assert.False(t, query.Found, "a response for another task must not be treated as requested task history")
	assert.Empty(t, query.Events)
}

func TestNibTaskHistoryProjection(t *testing.T) {
	base := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	const (
		taskID   = "task-a"
		runID    = "run-a"
		nodeAddr = "worker.a"
	)
	usagePayload := `{"kind":"assistant_usage","session_role":"worker","session_id":"sess-1","round":1,"usage":{"input_tokens":7,"output_tokens":2}}`
	current := nibTaskEventFixture("current", taskID, 2, 2, "lease-2", runID, nodeAddr, 1,
		"harness.assistant_message", `{"kind":"assistant_message","text":"current"}`, base.Add(time.Second))
	usageReplay := nibTaskEventFixture("usage-replay", taskID, 2, 2, "lease-2", runID, nodeAddr, 1,
		"harness.assistant_usage", usagePayload, base.Add(5*time.Second))
	baseline := []task.TaskEvent{current, usageReplay}
	sum := &run.NodeRunSummary{
		Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker", Status: run.StatusRunning,
		CurrentEpoch: 1, TaskID: taskID, Generation: 2,
	}
	newServer := func(t *testing.T, events []task.TaskEvent, respTaskID string, generation uint64, truncated bool, local ...task.TaskEvent) *Server {
		t.Helper()
		client := newNibTaskTestClient()
		client.setTask(taskID, &task.GetTaskResp{
			Found: true, Generation: 2, Attempt: 2, LeaseID: "lease-2", Status: model.TaskStatusRunning,
		})
		client.setEventResponse(taskID, &task.ListTaskEventsResp{
			TaskID: respTaskID, Generation: generation, Events: events, Truncated: truncated,
		})
		srv := newNibTaskTestServer(t, client, nil, nil)
		for _, event := range local {
			require.NoError(t, srv.handleNibTaskEvent(context.Background(), event))
		}
		return srv
	}
	project := func(t *testing.T, srv *Server, tailLines int) (nibNodeLogPage, bool) {
		t.Helper()
		page, found, err := srv.projectNibNodeLogs(context.Background(), runID, nodeAddr, nodeAddr, sum, 0, tailLines)
		require.NoError(t, err)
		return page, found
	}
	assertBaseline := func(t *testing.T, srv *Server) {
		t.Helper()
		page, found := project(t, srv, 0)
		require.True(t, found)
		assert.Equal(t, []string{"current", "usage-replay"}, nibLogEventIDs(t, page.Lines))
		assert.False(t, page.Truncated)
		detail := &NodeDetailResponse{}
		srv.applyNibTaskRuntime(context.Background(), runID, nodeAddr, sum, detail)
		requireNibWorkerInputTokens(t, detail, 7)
	}

	t.Run("baseline_active_history", func(t *testing.T) {
		assertBaseline(t, newServer(t, append([]task.TaskEvent(nil), baseline...), taskID, 2, false))
	})

	t.Run("scope_and_active_fence", func(t *testing.T) {
		wrongRun := usageReplay
		wrongRun.RunID = "run-b"
		wrongRun.CreatedAt = base
		cases := []struct {
			name  string
			extra task.TaskEvent
		}{
			{
				name: "wrong_lease_older_than_active_history",
				extra: nibTaskEventFixture("early-wrong-lease", taskID, 2, 2, "lease-other", runID, nodeAddr, 1,
					"harness.assistant_usage",
					`{"kind":"assistant_usage","session_role":"worker","session_id":"sess-1","round":1,"usage":{"input_tokens":73}}`,
					base),
			},
			{
				name: "wrong_generation_does_not_evict_current",
				extra: nibTaskEventFixture("wrong-generation", taskID, 3, 3, "lease-3", runID, nodeAddr, 1,
					"harness.assistant_usage",
					`{"kind":"assistant_usage","session_role":"worker","session_id":"sess-1","round":1,"usage":{"input_tokens":80}}`,
					base.Add(8*time.Second)),
			},
			{
				name: "wrong_node_does_not_evict_current",
				extra: nibTaskEventFixture("wrong-node", taskID, 2, 3, "lease-3", runID, "worker.b", 1,
					"harness.assistant_usage",
					`{"kind":"assistant_usage","session_role":"worker","session_id":"sess-1","round":1,"usage":{"input_tokens":65}}`,
					base.Add(2*time.Second)),
			},
			{name: "wrong_run_cannot_consume_valid_event_id", extra: wrongRun},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				events := append(append([]task.TaskEvent(nil), baseline...), tc.extra)
				assertBaseline(t, newServer(t, events, taskID, 2, false))
			})
		}
	})

	t.Run("rerun_duplicates_and_cross_task_are_isolated", func(t *testing.T) {
		crossTask := nibTaskEventFixture("cross-task-secret", "task-b", 2, 2, "lease-2", runID, nodeAddr, 1,
			"harness.assistant_message", `{"kind":"assistant_message","text":"cross-task-secret"}`, base.Add(2*time.Second))
		events := []task.TaskEvent{current, crossTask, usageReplay, usageReplay}
		assertBaseline(t, newServer(t, events, taskID, 2, false))
	})

	t.Run("active_attempt_has_not_emitted_yet", func(t *testing.T) {
		stale := nibTaskEventFixture("stale-usage", taskID, 2, 1, "lease-1", runID, nodeAddr, 1,
			"harness.assistant_usage",
			`{"kind":"assistant_usage","session_role":"worker","session_id":"sess-1","round":1,"usage":{"input_tokens":99}}`,
			base.Add(6*time.Second))
		srv := newServer(t, []task.TaskEvent{stale}, taskID, 2, false)
		page, found := project(t, srv, 0)
		require.True(t, found)
		assert.Empty(t, page.Lines)
		detail := &NodeDetailResponse{}
		srv.applyNibTaskRuntime(context.Background(), runID, nodeAddr, sum, detail)
		requireNoNibWorkerUsage(t, detail)
	})

	t.Run("invalid_remote_envelope_preserves_local_history", func(t *testing.T) {
		foreign := nibTaskEventFixture("cross-task-sentinel", "task-b", 2, 9, "lease-2", runID, nodeAddr, 1,
			"harness.assistant_usage",
			`{"kind":"assistant_usage","session_role":"worker","session_id":"sess-1","round":1,"usage":{"input_tokens":123}}`,
			base.Add(2*time.Second))
		srv := newServer(t, []task.TaskEvent{foreign}, "task-b", 2, false, current, usageReplay)
		assertBaseline(t, srv)
		page, _ := project(t, srv, 0)
		assert.NotContains(t, strings.Join(page.Lines, "\n"), "cross-task-sentinel")
	})

	t.Run("invalid_remote_envelope_without_local_history", func(t *testing.T) {
		foreign := nibTaskEventFixture("cross-task-sentinel", "task-b", 2, 9, "lease-2", runID, nodeAddr, 1,
			"harness.assistant_usage",
			`{"kind":"assistant_usage","session_role":"worker","session_id":"sess-1","round":1,"usage":{"input_tokens":123}}`,
			base.Add(2*time.Second))
		srv := newServer(t, []task.TaskEvent{foreign}, "task-b", 2, false)
		page, found := project(t, srv, 0)
		assert.False(t, found)
		assert.Empty(t, page.Lines)
		detail := &NodeDetailResponse{}
		srv.applyNibTaskRuntime(context.Background(), runID, nodeAddr, sum, detail)
		requireNoNibWorkerUsage(t, detail)
	})

	t.Run("overlap_is_not_clipping", func(t *testing.T) {
		events := make([]task.TaskEvent, 0, 1025)
		for index := 0; index < 1025; index++ {
			id := fmt.Sprintf("shared-%04d", index)
			events = append(events, nibTaskEventFixture(id, taskID, 2, 2, "lease-2", runID, nodeAddr, 1,
				"harness.assistant_message", fmt.Sprintf(`{"kind":"assistant_message","text":%q}`, id), base.Add(time.Duration(index)*time.Second)))
		}
		srv := newServer(t, events, taskID, 2, false, events...)
		page, found := project(t, srv, 0)
		require.True(t, found)
		require.Len(t, page.Lines, 1025)
		assert.False(t, page.Truncated)
		ids := nibLogEventIDs(t, page.Lines)
		assert.Equal(t, "shared-0000", ids[0])
		assert.Equal(t, "shared-1024", ids[len(ids)-1])
	})

	t.Run("evicted_id_cannot_reenter_tail", func(t *testing.T) {
		remote := make([]task.TaskEvent, 0, nibTaskEventMaxPerTask)
		for index := 0; index < nibTaskEventMaxPerTask; index++ {
			id := fmt.Sprintf("cap-%04d", index)
			remote = append(remote, nibTaskEventFixture(id, taskID, 2, 2, "lease-2", runID, nodeAddr, 1,
				"harness.assistant_message", fmt.Sprintf(`{"kind":"assistant_message","text":%q}`, id), base.Add(time.Duration(index)*time.Second)))
		}
		newLocal := nibTaskEventFixture("new-local", taskID, 2, 2, "lease-2", runID, nodeAddr, 1,
			"harness.assistant_message", `{"kind":"assistant_message","text":"new-local"}`, base.Add(time.Duration(nibTaskEventMaxPerTask)*time.Second))
		replay := nibTaskEventFixture("cap-0000", taskID, 2, 2, "lease-2", runID, nodeAddr, 1,
			"harness.assistant_message", `{"kind":"assistant_message","text":"cap-0000"}`, base.Add(time.Duration(nibTaskEventMaxPerTask+1)*time.Second))
		srv := newServer(t, remote, taskID, 2, false, newLocal, replay)
		page, found := project(t, srv, 0)
		require.True(t, found)
		require.True(t, page.Truncated)
		require.Len(t, page.Lines, nibTaskEventMaxPerTask)
		ids := nibLogEventIDs(t, page.Lines)
		assert.Equal(t, "cap-0001", ids[0])
		assert.Equal(t, "new-local", ids[len(ids)-1])
		assert.NotContains(t, ids, "cap-0000")
	})

	t.Run("upstream_truncation_and_explicit_tail", func(t *testing.T) {
		srv := newServer(t, append([]task.TaskEvent(nil), baseline...), taskID, 2, true)
		page, found := project(t, srv, 0)
		require.True(t, found)
		assert.True(t, page.Truncated)
		assert.Equal(t, []string{"current", "usage-replay"}, nibLogEventIDs(t, page.Lines))

		srv = newServer(t, append([]task.TaskEvent(nil), baseline...), taskID, 2, false)
		page, found = project(t, srv, 1)
		require.True(t, found)
		assert.True(t, page.Truncated)
		assert.Equal(t, []string{"usage-replay"}, nibLogEventIDs(t, page.Lines))
	})
}

func nibLogEventIDs(t *testing.T, lines []string) []string {
	t.Helper()
	ids := make([]string, 0, len(lines))
	for _, line := range lines {
		var event runner.LogEvent
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		ids = append(ids, event.EventID)
	}
	return ids
}

func requireNibWorkerInputTokens(t *testing.T, detail *NodeDetailResponse, want int64) {
	t.Helper()
	require.NotNil(t, detail.WorkerSession)
	require.NotNil(t, detail.WorkerSession.Runtime)
	require.NotNil(t, detail.WorkerSession.Runtime.Usage)
	assert.Equal(t, want, detail.WorkerSession.Runtime.Usage.InputTokens)
}

func requireNoNibWorkerUsage(t *testing.T, detail *NodeDetailResponse) {
	t.Helper()
	if detail.WorkerSession == nil || detail.WorkerSession.Runtime == nil || detail.WorkerSession.Runtime.Usage == nil {
		return
	}
	t.Fatalf("unexpected worker runtime usage: %+v", detail.WorkerSession.Runtime.Usage)
}

var _ NibClient = (*nibTaskTestClient)(nil)
var _ NibTaskEventReader = (*nibTaskTestClient)(nil)
var _ NibTaskEventWatcher = (*nibTaskTestClient)(nil)

func TestNibWorkerEventsBridgeExternalDevMode(t *testing.T) {
	t.Parallel()
	const eventID = "worker-1/drained/1"
	sofaTopic := sofaWorkerTopic281b(t)
	for _, topic := range []string{registry.DefaultWorkerEventsTopic, sofaTopic} {
		t.Run(topic, func(t *testing.T) {
			t.Parallel()
			barrier := nibTaskEventFixture("evt-bridge-barrier", "task-1", 1, 1, "lease-1", "run-1", "node-a", 1,
				"harness.assistant_message", `{"kind":"assistant_message","text":"bridge barrier"}`, time.Now())
			payload, err := json.Marshal(barrier)
			require.NoError(t, err)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer func() { _ = conn.CloseNow() }()
				for _, frame := range []nibclient.WSEvent{
					{Topic: topic, Payload: json.RawMessage(fmt.Sprintf(`{"event_id":%q,"kind":"drained","process_id":"worker-1"}`, eventID))},
					{Topic: task.TopicTaskLogs, Payload: payload},
				} {
					data, err := json.Marshal(frame)
					if err != nil || conn.Write(r.Context(), websocket.MessageText, data) != nil {
						return
					}
				}
				<-conn.CloseRead(r.Context()).Done()
			}))
			defer upstream.Close()
			client := nibclient.New(upstream.URL, "")
			client.WorkerEventsTopics = []string{registry.DefaultWorkerEventsTopic, sofaTopic}
			srv, err := New(Config{
				PublicAddr: "127.0.0.1:0",
				DevMode:    true,
				Backend:    &observationBackend{},
				NibClient:  client,
			})
			require.NoError(t, err)
			defer func() {
				stopCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
				defer cancel()
				_ = srv.Stop(stopCtx)
			}()
			sub, frames, ok := srv.hub.subscribe("", map[string]struct{}{
				sofaTopic:                         {},
				registry.DefaultWorkerEventsTopic: {},
				runner.EventsTopic:                {},
			}, nil)
			require.True(t, ok)
			defer srv.hub.unsubscribe(sub)
			require.NoError(t, srv.StartPublic(t.Context()))

			first := readWSFrame(t, frames)
			require.Equal(t, sofaTopic, first.Topic, "worker event must be normalized onto the SOFA topic")
			require.Equal(t, registry.WorkerEventDrained, first.Type)
			barrierFrame := readWSFrame(t, frames)
			require.Equal(t, runner.EventsTopic, barrierFrame.Topic)
			var logEvent runner.LogEvent
			require.NoError(t, json.Unmarshal(barrierFrame.Payload, &logEvent))
			require.Equal(t, "bridge barrier", logEvent.Text)
			select {
			case raw := <-frames:
				t.Fatalf("unexpected extra frame after barrier: %s", string(raw))
			case <-time.After(150 * time.Millisecond):
			}

			ingestor := srv.MCPEventIngestor()
			require.NotNil(t, ingestor)
			polled := pollWorkerEvents(t, ingestor, mcpserver.EventWorkerDrained)
			require.Len(t, polled.Events, 1)
			require.Equal(t, eventID, polled.Events[0].EventID)
			require.Equal(t, mcpserver.EventWorkerDrained, polled.Events[0].Name)
		})
	}
}

func newNibTaskExternalTestServer(t *testing.T, client *nibTaskTestClient) *Server {
	t.Helper()
	srv, err := New(Config{
		PublicAddr:   "127.0.0.1:0",
		InternalAddr: "127.0.0.1:0",
		APIToken:     "test-token",
		DevMode:      false,
		NibClient:    client,
		Clock:        func() time.Time { return time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC) },
	})
	require.NoError(t, err)
	return srv
}

func subscribeNibRunNodeStatus(t *testing.T, srv *Server, runID string) <-chan []byte {
	t.Helper()
	sub, ch, ok := srv.hub.subscribe(runID, map[string]struct{}{run.DefaultRunEventsTopic: {}}, func() {})
	require.True(t, ok)
	t.Cleanup(func() { srv.hub.unsubscribe(sub) })
	return ch
}

func readNodeStatusFrame(t *testing.T, ch <-chan []byte) (WSEvent, map[string]any) {
	t.Helper()
	frame := readWSFrame(t, ch)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(frame.Payload, &payload))
	return frame, payload
}

func assertNoRunFrame(t *testing.T, ch <-chan []byte, label string) {
	t.Helper()
	select {
	case raw := <-ch:
		t.Fatalf("%s: unexpected frame %s", label, string(raw))
	case <-time.After(80 * time.Millisecond):
	}
}

func TestPublishNibWorkerOutcomeStatus(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name        string
		payload     string
		wantStatus  run.NodeStatus
		expectFrame bool
	}{
		{name: "outcome_succeeded", payload: `{"outcome_status":"succeeded"}`, wantStatus: run.StatusSucceeded, expectFrame: true},
		{name: "outcome_failed", payload: `{"outcome_status":"failed"}`, wantStatus: run.StatusFailed, expectFrame: true},
		{name: "outcome_paused", payload: `{"outcome_status":"paused"}`, wantStatus: run.StatusPaused, expectFrame: true},
		{name: "outcome_fallback_triggered", payload: `{"outcome_status":"fallback_triggered"}`, wantStatus: run.StatusFallbackTriggered, expectFrame: true},
		{name: "status_succeeded_fallback", payload: `{"status":"SUCCEEDED"}`, wantStatus: run.StatusSucceeded, expectFrame: true},
		{name: "status_failed_fallback", payload: `{"status":"FAILED"}`, wantStatus: run.StatusFailed, expectFrame: true},
		{name: "status_paused_fallback", payload: `{"status":"PAUSED"}`, wantStatus: run.StatusPaused, expectFrame: true},
		{name: "outcome_wins_over_status", payload: `{"outcome_status":"fallback_triggered","status":"FAILED"}`, wantStatus: run.StatusFallbackTriggered, expectFrame: true},
		{name: "case_insensitive_trimmed", payload: `{"outcome_status":"  SUCCEEDED  "}`, wantStatus: run.StatusSucceeded, expectFrame: true},
		{name: "unknown_status_ignored", payload: `{"outcome_status":"mystery","status":"CANCELED"}`, expectFrame: false},
		{name: "empty_payload_ignored", payload: ``, expectFrame: false},
		{name: "malformed_payload_ignored", payload: `{`, expectFrame: false},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := newNibTaskTestClient()
			srv := newNibTaskTestServer(t, client, nil, nil)
			ch := subscribeNibRunNodeStatus(t, srv, "run-111")
			event := nibTaskEventFixture("outcome-"+tc.name, "task-111", 2, 1, "lease-111", "run-111", "worker.a", 3,
				"sofa.worker.outcome", tc.payload, base)
			require.NoError(t, srv.handleNibTaskEvent(context.Background(), event))
			if !tc.expectFrame {
				assertNoRunFrame(t, ch, tc.name)
				return
			}
			frame, payload := readNodeStatusFrame(t, ch)
			assert.Equal(t, run.DefaultRunEventsTopic, frame.Topic)
			assert.Equal(t, "node_status", frame.Type)
			assert.Equal(t, "run-111", frame.RunID)
			assert.Equal(t, "worker.a", frame.NodeAddr)
			assert.Equal(t, string(tc.wantStatus), payload["status"])
			assert.Equal(t, "run-111", payload["run_id"])
			assert.Equal(t, "worker.a", payload["node_addr"])
			assertNoRunFrame(t, ch, tc.name+"_after")
		})
	}
}

func TestNibWorkerOutcomeWaitingHumanDoesNotDuplicateStatusFrame(t *testing.T) {
	t.Parallel()
	client := newNibTaskTestClient()
	srv := newNibTaskTestServer(t, client, nil, nil)
	ch := subscribeNibRunNodeStatus(t, srv, "run-wait")
	event := nibTaskEventFixture("outcome-wait", "task-wait", 1, 1, "lease-wait", "run-wait", "worker.a", 1,
		"sofa.worker.outcome", `{"outcome_status":"waiting_human","status":"WAITING_HUMAN","pause_reason":"need approval"}`,
		time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC))
	require.NoError(t, srv.handleNibTaskEvent(context.Background(), event))
	statusFrames := 0
	for {
		select {
		case raw := <-ch:
			var frame WSEvent
			require.NoError(t, json.Unmarshal(raw, &frame))
			if frame.Type == "node_status" {
				statusFrames++
				var payload map[string]any
				require.NoError(t, json.Unmarshal(frame.Payload, &payload))
				assert.Equal(t, string(run.StatusWaitingHuman), payload["status"])
			}
		default:
			goto done
		}
	}
done:
	assert.Equal(t, 1, statusFrames, "WAITING_HUMAN outcome must emit exactly one node_status frame")
}

func TestNibWorkerEventsBridgeExternalServer(t *testing.T) {
	t.Parallel()
	stream := newNibTaskTestStream()
	client := newNibTaskTestClient()
	client.watch = func(context.Context) (nibclient.TaskEventStream, error) { return stream, nil }
	srv := newNibTaskExternalTestServer(t, client)
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	journal := mcpjournal.NewMemoryJournal()
	journal.SetClock(func() time.Time { return now })
	ingestor := mcpserver.NewEventIngestor(mcpserver.EventIngestorOptions{Journal: journal, Now: func() time.Time { return now }})
	srv.mcpEvents = ingestor
	const nibTopic = "nib.worker.events"
	sofaTopic := sofaWorkerTopic281b(t)
	sub, ch, ok := srv.hub.subscribe("run-111", map[string]struct{}{sofaTopic: {}, runner.EventsTopic: {}}, func() {})
	require.True(t, ok)
	defer srv.hub.unsubscribe(sub)
	nibSub, nibCh, ok := srv.hub.subscribe("run-111", map[string]struct{}{nibTopic: {}}, func() {})
	require.True(t, ok)
	defer srv.hub.unsubscribe(nibSub)

	srv.mu.Lock()
	srv.startNibTaskEventBridgeLocked()
	srv.mu.Unlock()
	defer srv.stopNibTaskEventBridge()

	raw := json.RawMessage(`{"event_id":"evt-111","seq":7,"kind":"task_started","process_id":"w1","app_id":"sofa-worker",` +
		`"hostname":"w1-host","timestamp":"2026-12-18T10:00:00Z","active_slots":1,"max_concurrency":16,` +
		`"taints":[],"tainted":false,"task_kind":"worker","run_id":"run-111","node_addr":"node-a"}`)
	stream.push(nibclient.WSEvent{Topic: sofaTopic, Type: registry.WorkerEventTaskStarted, Payload: raw})

	frame := readWSFrame(t, ch)
	assert.Equal(t, sofaTopic, frame.Topic)
	assert.Equal(t, registry.WorkerEventTaskStarted, frame.Type)
	assert.Equal(t, "run-111", frame.RunID)
	assert.Equal(t, "node-a", frame.NodeAddr)
	require.Eventually(t, func() bool { return ingestor.MirrorSize() >= 1 }, 2*time.Second, 10*time.Millisecond,
		"bridged worker event must flow into observeForEvents")

	t.Run("normalize_nib_topic", func(t *testing.T) {
		foreign := json.RawMessage(strings.Replace(string(raw), "evt-111", "evt-foreign", 1))
		stream.push(nibclient.WSEvent{Topic: "other.worker.events", Type: registry.WorkerEventTaskStarted, Payload: foreign})
		native := json.RawMessage(strings.Replace(string(raw), "evt-111", "evt-nib-111", 1))
		stream.push(nibclient.WSEvent{Topic: nibTopic, Type: registry.WorkerEventTaskStarted, Payload: native})
		pushWorkerBridgeBarrier281b(t, stream, now)
		got := readWSFrame(t, ch)
		require.Equal(t, sofaTopic, got.Topic)
		require.Equal(t, "run-111", got.RunID)
		require.Equal(t, "node-a", got.NodeAddr)
		require.Equal(t, registry.WorkerEventTaskStarted, got.Type)
		require.JSONEq(t, string(native), string(got.Payload))
		require.Equal(t, "bridge-barrier", readWSText(t, ch))
		require.Empty(t, ch)
		require.Empty(t, nibCh, "SOFA must not expose the remote Nib topic")
		res := pollWorkerEvents(t, ingestor, mcpserver.EventWorkerTaskStarted)
		require.Len(t, res.Events, 2)
		require.Equal(t, "evt-nib-111", res.Events[1].EventID)
	})
}

func TestNibWorkerEventsBridgeSkippedInEmbeddedDevMode(t *testing.T) {
	t.Parallel()
	stream := newNibTaskTestStream()
	client := newNibTaskTestClient()
	client.watch = func(context.Context) (nibclient.TaskEventStream, error) { return stream, nil }
	srv := newNibTaskTestServer(t, client, nil, nil)
	ctx := context.Background()
	sofaTopic := sofaWorkerTopic281b(t)
	sub, ch, ok := srv.hub.subscribe("run-111", map[string]struct{}{sofaTopic: {}, "nib.worker.events": {}, runner.EventsTopic: {}}, func() {})
	require.True(t, ok)
	defer srv.hub.unsubscribe(sub)

	srv.mu.Lock()
	srv.startNibTaskEventBridgeLocked()
	srv.mu.Unlock()
	defer srv.stopNibTaskEventBridge()

	raw := []byte(`{"event_id":"evt-111","seq":7,"kind":"task_started","process_id":"w1","app_id":"sofa-worker",` +
		`"hostname":"w1-host","timestamp":"2026-12-18T10:00:00Z","active_slots":1,"max_concurrency":16,` +
		`"taints":[],"tainted":false,"task_kind":"worker","run_id":"run-111","node_addr":"node-a"}`)
	require.NoError(t, srv.HandlePubSubEvent(ctx, sofaTopic, raw))
	frame := readWSFrame(t, ch)
	assert.Equal(t, registry.WorkerEventTaskStarted, frame.Type)
	assert.Equal(t, sofaTopic, frame.Topic)
	for _, topic := range []string{sofaTopic, "nib.worker.events"} {
		remote := json.RawMessage(strings.Replace(string(raw), "evt-111", "evt-remote-"+topic, 1))
		stream.push(nibclient.WSEvent{Topic: topic, Type: registry.WorkerEventTaskStarted, Payload: remote})
	}
	pushWorkerBridgeBarrier281b(t, stream, srv.nibTaskEventClock())
	require.Equal(t, "bridge-barrier", readWSText(t, ch), "embedded bridge must ignore worker events from either remote topic")
	require.Empty(t, ch)
}

func pushWorkerBridgeBarrier281b(t *testing.T, stream *nibTaskTestStream, now time.Time) {
	t.Helper()
	pushTaskFrame(t, stream, nibTaskEventFixture("evt-bridge-barrier", "task-bridge-barrier", 1, 1, "lease-111", "run-111", "node-a", 1,
		"harness.assistant_message", `{"kind":"assistant_message","text":"bridge-barrier"}`, now))
}

func TestIssue111_Adversarial(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name             string
		eventID          string
		eventType        string
		payload          string
		runID            string
		wantStatus       run.NodeStatus
		wantFrame        bool
		duplicateTrigger bool
	}{
		{name: "positive_succeeded", eventID: "adv-1", eventType: "sofa.worker.outcome", payload: `{"outcome_status":"succeeded"}`, runID: "run-111", wantStatus: run.StatusSucceeded, wantFrame: true},
		{name: "negative_unknown_outcome", eventID: "adv-2", eventType: "sofa.worker.outcome", payload: `{"outcome_status":"bogus"}`, runID: "run-111", wantFrame: false},
		{name: "negative_wrong_topic_isolation", eventID: "adv-3", eventType: "harness.assistant_message", payload: `{"outcome_status":"succeeded"}`, runID: "run-111", wantFrame: false},
		{name: "idempotent_duplicate_event_id", eventID: "adv-dup", eventType: "sofa.worker.outcome", payload: `{"outcome_status":"paused"}`, runID: "run-111", wantStatus: run.StatusPaused, wantFrame: true, duplicateTrigger: true},
		{name: "fallback_status_field_compat", eventID: "adv-4", eventType: "sofa.worker.outcome", payload: `{"status":"FAILED"}`, runID: "run-111", wantStatus: run.StatusFailed, wantFrame: true},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := newNibTaskTestClient()
			srv := newNibTaskTestServer(t, client, nil, nil)
			ch := subscribeNibRunNodeStatus(t, srv, tc.runID)
			event := nibTaskEventFixture(tc.eventID, "task-adv", 1, 1, "lease-adv", tc.runID, "worker.a", 1,
				tc.eventType, tc.payload, base)
			require.NoError(t, srv.handleNibTaskEvent(context.Background(), event))
			if tc.duplicateTrigger {
				require.NoError(t, srv.handleNibTaskEvent(context.Background(), event))
			}
			if !tc.wantFrame {
				assertNoRunFrame(t, ch, tc.name)
				return
			}
			_, payload := readNodeStatusFrame(t, ch)
			assert.Equal(t, string(tc.wantStatus), payload["status"])
			assertNoRunFrame(t, ch, tc.name+"_after")
		})
	}
}
