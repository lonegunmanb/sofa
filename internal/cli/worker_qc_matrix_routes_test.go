package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	serverpkg "github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

func qcPostMuxRoute(t *testing.T, handler http.Handler, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(common.APITokenKey, token)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestQC215cCanonicalWorkerCallbackRoutesMux(t *testing.T) {
	wd, err := newTaskWorkerFromRuntimeOptions(workerRuntimeOptions{
		ProcessID:        "qc-worker",
		AppID:            "qc-app",
		DevMode:          true,
		AllowHostSandbox: true,
		TempDir:          t.TempDir(),
		Executors:        executor.NewBuiltinExecutor(),
		Registry:         &qcMatrixRegistry{},
		Tasks:            &nopWorkerTaskClient{},
	})
	require.NoError(t, err)
	t.Cleanup(wd.Stop)

	mux := wd.MuxWithAppToken("worker-token")
	probeBody := `{"process_id":"qc-worker","run_id":"qc-run","node_addr":"worker.a","epoch":1}`
	for _, path := range []string{"/execute_action", "/poll_trap"} {
		t.Run(strings.TrimPrefix(path, "/")+"_route_probe", func(t *testing.T) {
			rec := qcPostMuxRoute(t, mux, path, "worker-token", probeBody)
			assert.NotEqual(t, http.StatusNotFound, rec.Code, rec.Body.String())
			assert.NotEqual(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.NotContains(t, rec.Body.String(), "404 page not found")
		})
		t.Run(strings.TrimPrefix(path, "/")+"_missing_token", func(t *testing.T) {
			rec := qcPostMuxRoute(t, mux, path, "", probeBody)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		})
		t.Run(strings.TrimPrefix(path, "/")+"_process_mismatch", func(t *testing.T) {
			mismatch := `{"process_id":"other-worker","run_id":"qc-run","node_addr":"worker.a","host_node_addr":"worker.a","epoch":1,` +
				`"action":{"type":"tool","name":"echo"},"action_type":"tool","action_name":"echo"}`
			rec := qcPostMuxRoute(t, mux, path, "worker-token", mismatch)
			assert.NotEqual(t, http.StatusNotFound, rec.Code, rec.Body.String())
			assert.NotEqual(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Contains(t, strings.ToLower(rec.Body.String()), "process")
		})
	}
}

func TestQC215cCPUOnlyWorkerHasNoGPUProbe(t *testing.T) {
	assert.Nil(t, deviceHealthProbe(hostCapacityFlags{}, nil))
}

type qcCheckpointTasks struct {
	*qcArchiveTasks
	mu          sync.Mutex
	checkpoints []*task.CheckpointReq
	cpDone      chan struct{}
	cpOnce      sync.Once
}

func newQCCheckpointTasks() *qcCheckpointTasks {
	return &qcCheckpointTasks{qcArchiveTasks: newQCArchiveTasks(), cpDone: make(chan struct{})}
}

func (c *qcCheckpointTasks) Checkpoint(_ context.Context, req *task.CheckpointReq) (*task.CheckpointResp, error) {
	c.mu.Lock()
	c.checkpoints = append(c.checkpoints, req)
	c.mu.Unlock()
	c.cpOnce.Do(func() { close(c.cpDone) })
	return &task.CheckpointResp{Accepted: true}, nil
}

func (c *qcCheckpointTasks) checkpointReqs() []*task.CheckpointReq {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*task.CheckpointReq(nil), c.checkpoints...)
}

type qcCheckpointExecutor struct{}

func (*qcCheckpointExecutor) Execute(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
	if rt.Artifacts() == nil {
		return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: "nil artifacts"}, errors.New("nil artifacts")
	}
	if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{
		Seq:  1,
		Data: []byte(`{"note":"resume"}`),
	}); err != nil {
		return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: err.Error()}, err
	}
	return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
}

