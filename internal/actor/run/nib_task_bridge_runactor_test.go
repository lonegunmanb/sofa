package run_test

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

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type qcNibCall struct {
	kind   string
	path   string
	taskID string
	body   []byte
}

type qcNibServer struct {
	mu             sync.Mutex
	calls          []qcNibCall
	submitStatus   model.TaskStatus
	pauseStatus    model.TaskStatus
	resumeStatus   model.TaskStatus
	cancelStatus   model.TaskStatus
	blockSubmit    bool
	submitEntered  chan struct{}
	releaseSubmit  chan struct{}
	enteredOnce    sync.Once
	failCancel     bool
	cancelAccepted bool
	server         *httptest.Server
}

func newQCNibServer(t *testing.T) *qcNibServer {
	t.Helper()
	s := &qcNibServer{
		submitStatus:   model.TaskStatusQueued,
		pauseStatus:    model.TaskStatusPaused,
		resumeStatus:   model.TaskStatusQueued,
		cancelStatus:   model.TaskStatusCanceled,
		cancelAccepted: true,
		submitEntered:  make(chan struct{}),
		releaseSubmit:  make(chan struct{}),
	}
	s.server = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.server.Close)
	return s
}

func (s *qcNibServer) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	kind, taskID := qcNibPath(r)
	s.mu.Lock()
	s.calls = append(s.calls, qcNibCall{kind: kind, path: r.URL.Path, taskID: taskID, body: body})
	submit := s.submitStatus
	pause := s.pauseStatus
	resume := s.resumeStatus
	cancel := s.cancelStatus
	failCancel := s.failCancel
	cancelAccepted := s.cancelAccepted
	block := kind == "submit" && s.blockSubmit
	if block {
		s.blockSubmit = false
	}
	s.mu.Unlock()

	if failCancel && kind == "cancel" {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"injected cancel failure"}`))
		return
	}
	if block {
		s.enteredOnce.Do(func() { close(s.submitEntered) })
		<-s.releaseSubmit
	}
	w.Header().Set("Content-Type", "application/json")
	switch kind {
	case "submit":
		var req task.SubmitTaskReq
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(task.SubmitTaskResp{
			Accepted: true, TaskID: req.Spec.TaskID, Generation: req.Spec.Generation, Status: submit,
		})
	case "pause":
		_ = json.NewEncoder(w).Encode(task.PauseTaskResp{Accepted: true, Status: pause})
	case "resume":
		_ = json.NewEncoder(w).Encode(task.ResumeTaskResp{Accepted: true, Status: resume})
	case "cancel":
		_ = json.NewEncoder(w).Encode(task.CancelTaskResp{Accepted: cancelAccepted, Status: cancel})
	default:
		http.NotFound(w, r)
	}
}

func qcNibPath(r *http.Request) (string, string) {
	if r.Method == http.MethodPost && r.URL.Path == "/api/v1/tasks" {
		return "submit", ""
	}
	for _, suffix := range []string{"/pause", "/resume", "/cancel"} {
		if strings.HasSuffix(r.URL.Path, suffix) {
			rest := strings.TrimPrefix(r.URL.Path, "/api/v1/tasks/")
			return strings.TrimPrefix(suffix, "/"), strings.TrimSuffix(rest, suffix)
		}
	}
	return "", ""
}

func (s *qcNibServer) callsOfKind(kind string) []qcNibCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []qcNibCall
	for _, call := range s.calls {
		if call.kind == kind {
			out = append(out, call)
		}
	}
	return out
}

func (s *qcNibServer) blockNextSubmit() {
	s.mu.Lock()
	s.blockSubmit = true
	s.mu.Unlock()
}

func newQCNibHarness(t *testing.T, runID string, srv *qcNibServer) *runHarness {
	t.Helper()
	return newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibClient = nibclient.New(srv.server.URL, "")
	})
}

func qcSimplePlan(t *testing.T, h *runHarness) {
	t.Helper()
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Do the work"
}

output "branch" {
  value = worker.w1.work_branch
}
`,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		Namespace:   "dev",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
}

func qcNodeSummary(t *testing.T, h *runHarness, canon string) run.NodeRunSummary {
	t.Helper()
	st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	for _, n := range st.Nodes {
		if n.CanonicalAddress == canon || n.Address == canon {
			return n
		}
	}
	t.Fatalf("node %s missing from run state", canon)
	return run.NodeRunSummary{}
}

func qcRunStatus(t *testing.T, h *runHarness) run.RunStatus {
	t.Helper()
	st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	return st.Status
}

