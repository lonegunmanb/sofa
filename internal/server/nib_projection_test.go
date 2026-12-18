package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

func newNibProjectionServer(
	t *testing.T,
	state *nibTestHTTP,
	backend Backend,
	store blob.Store,
) (*Server, *httptest.Server) {
	t.Helper()
	if backend == nil {
		backend = &nibTestStateBackend{}
	}
	ts := startNibTestHTTP(t, state)
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0",
		DevMode:    true,
		NibClient:  nibTestClient(ts),
		Backend:    backend,
		BlobStore:  store,
	})
	require.NoError(t, err)
	return srv, ts
}

func nibProjectionRunState(runID string, nodes ...run.NodeRunSummary) *run.GetRunStateResp {
	return &run.GetRunStateResp{RunID: runID, Namespace: "default", Status: run.RunStatusRunning, Nodes: nodes}
}

func TestNibNodeLogsProjectionTailEpochAndFallback(t *testing.T) {
	const (
		runID    = "run-logs"
		nodeAddr = "worker.one"
		taskID   = "task-logs"
	)
	events := []tasktypes.TaskLogEvent{
		{Timestamp: time.Date(2026, 4, 5, 0, 0, 1, 0, time.UTC), RunID: runID, NodeAddr: nodeAddr, Epoch: 2, Kind: "assistant_message_delta", Text: "one"},
		{Timestamp: time.Date(2026, 4, 5, 0, 0, 2, 0, time.UTC), RunID: runID, NodeAddr: nodeAddr, Epoch: 2, Kind: "tool_shell_output", Text: "two"},
		{Timestamp: time.Date(2026, 4, 5, 0, 0, 3, 0, time.UTC), RunID: runID, NodeAddr: nodeAddr, Epoch: 2, Kind: "assistant_message_delta", Text: "three"},
	}
	state := newNibTestHTTP(nil, nil, map[string]tasktypes.GetTaskResp{
		nibTestTaskKey(taskID, 2): {Found: true, Generation: 2, Status: model.TaskStatusRunning},
	})
	state.taskEvents = map[string]tasktypes.GetTaskEventsResp{
		nibTestTaskKey(taskID, 2): {
			Found: true, TaskID: taskID, Generation: 2, Status: model.TaskStatusRunning,
			Events: events, Total: len(events),
		},
	}
	backend := &nibTestStateBackend{runStates: map[string]*run.GetRunStateResp{
		runID: nibProjectionRunState(runID,
			run.NodeRunSummary{Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker", Status: node.StatusQueuedSlot, TaskID: taskID, Generation: 2, CurrentEpoch: 2},
			run.NodeRunSummary{Address: "worker.legacy", CanonicalAddress: "worker.legacy", Kind: "worker", Status: node.StatusSucceeded, CurrentEpoch: 1},
			run.NodeRunSummary{Address: "worker.fallback", CanonicalAddress: "worker.fallback", Kind: "worker", Status: node.StatusSucceeded, TaskID: "task-missing", Generation: 1, CurrentEpoch: 1},
		),
	}}
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	putLegacyLog := func(nodeAddr string) {
		line := `{"kind":"assistant_message","node_addr":"` + nodeAddr + `","text":"legacy"}`
		_, putErr := store.Put(context.Background(), daemon.NodeLogBlobKey(runID, nodeAddr, 1), strings.NewReader(line+"\n"), "")
		require.NoError(t, putErr)
	}
	putLegacyLog("worker.legacy")
	putLegacyLog("worker.fallback")
	srv, _ := newNibProjectionServer(t, state, backend, store)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID+"/nodes/"+nodeAddr+"/logs?tail_lines=2", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Header().Get("Content-Type"), "application/x-ndjson")
	assert.Equal(t, "true", rec.Header().Get("X-Sofa-Logs-Truncated"))
	lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
	require.Len(t, lines, 2)
	assert.Contains(t, lines[0], `"text":"two"`)
	assert.Contains(t, lines[1], `"text":"three"`)

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID+"/nodes/"+nodeAddr+"/logs?epoch=2", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 3, len(strings.Split(strings.TrimSpace(rec.Body.String()), "\n")))

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID+"/nodes/"+nodeAddr+"/logs?epoch=9", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID+"/nodes/"+nodeAddr+"/logs?tail_lines=0", "")
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	for _, legacyNode := range []string{"worker.legacy", "worker.fallback"} {
		rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID+"/nodes/"+legacyNode+"/logs", "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"text":"legacy"`)
	}

	page, mcpErr := srv.MCPNodeLogs(context.Background(), mcpserver.NodeLogsQuery{
		RunID: runID, NodeAddr: nodeAddr, Epoch: 2, TailLines: 2,
	})
	require.NoError(t, mcpErr)
	require.NotNil(t, page)
	require.Len(t, page.Lines, 2)
	assert.True(t, page.Truncated)
	assert.Equal(t, uint64(2), page.Epoch)
}

