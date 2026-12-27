package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

type uiCheckpointExecutor struct {
	cp         *runner.LocalNodeControlPlane
	branch     string
	initialSHA string
	finalSHA   string
	diary      checkpoint.DiaryInput
	errCh      chan error
}

func (e *uiCheckpointExecutor) Execute(ctx context.Context, _ nibexecutor.AssignedTask, rt nibexecutor.Runtime) (nibexecutor.Outcome, error) {
	cp := runner.NewAttemptScopedControlPlane(e.cp, uiRunID, uiNodeAddr, uiTaskID, 5, 1, rt.Decisions(), rt.Checkpoints(), nil)
	err := e.saveCompletedCheckpoint(ctx, cp)
	e.errCh <- err
	if err != nil {
		return nibexecutor.Outcome{Status: model.TaskStatusFailed}, err
	}
	return nibexecutor.Outcome{Status: model.TaskStatusSucceeded}, nil
}

func (e *uiCheckpointExecutor) saveCompletedCheckpoint(ctx context.Context, cp runner.NodeControlPlane) error {
	seq, err := cp.BeginCheckpoint(ctx, 5, e.branch, e.initialSHA, e.diary)
	if err != nil {
		return err
	}
	if err := cp.AppendFinalSHA(ctx, 5, seq, e.finalSHA); err != nil {
		return err
	}
	return cp.CompleteCheckpoint(ctx, 5, seq, e.finalSHA, nil)
}

func uiCheckpointMirrorKey(seq uint64) string {
	return fmt.Sprintf("g5-a1/runs/%s/checkpoints/worker-a/seq-%06d.json", uiRunID, seq)
}

type uiWorkerTaskClient struct {
	h            *uiContractHarness
	completeCh   chan struct{}
	completeOnce sync.Once
	calls        []task.CheckpointReq
}

func (c *uiWorkerTaskClient) BindLease(_ context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	return &task.BindLeaseResp{Accepted: true, Attempt: req.Attempt}, nil
}

func (c *uiWorkerTaskClient) StartExecution(_ context.Context, req *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	c.h.tasks.update(req.TaskID, req.Generation, func(resp *task.GetTaskResp) {
		resp.Status = model.TaskStatusRunning
		resp.Attempt = req.Attempt
		resp.LeaseID = req.LeaseID
	})
	return &task.StartExecutionResp{Accepted: true, Status: model.TaskStatusRunning}, nil
}

func (c *uiWorkerTaskClient) Checkpoint(_ context.Context, req *task.CheckpointReq) (*task.CheckpointResp, error) {
	c.h.tasks.mu.Lock()
	defer c.h.tasks.mu.Unlock()
	key := nibTestTaskKey(req.TaskID, req.Generation)
	resp, ok := c.h.tasks.tasks[key]
	if !ok {
		return &task.CheckpointResp{Accepted: false, Reason: "task not found"}, nil
	}
	if resp.Attempt != req.Attempt || resp.LeaseID != req.LeaseID || resp.Generation != req.Generation {
		return &task.CheckpointResp{Accepted: false, Reason: "stale task fence"}, nil
	}
	if req.CheckpointSeq != resp.CheckpointSeq+1 {
		return &task.CheckpointResp{Accepted: false, Reason: "non-monotonic checkpoint sequence"}, nil
	}
	resp.CheckpointSeq = req.CheckpointSeq
	resp.CheckpointBlobKey = req.BlobKey
	resp.CheckpointDigest = req.OutcomeDigest
	resp.CheckpointHistory = append(resp.CheckpointHistory, task.CheckpointRef{
		Seq: req.CheckpointSeq, Generation: req.Generation, Attempt: req.Attempt,
		BlobKey: req.BlobKey, OutcomeDigest: req.OutcomeDigest, SavedAt: req.SavedAt,
	})
	c.h.tasks.tasks[key] = resp
	c.calls = append(c.calls, *req)
	return &task.CheckpointResp{Accepted: true}, nil
}

