package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dapr/go-sdk/service/common"
	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sidecarTestToken = "sidecar-rest-test-token"

// sidecarTestBackend is the minimal Backend used by the sidecar control-plane tests. Everything the
// sidecar routes never touch is left to the embedded nil interface so an accidental call panics
// instead of silently succeeding.
type sidecarTestBackend struct {
	Backend

	mu sync.Mutex

	runState     *run.GetRunStateResp
	runStateErr  error
	nodeState    *node.GetNodeStateResp
	nodeStateErr error

	askResp   daemon.SidecarAskResponse
	askErr    error
	getResp   daemon.SidecarGetResponse
	getErr    error
	resetResp daemon.SidecarResetResponse
	resetErr  error

	askAppIDs   []string
	askCalls    []daemon.SidecarAskRequest
	getAppIDs   []string
	getCalls    []daemon.SidecarGetRequest
	resetAppIDs []string
	resetCalls  []daemon.SidecarResetRequest

	nodeStateCalls int
}

func (b *sidecarTestBackend) GetRunState(_ context.Context, runID string) (*run.GetRunStateResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.runStateErr != nil {
		return nil, b.runStateErr
	}
	if b.runState == nil {
		return nil, errors.Join(run.ErrRunNotFound, errors.New(runID))
	}
	return b.runState, nil
}

func (b *sidecarTestBackend) GetNodeState(_ context.Context, runID, nodeAddr string) (*node.GetNodeStateResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nodeStateCalls++
	if b.nodeStateErr != nil {
		return nil, b.nodeStateErr
	}
	if b.nodeState == nil {
		return nil, errors.Join(run.ErrNodeNotFound, errors.New(nodeAddr))
	}
	return b.nodeState, nil
}

func (b *sidecarTestBackend) SidecarAsk(_ context.Context, workerAppID string, req daemon.SidecarAskRequest) (daemon.SidecarAskResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.askAppIDs = append(b.askAppIDs, workerAppID)
	b.askCalls = append(b.askCalls, req)
	return b.askResp, b.askErr
}

func (b *sidecarTestBackend) SidecarGet(_ context.Context, workerAppID string, req daemon.SidecarGetRequest) (daemon.SidecarGetResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.getAppIDs = append(b.getAppIDs, workerAppID)
	b.getCalls = append(b.getCalls, req)
	return b.getResp, b.getErr
}

func (b *sidecarTestBackend) SidecarReset(_ context.Context, workerAppID string, req daemon.SidecarResetRequest) (daemon.SidecarResetResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.resetAppIDs = append(b.resetAppIDs, workerAppID)
	b.resetCalls = append(b.resetCalls, req)
	return b.resetResp, b.resetErr
}

func (b *sidecarTestBackend) nodeStateReads() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.nodeStateCalls
}

// seeds one RUNNING worker node plus one merge host of the same run.
func newSidecarRoutingBackend() *sidecarTestBackend {
	return &sidecarTestBackend{
		runState: &run.GetRunStateResp{
			RunID:     "run-1",
			Namespace: "default",
			Status:    run.RunStatusRunning,
			Nodes: []run.NodeRunSummary{
				{Address: "worker.a", CanonicalAddress: "worker.a", Kind: "worker", Status: node.StatusRunning, CurrentEpoch: 3},
				{Address: "merge.main", CanonicalAddress: "merge.main", Kind: "merge", Status: node.StatusRunning, CurrentEpoch: 1},
			},
		},
		nodeState: &node.GetNodeStateResp{
			RunID:        "run-1",
			NodeAddr:     "worker.a",
			Status:       node.StatusRunning,
			WorkerAppID:  "worker-app-7",
			CurrentEpoch: 3,
		},
	}
}

func newSidecarHTTPServer(t *testing.T, backend *sidecarTestBackend) *httptest.Server {
	t.Helper()
	srv, err := New(Config{PublicAddr: "127.0.0.1:0", APIToken: sidecarTestToken, Backend: backend})
	require.NoError(t, err)
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(ts.Close)
	return ts
}

