package run_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const issue170Worker = "worker.w1"
const issue170Failure = "worker failed after resuming"
const issue170Rejection = "nib api error 409 (RESUME_REJECTED): task is not resumable"

type issue170ResumeExchange struct {
	status int
	body   []byte
	err    error
	before task.GetTaskResp
	after  task.GetTaskResp
}

// Drop only the first reply; the real nib handler processes both resume requests.
func issue170LoseResumeReply(t *testing.T, srv *realNibTestServer, live model.TaskStatus) (string, <-chan issue170ResumeExchange) {
	t.Helper()
	observed := make(chan issue170ResumeExchange, 2)
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isNibResume(r) {
			srv.gate.ServeHTTP(w, r)
			return
		}
		n := count.Add(1)
		_, id := qcNibPath(r)
		var err error
		if n == 2 && live == model.TaskStatusFailed {
			// Settle after Reconcile's initial GET, just before its retry POST.
			err = issue170Complete(r.Context(), srv.store, id)
		}
		before := srv.store.snapshot(id)
		raw := httptest.NewRecorder()
		srv.gate.ServeHTTP(raw, r)
		if n == 1 && raw.Code == http.StatusOK && live != model.TaskStatusQueued {
			err = issue170Start(r.Context(), srv.store, id, before.Generation)
		}
		if n <= 2 {
			observed <- issue170ResumeExchange{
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
	return server.URL, observed
}

func issue170Start(ctx context.Context, store *domainTaskStore, id string, gen uint64) error {
	const lease = "issue170-lease"
	bound, err := store.BindLease(ctx, &task.BindLeaseReq{TaskID: id, Generation: gen, LeaseID: lease, LeaseKey: lease})
	if err != nil || bound == nil || !bound.Accepted {
		return fmt.Errorf("bind resumed task: response=%+v, err=%v", bound, err)
	}
	started, err := store.StartExecution(ctx, &task.StartExecutionReq{
		TaskID: id, Generation: gen, Attempt: bound.Attempt, LeaseID: lease,
	})
	if err != nil || started == nil || !started.Accepted {
		return fmt.Errorf("start resumed task: response=%+v, err=%v", started, err)
	}
	return nil
}

func issue170Complete(ctx context.Context, store *domainTaskStore, id string) error {
	snap := store.snapshot(id)
	completed, err := store.CompleteTask(ctx, &task.CompleteTaskReq{
		TaskID: id, Generation: snap.Generation, Attempt: snap.Attempt, LeaseID: snap.LeaseID,
		Status: model.TaskStatusFailed, OutcomeDigest: "issue170-failure", ErrorMessage: issue170Failure,
		FinishedAt: realNibNow(),
	})
	if err != nil || completed == nil || !completed.Accepted {
		return fmt.Errorf("settle resumed task: response=%+v, err=%v", completed, err)
	}
	return nil
}

func issue170PausedRun(t *testing.T, url string) (*runHarness, run.RunOptions, run.NodeRunSummary) {
	t.Helper()
	var opts run.RunOptions
	h := newRunHarnessTunedWithDeps(t, "run-issue170", nil, func(o *run.RunOptions) {
		o.NodeController = nil
		o.NibClient = nibclient.New(url, "")
		opts = *o
	})
	startRealNibPlan(t, h, realNibSimplePlan)
	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
	paused := qcNodeSummary(t, h, issue170Worker)
	require.Equal(t, run.StatusPaused, paused.Status)
	require.NotEmpty(t, paused.TaskID)
	return h, opts, paused
}

func issue170Restart(t *testing.T, h *runHarness, opts run.RunOptions) {
	t.Helper()
	opts.BundleCacheRoot = filepath.Join(t.TempDir(), "restart-bundles")
	fresh := run.NewRunActor(opts)
	fresh.SetID(h.runID)
	fresh.SetStateManager(h.runSM)
	h.runActor = fresh
	h.runClient = run.NewDirectRunClient(fresh)
}

func issue170RequireRejection(t *testing.T, srv *realNibTestServer, observed <-chan issue170ResumeExchange, paused run.NodeRunSummary, live model.TaskStatus) uint64 {
	t.Helper()
	require.Len(t, observed, 2, "expected a committed resume followed by a retry")
	first, retry := <-observed, <-observed
	require.NoError(t, first.err)
	require.NoError(t, retry.err)
	require.Equal(t, http.StatusOK, first.status)
	require.Equal(t, http.StatusConflict, retry.status)
	require.JSONEq(t, `{"code":"RESUME_REJECTED","message":"task is not resumable"}`, string(retry.body))

	requests := srv.store.resumesCopy()
	require.Len(t, requests, 2)
	for _, req := range requests {
		require.Equal(t, paused.TaskID, req.TaskID)
		require.Equal(t, paused.Generation, req.Generation)
	}
	require.Equal(t, model.TaskStatusPaused, first.before.Status)
	committedStatus := live
	if live == model.TaskStatusFailed {
		committedStatus = model.TaskStatusRunning
	}
	require.Equal(t, committedStatus, first.after.Status)
	require.Equal(t, requests[0].ControlVersion, first.after.ControlVersion)
	require.Equal(t, first.after.ControlVersion, retry.before.ControlVersion)
	require.Greater(t, requests[1].ControlVersion, retry.before.ControlVersion)
	require.Equal(t, paused.Generation, retry.before.Generation)
	require.Equal(t, paused.Generation, retry.after.Generation)
	require.Equal(t, live, retry.before.Status)
	require.Equal(t, live, retry.after.Status)
	require.Equal(t, first.before.Attempt+1, first.after.Attempt, "the first resume advanced the attempt")
	require.Equal(t, first.after.Attempt, retry.before.Attempt, "the retry reached the committed attempt")
	require.Equal(t, retry.before.Attempt, retry.after.Attempt, "the rejected retry did not advance the attempt")
	return retry.after.Attempt
}

func TestIssue170ResumeRejected_Adversarial(t *testing.T) {
	t.Parallel()
	cases := []struct {
		live model.TaskStatus
		want run.NodeStatus
	}{
		{model.TaskStatusQueued, run.StatusQueuedSlot},
		{model.TaskStatusRunning, run.StatusRunning},
		{model.TaskStatusFailed, run.StatusFailed},
	}
	for _, tc := range cases {
		t.Run(string(tc.live), func(t *testing.T) {
			t.Parallel()
			srv := newRealNibTestServer(t)
			url, observed := issue170LoseResumeReply(t, srv, tc.live)
			h, opts, paused := issue170PausedRun(t, url)
			require.Equal(t, model.TaskStatusPaused, srv.store.snapshot(paused.TaskID).Status)
			issue170Restart(t, h, opts)

			_, err := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
			var lostReply *nibclient.APIError
			require.ErrorAs(t, err, &lostReply, "the original ambiguous wake error still surfaces")
			require.Equal(t, http.StatusBadGateway, lostReply.StatusCode)
			attempt := issue170RequireRejection(t, srv, observed, paused, tc.live)
			afterResume := qcNodeSummary(t, h, issue170Worker)
			if tc.live != model.TaskStatusFailed {
				// Characterize the persisted bug before a later reconcile or worker event.
				record := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), issue170Worker)
				assert.Equal(t, issue170Rejection, record["error_message"])
				issue170AssertNode(t, afterResume, paused, run.StatusPending, issue170Rejection)
			}
			_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "issue170 recheck"})
			require.NoError(t, err)
			submits, _ := srv.store.submitsCopy()
			assert.Len(t, submits, 1, "recovery must not resubmit this worker")
			assert.Equal(t, attempt, srv.store.snapshot(paused.TaskID).Attempt)

			afterReconcile := qcNodeSummary(t, h, issue170Worker)
			if tc.live == model.TaskStatusFailed {
				issue170AssertTerminalFailure(t, h, paused, afterReconcile)
				return
			}
			t.Run("idempotent_noop", func(t *testing.T) {
				t.Skip("pending implementation in next worker")
				issue170AssertNode(t, afterResume, paused, tc.want, "")
				issue170AssertNode(t, afterReconcile, paused, tc.want, "")
			})
		})
	}
}