func (c *uiWorkerTaskClient) CompleteTask(_ context.Context, req *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	c.h.tasks.update(req.TaskID, req.Generation, func(resp *task.GetTaskResp) {
		resp.Status = model.TaskStatusSucceeded
	})
	c.completeOnce.Do(func() { close(c.completeCh) })
	return &task.CompleteTaskResp{Accepted: true, Terminal: true}, nil
}

func (c *uiWorkerTaskClient) WaitForHuman(_ context.Context, req *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
	return &task.WaitForHumanResp{Accepted: true, Status: model.TaskStatusWaitingHuman}, nil
}

func (c *uiWorkerTaskClient) SubmitDecision(_ context.Context, req *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	return &task.SubmitDecisionResp{Accepted: true}, nil
}

func (c *uiWorkerTaskClient) GetTask(ctx context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
	return c.h.tasks.GetTask(ctx, req)
}

type uiWorkerRegistry struct{}

func (uiWorkerRegistry) RegisterProcess(context.Context, *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	return &registry.RegisterProcessResp{Registered: true, Status: registry.StatusHealthy, HeartbeatIntervalMs: 1234}, nil
}

func (uiWorkerRegistry) Heartbeat(context.Context, *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	return &registry.HeartbeatResp{Status: registry.StatusHealthy}, nil
}

func (uiWorkerRegistry) ReportSuspect(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{Status: registry.StatusSuspect}, nil
}

type uiCheckpointRunSpec struct {
	branch     string
	initialSHA string
	finalSHA   string
	diary      checkpoint.DiaryInput
}

func uiRunWorkerCheckpoint(t *testing.T, h *uiContractHarness, spec uiCheckpointRunSpec) (string, *uiWorkerTaskClient) {
	t.Helper()
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 5})
	require.NoError(t, err)
	exec := &uiCheckpointExecutor{
		cp: cp, branch: spec.branch, initialSHA: spec.initialSHA,
		finalSHA: spec.finalSHA, diary: spec.diary, errCh: make(chan error, 1),
	}
	require.NoError(t, h.nibSrv.EmitTaskEvent(context.Background(), uiTaskEvent(t, h, 5, 1, "lease-1", "task_started", map[string]any{})))
	tasks := &uiWorkerTaskClient{h: h, completeCh: make(chan struct{})}
	worker := uiStartCheckpointWorker(t, h, exec, tasks)
	defer worker.Stop()
	uiPostCheckpointStart(t, worker)
	select {
	case err := <-exec.errCh:
		require.NoError(t, err, "worker checkpoint save failed")
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not complete checkpoint save")
	}
	select {
	case <-tasks.completeCh:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not settle task completion")
	}
	return uiCheckpointMirrorKey(1), tasks
}

func uiStartCheckpointWorker(t *testing.T, h *uiContractHarness, exec *uiCheckpointExecutor, tasks *uiWorkerTaskClient) *nibworker.TaskWorker {
	t.Helper()
	builtin := nibexecutor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("test.checkpoint", exec))
	workerOpts := nibworker.Options{
		ProcessID: "proc-1", AppID: "app-1", Executors: builtin,
		Capacity: nibworker.Capacity{
			MaxConcurrency: 1, Arch: "amd64", TotalMilliCPU: 4000,
			AllocatableMilliCPU: 4000, TotalMemoryBytes: 8 << 30, AllocatableMemoryBytes: 8 << 30,
		},
		Registry: uiWorkerRegistry{}, Tasks: tasks, BlobStore: h.local,
		Clock: func() time.Time { return h.fixed },
	}
	runner.ApplySofaWorkerOptions(&workerOpts, nil)
	worker, err := nibworker.NewTaskWorker(workerOpts)
	require.NoError(t, err)
	return worker
}