func sidecarRequest(t *testing.T, ts *httptest.Server, method, path, body string) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, ts.URL+path, reader)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+sidecarTestToken)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

func decodeBody(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out), string(raw))
	return out
}

const workerSidecarPath = "/api/v1/runs/run-1/nodes/worker.a/sidecar-ask"

// TestSidecarAskAcceptsRunningWorker pins the 202 envelope and the exact request forwarded to the
// owning worker daemon.
func TestSidecarAskAcceptsRunningWorker(t *testing.T) {
	backend := newSidecarRoutingBackend()
	backend.askResp = daemon.SidecarAskResponse{
		TurnID:           "sturn-1",
		SidecarSessionID: "side-1",
		SourceRole:       "qc",
		SourceSessionID:  "src-1",
	}
	ts := newSidecarHTTPServer(t, backend)

	resp := sidecarRequest(t, ts, http.MethodPost, workerSidecarPath,
		`{"question":"  what changed?  ","session_role":"QC","reset":true}`)
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	body := decodeBody(t, resp)

	assert.Equal(t, "sturn-1", body["turn_id"])
	assert.Equal(t, "side-1", body["sidecar_session_id"])
	assert.Equal(t, "qc", body["source_role"])
	assert.Equal(t, "src-1", body["source_session_id"])
	assert.NotContains(t, body, "error_code")

	require.Len(t, backend.askCalls, 1)
	assert.Equal(t, "worker-app-7", backend.askAppIDs[0])
	assert.Equal(t, daemon.SidecarAskRequest{
		RunID:       "run-1",
		NodeAddr:    "worker.a",
		Epoch:       3,
		Question:    "what changed?",
		SessionRole: "qc",
		Reset:       true,
	}, backend.askCalls[0])
}

// TestSidecarAskDefaultsRoleToActive pins that an omitted role travels as an empty role so the
// worker can resolve the node's active phase.
func TestSidecarAskDefaultsRoleToActive(t *testing.T) {
	backend := newSidecarRoutingBackend()
	backend.askResp = daemon.SidecarAskResponse{TurnID: "sturn-1"}
	ts := newSidecarHTTPServer(t, backend)

	resp := sidecarRequest(t, ts, http.MethodPost, workerSidecarPath, `{"question":"status?"}`)
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())

	require.Len(t, backend.askCalls, 1)
	assert.Empty(t, backend.askCalls[0].SessionRole)
	assert.Equal(t, "status?", backend.askCalls[0].Question)
	assert.False(t, backend.askCalls[0].Reset)
}

// TestSidecarAskValidationErrors pins the 400 contract for a malformed body, a blank question and an
// unknown session role. No worker RPC may be issued on any of them.
func TestSidecarAskValidationErrors(t *testing.T) {
	cases := map[string]string{
		"malformed json":   `{"question":`,
		"blank question":   `{"question":"   "}`,
		"missing question": `{}`,
		"unknown role":     `{"question":"hi","session_role":"reviewer"}`,
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			backend := newSidecarRoutingBackend()
			ts := newSidecarHTTPServer(t, backend)

			resp := sidecarRequest(t, ts, http.MethodPost, workerSidecarPath, payload)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			body := decodeBody(t, resp)
			assert.Equal(t, "INVALID_ARGUMENT", body["code"])
			assert.NotEmpty(t, body["error"])
			assert.Empty(t, backend.askCalls, "a rejected request must never reach the worker")
		})
	}
}