func TestQC215cDefaultTaskScopedCheckpointThroughProductionWorker(t *testing.T) {
	boundary := newQCPresignBoundary(t, "fixture-token")
	t.Setenv("SOFA_SERVER_ADDR", boundary.server.URL)
	t.Setenv("SOFA_API_TOKEN", "fixture-token")

	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("qc.task", &qcCheckpointExecutor{}))
	tasks := newQCCheckpointTasks()
	wd, err := newTaskWorkerFromRuntimeOptions(workerRuntimeOptions{
		ProcessID:        "qc-worker",
		AppID:            "qc-app",
		DevMode:          true,
		AllowHostSandbox: true,
		TempDir:          t.TempDir(),
		Executors:        builtin,
		Registry:         &qcMatrixRegistry{},
		Tasks:            tasks,
	})
	require.NoError(t, err)
	t.Cleanup(wd.Stop)

	req := nibworker.StartTaskReq{
		TaskID:     "qc-task",
		Generation: 1,
		Attempt:    1,
		LeaseID:    "qc-lease",
		LeaseKey:   "qc-claim",
		ProcessID:  "qc-worker",
		Spec: model.TaskSpec{
			TaskID:     "qc-task",
			Executor:   "qc.task",
			Generation: 1,
			Owner:      model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "qc-run/worker.a"},
			Payload:    json.RawMessage(`{"run_id":"qc-run","node_addr":"worker.a","epoch":1}`),
		},
	}
	raw, err := json.Marshal(req)
	require.NoError(t, err)
	rec := qcPostMuxRoute(t, wd.MuxWithAppToken("worker-token"), "/start_task", "worker-token", string(raw))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	completed := tasks.await(t)
	require.Equal(t, model.TaskStatusSucceeded, completed.Status, completed.ErrorMessage)

	select {
	case <-tasks.cpDone:
	case <-t.Context().Done():
		t.Fatal("checkpoint callback was not delivered")
	}
	cpReqs := tasks.checkpointReqs()
	require.Len(t, cpReqs, 1)
	assert.Equal(t, uint64(1), cpReqs[0].Generation)
	assert.Equal(t, uint64(1), cpReqs[0].Attempt)
	assert.Equal(t, uint64(1), cpReqs[0].CheckpointSeq)
	assert.NotEmpty(t, cpReqs[0].BlobKey)
	assert.Contains(t, string(boundary.object(cpReqs[0].BlobKey)), `"resume"`)

	dupRec := qcPostMuxRoute(t, wd.MuxWithAppToken("worker-token"), "/start_task", "worker-token", string(raw))
	require.Equal(t, http.StatusOK, dupRec.Code, dupRec.Body.String())
	assert.Len(t, tasks.checkpointReqs(), 1, "duplicate start must not re-execute checkpoint")
}

type qcExplicitArchiveExecutor struct{}

func (*qcExplicitArchiveExecutor) Execute(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
	marker := "qc215-synthetic-diagnostic-marker"
	if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{Seq: 1, Data: []byte(`{"message":"hello ` + marker + `"}`)}); err != nil {
		return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: err.Error()}, err
	}
	frame := json.RawMessage(`{"event_id":"assistant-1","kind":"assistant_message","text":"hello ` + marker + `","session_role":"worker","session_id":"qc-session"}`)
	if err := rt.Events().Emit(ctx, executor.Event{Type: "harness.assistant_message", Payload: frame}); err != nil {
		return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: err.Error()}, err
	}
	return executor.Outcome{Status: model.TaskStatusSucceeded, ArtifactRefs: []model.ArtifactRef{{
		Name: "artifact", RelPath: "dist/" + marker + "/file.txt",
	}}}, nil
}