func TestNibNodeDetailProjectsSessionRuntimeAndSkipsLegacyDigest(t *testing.T) {
	const (
		runID     = "run-runtime"
		nodeAddr  = "worker.one"
		emptyNode = "worker.empty"
		taskID    = "task-runtime"
	)
	state := newNibTestHTTP(nil, nil, map[string]tasktypes.GetTaskResp{
		nibTestTaskKey(taskID, 2):       {Found: true, Generation: 2, Status: model.TaskStatusRunning},
		nibTestTaskKey("task-empty", 2): {Found: true, Generation: 2, Status: model.TaskStatusRunning},
	})
	state.taskEvents = map[string]tasktypes.GetTaskEventsResp{
		nibTestTaskKey(taskID, 2): {
			Found: true, TaskID: taskID, Generation: 2, Total: 3,
			Events: []tasktypes.TaskLogEvent{
				{Timestamp: time.Date(2026, 4, 5, 0, 0, 0, 0, time.UTC), RunID: runID, NodeAddr: nodeAddr, Epoch: 1, Kind: "assistant_usage", SessionRole: "worker", Round: 9, SessionID: "stale-epoch", Usage: &tasktypes.TaskLogUsage{InputTokens: 1000}},
				{Timestamp: time.Date(2026, 4, 5, 0, 0, 1, 0, time.UTC), RunID: runID, NodeAddr: nodeAddr, Epoch: 2, Kind: "assistant_usage", SessionRole: "worker", Round: 2, SessionID: "work-1", Usage: &tasktypes.TaskLogUsage{InputTokens: 10, OutputTokens: 2}},
				{Timestamp: time.Date(2026, 4, 5, 0, 0, 2, 0, time.UTC), RunID: runID, NodeAddr: nodeAddr, Epoch: 2, Kind: "assistant_message", SessionRole: "noise", Text: strings.Repeat("x", 4096)},
				{Timestamp: time.Date(2026, 4, 5, 0, 0, 3, 0, time.UTC), RunID: runID, NodeAddr: nodeAddr, Epoch: 2, Kind: "assistant_usage", SessionRole: "qc", Round: 1, SessionID: "qc-1", Usage: &tasktypes.TaskLogUsage{InputTokens: 5, OutputTokens: 1}},
			},
		},
		nibTestTaskKey("task-empty", 2): {Found: true, TaskID: "task-empty", Generation: 2},
	}
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			runID: nibProjectionRunState(runID,
				run.NodeRunSummary{Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker", Status: node.StatusRunning, TaskID: taskID, Generation: 2, CurrentEpoch: 2},
				run.NodeRunSummary{Address: emptyNode, CanonicalAddress: emptyNode, Kind: "worker", Status: node.StatusRunning, TaskID: "task-empty", Generation: 2, CurrentEpoch: 2},
			),
		},
		nodeStates: map[string]*node.GetNodeStateResp{
			runID + "|" + nodeAddr:  {Status: node.StatusQueuedSlot, CurrentEpoch: 2, WorkerSession: &node.SessionConfigSummary{Model: "gpt-5"}, QCSession: &node.SessionConfigSummary{Model: "claude"}},
			runID + "|" + emptyNode: {Status: node.StatusQueuedSlot, CurrentEpoch: 2, WorkerSession: &node.SessionConfigSummary{Model: "gpt-5"}},
		},
	}
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	legacyLine := `{"kind":"assistant_usage","session_role":"worker","round":9,"session_id":"legacy-sess","usage":{"input_tokens":99}}` + "\n"
	_, err = store.Put(context.Background(), daemon.NodeLogBlobKey(runID, nodeAddr, 2), strings.NewReader(legacyLine), "")
	require.NoError(t, err)
	_, err = store.Put(context.Background(), daemon.NodeLogBlobKey(runID, emptyNode, 2), strings.NewReader(legacyLine), "")
	require.NoError(t, err)
	srv, _ := newNibProjectionServer(t, state, backend, store)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID+"/nodes/"+nodeAddr, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail NodeDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	assert.Equal(t, node.StatusRunning, detail.Status)
	assert.Equal(t, SessionPhaseQC, detail.ActivePhase)
	require.NotNil(t, detail.WorkerSession)
	require.NotNil(t, detail.WorkerSession.Runtime)
	assert.Equal(t, "work-1", detail.WorkerSession.Runtime.SessionID)
	assert.Equal(t, 2, detail.WorkerSession.Runtime.Round)
	require.NotNil(t, detail.WorkerSession.Runtime.Usage)
	assert.Equal(t, int64(10), detail.WorkerSession.Runtime.Usage.InputTokens)
	require.NotNil(t, detail.QCSession)
	require.NotNil(t, detail.QCSession.Runtime)
	assert.Equal(t, "qc-1", detail.QCSession.Runtime.SessionID)
	assert.Equal(t, int64(5), detail.QCSession.Runtime.Usage.InputTokens)

	emptyRec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID+"/nodes/"+emptyNode, "")
	require.Equal(t, http.StatusOK, emptyRec.Code, emptyRec.Body.String())
	var emptyDetail NodeDetailResponse
	require.NoError(t, json.Unmarshal(emptyRec.Body.Bytes(), &emptyDetail))
	require.NotNil(t, emptyDetail.WorkerSession)
	assert.Nil(t, emptyDetail.WorkerSession.Runtime, "nib-backed nodes must not read the legacy session digest")

	callsBefore := state.taskEventCalls
	boardRec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID+"/nodes/"+nodeAddr+"?projection=board", "")
	require.Equal(t, http.StatusOK, boardRec.Code, boardRec.Body.String())
	assert.Equal(t, callsBefore, state.taskEventCalls, "board-only projection must not read nib task events")
}