// TestSidecarAskResolutionErrors pins the frozen 404/409/422 mapping of the resolution chain.
func TestSidecarAskResolutionErrors(t *testing.T) {
	t.Run("run not found", func(t *testing.T) {
		backend := &sidecarTestBackend{runStateErr: errors.Join(run.ErrRunNotFound, errors.New("run-missing"))}
		ts := newSidecarHTTPServer(t, backend)
		resp := sidecarRequest(t, ts, http.MethodPost, "/api/v1/runs/run-missing/nodes/worker.a/sidecar-ask", `{"question":"hi"}`)
		require.Equal(t, http.StatusNotFound, resp.StatusCode)
		assert.Equal(t, "RUN_NOT_FOUND", decodeBody(t, resp)["code"])
	})

	t.Run("node not found", func(t *testing.T) {
		backend := newSidecarRoutingBackend()
		ts := newSidecarHTTPServer(t, backend)
		resp := sidecarRequest(t, ts, http.MethodPost, "/api/v1/runs/run-1/nodes/worker.ghost/sidecar-ask", `{"question":"hi"}`)
		require.Equal(t, http.StatusNotFound, resp.StatusCode)
		assert.Equal(t, "NODE_NOT_FOUND", decodeBody(t, resp)["code"])
	})

	t.Run("node actor read failure is a worker outage", func(t *testing.T) {
		backend := newSidecarRoutingBackend()
		backend.nodeStateErr = errors.New("dapr: remote actor unreachable")
		ts := newSidecarHTTPServer(t, backend)
		resp := sidecarRequest(t, ts, http.MethodPost, workerSidecarPath, `{"question":"hi"}`)
		require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
		assert.Equal(t, "WORKER_UNAVAILABLE", decodeBody(t, resp)["code"])
	})

	livenessCases := map[string]*node.GetNodeStateResp{
		"not running":      {RunID: "run-1", NodeAddr: "worker.a", Status: node.StatusSucceeded, WorkerAppID: "worker-app-7", CurrentEpoch: 3},
		"no worker app id": {RunID: "run-1", NodeAddr: "worker.a", Status: node.StatusRunning, CurrentEpoch: 3},
		"zero epoch":       {RunID: "run-1", NodeAddr: "worker.a", Status: node.StatusRunning, WorkerAppID: "worker-app-7"},
	}
	for name, state := range livenessCases {
		t.Run(name, func(t *testing.T) {
			backend := newSidecarRoutingBackend()
			backend.nodeState = state
			ts := newSidecarHTTPServer(t, backend)
			resp := sidecarRequest(t, ts, http.MethodPost, workerSidecarPath, `{"question":"hi"}`)
			require.Equal(t, http.StatusConflict, resp.StatusCode)
			assert.Equal(t, "NODE_NOT_RUNNING", decodeBody(t, resp)["code"])
			assert.Empty(t, backend.askCalls)
		})
	}

	t.Run("merge host is unsupported", func(t *testing.T) {
		backend := newSidecarRoutingBackend()
		ts := newSidecarHTTPServer(t, backend)
		resp := sidecarRequest(t, ts, http.MethodPost, "/api/v1/runs/run-1/nodes/merge.main/sidecar-ask", `{"question":"hi"}`)
		require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
		assert.Equal(t, "UNSUPPORTED_CAPABILITY", decodeBody(t, resp)["code"])
		assert.Zero(t, backend.nodeStateReads(), "a non-worker node must be intercepted before the NodeActor read")
	})
}

