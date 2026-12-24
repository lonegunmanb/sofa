package run_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type issue170OrderRecorder struct {
	mu    sync.Mutex
	steps []string
}

func (r *issue170OrderRecorder) record(step string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.steps = append(r.steps, step)
}

func (r *issue170OrderRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.steps...)
}

func (r *issue170OrderRecorder) PinArtifacts(context.Context, task.ArtifactPin) error {
	r.record("pin")
	return nil
}

func (r *issue170OrderRecorder) UnpinArtifacts(context.Context, string) error {
	return nil
}

func issue170CompleteWith(
	t *testing.T, ctx context.Context, store *domainTaskStore, id string,
	status model.TaskStatus, digest, errMsg string, refs []model.ArtifactRef,
) {
	t.Helper()
	snap := store.snapshot(id)
	resp, err := store.CompleteTask(ctx, &task.CompleteTaskReq{
		TaskID: id, Generation: snap.Generation, Attempt: snap.Attempt, LeaseID: snap.LeaseID,
		Status: status, OutcomeDigest: digest, ErrorMessage: errMsg, ArtifactRefs: refs,
		FinishedAt: realNibNow(),
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
}

// issue170AnswerNibTask drives the real nib task domain to DECISION_ANSWERED so the
// actor's wake ResumeTask is accepted on the first attempt.
func issue170AnswerNibTask(t *testing.T, store *domainTaskStore, id string, gen uint64, decisionID string) {
	t.Helper()
	store.mu.Lock()
	defer store.mu.Unlock()
	state, ok := store.states[id]
	require.True(t, ok, "task %q must exist", id)
	_, resp := taskdomain.SubmitDecision(&state, &task.SubmitDecisionReq{
		TaskID: id, Generation: gen, DecisionID: decisionID,
		Answer: json.RawMessage(`{"decision":"approve"}`), AnsweredAt: store.now(),
	}, store.now())
	require.True(t, resp.Accepted, resp.Reason)
	store.states[id] = state
}

// issue170Rig is the Issue #170 lost-reply rig extended with an outage window and a
// transient-lookup injection so QC-002/QC-003 can interrupt the first ResumeRun cleanly.
type issue170Rig struct {
	url            string
	srv            *realNibTestServer
	outage         atomic.Bool
	resumeCount    atomic.Int32
	retryRejected  atomic.Bool
	failedLookup   atomic.Bool
	mu             sync.Mutex
	resumeStatuses []int
	observed       chan issue170ResumeExchange
}

func newIssue170Rig(
	t *testing.T, srv *realNibTestServer, live model.TaskStatus,
	beforeRetry func(ctx context.Context, store *domainTaskStore, id string) error,
	failLookupAfter409 bool,
) *issue170Rig {
	t.Helper()
	rig := &issue170Rig{srv: srv, observed: make(chan issue170ResumeExchange, 4)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/tasks/") {
			if failLookupAfter409 && rig.retryRejected.Load() && rig.failedLookup.CompareAndSwap(false, true) {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"code":"TASK_SERVICE_ERROR","message":"injected transient lookup failure"}`))
				return
			}
			srv.gate.ServeHTTP(w, r)
			return
		}
		if !isNibResume(r) {
			srv.gate.ServeHTTP(w, r)
			return
		}
		n := int(rig.resumeCount.Add(1))
		if n > 1 && rig.outage.Load() {
			rig.mu.Lock()
			rig.resumeStatuses = append(rig.resumeStatuses, http.StatusBadGateway)
			rig.mu.Unlock()
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"code":"TASK_SERVICE_ERROR","message":"injected transient resume outage"}`))
			return
		}
		_, id := qcNibPath(r)
		var err error
		if n == 2 && beforeRetry != nil {
			err = beforeRetry(r.Context(), srv.store, id)
		}
		before := srv.store.snapshot(id)
		raw := httptest.NewRecorder()
		srv.gate.ServeHTTP(raw, r)
		if n == 1 && raw.Code == http.StatusOK && live != model.TaskStatusQueued {
			err = issue170Start(r.Context(), srv.store, id, before.Generation)
		}
		rig.mu.Lock()
		rig.resumeStatuses = append(rig.resumeStatuses, raw.Code)
		rig.mu.Unlock()
		if raw.Code == http.StatusConflict {
			rig.retryRejected.Store(true)
		}
		if n <= 2 {
			rig.observed <- issue170ResumeExchange{
				status: raw.Code, body: raw.Body.Bytes(), err: err,
				before: before, after: srv.store.snapshot(id),
			}
		}
		if n == 1 && raw.Code == http.StatusOK {
			writeLostReply(w)
			return
		}
		copyRecordedResponse(w, raw)
	}))
	t.Cleanup(server.Close)
	rig.url = server.URL
	return rig
}

