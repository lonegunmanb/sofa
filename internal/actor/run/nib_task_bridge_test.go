package run

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/plan"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type nibRecordedCall struct {
	method string
	path   string
	body   []byte
}

type nibBridgeTestServer struct {
	mu     sync.Mutex
	calls  []nibRecordedCall
	server *httptest.Server
}

func newNibBridgeTestServer(t *testing.T) *nibBridgeTestServer {
	t.Helper()
	s := &nibBridgeTestServer{}
	s.server = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.server.Close)
	return s
}

func (s *nibBridgeTestServer) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.calls = append(s.calls, nibRecordedCall{method: r.Method, path: r.URL.Path, body: body})
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/tasks":
		s.handleSubmit(w, body)
	case strings.HasSuffix(r.URL.Path, "/pause"):
		_ = json.NewEncoder(w).Encode(task.PauseTaskResp{Accepted: true, Status: model.TaskStatusPaused})
	case strings.HasSuffix(r.URL.Path, "/resume"):
		_ = json.NewEncoder(w).Encode(task.ResumeTaskResp{Accepted: true, Status: model.TaskStatusQueued})
	case strings.HasSuffix(r.URL.Path, "/cancel"):
		_ = json.NewEncoder(w).Encode(task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled})
	default:
		http.NotFound(w, r)
	}
}

func (s *nibBridgeTestServer) handleSubmit(w http.ResponseWriter, body []byte) {
	var req task.SubmitTaskReq
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	_ = json.NewEncoder(w).Encode(task.SubmitTaskResp{
		Accepted:   true,
		TaskID:     req.Spec.TaskID,
		Generation: req.Spec.Generation,
		Status:     model.TaskStatusQueued,
	})
}

func (s *nibBridgeTestServer) snapshot() []nibRecordedCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]nibRecordedCall(nil), s.calls...)
}

func (s *nibBridgeTestServer) last() nibRecordedCall {
	calls := s.snapshot()
	return calls[len(calls)-1]
}

func strPtr(s string) *string { return &s }

func TestNibTaskBridgeDeterministicTaskSpec(t *testing.T) {
	t.Parallel()
	bridge := NewNibTaskBridge(nil, nil)
	req := NibTaskRequest{
		RunID:      "run-1",
		NodeAddr:   "worker.build",
		Role:       NibTaskRoleWorker,
		Namespace:  "dev",
		Generation: 2,
		Priority:   7,
		Resources: model.ResourceRequest{
			MilliCPU:     2000,
			MemoryBytes:  4096,
			GPUCount:     1,
			Architecture: "amd64",
			Tolerations:  []string{"gpu"},
		},
		Payload:         json.RawMessage(`{"phase":"build"}`),
		TokenRef:        strPtr("GH_PAT"),
		SSHKeyRef:       strPtr("DEPLOY_KEY"),
		RequiredEnvKeys: []string{"GITHUB_TOKEN"},
	}
	first, err := bridge.BuildTaskSpec(req)
	require.NoError(t, err)
	second, err := bridge.BuildTaskSpec(req)
	require.NoError(t, err)

	assert.Equal(t, first.TaskID, second.TaskID)
	assert.Equal(t, first, second)
	assert.Equal(t, nibTaskID("run-1", "worker.build", NibTaskRoleWorker, 2), first.TaskID)
	assert.Equal(t, model.TaskID(first.Owner, 2), first.TaskID)
	assert.Equal(t, "sofa.worker.v1", first.Executor)
	assert.Equal(t, req.Resources, first.Resources)
	assert.JSONEq(t, `{"phase":"build"}`, string(first.Payload))
	require.Len(t, first.SecretRefs, 3)
	assert.Equal(t, []string{"GH_PAT", "DEPLOY_KEY", "GITHUB_TOKEN"}, []string{
		first.SecretRefs[0].Source, first.SecretRefs[1].Source, first.SecretRefs[2].Source,
	})
	for _, ref := range first.SecretRefs {
		assert.NotEmpty(t, ref.Name)
		assert.NotEmpty(t, ref.Source)
		assert.NotEmpty(t, ref.Scope)
	}
	raw, err := json.Marshal(first)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "ghp_")
	assert.NotContains(t, string(raw), "BEGIN PRIVATE KEY")

	qcReq := req
	qcReq.Role = NibTaskRoleQC
	qc, err := bridge.BuildTaskSpec(qcReq)
	require.NoError(t, err)
	assert.NotEqual(t, first.TaskID, qc.TaskID)
	assert.True(t, strings.HasSuffix(qc.Owner.SubID, ":qc"))
}