// TestSidecarBackendErrorMapping pins the worker business-code → HTTP status table and the transport
// failure fallback.
func TestSidecarBackendErrorMapping(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"invalid argument", &daemon.SidecarRPCError{Code: daemon.SidecarErrorInvalidArgument, Message: "question is required"}, http.StatusBadRequest, "INVALID_ARGUMENT"},
		{"session missing", &daemon.SidecarRPCError{Code: daemon.SidecarErrorSessionNotFound, Message: "no session"}, http.StatusNotFound, "SESSION_NOT_FOUND"},
		{"node not running", &daemon.SidecarRPCError{Code: daemon.SidecarErrorNodeNotRunning}, http.StatusConflict, "NODE_NOT_RUNNING"},
		{"busy", &daemon.SidecarRPCError{Code: daemon.SidecarErrorBusy, Message: "in flight"}, http.StatusConflict, "SIDECAR_BUSY"},
		{"unsupported", &daemon.SidecarRPCError{Code: daemon.SidecarErrorUnsupported}, http.StatusUnprocessableEntity, "UNSUPPORTED_CAPABILITY"},
		{"internal", &daemon.SidecarRPCError{Code: daemon.SidecarErrorInternal, Message: "boom"}, http.StatusServiceUnavailable, "WORKER_UNAVAILABLE"},
		{"transport", errors.New("dapr: connection refused"), http.StatusServiceUnavailable, "WORKER_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := newSidecarRoutingBackend()
			backend.askErr = tc.err
			ts := newSidecarHTTPServer(t, backend)

			resp := sidecarRequest(t, ts, http.MethodPost, workerSidecarPath, `{"question":"hi"}`)
			require.Equal(t, tc.status, resp.StatusCode)
			body := decodeBody(t, resp)
			assert.Equal(t, tc.code, body["code"])
			assert.NotEmpty(t, body["error"])
		})
	}
}