func TestQC213bQueuedDispatchStaysActiveAcrossReconcileAndPublicPauseResume(t *testing.T) {
	srv := newQCNibServer(t)
	h := newQCNibHarness(t, "run-qc-queued", srv)
	qcSimplePlan(t, h)

	nodeState := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, node.StatusQueuedSlot, nodeState.Status,
		"an accepted QUEUED task must not regress to dispatchable PENDING")
	assert.NotEmpty(t, nodeState.TaskID)
	assert.Equal(t, uint64(1), nodeState.Generation)
	require.Len(t, srv.callsOfKind("submit"), 1)

	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "second-pass"})
	require.NoError(t, err)
	assert.Len(t, srv.callsOfKind("submit"), 1, "a queued pre-running task must not be submitted twice")
	assert.Equal(t, node.StatusQueuedSlot, qcNodeSummary(t, h, "worker.w1").Status)

	pauseResp, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	require.NotNil(t, pauseResp)
	assert.True(t, pauseResp.Paused)
	assert.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
	assert.Equal(t, node.StatusPaused, qcNodeSummary(t, h, "worker.w1").Status,
		"an accepted PAUSED pause response must settle the node out of QUEUED_SLOT")
	pauses := srv.callsOfKind("pause")
	require.Len(t, pauses, 1)
	assert.Equal(t, nodeState.TaskID, pauses[0].taskID)

	resumeResp, err := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	require.NotNil(t, resumeResp)
	assert.True(t, resumeResp.Resumed)
	resumes := srv.callsOfKind("resume")
	require.Len(t, resumes, 1, "a paused nib task must resume through ResumeTask, not a second SubmitTask")
	var resumeReq task.ResumeTaskReq
	require.NoError(t, json.Unmarshal(resumes[0].body, &resumeReq))
	assert.Equal(t, nodeState.TaskID, resumeReq.TaskID)
	assert.Greater(t, resumeReq.ControlVersion, uint64(0))
	var pauseReq task.PauseTaskReq
	require.NoError(t, json.Unmarshal(pauses[0].body, &pauseReq))
	assert.Greater(t, resumeReq.ControlVersion, pauseReq.ControlVersion,
		"resume must carry a strictly increasing ControlVersion")
	assert.Len(t, srv.callsOfKind("submit"), 1, "resuming a parked task must not resubmit it")
	assert.Equal(t, node.StatusQueuedSlot, qcNodeSummary(t, h, "worker.w1").Status)
}

func TestQC213bForcePauseCancelIsTerminalAndResumeSubmitsNewGeneration(t *testing.T) {
	srv := newQCNibServer(t)
	h := newQCNibHarness(t, "run-qc-force-pause", srv)
	qcSimplePlan(t, h)
	first := qcNodeSummary(t, h, "worker.w1")
	require.Equal(t, node.StatusQueuedSlot, first.Status)

	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Immediate: true, Reason: "force"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
	paused := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, node.StatusPaused, paused.Status)
	assert.Equal(t, first.Generation+1, paused.Generation, "CANCELED is terminal: resume must use a fresh generation")
	assert.Empty(t, paused.TaskID)
	require.Len(t, srv.callsOfKind("cancel"), 1)

	_, err = h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	submits := srv.callsOfKind("submit")
	require.Len(t, submits, 2, "resuming a CANCELED generation must submit a new generation")
	var fresh task.SubmitTaskReq
	require.NoError(t, json.Unmarshal(submits[1].body, &fresh))
	assert.Equal(t, uint64(2), fresh.Spec.Generation)
	assert.NotEqual(t, first.TaskID, fresh.Spec.TaskID)
	assert.Empty(t, srv.callsOfKind("resume"))
}

func TestQC213bGraceExpiredForceCancelAndFreshGenerationResume(t *testing.T) {
	srv := newQCNibServer(t)
	h := newQCNibHarness(t, "run-qc-grace-nib", srv)
	qcSimplePlan(t, h)
	first := qcNodeSummary(t, h, "worker.w1")
	srv.mu.Lock()
	srv.pauseStatus = model.TaskStatusPausing
	srv.mu.Unlock()

	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPausing, qcRunStatus(t, h))
	assert.Equal(t, node.StatusRunning, qcNodeSummary(t, h, "worker.w1").Status)

	h.clock.Advance(30 * time.Second)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "grace_expired"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
	paused := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, node.StatusPaused, paused.Status)
	assert.Equal(t, first.Generation+1, paused.Generation)
	assert.Empty(t, paused.TaskID)
	require.Len(t, srv.callsOfKind("cancel"), 1)
	require.Len(t, srv.callsOfKind("pause"), 1, "grace expiry forces via CancelTask, not PauseTask")

	_, err = h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	submits := srv.callsOfKind("submit")
	require.Len(t, submits, 2, "a CANCELED generation must be resubmitted with a new generation")
	var fresh task.SubmitTaskReq
	require.NoError(t, json.Unmarshal(submits[1].body, &fresh))
	assert.Equal(t, uint64(2), fresh.Spec.Generation)
	assert.NotEqual(t, first.TaskID, fresh.Spec.TaskID)
}

