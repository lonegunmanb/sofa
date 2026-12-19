package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

type qcSidecarSession struct {
	id          string
	started     chan struct{}
	release     chan struct{}
	startOne    sync.Once
	releaseOnce sync.Once
	closed      atomic.Bool
}

func (s *qcSidecarSession) ID() string { return s.id }

func (s *qcSidecarSession) RunTurn(ctx context.Context, _ string, onEvent func(SidecarStreamEvent)) (SidecarTurnSummary, error) {
	if onEvent != nil {
		onEvent(SidecarStreamEvent{Kind: "assistant_delta", Text: "thinking"})
	}
	s.startOne.Do(func() { close(s.started) })
	select {
	case <-s.release:
	case <-ctx.Done():
		return SidecarTurnSummary{}, ctx.Err()
	}
	return SidecarTurnSummary{TurnID: s.id, FinalContent: "final answer"}, nil
}

func (s *qcSidecarSession) releaseTurn() {
	s.releaseOnce.Do(func() { close(s.release) })
}

func (s *qcSidecarSession) Close(context.Context) error {
	s.closed.Store(true)
	s.releaseTurn()
	return nil
}

type qcSidecarOpener struct {
	mu       sync.Mutex
	opens    []SidecarOpenRecord
	sessions []*qcSidecarSession
}

func (o *qcSidecarOpener) Open(_ context.Context, rec SidecarOpenRecord) (SidecarSession, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.opens = append(o.opens, rec)
	s := &qcSidecarSession{
		id:      "sess-" + rec.Role + "-" + rec.SessionID,
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	o.sessions = append(o.sessions, s)
	return s, nil
}

func (o *qcSidecarOpener) snapshot() ([]SidecarOpenRecord, []*qcSidecarSession) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]SidecarOpenRecord(nil), o.opens...), append([]*qcSidecarSession(nil), o.sessions...)
}

func newQCWorker(t *testing.T, reg RegistryClient, tasks TaskClient, exec executor.TaskExecutor, opener SidecarOpener) *TaskWorker {
	t.Helper()
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("test.exec", exec))
	w, err := NewTaskWorker(Options{
		ProcessID: "qc-worker",
		AppID:     "qc-app",
		Executors: builtin,
		Capacity: Capacity{
			MaxConcurrency:         1,
			Arch:                   "amd64",
			TotalMilliCPU:          4000,
			AllocatableMilliCPU:    3000,
			TotalMemoryBytes:       8 << 30,
			AllocatableMemoryBytes: 6 << 30,
			AllowHostSandbox:       true,
		},
		Registry:      reg,
		Tasks:         tasks,
		SidecarOpener: opener,
	})
	require.NoError(t, err)
	return w
}

func postSidecar(t *testing.T, h http.Handler, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(common.APITokenKey, token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSidecarCallbacksIdleWireCompatibilityAndTokenFence(t *testing.T) {
	reg := &fakeRegistry{}
	tasks := &fakeTasks{}
	w := newQCWorker(t, reg, tasks, noopExec(), &qcSidecarOpener{})
	h := w.MuxWithAppToken("local-fixture-token")

	askBody := map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 1, "question": "status?"}
	askRec := postSidecar(t, h, "/sidecar_ask", "local-fixture-token", askBody)
	require.Equal(t, http.StatusOK, askRec.Code, askRec.Body.String())
	var askResp map[string]any
	require.NoError(t, json.Unmarshal(askRec.Body.Bytes(), &askResp))
	require.NotEmpty(t, askResp["error_code"])

	getRec := postSidecar(t, h, "/sidecar_get", "local-fixture-token", map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 1})
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	var getRaw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &getRaw))
	require.Equal(t, `false`, string(getRaw["running"]))
	require.Equal(t, `false`, string(getRaw["supported"]))
	require.Equal(t, `[]`, string(getRaw["roles"]))

	resetRec := postSidecar(t, h, "/sidecar_reset", "local-fixture-token", map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 1})
	require.Equal(t, http.StatusOK, resetRec.Code, resetRec.Body.String())
	var resetResp map[string]any
	require.NoError(t, json.Unmarshal(resetRec.Body.Bytes(), &resetResp))
	require.Equal(t, false, resetResp["closed"])

	unauthorized := postSidecar(t, h, "/sidecar_get", "", map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 1})
	require.Equal(t, http.StatusUnauthorized, unauthorized.Code)

	ping := postSidecar(t, h, "/ping", "local-fixture-token", map[string]any{"process_id": "other-process"})
	require.Equal(t, http.StatusConflict, ping.Code)
	pingOK := postSidecar(t, h, "/ping", "local-fixture-token", map[string]any{"process_id": "qc-worker"})
	require.Equal(t, http.StatusOK, pingOK.Code)
}