// TestSidecarGetReturnsWorkerProjection pins the capability/history projection and the epoch fence
// forwarded with the read.
func TestSidecarGetReturnsWorkerProjection(t *testing.T) {
	backend := newSidecarRoutingBackend()
	completed := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	backend.getResp = daemon.SidecarGetResponse{
		Running:    true,
		Supported:  true,
		SessionID:  "side-1",
		ActiveRole: "work",
		Roles: []daemon.SidecarSessionStatus{
			{SessionID: "src-work", Role: "work", SupportsSessionFork: true, Active: true},
			{SessionID: "src-qc", Role: "qc", SupportsSessionFork: false},
		},
		Turns: []daemon.SidecarTurnRecord{{
			TurnID:           "sturn-1",
			SidecarSessionID: "side-1",
			SourceRole:       "work",
			SourceSessionID:  "src-work",
			Question:         "what changed?",
			Answer:           "three files",
			Status:           daemon.SidecarTurnCompleted,
			StartedAt:        completed.Add(-time.Minute),
			CompletedAt:      &completed,
		}},
	}
	ts := newSidecarHTTPServer(t, backend)

	resp := sidecarRequest(t, ts, http.MethodGet, workerSidecarPath, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body := decodeBody(t, resp)

	assert.Equal(t, true, body["running"])
	assert.Equal(t, true, body["supported"])
	assert.Equal(t, "side-1", body["session_id"])
	assert.Equal(t, "work", body["active_role"])
	roles, ok := body["roles"].([]any)
	require.True(t, ok)
	require.Len(t, roles, 2)
	turns, ok := body["turns"].([]any)
	require.True(t, ok)
	require.Len(t, turns, 1)
	assert.Equal(t, "sturn-1", turns[0].(map[string]any)["turn_id"])

	require.Len(t, backend.getCalls, 1)
	assert.Equal(t, "worker-app-7", backend.getAppIDs[0])
	assert.Equal(t, daemon.SidecarGetRequest{RunID: "run-1", NodeAddr: "worker.a", Epoch: 3}, backend.getCalls[0])
}

// TestSidecarGetShortCircuitsWithoutWorkerRPC pins the optimistic-empty answers for a dead node and a
// non-worker node: neither may issue a worker RPC.
func TestSidecarGetShortCircuitsWithoutWorkerRPC(t *testing.T) {
	t.Run("node not running", func(t *testing.T) {
		backend := newSidecarRoutingBackend()
		backend.nodeState = &node.GetNodeStateResp{RunID: "run-1", NodeAddr: "worker.a", Status: node.StatusWaitingHuman, WorkerAppID: "worker-app-7", CurrentEpoch: 3}
		ts := newSidecarHTTPServer(t, backend)

		resp := sidecarRequest(t, ts, http.MethodGet, workerSidecarPath, "")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		body := decodeBody(t, resp)
		assert.Equal(t, false, body["running"])
		assert.Equal(t, false, body["supported"])
		assert.Empty(t, body["roles"])
		assert.Empty(t, body["turns"])
		assert.Empty(t, backend.getCalls)
	})

	t.Run("merge host", func(t *testing.T) {
		backend := newSidecarRoutingBackend()
		ts := newSidecarHTTPServer(t, backend)

		resp := sidecarRequest(t, ts, http.MethodGet, "/api/v1/runs/run-1/nodes/merge.main/sidecar-ask", "")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		body := decodeBody(t, resp)
		assert.Equal(t, false, body["running"])
		assert.Equal(t, false, body["supported"])
		assert.Empty(t, body["roles"])
		assert.Empty(t, backend.getCalls)
		assert.Zero(t, backend.nodeStateReads())
	})

	t.Run("worker business rejection", func(t *testing.T) {
		backend := newSidecarRoutingBackend()
		backend.getErr = &daemon.SidecarRPCError{Code: daemon.SidecarErrorNodeNotRunning}
		ts := newSidecarHTTPServer(t, backend)

		resp := sidecarRequest(t, ts, http.MethodGet, workerSidecarPath, "")
		require.Equal(t, http.StatusConflict, resp.StatusCode)
		assert.Equal(t, "NODE_NOT_RUNNING", decodeBody(t, resp)["code"])
	})
}

// TestSidecarDeleteIsIdempotent pins the closed projection on a live node, the optimistic false on a
// dead/non-worker node, and the repeat-delete behaviour.
func TestSidecarDeleteIsIdempotent(t *testing.T) {
	t.Run("live node closes once, then reports false", func(t *testing.T) {
		backend := newSidecarRoutingBackend()
		backend.resetResp = daemon.SidecarResetResponse{Closed: true}
		ts := newSidecarHTTPServer(t, backend)

		resp := sidecarRequest(t, ts, http.MethodDelete, workerSidecarPath, "")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, true, decodeBody(t, resp)["closed"])
		require.Len(t, backend.resetCalls, 1)
		assert.Equal(t, daemon.SidecarResetRequest{RunID: "run-1", NodeAddr: "worker.a", Epoch: 3}, backend.resetCalls[0])
		assert.Equal(t, "worker-app-7", backend.resetAppIDs[0])

		backend.resetResp = daemon.SidecarResetResponse{Closed: false}
		resp = sidecarRequest(t, ts, http.MethodDelete, workerSidecarPath, "")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, false, decodeBody(t, resp)["closed"])
	})

	t.Run("not running is a closed:false no-op", func(t *testing.T) {
		backend := newSidecarRoutingBackend()
		backend.nodeState = &node.GetNodeStateResp{RunID: "run-1", NodeAddr: "worker.a", Status: node.StatusFailed, WorkerAppID: "worker-app-7", CurrentEpoch: 3}
		ts := newSidecarHTTPServer(t, backend)

		resp := sidecarRequest(t, ts, http.MethodDelete, workerSidecarPath, "")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, false, decodeBody(t, resp)["closed"])
		assert.Empty(t, backend.resetCalls)
	})

	t.Run("merge host is a closed:false no-op", func(t *testing.T) {
		backend := newSidecarRoutingBackend()
		ts := newSidecarHTTPServer(t, backend)

		resp := sidecarRequest(t, ts, http.MethodDelete, "/api/v1/runs/run-1/nodes/merge.main/sidecar-ask", "")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, false, decodeBody(t, resp)["closed"])
		assert.Empty(t, backend.resetCalls)
		assert.Zero(t, backend.nodeStateReads())
	})

	t.Run("worker rejection maps to a coded conflict", func(t *testing.T) {
		backend := newSidecarRoutingBackend()
		backend.resetErr = &daemon.SidecarRPCError{Code: daemon.SidecarErrorBusy, Message: "preempting"}
		ts := newSidecarHTTPServer(t, backend)

		resp := sidecarRequest(t, ts, http.MethodDelete, workerSidecarPath, "")
		require.Equal(t, http.StatusConflict, resp.StatusCode)
		assert.Equal(t, "SIDECAR_BUSY", decodeBody(t, resp)["code"])
	})
}