func TestQC213bDecisionPendingThenAnsweredFence(t *testing.T) {
	srv := newQCNibServer(t)
	h := newQCNibHarness(t, "run-qc-decision", srv)
	qcSimplePlan(t, h)
	taskState := qcNodeSummary(t, h, "worker.w1")

	pending := &node.DecisionCard{CardID: "card-1", Status: node.DecisionStatusPending}
	_, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID: h.runID, NodeAddr: "worker.w1", Epoch: 1, Status: node.StatusWaitingHuman, DecisionCard: pending,
	})
	require.NoError(t, err)
	assert.Equal(t, node.StatusWaitingHuman, qcNodeSummary(t, h, "worker.w1").Status)

	_, err = h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	assert.Empty(t, srv.callsOfKind("resume"), "an unanswered pending card must never trigger ResumeTask")

	answered := &node.DecisionCard{CardID: "card-1", Status: node.DecisionStatusAnswered}
	_, err = h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID: h.runID, NodeAddr: "worker.w1", Epoch: 1, Status: node.StatusWaitingHuman, DecisionCard: answered,
	})
	require.NoError(t, err)

	_, err = h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	resumes := srv.callsOfKind("resume")
	require.Len(t, resumes, 1)
	var resumeReq task.ResumeTaskReq
	require.NoError(t, json.Unmarshal(resumes[0].body, &resumeReq))
	assert.Equal(t, taskState.TaskID, resumeReq.TaskID)
	assert.Equal(t, "card-1", resumeReq.DecisionID)
	assert.Equal(t, uint64(1), resumeReq.ControlVersion)
	assert.Equal(t, node.StatusQueuedSlot, qcNodeSummary(t, h, "worker.w1").Status)
	assert.Len(t, srv.callsOfKind("submit"), 1)
}

func TestQC213bAnsweredDecisionPausedThenResumedKeepsExactKey(t *testing.T) {
	srv := newQCNibServer(t)
	h := newQCNibHarness(t, "run-qc-answered-pause", srv)
	qcSimplePlan(t, h)
	taskState := qcNodeSummary(t, h, "worker.w1")

	_, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID: h.runID, NodeAddr: "worker.w1", Epoch: 1, Status: node.StatusWaitingHuman,
		DecisionCard: &node.DecisionCard{CardID: "card-1", Status: node.DecisionStatusPending},
	})
	require.NoError(t, err)
	_, err = h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID: h.runID, NodeAddr: "worker.w1", Epoch: 2, Status: node.StatusQueuedSlot,
		DecisionCard: &node.DecisionCard{CardID: "card-1", Status: node.DecisionStatusAnswered},
	})
	require.NoError(t, err)
	require.Equal(t, node.StatusQueuedSlot, qcNodeSummary(t, h, "worker.w1").Status)

	_, err = h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	require.Equal(t, node.StatusPaused, qcNodeSummary(t, h, "worker.w1").Status)

	_, err = h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	resumes := srv.callsOfKind("resume")
	require.Len(t, resumes, 1, "a paused node with an answered card must resume via ResumeTask")
	var resumeReq task.ResumeTaskReq
	require.NoError(t, json.Unmarshal(resumes[0].body, &resumeReq))
	assert.Equal(t, taskState.TaskID, resumeReq.TaskID)
	assert.Equal(t, "card-1", resumeReq.DecisionID)
	assert.Equal(t, uint64(2), resumeReq.ControlVersion)
	assert.Len(t, srv.callsOfKind("submit"), 1)
}

func TestQC213bDeleteCancelsParkedWaitingHumanTask(t *testing.T) {
	srv := newQCNibServer(t)
	h := newQCNibHarness(t, "run-qc-delete-waiting", srv)
	qcSimplePlan(t, h)
	taskState := qcNodeSummary(t, h, "worker.w1")
	_, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID: h.runID, NodeAddr: "worker.w1", Epoch: 1, Status: node.StatusWaitingHuman,
		DecisionCard: &node.DecisionCard{CardID: "card-1", Status: node.DecisionStatusPending},
	})
	require.NoError(t, err)
	require.Equal(t, node.StatusWaitingHuman, qcNodeSummary(t, h, "worker.w1").Status)

	resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Deleted)
	cancels := srv.callsOfKind("cancel")
	require.Len(t, cancels, 1, "deleting a run must cancel its parked WAITING_HUMAN nib task")
	assert.Equal(t, taskState.TaskID, cancels[0].taskID)
	assert.Equal(t, run.RunStatusDeleted, qcRunStatus(t, h))
}