func TestSidecarCallbacksLiveForkAskGetResetAndIsolation(t *testing.T) {
	reg := &fakeRegistry{}
	tasks := &fakeTasks{}
	opener := &qcSidecarOpener{}
	taskStarted := make(chan struct{})
	taskRelease := make(chan struct{})
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		registrar, ok := rt.Sessions().(executor.SessionRegistrar)
		require.True(t, ok)
		require.NoError(t, registrar.RegisterSession(ctx, executor.SessionRegistration{
			Role:                "work",
			SessionID:           "work-session",
			SupportsSessionFork: true,
			RecordJSON:          json.RawMessage(`{"harness":"fake","provider":{"name":"fake"},"model":"fake-model"}`),
		}))
		close(taskStarted)
		<-taskRelease
		return executor.Outcome{Status: "SUCCEEDED"}, nil
	})
	w := newQCWorker(t, reg, tasks, exec, opener)
	h := w.MuxWithAppToken("app-secret")

	req := startTaskRequest("qc-worker", "task-1", "lease-1")
	req.Spec.Payload = json.RawMessage(`{"run_id":"r","node_addr":"worker.a","epoch":1}`)
	startRec := postSidecar(t, h, "/start_task", "app-secret", req)
	require.Equal(t, http.StatusOK, startRec.Code, startRec.Body.String())
	<-taskStarted

	askRec := postSidecar(t, h, "/sidecar_ask", "app-secret", map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 1, "question": "status?"})
	require.Equal(t, http.StatusOK, askRec.Code, askRec.Body.String())
	var askResp SidecarAskResponse
	require.NoError(t, json.Unmarshal(askRec.Body.Bytes(), &askResp))
	require.NotEmpty(t, askResp.TurnID)
	require.Empty(t, askResp.ErrorCode)

	_, sessions := opener.snapshot()
	require.Len(t, sessions, 1)
	<-sessions[0].started

	getRunningRec := postSidecar(t, h, "/sidecar_get", "app-secret", map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 1})
	require.Equal(t, http.StatusOK, getRunningRec.Code)
	var running SidecarGetResponse
	require.NoError(t, json.Unmarshal(getRunningRec.Body.Bytes(), &running))
	require.True(t, running.Running)
	require.True(t, running.Supported)
	require.Len(t, running.Roles, 1)
	require.Equal(t, "work", running.Roles[0].Role)
	require.Equal(t, "running", running.Turns[0].Status)

	sessions[0].releaseTurn()
	require.Eventually(t, func() bool {
		rec := postSidecar(t, h, "/sidecar_get", "app-secret", map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 1})
		var got SidecarGetResponse
		return json.Unmarshal(rec.Body.Bytes(), &got) == nil && len(got.Turns) == 1 && got.Turns[0].Status == "completed" && got.Turns[0].Answer == "final answer"
	}, 2*time.Second, 5*time.Millisecond)

	// Wrong epoch and wrong node must not see the live node's session.
	wrongEpoch := postSidecar(t, h, "/sidecar_ask", "app-secret", map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 2, "question": "status?"})
	require.Equal(t, http.StatusOK, wrongEpoch.Code)
	var epochResp SidecarAskResponse
	require.NoError(t, json.Unmarshal(wrongEpoch.Body.Bytes(), &epochResp))
	require.NotEmpty(t, epochResp.ErrorCode)
	wrongNode := postSidecar(t, h, "/sidecar_get", "app-secret", map[string]any{"run_id": "r", "node_addr": "worker.b", "epoch": 1})
	var nodeResp SidecarGetResponse
	require.NoError(t, json.Unmarshal(wrongNode.Body.Bytes(), &nodeResp))
	require.False(t, nodeResp.Running)
	require.Empty(t, nodeResp.Roles)

	resetRec := postSidecar(t, h, "/sidecar_reset", "app-secret", map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 1})
	var resetResp SidecarResetResponse
	require.NoError(t, json.Unmarshal(resetRec.Body.Bytes(), &resetResp))
	require.True(t, resetResp.Closed)

	close(taskRelease)
	require.Eventually(t, func() bool {
		rec := postSidecar(t, h, "/sidecar_get", "app-secret", map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 1})
		var got SidecarGetResponse
		return json.Unmarshal(rec.Body.Bytes(), &got) == nil && !got.Running && len(got.Roles) == 0
	}, 2*time.Second, 5*time.Millisecond)
}