func TestNibRuntimeIgnoresStaleLegacyEpoch(t *testing.T) {
	const (
		runID      = "run-1"
		taskID     = "task-1"
		generation = uint64(2)
		runEpoch   = uint64(2)
	)
	eventAt := func(nodeAddr string, epoch uint64, sessionID string, round int, input int64) tasktypes.TaskLogEvent {
		return tasktypes.TaskLogEvent{
			Timestamp:   time.Date(2026, 4, 5, 0, 0, 1, 0, time.UTC),
			RunID:       runID,
			NodeAddr:    nodeAddr,
			Epoch:       epoch,
			Kind:        "assistant_usage",
			SessionRole: "worker",
			SessionID:   sessionID,
			Round:       round,
			Usage:       &tasktypes.TaskLogUsage{InputTokens: input},
		}
	}
	cases := []struct {
		name        string
		nodeAddr    string
		legacyEpoch uint64
		legacyState node.NodeStatus
		events      []tasktypes.TaskLogEvent
		wantRuntime bool
	}{
		{
			name:        "stale legacy epoch is ignored",
			nodeAddr:    "worker.one",
			legacyEpoch: 1,
			legacyState: node.StatusQueuedSlot,
			events: []tasktypes.TaskLogEvent{
				eventAt("worker.one", 1, "stale-session", 9, 99),
				eventAt("worker.one", 2, "nib-session", 2, 10),
			},
			wantRuntime: true,
		},
		{
			name:        "legacy epoch zero uses run epoch",
			nodeAddr:    "worker.zero",
			legacyEpoch: 0,
			legacyState: node.StatusQueuedSlot,
			events:      []tasktypes.TaskLogEvent{eventAt("worker.zero", 2, "nib-session", 2, 10)},
			wantRuntime: true,
		},
		{
			name:        "matching epochs project runtime",
			nodeAddr:    "worker.match",
			legacyEpoch: 2,
			legacyState: node.StatusRunning,
			events:      []tasktypes.TaskLogEvent{eventAt("worker.match", 2, "nib-session", 2, 10)},
			wantRuntime: true,
		},
		{
			name:        "prior epoch events remain excluded",
			nodeAddr:    "worker.prior",
			legacyEpoch: 2,
			legacyState: node.StatusRunning,
			events:      []tasktypes.TaskLogEvent{eventAt("worker.prior", 1, "prior-session", 5, 55)},
			wantRuntime: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := newNibTestHTTP(nil, nil, map[string]tasktypes.GetTaskResp{
				nibTestTaskKey(taskID, generation): {Found: true, Generation: generation, Status: model.TaskStatusRunning},
			})
			state.taskEvents = map[string]tasktypes.GetTaskEventsResp{
				nibTestTaskKey(taskID, generation): {
					Found: true, TaskID: taskID, Generation: generation,
					Status: model.TaskStatusRunning, Events: tc.events, Total: len(tc.events),
				},
			}
			backend := &nibTestStateBackend{
				runStates: map[string]*run.GetRunStateResp{
					runID: nibProjectionRunState(runID,
						run.NodeRunSummary{
							Address: tc.nodeAddr, CanonicalAddress: tc.nodeAddr, Kind: "worker",
							Status: node.StatusRunning, TaskID: taskID, Generation: generation, CurrentEpoch: runEpoch,
						},
					),
				},
				nodeStates: map[string]*node.GetNodeStateResp{
					runID + "|" + tc.nodeAddr: {
						Status: tc.legacyState, CurrentEpoch: tc.legacyEpoch,
						WorkerSession: &node.SessionConfigSummary{Model: "gpt"},
					},
				},
			}
			srv, _ := newNibProjectionServer(t, state, backend, nil)
			rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID+"/nodes/"+tc.nodeAddr, "")
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var detail NodeDetailResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
			assert.Equal(t, runEpoch, detail.CurrentEpoch)
			assert.Equal(t, node.StatusRunning, detail.Status)
			require.NotNil(t, detail.WorkerSession)
			if !tc.wantRuntime {
				assert.Empty(t, detail.ActivePhase)
				assert.Nil(t, detail.WorkerSession.Runtime, "prior-epoch events must be excluded")
				return
			}
			assert.Equal(t, SessionPhaseWork, detail.ActivePhase)
			require.NotNil(t, detail.WorkerSession.Runtime)
			assert.Equal(t, "nib-session", detail.WorkerSession.Runtime.SessionID)
			assert.Equal(t, 2, detail.WorkerSession.Runtime.Round)
			require.NotNil(t, detail.WorkerSession.Runtime.Usage)
			assert.Equal(t, int64(10), detail.WorkerSession.Runtime.Usage.InputTokens)
		})
	}
}