func TestNibTaskBridgeRejectsInlinePlaintextSecret(t *testing.T) {
	t.Parallel()
	bridge := NewNibTaskBridge(nil, nil)
	_, err := bridge.BuildTaskSpec(NibTaskRequest{
		RunID:      "run-1",
		NodeAddr:   "worker.build",
		Generation: 1,
		TokenRef:   strPtr("ghp_rawsecret123456"),
	})
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNibResumeFenceInvalid)
	assert.Contains(t, err.Error(), "secret ref")
}

func TestNibTaskBridgeBuildWorkerTaskSpecFenceAndSecrets(t *testing.T) {
	t.Parallel()
	bridge := NewNibTaskBridge(nil, nil)
	workerRaw, err := json.Marshal(workerspec.Config{
		UpstreamURL: "https://example.test/repo.git",
		Tolerations: []string{"gpu"},
	})
	require.NoError(t, err)
	req := &StartOrResumeReq{
		RunID:           "run-9",
		NodeAddr:        "worker.qc",
		Namespace:       "dev",
		RepoURL:         "https://example.test/repo.git",
		TokenRef:        strPtr("GH_PAT"),
		SSHKeyRef:       strPtr("DEPLOY_KEY"),
		RequiredEnvKeys: []string{"GITHUB_TOKEN"},
		Worker:          workerRaw,
		SystemPrompt:    "system",
		Prompt:          "do work",
	}
	spec, err := bridge.BuildWorkerTaskSpec(3, 2, req)
	require.NoError(t, err)
	assert.Equal(t, nibTaskID("run-9", "worker.qc", NibTaskRoleWorker, 3), spec.TaskID)
	assert.Equal(t, "sofa.worker.v1", spec.Executor)
	assert.Equal(t, uint64(3), spec.Generation)
	assert.Equal(t, "sofa.node", spec.Owner.Kind)
	assert.Equal(t, "run-9", spec.Owner.ID)
	assert.Contains(t, spec.Resources.Tolerations, "gpu")
	payload, err := runnerDecodePayload(spec.Payload)
	require.NoError(t, err)
	assert.Equal(t, spec.TaskID, payload.TaskID)
	assert.Equal(t, uint64(3), payload.Generation)
	assert.Equal(t, "run-9", payload.RunID)
	assert.Equal(t, "worker.qc", payload.NodeAddr)
	assert.Equal(t, uint64(2), payload.Epoch)
	assert.NotContains(t, string(spec.Payload), "ghp_")
}

type decodedNibPayload struct {
	TaskID     string
	Generation uint64
	RunID      string
	NodeAddr   string
	Epoch      uint64
}