func uiPostCheckpointStart(t *testing.T, worker *nibworker.TaskWorker) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"run_id": uiRunID, "node_addr": uiNodeAddr, "epoch": 5})
	require.NoError(t, err)
	start := nibworker.StartTaskReq{
		TaskID: uiTaskID, Generation: 5, Attempt: 1,
		LeaseID: "lease-1", LeaseKey: "claim-lease-1", ProcessID: "proc-1",
		Spec: model.TaskSpec{
			TaskID: uiTaskID, Executor: "test.checkpoint", Generation: 5, Payload: payload,
		},
	}
	body, err := json.Marshal(start)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/start_task", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	worker.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "start_task body=%s", rec.Body.String())
}

func TestUIContractParity_WorkerCheckpointDetailAndRunOutput(t *testing.T) {
	t.Parallel()
	h := newUIParityHarness(t)
	key, tasks := uiRunWorkerCheckpoint(t, h, uiCheckpointRunSpec{
		branch:     "sofa/ckpt/run-1/worker.a/e5/0001",
		initialSHA: "1111111111111111111111111111111111111111",
		finalSHA:   "2222222222222222222222222222222222222222",
		diary: checkpoint.DiaryInput{
			Completed:     []string{"finished implementation"},
			Hypotheses:    []string{"worker checkpoint is mirrored"},
			Decisions:     []string{"use canonical checkpoint key"},
			TestEvidence:  []string{"go test ./internal/server passed"},
			OpenQuestions: []string{"none"},
			NextSteps:     []string{"run QC"},
		},
	})
	require.Len(t, uiCheckpointCallsSnapshot(tasks), 1)
	call := uiCheckpointCallsSnapshot(tasks)[0]
	require.EqualValues(t, 1, call.CheckpointSeq)
	require.Equal(t, key, call.BlobKey)
	require.NotEmpty(t, call.OutcomeDigest)
	rawBlob, ok := h.local.raw(key)
	require.True(t, ok, "worker checkpoint blob %s missing from blob store", key)
	require.Equal(t, call.OutcomeDigest, uiSHA256(rawBlob))
	var stored checkpoint.CheckpointRecord
	require.NoError(t, json.Unmarshal(rawBlob, &stored))
	require.Equal(t, checkpoint.StatusComplete, stored.Status)
	require.Equal(t, "2222222222222222222222222222222222222222", stored.FinalSHA)

	uiEmitDetailRuntimeEvents(t, h)
	node := uiWaitDetailMap(t, h)
	uiAssertDetailPayload(t, node, stored)
	uiAssertDetailSummary(t, node)
	uiAssertRunOutputPayload(t, h)
}

func uiUsageLogPayload() map[string]any {
	return map[string]any{
		"kind": "assistant_usage", "text": "worker usage", "session_role": "worker", "round": 2,
		"session_id": "sess-work", "model": "worker-model",
		"usage": map[string]any{
			"model": "worker-model", "api_call_id": "api-1",
			"input_tokens": 1200, "output_tokens": 300, "reasoning_tokens": 75,
		},
	}
}

func uiCheckpointCallsSnapshot(c *uiWorkerTaskClient) []task.CheckpointReq {
	return append([]task.CheckpointReq(nil), c.calls...)
}

func uiEmitDetailRuntimeEvents(t *testing.T, h *uiContractHarness) {
	t.Helper()
	for _, event := range []task.TaskEvent{
		uiTaskEvent(t, h, 5, 1, "lease-1", "harness.assistant", uiUsageLogPayload()),
		uiTaskEvent(t, h, 5, 1, "lease-1", "harness.assistant", uiVerdictPayload(t, 1, "revise", "qc")),
	} {
		require.NoError(t, h.nibSrv.EmitTaskEvent(context.Background(), event))
	}
}

func uiWaitDetailMap(t *testing.T, h *uiContractHarness) map[string]any {
	t.Helper()
	var detail map[string]any
	require.Eventually(t, func() bool {
		code, raw := uiRequest(t, h, http.MethodGet, "/api/v1/runs/"+uiRunID+"/nodes/"+uiNodeAddr, "", true)
		if code != http.StatusOK {
			return false
		}
		detail = uiJSONMap(t, raw)
		_, hasWorker := detail["worker_session"].(map[string]any)
		qc, hasQC := detail["qc_session"].(map[string]any)
		verdicts, hasVerdicts := detail["qc_verdicts"].([]any)
		return hasWorker && hasQC && hasVerdicts && len(verdicts) > 0 &&
			qc["runtime"] != nil && detail["checkpoints"] != nil
	}, 10*time.Second, 20*time.Millisecond)
	return detail
}