func TestNibRuntimeFallsBackWhenEventEndpointMissing(t *testing.T) {
	const (
		runID      = "run-1"
		nodeAddr   = "worker.one"
		taskID     = "task-1"
		generation = uint64(2)
		epoch      = uint64(2)
	)
	newFallbackServer := func(t *testing.T, state *nibTestHTTP) *Server {
		t.Helper()
		backend := &nibTestStateBackend{
			runStates: map[string]*run.GetRunStateResp{
				runID: nibProjectionRunState(runID,
					run.NodeRunSummary{
						Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker",
						TaskID: taskID, Generation: generation, CurrentEpoch: epoch, Status: node.StatusRunning,
					},
				),
			},
			nodeStates: map[string]*node.GetNodeStateResp{
				runID + "|" + nodeAddr: {
					CurrentEpoch: epoch, Status: node.StatusQueuedSlot,
					WorkerSession: &node.SessionConfigSummary{Model: "gpt"},
				},
			},
		}
		store, err := blob.NewLocalStore(t.TempDir())
		require.NoError(t, err)
		legacyLine := `{"kind":"assistant_usage","session_role":"worker","round":7,"session_id":"legacy-session","usage":{"input_tokens":99}}` + "\n"
		_, err = store.Put(context.Background(), daemon.NodeLogBlobKey(runID, nodeAddr, epoch), strings.NewReader(legacyLine), "")
		require.NoError(t, err)
		srv, _ := newNibProjectionServer(t, state, backend, store)
		return srv
	}
	assertLegacyRuntime := func(t *testing.T, srv *Server) NodeDetailResponse {
		t.Helper()
		rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID+"/nodes/"+nodeAddr, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var detail NodeDetailResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
		assert.Equal(t, epoch, detail.CurrentEpoch)
		assert.Equal(t, SessionPhaseWork, detail.ActivePhase)
		require.NotNil(t, detail.WorkerSession)
		assert.Equal(t, "gpt", detail.WorkerSession.Model)
		require.NotNil(t, detail.WorkerSession.Runtime)
		assert.Equal(t, "legacy-session", detail.WorkerSession.Runtime.SessionID)
		assert.Equal(t, 7, detail.WorkerSession.Runtime.Round)
		require.NotNil(t, detail.WorkerSession.Runtime.Usage)
		assert.Equal(t, int64(99), detail.WorkerSession.Runtime.Usage.InputTokens)
		return detail
	}
	newState := func(t *testing.T) *nibTestHTTP {
		t.Helper()
		return newNibTestHTTP(nil, nil, map[string]tasktypes.GetTaskResp{
			nibTestTaskKey(taskID, generation): {Found: true, Generation: generation, Status: model.TaskStatusRunning},
		})
	}

	t.Run("not found events endpoint falls back", func(t *testing.T) {
		state := newState(t)
		state.fail(http.MethodGet, "/api/v1/tasks/"+taskID+"/events", http.StatusNotFound, "NOT_FOUND", "old nib server has no events route")
		srv := newFallbackServer(t, state)
		assertLegacyRuntime(t, srv)
	})

	t.Run("found false response falls back", func(t *testing.T) {
		state := newState(t)
		state.taskEvents = map[string]tasktypes.GetTaskEventsResp{
			nibTestTaskKey(taskID, generation): {Found: false},
		}
		srv := newFallbackServer(t, state)
		assertLegacyRuntime(t, srv)
	})

	t.Run("board projection reads neither events nor archive", func(t *testing.T) {
		state := newState(t)
		state.taskEvents = map[string]tasktypes.GetTaskEventsResp{
			nibTestTaskKey(taskID, generation): {Found: true, TaskID: taskID, Generation: generation},
		}
		srv := newFallbackServer(t, state)
		rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID+"/nodes/"+nodeAddr+"?projection=board", "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var detail NodeDetailResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
		assert.Equal(t, 0, state.taskEventCalls, "board projection must not read nib task events")
		require.NotNil(t, detail.WorkerSession)
		assert.Nil(t, detail.WorkerSession.Runtime, "board projection must not read the legacy archive")
	})
}