func TestQC215cExplicitStoreArchiveAndRedaction(t *testing.T) {
	const marker = "qc215-synthetic-diagnostic-marker"
	const source = "SOFA_QC215_MARKER"
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("qc.task", &qcExplicitArchiveExecutor{}))
	tasks := newQCCheckpointTasks()
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == source {
				return marker, true
			}
			return "", false
		},
	})
	wd, err := newTaskWorkerFromRuntimeOptions(workerRuntimeOptions{
		ProcessID: "qc-worker", AppID: "qc-app", DevMode: true, AllowHostSandbox: true,
		TempDir: t.TempDir(), Executors: builtin, Registry: &qcMatrixRegistry{}, Tasks: tasks,
		BlobStore: store, SecretResolver: resolver,
	})
	require.NoError(t, err)
	t.Cleanup(wd.Stop)

	req := nibworker.StartTaskReq{
		TaskID: "qc-task", Generation: 1, Attempt: 1, LeaseID: "qc-lease", LeaseKey: "qc-claim", ProcessID: "qc-worker",
		Spec: model.TaskSpec{
			TaskID: "qc-task", Executor: "qc.task", Generation: 1,
			Owner:   model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "qc-run/worker.a"},
			Payload: json.RawMessage(`{"run_id":"qc-run","node_addr":"worker.a","epoch":1}`),
			SecretRefs: []model.SecretRef{{
				Name: "qc215-marker", Source: source, Scope: model.SecretScopeRedactOnly,
			}},
		},
	}
	raw, err := json.Marshal(req)
	require.NoError(t, err)
	mux := wd.MuxWithAppToken("worker-token")
	rec := qcPostMuxRoute(t, mux, "/start_task", "worker-token", string(raw))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	completed := tasks.await(t)
	require.Equal(t, model.TaskStatusSucceeded, completed.Status, completed.ErrorMessage)
	require.Len(t, completed.ArtifactRefs, 1)
	assert.NotContains(t, completed.ArtifactRefs[0].RelPath, marker)
	cp := tasks.checkpointReqs()
	require.Len(t, cp, 1)
	cpData, _, err := store.Get(context.Background(), cp[0].BlobKey, "")
	require.NoError(t, err)
	cpRaw, err := io.ReadAll(cpData)
	require.NoError(t, cpData.Close())
	require.NoError(t, err)
	assert.Contains(t, string(cpRaw), "hello")
	assert.NotContains(t, string(cpRaw), marker)

	ctx := context.Background()
	rc, _, err := store.Get(ctx, runner.NodeLogBlobKey("qc-run", "worker.a", 1), "")
	require.NoError(t, err)
	logRaw, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Contains(t, string(logRaw), "hello")
	assert.NotContains(t, string(logRaw), marker)
	_, _, siblingErr := store.Get(ctx, runner.NodeLogBlobKey("qc-run", "worker.b", 1), "")
	require.Error(t, siblingErr)

	dupRec := qcPostMuxRoute(t, mux, "/start_task", "worker-token", string(raw))
	require.Equal(t, http.StatusOK, dupRec.Code, dupRec.Body.String())
	assert.Len(t, tasks.checkpointReqs(), 1, "duplicate start must not re-execute")
}

func TestQC215cEmbeddedProductionMuxSidecarRoutes(t *testing.T) {
	wd, err := newTaskWorkerFromRuntimeOptions(workerRuntimeOptions{
		ProcessID:        "qc-worker",
		AppID:            "qc-app",
		DevMode:          true,
		AllowHostSandbox: true,
		TempDir:          t.TempDir(),
		Executors:        executor.NewBuiltinExecutor(),
		Registry:         &qcMatrixRegistry{},
		Tasks:            &nopWorkerTaskClient{},
	})
	require.NoError(t, err)
	t.Cleanup(wd.Stop)

	srv, err := serverpkg.New(serverpkg.Config{
		DevMode:          true,
		PublicAddr:       "127.0.0.1:0",
		InternalAddr:     "127.0.0.1:0",
		APIToken:         "public-token",
		AppAPIToken:      "worker-token",
		AllowHostSandbox: true,
	})
	require.NoError(t, err)
	require.NoError(t, mountNibWorkerHandlers(srv, wd))
	handler := srv.InternalHandler()

	askBody := `{"run_id":"qc-run","node_addr":"worker.a","epoch":1,"question":"status?"}`
	targetBody := `{"run_id":"qc-run","node_addr":"worker.a","epoch":1}`

	for _, path := range []string{"/sidecar_ask", "/sidecar_get", "/sidecar_reset"} {
		rec := qcPostMuxRoute(t, handler, path, "", askBody)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	}

	askRec := qcPostMuxRoute(t, handler, "/sidecar_ask", "worker-token", askBody)
	require.Equal(t, http.StatusOK, askRec.Code, askRec.Body.String())
	var askResp struct {
		ErrorCode string `json:"error_code"`
	}
	require.NoError(t, json.Unmarshal(askRec.Body.Bytes(), &askResp))
	assert.Equal(t, "NODE_NOT_RUNNING", askResp.ErrorCode)

	getRec := qcPostMuxRoute(t, handler, "/sidecar_get", "worker-token", targetBody)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	var getResp struct {
		Running bool `json:"running"`
	}
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &getResp))
	assert.False(t, getResp.Running)

	resetRec := qcPostMuxRoute(t, handler, "/sidecar_reset", "worker-token", targetBody)
	require.Equal(t, http.StatusOK, resetRec.Code, resetRec.Body.String())
	var resetResp struct {
		Closed bool `json:"closed"`
	}
	require.NoError(t, json.Unmarshal(resetRec.Body.Bytes(), &resetResp))
	assert.False(t, resetResp.Closed)
}