func (r *issue170Rig) statuses() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.resumeStatuses...)
}

func issue170PausedRunWithPlan(
	t *testing.T, url, plan string, pinner run.RunArtifactPinner,
) (*runHarness, run.RunOptions, run.NodeRunSummary) {
	t.Helper()
	var opts run.RunOptions
	h := newRunHarnessTunedWithDeps(t, "run-issue170", nil, func(o *run.RunOptions) {
		o.NodeController = nil
		o.NibClient = nibclient.New(url, "")
		o.ArtifactPinner = pinner
		opts = *o
	})
	startRealNibPlan(t, h, plan)
	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
	paused := qcNodeSummary(t, h, issue170Worker)
	require.Equal(t, run.StatusPaused, paused.Status)
	require.NotEmpty(t, paused.TaskID)
	return h, opts, paused
}

// issue170WaitingHumanRun parks the real nib task and the actor node in WAITING_HUMAN
// with an answered decision so the direct ResumeRun wake path is exercised.
func issue170WaitingHumanRun(
	t *testing.T, srv *realNibTestServer, url string, pinner run.RunArtifactPinner,
) (*runHarness, run.RunOptions, string, uint64) {
	t.Helper()
	var opts run.RunOptions
	h := newRunHarnessTunedWithDeps(t, "run-issue170", nil, func(o *run.RunOptions) {
		o.NodeController = nil
		o.NibClient = nibclient.New(url, "")
		o.ArtifactPinner = pinner
		opts = *o
	})
	startRealNibPlan(t, h, realNibSimplePlan)
	_, resps := srv.store.submitsCopy()
	require.NotEmpty(t, resps, "plan start must submit the worker task")
	taskID := resps[0].TaskID
	gen := srv.store.snapshot(taskID).Generation

	waitResp, err := srv.store.WaitHuman(h.ctx, &task.WaitHumanReq{
		TaskID: taskID, Generation: gen, DecisionID: "card-1",
	})
	require.NoError(t, err)
	require.True(t, waitResp.Accepted, waitResp.Reason)

	_, err = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID: h.runID, NodeAddr: issue170Worker, Epoch: 1, Status: run.StatusWaitingHuman,
		DecisionCard: &run.DecisionCard{CardID: "card-1", Status: run.DecisionStatusPending},
	})
	require.NoError(t, err)
	_, err = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID: h.runID, NodeAddr: issue170Worker, Epoch: 1, Status: run.StatusWaitingHuman,
		DecisionCard: &run.DecisionCard{CardID: "card-1", Status: run.DecisionStatusAnswered},
	})
	require.NoError(t, err)
	issue170AnswerNibTask(t, srv.store, taskID, gen, "card-1")
	record := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), issue170Worker)
	require.Equal(t, string(run.StatusWaitingHuman), record["status"], "node must be WAITING_HUMAN")
	require.Equal(t, "card-1", record["pending_decision_id"], "pending decision must be recorded")
	require.Equal(t, true, record["decision_answered"], "decision must be marked answered")
	return h, opts, taskID, gen
}

func issue170GitDependentPlan() string {
	return `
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

worker "w2" {
  upstream      = worker.w1
  model         = "gpt-5"
  system_prompt = "Follow up"
}

output "branch" {
  value = worker.w1.work_branch
}
`
}

func issue170CaptureState(sm *memoryStateManager) map[string]any {
	var state map[string]any
	if err := sm.Get(context.Background(), "run_actor_v1", &state); err != nil {
		return nil
	}
	return state
}