func TestHandleNibEventInvalidatesCachesAndPublishesRunningStatus(t *testing.T) {
	const (
		runID    = "run-ws"
		otherRun = "run-other"
	)
	state := newNibTestHTTP(nil, nil, map[string]tasktypes.GetTaskResp{
		nibTestTaskKey("task-1", 1): {Found: true, Generation: 1, Status: model.TaskStatusLaunching},
		nibTestTaskKey("task-2", 1): {Found: true, Generation: 1, Status: model.TaskStatusLaunching},
	})
	backend := &nibTestStateBackend{runStates: map[string]*run.GetRunStateResp{
		runID: nibProjectionRunState(runID,
			run.NodeRunSummary{Address: "worker.one", CanonicalAddress: "worker.one", Kind: "worker", Status: node.StatusPending, TaskID: "task-1", Generation: 1},
			run.NodeRunSummary{Address: "worker.two", CanonicalAddress: "worker.two", Kind: "worker", Status: node.StatusPending, TaskID: "task-2", Generation: 1},
		),
	}}
	srv, _ := newNibProjectionServer(t, state, NewCachingBackend(backend, StateCacheOptions{}), nil)
	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	state.mu.Lock()
	firstTaskOne := countNibTaskCalls(state.taskCalls, "task-1")
	firstTaskTwo := countNibTaskCalls(state.taskCalls, "task-2")
	state.mu.Unlock()
	assert.Equal(t, 1, firstTaskOne)
	assert.Equal(t, 1, firstTaskTwo)
	stateCallsBefore := backend.getStateCalls

	runCancel := func() {}
	runSub, runCh, ok := srv.hub.subscribe(runID, map[string]struct{}{run.DefaultRunEventsTopic: {}}, runCancel)
	require.True(t, ok)
	defer srv.hub.unsubscribe(runSub)
	otherSub, otherCh, ok := srv.hub.subscribe(otherRun, map[string]struct{}{run.DefaultRunEventsTopic: {}}, func() {})
	require.True(t, ok)
	defer srv.hub.unsubscribe(otherSub)

	state.mu.Lock()
	state.tasks[nibTestTaskKey("task-1", 1)] = tasktypes.GetTaskResp{Found: true, Generation: 1, Status: model.TaskStatusRunning, ControlVersion: 3}
	state.mu.Unlock()
	event := nibclient.WSEvent{
		Topic: nibTaskEventsTopic, Type: "task_running", RunID: runID, NodeAddr: "worker.one", Epoch: 2,
		Payload: json.RawMessage(`{"task_id":"task-1","generation":1,"status":"RUNNING","run_id":"run-ws","node_addr":"worker.one","epoch":2}`),
	}
	require.NoError(t, srv.HandleNibEvent(context.Background(), event))
	frame := readProjectionWSEvent(t, runCh)
	assert.Equal(t, run.DefaultRunEventsTopic, frame.Topic)
	assert.Equal(t, "node_status", frame.Type)
	assert.Equal(t, runID, frame.RunID)
	assert.Equal(t, "worker.one", frame.NodeAddr)
	assert.Equal(t, uint64(2), frame.Epoch)
	assert.Contains(t, string(frame.Payload), `"status":"RUNNING"`)
	assert.Contains(t, string(frame.Payload), `"prior_status":"QUEUED_SLOT"`)
	select {
	case leaked := <-otherCh:
		t.Fatalf("run-scoped subscriber received cross-run frame: %s", leaked)
	case <-time.After(20 * time.Millisecond):
	}

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail RunDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	require.Len(t, detail.Nodes, 2)
	assert.Equal(t, node.StatusRunning, detail.Nodes[0].Status)
	assert.Equal(t, node.StatusQueuedSlot, detail.Nodes[1].Status)
	assert.Greater(t, backend.getStateCalls, stateCallsBefore, "run lifecycle event must invalidate the run projection cache")

	state.mu.Lock()
	assert.Equal(t, 2, countNibTaskCalls(state.taskCalls, "task-1"))
	assert.Equal(t, 1, countNibTaskCalls(state.taskCalls, "task-2"))
	state.mu.Unlock()
	require.NoError(t, srv.HandleNibEvent(context.Background(), event))
	frame = readProjectionWSEvent(t, runCh)
	assert.Equal(t, "node_status", frame.Type)
	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	state.mu.Lock()
	assert.Equal(t, 3, countNibTaskCalls(state.taskCalls, "task-1"), "duplicate lifecycle frames must remain idempotent")
	assert.Equal(t, 1, countNibTaskCalls(state.taskCalls, "task-2"))
	state.mu.Unlock()
}