func sidecarEventPayload(t *testing.T, ev daemon.SidecarEvent) []byte {
	t.Helper()
	raw, err := json.Marshal(ev)
	require.NoError(t, err)
	return raw
}

// TestSidecarEventsFanOutOnDedicatedTopic pins the WSHub mapping and the topic/run isolation.
func TestSidecarEventsFanOutOnDedicatedTopic(t *testing.T) {
	const token = "sidecar-ws-token"
	srv := &Server{cfg: Config{APIToken: token}, hub: NewWSHub(defaultWSClientBuffer)}
	defer srv.hub.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/ws", srv.handleWebSocket)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	sidecar := dialWorkerWS(t, ts.URL, token, "?topics="+daemon.SidecarEventsTopic)
	logs := dialWorkerWS(t, ts.URL, token, "?topics="+daemon.EventsTopic)
	scoped := dialWorkerWS(t, ts.URL, token, "?topics="+daemon.SidecarEventsTopic+"&run_id=run-1")
	otherRun := dialWorkerWS(t, ts.URL, token, "?topics="+daemon.SidecarEventsTopic+"&run_id=run-2")
	started := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	raw := sidecarEventPayload(t, daemon.SidecarEvent{
		RunID:            "run-1",
		NodeAddr:         "worker.a",
		Epoch:            3,
		SidecarSessionID: "side-1",
		SourceRole:       "work",
		TurnID:           "sturn-1",
		Kind:             daemon.SidecarEventTurnStarted,
		Timestamp:        started,
	})
	require.NoError(t, srv.HandlePubSubEvent(context.Background(), daemon.SidecarEventsTopic, raw))

	ev, err := sidecar.next(10 * time.Second)
	require.NoError(t, err)
	assert.Equal(t, daemon.SidecarEventsTopic, ev.Topic)
	assert.Equal(t, daemon.SidecarEventTurnStarted, ev.Type, "the sidecar kind must become the WSEvent type")
	assert.Equal(t, "run-1", ev.RunID)
	assert.Equal(t, "worker.a", ev.NodeAddr)
	assert.Equal(t, uint64(3), ev.Epoch)
	assert.Equal(t, started.UTC(), ev.Timestamp.UTC())
	assert.Contains(t, string(ev.Payload), `"turn_id":"sturn-1"`)

	ev, err = scoped.next(10 * time.Second)
	require.NoError(t, err)
	assert.Equal(t, daemon.SidecarEventTurnStarted, ev.Type)

	_, err = logs.next(300 * time.Millisecond)
	assert.ErrorIs(t, err, errWSTestTimeout, "a sofa-events subscriber must never see sidecar frames")
	_, err = otherRun.next(300 * time.Millisecond)
	assert.ErrorIs(t, err, errWSTestTimeout, "a run-scoped subscriber must not see another run's sidecar frames")
}