func TestIssue170Qc001TerminalAdoptionOnRejectedResume(t *testing.T) {
	t.Parallel()
	t.Run("FAILED adopts receipt and artifact before ACK", func(t *testing.T) {
		t.Parallel()
		srv := newRealNibTestServer(t)
		rig := newIssue170Rig(t, srv, model.TaskStatusFailed, func(ctx context.Context, store *domainTaskStore, id string) error {
			issue170CompleteWith(t, ctx, store, id, model.TaskStatusFailed,
				"issue170-failure", issue170Failure,
				[]model.ArtifactRef{{Name: "report", BlobKey: "artifacts/report.txt", SizeBytes: 12}})
			return nil
		}, false)
		recorder := &issue170OrderRecorder{}
		h, opts, paused := issue170PausedRunWithPlan(t, rig.url, realNibSimplePlan, recorder)
		issue170Restart(t, h, opts)

		var ackState map[string]any
		var ackSubmits int
		srv.store.setAckHook(func() {
			recorder.record("ack")
			ackState = issue170CaptureState(h.runSM)
			submits, _ := srv.store.submitsCopy()
			ackSubmits = len(submits)
		})

		_, err := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
		require.Error(t, err)
		issue170RequireRejection(t, srv, rig.observed, paused, model.TaskStatusFailed)

		_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "issue170 recheck"})
		require.NoError(t, err)

		assert.Equal(t, []string{"pin", "ack"}, recorder.snapshot(), "artifact pin must precede terminal ACK")
		assert.Equal(t, 1, ackSubmits, "no resubmission before ACK")
		ackRec := persistedNodeRecord(t, ackState, issue170Worker)
		assert.Equal(t, float64(paused.Generation), ackRec["terminal_adopted_generation"])
		assert.Equal(t, true, ackRec["terminal_ack_pending"], "ACK must happen after persistence")

		record := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), issue170Worker)
		assert.Equal(t, paused.TaskID, record["task_id"], "identity must not change")
		assert.Equal(t, float64(paused.Generation), record["generation"])
		assert.Equal(t, float64(paused.CurrentEpoch), record["current_epoch"])
		assert.Contains(t, fmt.Sprint(record["error_message"]), issue170Failure, "real worker error must surface")
		assert.NotEqual(t, true, record["work_promotion_pending"])
		submits, _ := srv.store.submitsCopy()
		assert.Len(t, submits, 1, "failed task must not be resubmitted")
	})

	t.Run("SUCCEEDED adopts receipt before dependent dispatch", func(t *testing.T) {
		t.Parallel()
		srv := newRealNibTestServer(t)
		rig := newIssue170Rig(t, srv, model.TaskStatusSucceeded, func(ctx context.Context, store *domainTaskStore, id string) error {
			issue170CompleteWith(t, ctx, store, id, model.TaskStatusSucceeded,
				"issue170-success", "",
				[]model.ArtifactRef{{Name: "report", BlobKey: "artifacts/report.txt", SizeBytes: 12}})
			return nil
		}, false)
		recorder := &issue170OrderRecorder{}
		h, opts, paused := issue170PausedRunWithPlan(t, rig.url, issue170GitDependentPlan(), recorder)
		issue170Restart(t, h, opts)

		var ackState map[string]any
		var ackSubmits int
		srv.store.setAckHook(func() {
			recorder.record("ack")
			ackState = issue170CaptureState(h.runSM)
			submits, _ := srv.store.submitsCopy()
			ackSubmits = len(submits)
		})

		_, err := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
		require.Error(t, err)
		issue170RequireRejection(t, srv, rig.observed, paused, model.TaskStatusSucceeded)

		_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "issue170 recheck"})
		require.NoError(t, err)

		assert.Equal(t, []string{"pin", "ack"}, recorder.snapshot(), "artifact pin must precede terminal ACK")
		assert.Equal(t, 1, ackSubmits, "dependent must not be submitted before ACK")
		ackRec := persistedNodeRecord(t, ackState, issue170Worker)
		assert.Equal(t, float64(paused.Generation), ackRec["terminal_adopted_generation"])
		assert.Equal(t, true, ackRec["work_promotion_pending"],
			"success must stay behind the work promotion barrier")

		record := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), issue170Worker)
		assert.Equal(t, paused.TaskID, record["task_id"], "identity must not change")
		assert.Equal(t, float64(paused.Generation), record["generation"])
		assert.Equal(t, float64(paused.CurrentEpoch), record["current_epoch"])

		submits, _ := srv.store.submitsCopy()
		require.LessOrEqual(t, len(submits), 2)
		if len(submits) == 2 {
			assert.Equal(t, run.StatusSucceeded, qcNodeSummary(t, h, issue170Worker).Status,
				"dependent may only dispatch after work promotion releases the worker")
		} else {
			dep := qcNodeSummary(t, h, "worker.w2")
			assert.Equal(t, run.StatusPending, dep.Status)
		}
	})
}