func TestHandleNibEventRepublishesTaskLogAndIsolatesSubscribers(t *testing.T) {
	srv, err := New(Config{PublicAddr: "127.0.0.1:0", DevMode: true})
	require.NoError(t, err)
	sub, ch, ok := srv.hub.subscribe("run-1", map[string]struct{}{daemon.EventsTopic: {}}, func() {})
	require.True(t, ok)
	defer srv.hub.unsubscribe(sub)
	other, otherCh, ok := srv.hub.subscribe("run-2", map[string]struct{}{daemon.EventsTopic: {}}, func() {})
	require.True(t, ok)
	defer srv.hub.unsubscribe(other)

	ts := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	inner := `{"timestamp":"` + ts.Format(time.RFC3339) + `","run_id":"run-1","node_addr":"worker.one","epoch":2,"kind":"assistant_message_delta","text":"hello"}`
	event := nibclient.WSEvent{
		Topic: nibTaskEventsTopic, Type: "task_log", RunID: "run-1", NodeAddr: "worker.one", Epoch: 2,
		Payload: json.RawMessage(`{"task_id":"task-1","generation":2,"status":"RUNNING","event":` + inner + `}`),
	}
	require.NoError(t, srv.HandleNibEvent(context.Background(), event))
	frame := readProjectionWSEvent(t, ch)
	assert.Equal(t, daemon.EventsTopic, frame.Topic)
	assert.Equal(t, "assistant_message_delta", frame.Type)
	assert.Equal(t, "run-1", frame.RunID)
	assert.Equal(t, "worker.one", frame.NodeAddr)
	assert.Equal(t, uint64(2), frame.Epoch)
	assert.Equal(t, ts, frame.Timestamp)
	assert.Contains(t, string(frame.Payload), `"text":"hello"`)
	select {
	case leaked := <-otherCh:
		t.Fatalf("task log leaked to another run: %s", leaked)
	case <-time.After(20 * time.Millisecond):
	}

	require.NoError(t, srv.HandleNibEvent(context.Background(), nibclient.WSEvent{Topic: "other", Type: "task_log"}))
	require.Error(t, srv.HandleNibEvent(context.Background(), nibclient.WSEvent{Topic: nibTaskEventsTopic, Type: "task_log", Payload: json.RawMessage(`{`)}))
}