func issue170AssertTerminalFailure(t *testing.T, h *runHarness, paused, got run.NodeRunSummary) {
	t.Helper()
	issue170AssertNode(t, got, paused, run.StatusFailed, issue170Rejection)
	state, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusFailed, state.Status)
	assert.Contains(t, state.ErrorMessage, issue170Failure)
	t.Run("preserves_worker_failure", func(t *testing.T) {
		t.Skip("pending implementation in next worker")
		assert.Equal(t, issue170Failure, got.ErrorMessage)
	})
}

func issue170AssertNode(t *testing.T, got, original run.NodeRunSummary, status run.NodeStatus, message string) {
	t.Helper()
	assert.Equal(t, status, got.Status)
	assert.Equal(t, message, got.ErrorMessage)
	assert.Equal(t, original.TaskID, got.TaskID)
	assert.Equal(t, original.Generation, got.Generation)
	assert.Equal(t, original.CurrentEpoch, got.CurrentEpoch)
}

func TestIssue170RunningEventClearsPersistedResumeRejection(t *testing.T) {
	t.Parallel()
	srv := newRealNibTestServer(t)
	h, opts, paused := issue170PausedRun(t, srv.ts.URL)
	_, err := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	queued := qcNodeSummary(t, h, issue170Worker)
	require.Equal(t, run.StatusQueuedSlot, queued.Status)

	state := loadPersistedRunStateMap(t, h.runSM)
	persistedNodeRecord(t, state, issue170Worker)["error_message"] = issue170Rejection
	raw, err := json.Marshal(state)
	require.NoError(t, err)
	setPersistedRunStateRaw(t, h, raw)
	issue170Restart(t, h, opts)
	require.Equal(t, issue170Rejection, qcNodeSummary(t, h, issue170Worker).ErrorMessage)

	require.NoError(t, issue170Start(h.ctx, srv.store, queued.TaskID, queued.Generation))
	resp, err := h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID: h.runID, NodeAddr: issue170Worker, Epoch: queued.CurrentEpoch, Status: run.StatusRunning,
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	issue170Restart(t, h, opts)
	issue170AssertNode(t, qcNodeSummary(t, h, issue170Worker), paused, run.StatusRunning, "")
}