func TestIssue170Qc002TransientLookupAfterDuplicateResume(t *testing.T) {
	t.Parallel()
	srv := newRealNibTestServer(t)
	rig := newIssue170Rig(t, srv, model.TaskStatusQueued, nil, true)
	h, opts, paused := issue170PausedRunWithPlan(t, rig.url, realNibSimplePlan, nil)
	issue170Restart(t, h, opts)

	rig.outage.Store(true)
	_, err := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.Error(t, err)

	issue170Restart(t, h, opts)
	require.NoError(t, issue170Start(h.ctx, srv.store, paused.TaskID, paused.Generation))
	rig.outage.Store(false)

	_, err = h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.Error(t, err, "the injected 502 lookup must surface")

	statuses := rig.statuses()
	require.Contains(t, statuses, http.StatusConflict, "duplicate resume must hit the real 409")
	submits, _ := srv.store.submitsCopy()
	assert.Len(t, submits, 1, "transient lookup failure must not resubmit")

	record := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), issue170Worker)
	assert.Equal(t, paused.TaskID, record["task_id"], "TaskID must survive transient lookup failure")
	assert.Equal(t, float64(paused.Generation), record["generation"])
	assert.Equal(t, float64(paused.CurrentEpoch), record["current_epoch"])
	assert.NotContains(t, fmt.Sprint(record["error_message"]), "RESUME_REJECTED", "409 must not be persisted as failure")
	assert.Equal(t, uint64(1), srv.store.snapshot(paused.TaskID).Attempt)

	got := qcNodeSummary(t, h, issue170Worker)
	assert.Equal(t, run.StatusRunning, got.Status, "task must eventually be RUNNING on the original task")
	assert.Equal(t, paused.TaskID, got.TaskID)
	assert.Equal(t, paused.Generation, got.Generation)
	assert.Equal(t, paused.CurrentEpoch, got.CurrentEpoch)
}

func TestIssue170Qc003WakePreservesAdvancedTask(t *testing.T) {
	t.Parallel()
	t.Run("SUCCEEDED during ambiguous resume is adopted", func(t *testing.T) {
		t.Parallel()
		srv := newRealNibTestServer(t)
		rig := newIssue170Rig(t, srv, model.TaskStatusDecisionAnswered, nil, false)
		recorder := &issue170OrderRecorder{}
		h, opts, taskID, gen := issue170WaitingHumanRun(t, srv, rig.url, recorder)
		issue170Restart(t, h, opts)

		_, err := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
		require.Error(t, err)

		issue170Restart(t, h, opts)
		issue170CompleteWith(t, h.ctx, srv.store, taskID,
			model.TaskStatusSucceeded, "issue170-success", "",
			[]model.ArtifactRef{{Name: "report", BlobKey: "artifacts/report.txt", SizeBytes: 12}})
		srv.store.setAckHook(func() { recorder.record("ack") })

		_, err = h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
		require.NoError(t, err, "the retry must resolve the 409 through receipt adoption or human wait")
		require.Contains(t, rig.statuses(), http.StatusConflict, "retry must hit the real 409")

		submits, _ := srv.store.submitsCopy()
		assert.Len(t, submits, 1, "rejected wake must not resubmit")
		record := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), issue170Worker)
		assert.Equal(t, taskID, record["task_id"], "identity must not change")
		assert.Equal(t, float64(gen), record["generation"])
		assert.Equal(t, float64(1), record["current_epoch"])
		assert.Equal(t, uint64(1), srv.store.snapshot(taskID).Attempt)
		assert.Equal(t, float64(gen), record["terminal_adopted_generation"],
			"success must be adopted on the original task")
		assert.NotEqual(t, true, record["terminal_ack_pending"])
		assert.Equal(t, []string{"pin", "ack"}, recorder.snapshot(), "artifact pin must precede terminal ACK")
	})

	t.Run("WAITING_HUMAN keeps the new decision answerable on the original task", func(t *testing.T) {
		t.Parallel()
		srv := newRealNibTestServer(t)
		rig := newIssue170Rig(t, srv, model.TaskStatusDecisionAnswered, nil, false)
		h, opts, taskID, gen := issue170WaitingHumanRun(t, srv, rig.url, nil)
		issue170Restart(t, h, opts)

		_, err := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
		require.Error(t, err)

		issue170Restart(t, h, opts)
		resp, err := srv.store.WaitHuman(h.ctx, &task.WaitHumanReq{
			TaskID: taskID, Generation: gen, DecisionID: "issue170-decision-2",
		})
		require.NoError(t, err)
		require.True(t, resp.Accepted, resp.Reason)

		_, err = h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
		require.NoError(t, err, "the retry must resolve the 409 through receipt adoption or human wait")
		require.Contains(t, rig.statuses(), http.StatusConflict, "retry must hit the real 409")

		submits, _ := srv.store.submitsCopy()
		assert.Len(t, submits, 1, "rejected wake must not resubmit")
		got := qcNodeSummary(t, h, issue170Worker)
		assert.Equal(t, run.StatusWaitingHuman, got.Status)
		assert.Equal(t, taskID, got.TaskID, "identity must not change")
		assert.Equal(t, gen, got.Generation)
		assert.Equal(t, uint64(1), got.CurrentEpoch)
		assert.Equal(t, uint64(1), srv.store.snapshot(taskID).Attempt)
		record := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), issue170Worker)
		assert.Equal(t, "issue170-decision-2", record["pending_decision_id"],
			"new human decision must stay answerable on the original task")
		assert.NotEqual(t, true, record["decision_answered"])
	})
}