func TestNibEventBridgeStartsOnPublicServerAndStops(t *testing.T) {
	stream := newFakeNibEventStream()
	watcher := &fakeNibEventClient{stream: stream}
	srv, err := New(Config{PublicAddr: "127.0.0.1:0", DevMode: true, NibClient: watcher})
	require.NoError(t, err)
	sub, ch, ok := srv.hub.subscribe("run-bridge", map[string]struct{}{run.DefaultRunEventsTopic: {}}, func() {})
	require.True(t, ok)
	defer srv.hub.unsubscribe(sub)
	require.NoError(t, srv.StartPublic(context.Background()))
	require.Eventually(t, func() bool { return len(watcher.topics()) == 1 }, time.Second, 10*time.Millisecond)
	assert.Equal(t, []string{nibTaskEventsTopic}, watcher.topics()[0])

	stream.events <- nibclient.WSEvent{
		Topic: nibTaskEventsTopic, Type: "task_running", RunID: "run-bridge", NodeAddr: "worker.bridge", Epoch: 1,
		Payload: json.RawMessage(`{"task_id":"task-bridge","generation":1,"status":"RUNNING","run_id":"run-bridge","node_addr":"worker.bridge","epoch":1}`),
	}
	frame := readProjectionWSEvent(t, ch)
	assert.Equal(t, "node_status", frame.Type)
	assert.Equal(t, "run-bridge", frame.RunID)
	require.NoError(t, srv.StopPublic(context.Background()))
	select {
	case <-stream.closed:
	case <-time.After(time.Second):
		t.Fatal("bridge stream was not closed on StopPublic")
	}
}

type nibClientWithoutTaskEvents struct {
	NibClient
}

func TestNibNodeLogsPropagatesNonNotFoundEventError(t *testing.T) {
	const (
		runID    = "run-err"
		nodeAddr = "worker.err"
		taskID   = "task-err"
	)
	state := newNibTestHTTP(nil, nil, map[string]tasktypes.GetTaskResp{
		nibTestTaskKey(taskID, 1): {Found: true, Generation: 1, Status: model.TaskStatusRunning},
	})
	state.fail(http.MethodGet, "/api/v1/tasks/"+taskID+"/events", http.StatusInternalServerError, "INTERNAL", "boom")
	backend := &nibTestStateBackend{runStates: map[string]*run.GetRunStateResp{
		runID: nibProjectionRunState(runID,
			run.NodeRunSummary{Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker", Status: node.StatusRunning, TaskID: taskID, Generation: 1, CurrentEpoch: 1},
		),
	}}
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	_, err = store.Put(context.Background(), daemon.NodeLogBlobKey(runID, nodeAddr, 1), strings.NewReader(`{"kind":"assistant_message","text":"stale legacy"}`+"\n"), "")
	require.NoError(t, err)
	srv, _ := newNibProjectionServer(t, state, backend, store)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID+"/nodes/"+nodeAddr+"/logs", "")
	assert.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	_, mcpErr := srv.MCPNodeLogs(context.Background(), mcpserver.NodeLogsQuery{RunID: runID, NodeAddr: nodeAddr})
	require.Error(t, mcpErr)
}