// TestSidecarEventFramesAreDeltaDroppableAndControlSafe pins the backpressure classification and the
// guarantee that a delta flood never disconnects a subscriber.
func TestSidecarEventFramesAreDeltaDroppableAndControlSafe(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{daemon.SidecarEventDelta, daemon.SidecarEventReasoningDelta} {
		assert.True(t, isDroppableStreamingFrame(WSEvent{Topic: daemon.SidecarEventsTopic, Type: kind}), kind)
	}
	for _, kind := range []string{
		daemon.SidecarEventTurnStarted,
		daemon.SidecarEventToolStart,
		daemon.SidecarEventToolComplete,
		daemon.SidecarEventTurnCompleted,
		daemon.SidecarEventTurnFailed,
		daemon.SidecarEventSessionClosed,
	} {
		assert.False(t, isDroppableStreamingFrame(WSEvent{Topic: daemon.SidecarEventsTopic, Type: kind}), kind)
	}
	assert.False(t, isDroppableStreamingFrame(WSEvent{Topic: daemon.EventsTopic, Type: daemon.SidecarEventDelta}),
		"the sidecar rule must not leak onto the main log topic")

	hub := NewWSHub(4)
	defer hub.Close()
	var cancelled bool
	_, frames, ok := hub.subscribe("run-1", map[string]struct{}{daemon.SidecarEventsTopic: {}}, func() { cancelled = true })
	require.True(t, ok)

	for i := 0; i < 200; i++ {
		hub.Publish(WSEvent{Topic: daemon.SidecarEventsTopic, Type: daemon.SidecarEventDelta, RunID: "run-1", Payload: json.RawMessage(`{}`)})
	}
	assert.False(t, cancelled, "a delta overflow must never kick the subscriber")
	for i := 0; i < 4; i++ {
		select {
		case raw := <-frames:
			var ev WSEvent
			require.NoError(t, json.Unmarshal(raw, &ev))
			assert.Equal(t, daemon.SidecarEventDelta, ev.Type)
		default:
			require.FailNow(t, "the buffered deltas must be readable")
		}
	}

	hub.Publish(WSEvent{Topic: daemon.SidecarEventsTopic, Type: daemon.SidecarEventTurnCompleted, RunID: "run-1", Payload: json.RawMessage(`{"text":"final"}`)})
	select {
	case raw := <-frames:
		var ev WSEvent
		require.NoError(t, json.Unmarshal(raw, &ev))
		assert.Equal(t, daemon.SidecarEventTurnCompleted, ev.Type)
		assert.Contains(t, string(ev.Payload), "final")
	case <-time.After(2 * time.Second):
		require.FailNow(t, "sidecar.turn_completed must always be delivered")
	}
	assert.False(t, cancelled)
}

// TestPubSubSubscriptionsBridgeSidecarTopic pins the Dapr subscription and the zero-journal rule.
func TestPubSubSubscriptionsBridgeSidecarTopic(t *testing.T) {
	t.Parallel()
	journal := mcpjournal.NewMemoryJournal()
	ingestor := mcpserver.NewEventIngestor(mcpserver.EventIngestorOptions{Journal: journal})
	srv := &Server{cfg: Config{}, hub: NewWSHub(defaultWSClientBuffer), mcpEvents: ingestor}
	defer srv.hub.Close()

	var sidecar *pubSubSubscription
	for _, sub := range srv.pubSubSubscriptions() {
		candidate := sub
		if candidate.topic == daemon.SidecarEventsTopic {
			sidecar = &candidate
		}
	}
	require.NotNil(t, sidecar, "the server must subscribe sofa.node.sidecar")
	assert.Equal(t, "/pubsub/sofa-node-sidecar", sidecar.route)

	_, frames, subscribed := srv.hub.subscribe("run-1", map[string]struct{}{daemon.SidecarEventsTopic: {}}, nil)
	require.True(t, subscribed)

	raw := sidecarEventPayload(t, daemon.SidecarEvent{
		RunID:    "run-1",
		NodeAddr: "worker.a",
		Epoch:    3,
		TurnID:   "sturn-1",
		Kind:     daemon.SidecarEventTurnCompleted,
		Text:     "final answer",
	})
	retry, err := sidecar.handle(context.Background(), &common.TopicEvent{RawData: raw})
	require.NoError(t, err)
	assert.False(t, retry)

	select {
	case msg := <-frames:
		var frame WSEvent
		require.NoError(t, json.Unmarshal(msg, &frame))
		assert.Equal(t, daemon.SidecarEventTurnCompleted, frame.Type)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the sidecar subscription must fan the frame out to /api/v1/ws")
	}

	assert.Zero(t, ingestor.MirrorSize(), "sidecar frames must never reach the SEP-3415 journal")
}