func uiAssertDetailPayload(t *testing.T, detail map[string]any, stored checkpoint.CheckpointRecord) {
	t.Helper()
	require.Equal(t, uiRunID, detail["run_id"])
	require.Equal(t, uiNodeAddr, detail["node_addr"])
	require.Equal(t, "SUCCEEDED", detail["status"])
	require.EqualValues(t, 5, detail["current_epoch"])
	require.NotEmpty(t, detail["active_phase"])
	uiAssertDetailCheckpoint(t, detail, stored)
	uiAssertDetailSessions(t, detail)
	uiAssertDetailVerdicts(t, detail)
	conversation := uiSliceField(t, detail, "conversation")
	entry := uiFindMap(conversation, "kind", "checkpoint")
	require.NotNil(t, entry, "checkpoint conversation entry missing: %s", detail["conversation"])
	require.Equal(t, fmt.Sprintf("checkpoint-5-%d", stored.Seq), entry["id"])
	require.EqualValues(t, stored.TimelineSeq, entry["timeline_seq"])
	require.EqualValues(t, 0, detail["pending_unreplied_human_count"])
}

func uiFindCheckpointSeq(rows []any, seq uint64) map[string]any {
	for _, row := range rows {
		field, ok := row.(map[string]any)
		if !ok {
			continue
		}
		if got, ok := field["seq"].(float64); ok && uint64(got) == seq {
			return field
		}
	}
	return nil
}

func uiAssertDetailCheckpoint(t *testing.T, detail map[string]any, stored checkpoint.CheckpointRecord) {
	t.Helper()
	checkpoints := uiSliceField(t, detail, "checkpoints")
	record := uiFindCheckpointSeq(checkpoints, stored.Seq)
	require.NotNil(t, record, "checkpoint seq %d missing: %s", stored.Seq, detail["checkpoints"])
	require.EqualValues(t, stored.TimelineSeq, record["timeline_seq"])
	require.EqualValues(t, 5, record["epoch"])
	require.Equal(t, stored.Branch, record["branch"])
	require.Equal(t, stored.InitialSHA, record["initial_sha"])
	require.Equal(t, stored.FinalSHA, record["final_sha"])
	require.Equal(t, string(checkpoint.StatusComplete), record["status"])
	_, hasArtifacts := record["artifacts_snapshot"]
	require.False(t, hasArtifacts, "nil artifacts snapshot must be omitted")
	diary := uiMapField(t, record, "diary")
	require.Equal(t, []any{"finished implementation"}, diary["completed"])
	require.Equal(t, []any{"use canonical checkpoint key"}, diary["decisions"])
	require.Equal(t, []any{"worker checkpoint is mirrored"}, diary["hypotheses"])
	require.Equal(t, []any{"go test ./internal/server passed"}, diary["test_evidence"])
	require.Equal(t, []any{"none"}, diary["open_questions"])
	require.Equal(t, []any{"run QC"}, diary["next_steps"])
}

func uiAssertDetailSummary(t *testing.T, detail map[string]any) {
	t.Helper()
	summary := uiMapField(t, detail, "summary")
	require.Equal(t, "run-1/worker.a", summary["work_branch"])
	require.Equal(t, uiCommitSHA(), summary["commit_sha"])
}

func uiAssertDetailSessions(t *testing.T, detail map[string]any) {
	t.Helper()
	worker := uiMapField(t, detail, "worker_session")
	workerRuntime := uiMapField(t, worker, "runtime")
	require.Equal(t, "sess-work", workerRuntime["session_id"])
	require.EqualValues(t, 2, workerRuntime["round"])
	usage := uiMapField(t, workerRuntime, "usage")
	require.EqualValues(t, 1200, usage["input_tokens"])
	require.EqualValues(t, 300, usage["output_tokens"])
	require.EqualValues(t, 75, usage["reasoning_tokens"])
	qc := uiMapField(t, detail, "qc_session")
	qcRuntime := uiMapField(t, qc, "runtime")
	require.Equal(t, "sess-qc", qcRuntime["session_id"])
	require.EqualValues(t, 1, qcRuntime["round"])
	require.NotEmpty(t, qcRuntime["active_phase"])
}