func TestNibNodeDetailFallsBackToLegacyDigestWithoutEventReader(t *testing.T) {
	const (
		runID    = "run-compat"
		nodeAddr = "worker.compat"
		taskID   = "task-compat"
	)
	state := newNibTestHTTP(nil, nil, map[string]tasktypes.GetTaskResp{
		nibTestTaskKey(taskID, 2): {Found: true, Generation: 2, Status: model.TaskStatusRunning},
	})
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			runID: nibProjectionRunState(runID,
				run.NodeRunSummary{Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker", Status: node.StatusRunning, TaskID: taskID, Generation: 2, CurrentEpoch: 2},
			),
		},
		nodeStates: map[string]*node.GetNodeStateResp{
			runID + "|" + nodeAddr: {Status: node.StatusRunning, CurrentEpoch: 2, WorkerSession: &node.SessionConfigSummary{Model: "gpt-5"}},
		},
	}
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	legacyLine := `{"kind":"assistant_usage","session_role":"worker","round":7,"session_id":"legacy-sess","usage":{"input_tokens":99}}` + "\n"
	_, err = store.Put(context.Background(), daemon.NodeLogBlobKey(runID, nodeAddr, 2), strings.NewReader(legacyLine), "")
	require.NoError(t, err)
	ts := startNibTestHTTP(t, state)
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0",
		DevMode:    true,
		NibClient:  nibClientWithoutTaskEvents{NibClient: nibTestClient(ts)},
		Backend:    backend,
		BlobStore:  store,
	})
	require.NoError(t, err)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID+"/nodes/"+nodeAddr, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail NodeDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	require.NotNil(t, detail.WorkerSession)
	require.NotNil(t, detail.WorkerSession.Runtime)
	assert.Equal(t, "legacy-sess", detail.WorkerSession.Runtime.SessionID)
	assert.Equal(t, 7, detail.WorkerSession.Runtime.Round)
	require.NotNil(t, detail.WorkerSession.Runtime.Usage)
	assert.Equal(t, int64(99), detail.WorkerSession.Runtime.Usage.InputTokens)
}

func countNibTaskCalls(calls []nibTestTaskCall, taskID string) int {
	count := 0
	for _, call := range calls {
		if call.TaskID == taskID {
			count++
		}
	}
	return count
}

func readProjectionWSEvent(t *testing.T, ch <-chan []byte) WSEvent {
	t.Helper()
	select {
	case raw := <-ch:
		var event WSEvent
		require.NoError(t, json.Unmarshal(raw, &event))
		return event
	case <-time.After(time.Second):
		t.Fatal("expected WebSocket projection frame")
		return WSEvent{}
	}
}

type fakeNibEventClient struct {
	NibClient
	mu     sync.Mutex
	stream *fakeNibEventStream
	seen   [][]string
}

func (c *fakeNibEventClient) WatchEvents(_ context.Context, topics []string) (NibEventStream, error) {
	c.mu.Lock()
	c.seen = append(c.seen, append([]string(nil), topics...))
	c.mu.Unlock()
	return c.stream, nil
}

func (c *fakeNibEventClient) topics() [][]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][]string(nil), c.seen...)
}

type fakeNibEventStream struct {
	events chan nibclient.WSEvent
	closed chan struct{}
	once   sync.Once
}

func newFakeNibEventStream() *fakeNibEventStream {
	return &fakeNibEventStream{events: make(chan nibclient.WSEvent, 8), closed: make(chan struct{})}
}

func (s *fakeNibEventStream) Next(ctx context.Context) (nibclient.WSEvent, error) {
	select {
	case event := <-s.events:
		return event, nil
	case <-ctx.Done():
		return nibclient.WSEvent{}, ctx.Err()
	case <-s.closed:
		return nibclient.WSEvent{}, io.EOF
	}
}

func (s *fakeNibEventStream) Close() error {
	s.once.Do(func() { close(s.closed) })
	return nil
}