func TestQC213bDeleteCancelsPausedTaskAndPropagatesCancelFailure(t *testing.T) {
	srv := newQCNibServer(t)
	h := newQCNibHarness(t, "run-qc-delete-paused", srv)
	qcSimplePlan(t, h)
	taskState := qcNodeSummary(t, h, "worker.w1")
	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	require.Equal(t, node.StatusPaused, qcNodeSummary(t, h, "worker.w1").Status)

	resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{})
	require.NoError(t, err)
	require.True(t, resp.Deleted)
	cancels := srv.callsOfKind("cancel")
	require.Len(t, cancels, 1, "deleting a run must cancel its paused nib task")
	assert.Equal(t, taskState.TaskID, cancels[0].taskID)

	srv2 := newQCNibServer(t)
	srv2.failCancel = true
	h2 := newQCNibHarness(t, "run-qc-delete-fail", srv2)
	qcSimplePlan(t, h2)
	_, err = h2.runActor.PauseRun(h2.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	_, err = h2.runActor.DeleteRun(h2.ctx, &run.DeleteRunReq{})
	require.Error(t, err, "cancellation failure must fail the delete before cleanup completes")
	assert.NotEqual(t, run.RunStatusDeleted, qcRunStatus(t, h2))
}

func TestQC213bProductionConstructionWithoutNibClientFailsClosed(t *testing.T) {
	srv := newQCNibServer(t)
	h := newRunHarnessTunedWithDeps(t, "run-qc-prod-route", nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibClient = nil
		opts.ClientProvider = func() daprclient.Client { return nil }
	})
	qcSimplePlan(t, h)
	n := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, node.StatusPending, n.Status)
	assert.Contains(t, n.ErrorMessage, run.ErrNibTaskClientMissing.Error(),
		"production construction with ClientProvider and no nib client must not fall back to NodeController")
	assert.Empty(t, srv.callsOfKind("submit"))
}

func TestQC213bBlockedSubmitRacingPublicPauseFencesPersistedIdentity(t *testing.T) {
	srv := newQCNibServer(t)
	srv.blockNextSubmit()
	h := newQCNibHarness(t, "run-qc-submit-pause-race", srv)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Do the work"
}

output "branch" {
  value = worker.w1.work_branch
}
`,
	})
	startDone := make(chan error, 1)
	go func() {
		_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
			RunID: h.runID, Namespace: "dev", PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
		})
		startDone <- err
	}()
	select {
	case <-srv.submitEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked SubmitTask was never entered")
	}

	pauseResp, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "race"})
	require.NoError(t, err)
	require.NotNil(t, pauseResp)
	pauses := srv.callsOfKind("pause")
	require.Len(t, pauses, 1, "pause must fence the in-flight submission using its persisted deterministic identity")
	assert.NotEmpty(t, pauses[0].taskID)
	assert.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))

	close(srv.releaseSubmit)
	select {
	case err := <-startDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("StartRun did not return after releasing SubmitTask")
	}
	assert.Len(t, srv.callsOfKind("submit"), 1)
	assert.Equal(t, node.StatusPaused, qcNodeSummary(t, h, "worker.w1").Status,
		"the late SubmitTask reply must not resurrect a node that was paused while submitting")
}

func TestQC213bBlockedSubmitRacingPublicDeleteCancelsPersistedIdentity(t *testing.T) {
	srv := newQCNibServer(t)
	srv.blockNextSubmit()
	h := newQCNibHarness(t, "run-qc-submit-delete-race", srv)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Do the work"
}

output "branch" {
  value = worker.w1.work_branch
}
`,
	})
	startDone := make(chan error, 1)
	go func() {
		_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
			RunID: h.runID, Namespace: "dev", PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
		})
		startDone <- err
	}()
	select {
	case <-srv.submitEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked SubmitTask was never entered")
	}

	resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{})
	require.NoError(t, err)
	require.True(t, resp.Deleted)
	cancels := srv.callsOfKind("cancel")
	require.Len(t, cancels, 1, "delete must cancel an in-flight submission by its persisted deterministic identity")
	assert.NotEmpty(t, cancels[0].taskID)

	close(srv.releaseSubmit)
	select {
	case err := <-startDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("StartRun did not return after releasing SubmitTask")
	}
	assert.Equal(t, run.RunStatusDeleted, qcRunStatus(t, h))
}

// Keep context imported for helpers that accept it directly.
var _ = context.Background