func uiAssertDetailVerdicts(t *testing.T, detail map[string]any) {
	t.Helper()
	verdicts := uiSliceField(t, detail, "qc_verdicts")
	verdict := uiFindMap(verdicts, "decision", "revise")
	require.NotNil(t, verdict, "revise QC verdict missing: %s", detail["qc_verdicts"])
	require.EqualValues(t, 1, verdict["round"])
	require.Equal(t, "QC review findings", verdict["summary"])
	issues := uiSliceField(t, verdict, "issues")
	require.Len(t, issues, 1)
	issue, ok := issues[0].(map[string]any)
	require.True(t, ok, "qc issue row must be object: %#v", issues[0])
	require.Equal(t, "B1", issue["id"])
	require.Equal(t, "behavior_and_tests", issue["criterion"])
	require.Equal(t, "UI115_TEST", issue["code"])
	require.Equal(t, "blocker", issue["severity"])
	require.Equal(t, "Missing durability assertion", issue["message"])
	require.Equal(t, "internal/server/ui_contract_parity_test.go:1", issue["path"])
}

func uiAssertRunOutputPayload(t *testing.T, h *uiContractHarness) {
	t.Helper()
	code, raw := uiRequest(t, h, http.MethodGet, "/api/v1/runs/"+uiRunID, "", true)
	require.Equal(t, http.StatusOK, code, "run detail raw=%s", raw)
	runMap := uiJSONMap(t, raw)
	outputs := uiMapField(t, runMap, "outputs")
	report := uiMapField(t, outputs, "report")
	require.Equal(t, "report", report["name"])
	require.Equal(t, "ui contract output", report["value"])
	require.Equal(t, false, report["sensitive"])
}

func TestUIContractParity_WorkerCheckpointSparseAbsentFields(t *testing.T) {
	t.Parallel()
	h := newUIParityHarness(t)
	uiRunWorkerCheckpoint(t, h, uiCheckpointRunSpec{
		branch:     "sofa/ckpt/run-1/worker.a/e5/0001",
		initialSHA: "3333333333333333333333333333333333333333",
		finalSHA:   "4444444444444444444444444444444444444444",
		diary:      checkpoint.DiaryInput{Completed: []string{"minimal"}},
	})
	code, raw := uiRequest(t, h, http.MethodGet, "/api/v1/runs/"+uiRunID+"/nodes/"+uiNodeAddr, "", true)
	require.Equal(t, http.StatusOK, code, "node detail raw=%s", raw)
	detail := uiJSONMap(t, raw)
	checkpoints := uiSliceField(t, detail, "checkpoints")
	require.Len(t, checkpoints, 1)
	record, ok := checkpoints[0].(map[string]any)
	require.True(t, ok, "checkpoint row must be object: %#v", checkpoints[0])
	require.Equal(t, "3333333333333333333333333333333333333333", record["initial_sha"])
	require.Equal(t, "4444444444444444444444444444444444444444", record["final_sha"])
	_, hasSnapshot := record["artifacts_snapshot"]
	require.False(t, hasSnapshot)
	diary := uiMapField(t, record, "diary")
	for _, key := range []string{"decisions", "hypotheses", "test_evidence", "open_questions"} {
		_, exists := diary[key]
		require.False(t, exists, "sparse diary must omit %s", key)
	}
	_, hasVerdicts := detail["qc_verdicts"]
	require.False(t, hasVerdicts, "absent QC verdicts should be omitted")
	_, hasWorkerSession := detail["worker_session"]
	require.False(t, hasWorkerSession, "absent session attribution should be omitted")
}