func runnerDecodePayload(raw []byte) (decodedNibPayload, error) {
	var wire struct {
		Fence struct {
			TaskID     string `json:"task_id"`
			Generation uint64 `json:"generation"`
		} `json:"fence"`
		RunID    string `json:"run_id"`
		NodeAddr string `json:"node_addr"`
		Epoch    uint64 `json:"epoch"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return decodedNibPayload{}, err
	}
	return decodedNibPayload{
		TaskID:     wire.Fence.TaskID,
		Generation: wire.Fence.Generation,
		RunID:      wire.RunID,
		NodeAddr:   wire.NodeAddr,
		Epoch:      wire.Epoch,
	}, nil
}

func TestNibTaskBridgeResumeTwoKeyFence(t *testing.T) {
	t.Parallel()
	srv := newNibBridgeTestServer(t)
	bridge := NewNibTaskBridge(nibclient.New(srv.server.URL, ""), func() time.Time {
		return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	})
	ctx := context.Background()
	base := NibResumeRequest{
		TaskID:                "task-1",
		Generation:            1,
		AppliedControlVersion: 1,
		ControlVersion:        2,
		RequireDecision:       true,
		PendingDecisionID:     "card-7",
		DecisionID:            "card-7",
	}

	stale := base
	stale.ControlVersion = 1
	_, err := bridge.Resume(ctx, stale)
	require.ErrorIs(t, err, ErrNibResumeFenceInvalid)

	missing := base
	missing.DecisionID = ""
	_, err = bridge.Resume(ctx, missing)
	require.ErrorIs(t, err, ErrNibResumeFenceInvalid)

	mismatch := base
	mismatch.DecisionID = "card-other"
	_, err = bridge.Resume(ctx, mismatch)
	require.ErrorIs(t, err, ErrNibResumeFenceInvalid)
	assert.Empty(t, srv.snapshot(), "rejected resumes must never reach the HTTP layer")

	resp, err := bridge.Resume(ctx, base)
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	calls := srv.snapshot()
	require.Len(t, calls, 1)
	assert.Equal(t, "/api/v1/tasks/task-1/resume", calls[0].path)
	var sent task.ResumeTaskReq
	require.NoError(t, json.Unmarshal(calls[0].body, &sent))
	assert.Equal(t, uint64(2), sent.ControlVersion)
	assert.Equal(t, "card-7", sent.DecisionID)
	assert.Equal(t, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), sent.ResumedAt)
}

func TestNibTaskBridgeRunActorDispatchAndControl(t *testing.T) {
	t.Parallel()
	srv := newNibBridgeTestServer(t)
	client := nibclient.New(srv.server.URL, "")
	runID := "run-nib-control"
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID:  runID,
		Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			"worker.w1": {
				Address:          "worker.w1",
				CanonicalAddress: "worker.w1",
				Kind:             "worker",
				Status:           StatusPending,
				CurrentEpoch:     1,
				TaskID:           nibTaskID(runID, "worker.w1", NibTaskRoleWorker, 1),
				Generation:       1,
			},
		},
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{NibClient: client})
	ctx := context.Background()
	workerRaw, err := json.Marshal(workerspec.Config{UpstreamURL: "https://example.test/repo.git"})
	require.NoError(t, err)
	act := dispatchNodeAction{
		canonAddr:      "worker.w1",
		taskID:         nibTaskID(runID, "worker.w1", NibTaskRoleWorker, 1),
		generation:     1,
		controlVersion: 0,
		epoch:          1,
		req: &StartOrResumeReq{
			RunID:     runID,
			NodeAddr:  "worker.w1",
			Namespace: "dev",
			RepoURL:   "https://example.test/repo.git",
			TokenRef:  strPtr("GH_PAT"),
			Worker:    workerRaw,
		},
	}

	out := a.startOrResumeNode(ctx, runID, act)
	require.NoError(t, out.err)
	require.NotNil(t, out.resp)
	assert.True(t, out.resp.Accepted)
	wantTaskID := nibTaskID(runID, "worker.w1", NibTaskRoleWorker, 1)
	assert.Equal(t, wantTaskID, out.taskID)
	require.NoError(t, a.foldAndSave(t, ctx, act, out))

	require.NoError(t, a.pauseNibTasks(ctx, a.nibBridge(), []string{"worker.w1"}, false, 0, "manual"))
	assert.True(t, strings.HasSuffix(srv.last().path, "/pause"))
	require.NoError(t, a.resumeNibTasks(ctx, a.nibBridge()))
	require.NoError(t, a.pauseNibTasks(ctx, a.nibBridge(), []string{"worker.w1"}, true, 0, "pause_immediate"))
	assert.True(t, strings.HasSuffix(srv.last().path, "/cancel"))

	require.NoError(t, a.mutateNode(ctx, "worker.w1", func(rec *nodeStateRecord) {
		rec.TaskID = nibTaskID(runID, "worker.w1", NibTaskRoleWorker, rec.Generation)
		rec.Status = StatusWaitingHuman
		rec.PendingDecisionID = "card-9"
		rec.DecisionAnswered = true
		rec.ControlVersion = 0
	}))
	require.NoError(t, a.resumeNibTasks(ctx, a.nibBridge()))
	last := srv.last()
	assert.True(t, strings.HasSuffix(last.path, "/resume"))
	var resumed task.ResumeTaskReq
	require.NoError(t, json.Unmarshal(last.body, &resumed))
	assert.Equal(t, uint64(1), resumed.ControlVersion)
	assert.Equal(t, "card-9", resumed.DecisionID)
	cur, ok, err := a.loadStateLocked(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, StatusQueuedSlot, cur.Nodes["worker.w1"].Status)
	assert.Equal(t, uint64(1), cur.Nodes["worker.w1"].ControlVersion)
	assert.Empty(t, cur.Nodes["worker.w1"].PendingDecisionID)
	assert.False(t, cur.Nodes["worker.w1"].DecisionAnswered)

	require.NoError(t, a.cancelNibTasksForDelete(ctx, a.nibBridge(), []string{"worker.w1"}))
	assert.True(t, strings.HasSuffix(srv.last().path, "/cancel"))
	cur, _, _ = a.loadStateLocked(ctx)
	assert.Equal(t, uint64(2), cur.Nodes["worker.w1"].ControlVersion)
}

func (a *RunActor) foldAndSave(t *testing.T, ctx context.Context, act dispatchNodeAction, out dispatchCallOutcome) error {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil {
		return err
	}
	if !ok {
		t.Fatalf("run state missing")
	}
	_ = foldDispatchOutcomeLocked(&cur, act, out)
	return a.saveStateLocked(ctx, cur)
}

func (a *RunActor) mutateNode(ctx context.Context, canon string, fn func(*nodeStateRecord)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return ErrRunNotFound
	}
	if rec := cur.Nodes[canon]; rec != nil {
		fn(rec)
	}
	return a.saveStateLocked(ctx, cur)
}

func TestNibTaskBridgeWorkerDeathNoUpperRedispatch(t *testing.T) {
	t.Parallel()
	_, hasHandler := reflect.TypeOf((*RunActor)(nil)).MethodByName("OnWorkerDead")
	assert.False(t, hasHandler, "RunActor must not expose an OnWorkerDead redispatch handler")

	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		// Slice 215b relocated the pure NodeActor DTOs (OnWorkerDeadResp and the typed
		// ClientStub field) into this package. Those declarations are not RunActor hooks.
		if name == "node_types.go" || name == "node_client_stub.go" {
			continue
		}
		raw, readErr := os.ReadFile(filepath.Join(".", name))
		require.NoError(t, readErr)
		assert.NotContains(t, string(raw), "OnWorkerDead", "production file %s must not hook OnWorkerDead", name)
	}

	srv := newNibBridgeTestServer(t)
	client := nibclient.New(srv.server.URL, "")
	bridge := NewNibTaskBridge(client, nil)
	workerRaw, err := json.Marshal(workerspec.Config{UpstreamURL: "https://example.test/repo.git"})
	require.NoError(t, err)
	req := &StartOrResumeReq{RunID: "run-dead", NodeAddr: "worker.w1", Worker: workerRaw}
	resp, taskID, err := bridge.DispatchWorker(context.Background(), 1, 1, req)
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	assert.Equal(t, nibTaskID("run-dead", "worker.w1", NibTaskRoleWorker, 1), taskID)
	assert.Len(t, srv.snapshot(), 1, "one dispatch is exactly one SubmitTask call")

	// A failed task state is surfaced as failed generation state; it never triggers another SubmitTask.
	start := nibSubmitRespToStartResp(&task.SubmitTaskResp{
		Accepted: true,
		TaskID:   taskID,
		Status:   model.TaskStatusFailed,
		Reason:   "worker_dead",
	}, 1)
	assert.Equal(t, StatusFailed, start.Status)
	assert.Len(t, srv.snapshot(), 1)
}

func TestNibTaskBridgePreservesQueuedPreRunningStatus(t *testing.T) {
	t.Parallel()
	for _, status := range []model.TaskStatus{
		model.TaskStatusQueued,
		model.TaskStatusClaiming,
		model.TaskStatusLaunching,
	} {
		resp := nibSubmitRespToStartResp(&task.SubmitTaskResp{
			Accepted: true,
			Status:   status,
		}, 1)
		require.NotNil(t, resp)
		assert.Equal(t, StatusQueuedSlot, resp.Status, "status %s must remain active", status)
	}
}

func TestSlice304NibTaskBridgeExecutorReferences(t *testing.T) {
	t.Parallel()
	for _, versioned := range []bool{false, true} {
		name := "static executor with no lock"
		if versioned {
			name = "locked executor and git credential helper"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want := slice304TaskExecutorRef()
			require.NoError(t, want.Validate())
			call := slice304DispatchWorker(t, versioned, want)
			var submitted task.SubmitTaskReq
			require.NoError(t, json.Unmarshal(call.body, &submitted))
			require.Equal(t, uint64(3), submitted.Spec.Generation)
			require.Equal(t, "run-slice-304", submitted.Spec.Owner.ID)
			if !versioned {
				require.Equal(t, "sofa.worker.v1", submitted.Spec.Executor)
				require.Nil(t, submitted.Spec.ExecutorRef)
				require.Empty(t, submitted.Spec.HostHelperRefs)
				require.NotContains(t, string(call.body), `"executor_ref"`)
				require.NotContains(t, string(call.body), `"host_helper_refs"`)
				return
			}
			require.NotNil(t, submitted.Spec.ExecutorRef)
			require.Equal(t, want, *submitted.Spec.ExecutorRef)
			require.Equal(t, map[string]model.PluginRef{"git-credential": want}, submitted.Spec.HostHelperRefs)
			require.NoError(t, submitted.Spec.Validate())
		})
	}
}

func slice304DispatchWorker(t *testing.T, versioned bool, locked model.PluginRef) nibRecordedCall {
	t.Helper()
	// Drive the actual dispatch DTO and bridge. Never seed references on the outgoing TaskSpec.
	request := map[string]any{
		"run_id": "run-slice-304", "node_addr": "worker.build", "namespace": "sofa",
		"repo_url": "https://example.invalid/repo.git", "worker": map[string]any{},
	}
	if versioned {
		request["executor_ref"] = locked
	}
	data, err := json.Marshal(request)
	require.NoError(t, err)
	var req StartOrResumeReq
	require.NoError(t, json.Unmarshal(data, &req))
	srv := newNibBridgeTestServer(t)
	bridge := NewNibTaskBridge(nibclient.New(srv.server.URL, ""), func() time.Time {
		return time.Unix(1000, 0).UTC()
	})
	resp, id, err := bridge.DispatchWorker(t.Context(), 3, 2, &req)
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	require.Equal(t, id, resp.TaskID)
	calls := srv.snapshot()
	require.Len(t, calls, 1)
	require.Equal(t, http.MethodPost, calls[0].method)
	require.Equal(t, "/api/v1/tasks", calls[0].path)
	return calls[0]
}

func slice304TaskExecutorRef() model.PluginRef {
	ref := model.PluginRef{
		Source: "github.com/lonegunmanb/sofa-executor", Version: "0.1.7", Assets: make(map[string]model.PluginAsset),
	}
	for i, platform := range []string{"linux_amd64", "linux_arm64", "darwin_arm64", "windows_amd64"} {
		name := "sofa-executor"
		if platform == "windows_amd64" {
			name += ".exe"
		}
		ref.Assets[platform] = model.PluginAsset{
			SHA256: strings.Repeat(string(rune('a'+i)), 64),
			URL:    "https://releases.example.invalid/" + platform + ".zip", BinaryName: name,
		}
	}
	return ref
}

func TestQC304RunDispatchReadsArchivePin(t *testing.T) {
	t.Run("versioned archive pins executor and git-credential", func(t *testing.T) {
		const runID = "run-qc304"
		dir := t.TempDir()
		hcl := `sofa {
   required_executors {
     sofa = { source = "github.com/lonegunmanb/sofa-executor", version = "~> 0.1.0" }
   }
 }`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "workflow.sofa.hcl"), []byte(hcl), 0600))
		want := slice304TaskExecutorRef()
		lock, err := json.Marshal(map[string]any{"format_version": 1, "executors": map[string]model.PluginRef{"sofa": want}})
		require.NoError(t, err)
		p, err := plan.New(plan.Args{BundlePath: "config"})
		require.NoError(t, err)
		archive := filepath.Join(t.TempDir(), "plan.sofaplan")
		require.NoError(t, plan.SaveArchive(archive, p, plan.ArchiveSource{ConfigDir: dir, ExecutorLock: lock}))
		raw, err := os.ReadFile(archive)
		require.NoError(t, err)
		loaded, err := plan.LoadArchive(archive, t.TempDir(), plan.LoadArchiveOptions{})
		require.NoError(t, err)
		require.NotEmpty(t, loaded.ExecutorLock)
		srv := newNibBridgeTestServer(t)
		a := newProbeRunActor(t, runID, newProbeStateManager(), RunOptions{NibClient: nibclient.New(srv.server.URL, "")})
		a.cachedArchive = loaded
		st := persistedRunState{RunID: runID, PlanBlobKey: "runs/run-qc304/plan/plan.sofaplan", PlanSHA256: fmt.Sprintf("%x", sha256.Sum256(raw))}
		rec := nodeStateRecord{CanonicalAddress: "worker.w1", CurrentEpoch: 1}
		act := a.newWorkerDispatchAction(&st, loaded.Plan, &rec, []byte(`{}`), "", "", false, false, "https://example.invalid/repo.git", "", "", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
		out := a.startOrResumeNode(t.Context(), runID, act)
		require.NoError(t, out.err)
		call := srv.last()
		require.Equal(t, "/api/v1/tasks", call.path)
		var req task.SubmitTaskReq
		require.NoError(t, json.Unmarshal(call.body, &req))
		require.Equal(t, &want, req.Spec.ExecutorRef)
		require.Equal(t, want, req.Spec.HostHelperRefs["git-credential"])
	})
	t.Run("unversioned archive leaves executor and helper absent", func(t *testing.T) {
		const runID = "run-qc304-legacy"
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "workflow.sofa.hcl"),
			[]byte(`output "status" { value = "ready" }`), 0600))
		p, err := plan.New(plan.Args{BundlePath: "config"})
		require.NoError(t, err)
		archive := filepath.Join(t.TempDir(), "legacy.sofaplan")
		require.NoError(t, plan.SaveArchive(archive, p, plan.ArchiveSource{ConfigDir: dir}))
		raw, err := os.ReadFile(archive)
		require.NoError(t, err)
		loaded, err := plan.LoadArchive(archive, t.TempDir(), plan.LoadArchiveOptions{})
		require.NoError(t, err)
		require.Empty(t, loaded.ExecutorLock)
		srv := newNibBridgeTestServer(t)
		a := newProbeRunActor(t, runID, newProbeStateManager(), RunOptions{NibClient: nibclient.New(srv.server.URL, "")})
		a.cachedArchive = loaded
		st := persistedRunState{RunID: runID, PlanBlobKey: "runs/run-qc304-legacy/plan/plan.sofaplan", PlanSHA256: fmt.Sprintf("%x", sha256.Sum256(raw))}
		rec := nodeStateRecord{CanonicalAddress: "worker.w1", CurrentEpoch: 1}
		act := a.newWorkerDispatchAction(&st, loaded.Plan, &rec, []byte(`{}`), "", "", false, false, "https://example.invalid/repo.git", "", "", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
		out := a.startOrResumeNode(t.Context(), runID, act)
		require.NoError(t, out.err)
		call := srv.last()
		require.Equal(t, "/api/v1/tasks", call.path)
		var req task.SubmitTaskReq
		require.NoError(t, json.Unmarshal(call.body, &req))
		require.Equal(t, "sofa.worker.v1", req.Spec.Executor)
		require.Nil(t, req.Spec.ExecutorRef)
		_, hasGitCredential := req.Spec.HostHelperRefs["git-credential"]
		require.False(t, hasGitCredential)
		require.NotContains(t, string(call.body), `"executor_ref"`)
		require.NotContains(t, string(call.body), `"host_helper_refs"`)
	})
}

func TestQC304MissingArchiveMetadataPreservesStaticExecutor(t *testing.T) {
	const runID = "run-qc304-missing"
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "workflow.sofa.hcl"),
		[]byte(`output "status" { value = "ready" }`), 0600))
	p, err := plan.New(plan.Args{BundlePath: "config"})
	require.NoError(t, err)
	archive := filepath.Join(t.TempDir(), "legacy.sofaplan")
	require.NoError(t, plan.SaveArchive(archive, p, plan.ArchiveSource{ConfigDir: dir}))
	raw, err := os.ReadFile(archive)
	require.NoError(t, err)
	loaded, err := plan.LoadArchive(archive, t.TempDir(), plan.LoadArchiveOptions{})
	require.NoError(t, err)
	srv := newNibBridgeTestServer(t)
	a := newProbeRunActor(t, runID, newProbeStateManager(), RunOptions{NibClient: nibclient.New(srv.server.URL, "")})
	a.cachedArchive = loaded
	// An unknown digest must not inherit a pin from another archive or panic.
	st := persistedRunState{
		RunID: runID, PlanBlobKey: "runs/run-qc304-missing/plan/plan.sofaplan",
		PlanSHA256: fmt.Sprintf("%x", sha256.Sum256(append(raw, 0x00))),
	}
	rec := nodeStateRecord{CanonicalAddress: "worker.w1", CurrentEpoch: 1}
	act := a.newWorkerDispatchAction(&st, loaded.Plan, &rec, []byte(`{}`), "", "", false, false, "https://example.invalid/repo.git", "", "", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	out := a.startOrResumeNode(t.Context(), runID, act)
	require.NoError(t, out.err)
	var req task.SubmitTaskReq
	require.NoError(t, json.Unmarshal(srv.last().body, &req))
	require.Nil(t, req.Spec.ExecutorRef)
	require.NotContains(t, req.Spec.HostHelperRefs, "git-credential")
}

func TestR2ExecutorPinSurvivesUnrelatedArchiveLoads(t *testing.T) {
	const churnLoads = 4096
	versionedDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(versionedDir, "workflow.sofa.hcl"), []byte(`sofa {
  required_executors {
    sofa = { source = "github.com/lonegunmanb/sofa-executor", version = "~> 0.1.0" }
  }
}`), 0600))
	want := slice304TaskExecutorRef()
	lock, err := json.Marshal(plan.ExecutorLock{
		FormatVersion: 1,
		Executors:     map[string]model.PluginRef{"sofa": want},
	})
	require.NoError(t, err)
	versionedPlan, err := plan.New(plan.Args{BundlePath: "config"})
	require.NoError(t, err)
	versionedArchive := filepath.Join(t.TempDir(), "versioned.sofaplan")
	require.NoError(t, plan.SaveArchive(versionedArchive, versionedPlan,
		plan.ArchiveSource{ConfigDir: versionedDir, ExecutorLock: lock}))
	versionedRaw, err := os.ReadFile(versionedArchive)
	require.NoError(t, err)
	versionedLoaded, err := plan.LoadArchive(versionedArchive, t.TempDir(), plan.LoadArchiveOptions{})
	require.NoError(t, err)

	legacyDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(legacyDir, "workflow.sofa.hcl"),
		[]byte(`output "status" { value = "ready" }`), 0600))
	legacyPlan, err := plan.New(plan.Args{BundlePath: "config"})
	require.NoError(t, err)
	legacyArchive := filepath.Join(t.TempDir(), "legacy.sofaplan")
	require.NoError(t, plan.SaveArchive(legacyArchive, legacyPlan, plan.ArchiveSource{ConfigDir: legacyDir}))
	legacyRaw, err := os.ReadFile(legacyArchive)
	require.NoError(t, err)
	legacyLoaded, err := plan.LoadArchive(legacyArchive, t.TempDir(), plan.LoadArchiveOptions{})
	require.NoError(t, err)

	srv := newNibBridgeTestServer(t)
	versionedActor := newProbeRunActor(t, "run-r2-versioned", newProbeStateManager(),
		RunOptions{NibClient: nibclient.New(srv.server.URL, "")})
	versionedActor.cachedArchive = versionedLoaded
	legacyActor := newProbeRunActor(t, "run-r2-legacy", newProbeStateManager(),
		RunOptions{NibClient: nibclient.New(srv.server.URL, "")})
	legacyActor.cachedArchive = legacyLoaded

	churnDir := t.TempDir()
	churnConfig := filepath.Join(churnDir, "workflow.sofa.hcl")
	churnPlan, err := plan.New(plan.Args{BundlePath: "config"})
	require.NoError(t, err)
	churnArchive := filepath.Join(t.TempDir(), "churn.sofaplan")
	churnExtract := t.TempDir()
	for i := range churnLoads {
		legacyHCL := fmt.Sprintf(`output "status" { value = "ready-%d" }`, i)
		require.NoError(t, os.WriteFile(churnConfig, []byte(legacyHCL), 0600))
		require.NoError(t, plan.SaveArchive(churnArchive, churnPlan, plan.ArchiveSource{ConfigDir: churnDir}))
		_, loadErr := plan.LoadArchive(churnArchive, churnExtract, plan.LoadArchiveOptions{})
		require.NoError(t, loadErr)
	}

	rec := nodeStateRecord{CanonicalAddress: "worker.w1", CurrentEpoch: 1}
	versionedState := persistedRunState{
		RunID:       "run-r2-versioned",
		PlanBlobKey: "runs/run-r2-versioned/plan/plan.sofaplan",
		PlanSHA256:  fmt.Sprintf("%x", sha256.Sum256(versionedRaw)),
	}
	versionedAction := versionedActor.newWorkerDispatchAction(&versionedState, versionedLoaded.Plan, &rec,
		[]byte(`{}`), "", "", false, false, "https://example.invalid/repo.git", "", "",
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	versionedOut := versionedActor.startOrResumeNode(t.Context(), versionedState.RunID, versionedAction)
	require.NoError(t, versionedOut.err)
	var versionedReq task.SubmitTaskReq
	require.NoError(t, json.Unmarshal(srv.last().body, &versionedReq))
	require.Equal(t, &want, versionedReq.Spec.ExecutorRef,
		"unrelated legacy archive loads must not evict an active run's executor pin")
	require.Equal(t, want, versionedReq.Spec.HostHelperRefs["git-credential"])

	legacyState := persistedRunState{
		RunID:       "run-r2-legacy",
		PlanBlobKey: "runs/run-r2-legacy/plan/plan.sofaplan",
		PlanSHA256:  fmt.Sprintf("%x", sha256.Sum256(legacyRaw)),
	}
	legacyAction := legacyActor.newWorkerDispatchAction(&legacyState, legacyLoaded.Plan, &rec,
		[]byte(`{}`), "", "", false, false, "https://example.invalid/repo.git", "", "",
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	legacyOut := legacyActor.startOrResumeNode(t.Context(), legacyState.RunID, legacyAction)
	require.NoError(t, legacyOut.err)
	var legacyReq task.SubmitTaskReq
	require.NoError(t, json.Unmarshal(srv.last().body, &legacyReq))
	require.Nil(t, legacyReq.Spec.ExecutorRef)
	require.NotContains(t, legacyReq.Spec.HostHelperRefs, "git-credential")
}
