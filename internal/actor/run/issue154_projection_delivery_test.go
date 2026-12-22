package run_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newRealNibTunedHarness(t *testing.T, runID string, srv *realNibTestServer, tune func(*run.RunOptions)) *runHarness {
	t.Helper()
	return newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibClient = nibclient.New(srv.ts.URL, "")
		if tune != nil {
			tune(opts)
		}
	})
}

func bindIssue154Lease(t *testing.T, srv *realNibTestServer, h *runHarness) string {
	t.Helper()
	startRealNibPlan(t, h, realNibSimplePlan)
	nodeState := qcNodeSummary(t, h, "worker.w1")
	require.NotEmpty(t, nodeState.TaskID)
	bindResp, err := srv.store.BindLease(h.ctx, &task.BindLeaseReq{
		TaskID:     nodeState.TaskID,
		Generation: nodeState.Generation,
		LeaseID:    "lease-issue154-proj",
		LeaseKey:   "lease-key-issue154-proj",
	})
	require.NoError(t, err)
	require.True(t, bindResp.Accepted, bindResp.Reason)
	return nodeState.TaskID
}

type pausedSaveFailure struct {
	mu       sync.Mutex
	failAt   int
	attempts int
}

func (p *pausedSaveFailure) hook(_ string, data []byte) error {
	var snap struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(data, &snap); err != nil || snap.Status != string(run.RunStatusPaused) {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.attempts++
	if p.failAt > 0 && p.attempts == p.failAt {
		return errors.New("injected transient state save failure")
	}
	return nil
}

func (p *pausedSaveFailure) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.attempts
}

// TestIssue154_CommittedPausedProjectsDespiteSecondSaveFailure reproduces QC-001: a cooperative
// pause resend commits PAUSED in one transaction; a transient failure on any redundant follow-up
// write must not skip projecting the committed transition to OperatorActor and run events.
func TestIssue154_CommittedPausedProjectsDespiteSecondSaveFailure(t *testing.T) {
	srv := newRealNibTestServer(t)
	h := newRealNibTunedHarness(t, "run-issue154-qc001", srv, nil)
	taskID := bindIssue154Lease(t, srv, h)

	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, qcRunStatus(t, h))
	srv.store.confirmAllReleases(taskID)

	hook := &pausedSaveFailure{failAt: 2}
	h.runSM.mu.Lock()
	h.runSM.saveHook = hook.hook
	h.runSM.mu.Unlock()

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "confirm_release"})
	require.NoError(t, err)
	assert.Equal(t, 2, hook.count(),
		"PAUSED commits one transition carrying its projection marker and one marker-clear transaction")
	assert.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
	assert.Equal(t, model.TaskStatusPaused, srv.store.snapshot(taskID).Status)
	assert.Equal(t, run.RunStatusPaused, issue154ListedStatus(t, h))
	assert.True(t, issue154PublishedStatus(h.events, h.runID, run.RunStatusPaused))
}

// TestIssue154_CommittedPausedProjectsWhenActionReportsError reproduces the QC-001 ordering where
// the PAUSED transaction is already durable when the state store's response reports an error.
// Reconcile surfaces the error, but must still project the committed PAUSED transition.
func TestIssue154_CommittedPausedProjectsWhenActionReportsError(t *testing.T) {
	srv := newRealNibTestServer(t)
	h := newRealNibTunedHarness(t, "run-issue154-qc001-error", srv, nil)
	taskID := bindIssue154Lease(t, srv, h)

	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	srv.store.confirmAllReleases(taskID)

	failedOnce := false
	h.runSM.mu.Lock()
	h.runSM.postSaveHook = func(_ string, data []byte) error {
		var snap struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(data, &snap); err != nil || snap.Status != string(run.RunStatusPaused) {
			return nil
		}
		if failedOnce {
			return nil
		}
		failedOnce = true
		return errors.New("injected post-commit state save error")
	}
	h.runSM.mu.Unlock()

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "confirm_release"})
	require.Error(t, err, "the post-commit save error is still surfaced by Reconcile")
	assert.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
	assert.Equal(t, run.RunStatusPaused, issue154ListedStatus(t, h),
		"a committed PAUSED transition must project its index update despite the save error")
	assert.True(t, issue154PublishedStatus(h.events, h.runID, run.RunStatusPaused),
		"a committed PAUSED transition must publish its projection event despite the save error")
}

type flakyOperatorIndex struct {
	inner       run.OperatorIndex
	mu          sync.Mutex
	failByState map[run.RunStatus]int
	attempts    []run.RunStatus
	successes   []run.RunStatus
}

func (f *flakyOperatorIndex) setFailures(status run.RunStatus, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failByState == nil {
		f.failByState = make(map[run.RunStatus]int)
	}
	f.failByState[status] = n
}

func (f *flakyOperatorIndex) UpsertRun(ctx context.Context, req *run.UpsertRunReq) (*run.UpsertRunResp, error) {
	status := req.Summary.Status
	f.mu.Lock()
	f.attempts = append(f.attempts, status)
	if f.failByState[status] > 0 {
		f.failByState[status]--
		f.mu.Unlock()
		return nil, errors.New("injected UpsertRun failure")
	}
	f.mu.Unlock()
	resp, err := f.inner.UpsertRun(ctx, req)
	if err == nil {
		f.mu.Lock()
		f.successes = append(f.successes, status)
		f.mu.Unlock()
	}
	return resp, err
}

func (f *flakyOperatorIndex) RemoveRun(ctx context.Context, req *run.RemoveRunReq) (*run.RemoveRunResp, error) {
	return f.inner.RemoveRun(ctx, req)
}

func (f *flakyOperatorIndex) successCount(status run.RunStatus) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, s := range f.successes {
		if s == status {
			count++
		}
	}
	return count
}

type flakyEventPublisher struct {
	inner       run.EventPublisher
	mu          sync.Mutex
	failByState map[run.RunStatus]int
	successes   []run.RunStatus
}

func (f *flakyEventPublisher) setFailures(status run.RunStatus, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failByState == nil {
		f.failByState = make(map[run.RunStatus]int)
	}
	f.failByState[status] = n
}

func (f *flakyEventPublisher) PublishEvent(ctx context.Context, pubsubName, topic string, data any) error {
	status, _ := eventRunStatus(data)
	f.mu.Lock()
	if status != "" && f.failByState[status] > 0 {
		f.failByState[status]--
		f.mu.Unlock()
		return errors.New("injected PublishEvent failure")
	}
	f.mu.Unlock()
	err := f.inner.PublishEvent(ctx, pubsubName, topic, data)
	if err == nil && status != "" {
		f.mu.Lock()
		f.successes = append(f.successes, status)
		f.mu.Unlock()
	}
	return err
}

func (f *flakyEventPublisher) successCount(status run.RunStatus) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, s := range f.successes {
		if s == status {
			count++
		}
	}
	return count
}

func eventRunStatus(data any) (run.RunStatus, bool) {
	ev, ok := data.(map[string]any)
	if !ok {
		return "", false
	}
	status, ok := ev["status"].(run.RunStatus)
	return status, ok
}

func issue154PersistedPendingProjection(t *testing.T, h *runHarness) map[string]any {
	t.Helper()
	h.runSM.mu.Lock()
	raw := append([]byte(nil), h.runSM.persisted["run_actor_v1"]...)
	h.runSM.mu.Unlock()
	require.NotEmpty(t, raw)
	var state map[string]any
	require.NoError(t, json.Unmarshal(raw, &state))
	pending, _ := state["pending_run_projection"].(map[string]any)
	return pending
}

// TestIssue154_PausedProjectionFailuresRetriedWhileParked reproduces QC-002: transient
// OperatorActor upsert and event publish failures while settling PAUSED are persisted and retried
// on later reminder-driven reconcile turns even though the run is parked.
func TestIssue154_PausedProjectionFailuresRetriedWhileParked(t *testing.T) {
	cases := []struct {
		name        string
		failUpsert  bool
		failPublish bool
	}{
		{name: "upsert_only", failUpsert: true},
		{name: "publish_only", failPublish: true},
		{name: "both", failUpsert: true, failPublish: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newRealNibTestServer(t)
			var idx *flakyOperatorIndex
			var pub *flakyEventPublisher
			h := newRealNibTunedHarness(t, "run-issue154-qc002", srv, func(opts *run.RunOptions) {
				idx = &flakyOperatorIndex{inner: opts.OperatorIndex}
				pub = &flakyEventPublisher{inner: opts.EventPublisher}
				opts.OperatorIndex = idx
				opts.EventPublisher = pub
			})
			taskID := bindIssue154Lease(t, srv, h)

			_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
			require.NoError(t, err)
			require.Equal(t, run.RunStatusPausing, qcRunStatus(t, h))
			srv.store.confirmAllReleases(taskID)

			if tc.failUpsert {
				idx.setFailures(run.RunStatusPaused, 1)
			}
			if tc.failPublish {
				pub.setFailures(run.RunStatusPaused, 1)
			}
			_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "confirm_release"})
			require.NoError(t, err)
			require.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))

			if tc.failUpsert {
				assert.Equal(t, run.RunStatusPausing, issue154ListedStatus(t, h),
					"failed upsert must leave the index stale until retry")
				assert.Zero(t, idx.successCount(run.RunStatusPaused))
			} else {
				assert.Equal(t, run.RunStatusPaused, issue154ListedStatus(t, h))
				assert.Equal(t, 1, idx.successCount(run.RunStatusPaused))
			}
			if tc.failPublish {
				assert.Zero(t, pub.successCount(run.RunStatusPaused))
			} else {
				assert.Equal(t, 1, pub.successCount(run.RunStatusPaused))
			}
			pending := issue154PersistedPendingProjection(t, h)
			require.NotNil(t, pending, "incomplete PAUSED projection must be persisted")
			assert.Equal(t, string(run.RunStatusPaused), pending["status"])
			assert.Equal(t, tc.failUpsert, pending["upsert"] == true)
			assert.Equal(t, tc.failPublish, pending["publish"] == true)
			assert.True(t, h.remSched.isRegistered(run.DefaultReconcileReminderName))

			h.runActor.ReminderCall(run.DefaultReconcileReminderName, nil, "", "")

			assert.Equal(t, run.RunStatusPaused, issue154ListedStatus(t, h))
			assert.Equal(t, 1, idx.successCount(run.RunStatusPaused))
			assert.Equal(t, 1, pub.successCount(run.RunStatusPaused),
				"retry must deliver PAUSED once without duplicating an already successful leg")
			assert.Nil(t, issue154PersistedPendingProjection(t, h))

			h.runActor.ReminderCall(run.DefaultReconcileReminderName, nil, "", "")
			assert.False(t, h.remSched.isRegistered(run.DefaultReconcileReminderName),
				"a parked run with no pending projection unregisters its reconcile reminder")
		})
	}
}

// TestIssue154_StalePendingPausedProjectionDoesNotRegressResumedRun verifies QC-002's fencing:
// once a newer status supersedes a pending PAUSED projection, retries must discard the stale
// marker without publishing or indexing PAUSED.
func TestIssue154_StalePendingPausedProjectionDoesNotRegressResumedRun(t *testing.T) {
	srv := newRealNibTestServer(t)
	var idx *flakyOperatorIndex
	var pub *flakyEventPublisher
	h := newRealNibTunedHarness(t, "run-issue154-qc002-stale", srv, func(opts *run.RunOptions) {
		idx = &flakyOperatorIndex{inner: opts.OperatorIndex}
		pub = &flakyEventPublisher{inner: opts.EventPublisher}
		opts.OperatorIndex = idx
		opts.EventPublisher = pub
	})
	taskID := bindIssue154Lease(t, srv, h)

	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	srv.store.confirmAllReleases(taskID)

	idx.setFailures(run.RunStatusPaused, 1)
	pub.setFailures(run.RunStatusPaused, 1)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "confirm_release"})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
	require.NotNil(t, issue154PersistedPendingProjection(t, h))

	resp, err := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, resp.Resumed)

	assert.Equal(t, run.RunStatusRunning, issue154ListedStatus(t, h))
	assert.Zero(t, idx.successCount(run.RunStatusPaused),
		"a superseded PAUSED projection must never reach the OperatorActor index")
	assert.Zero(t, pub.successCount(run.RunStatusPaused),
		"a superseded PAUSED projection must never be published")
	assert.Nil(t, issue154PersistedPendingProjection(t, h))
}

// TestIssue154_RejectedPausedSaveIsNotProjectedOrUnregistered reproduces QC-005: a PAUSED write
// rejected before commit keeps the staged value readable through the production state manager's
// Get, so the actor must flush it and reload durable PAUSING rather than projecting or letting the
// reminder believe the run settled.
func TestIssue154_RejectedPausedSaveIsNotProjectedOrUnregistered(t *testing.T) {
	srv := newRealNibTestServer(t)
	var idx *flakyOperatorIndex
	var pub *flakyEventPublisher
	h := newRealNibTunedHarness(t, "run-issue154-qc005", srv, func(opts *run.RunOptions) {
		idx = &flakyOperatorIndex{inner: opts.OperatorIndex}
		pub = &flakyEventPublisher{inner: opts.EventPublisher}
		opts.OperatorIndex = idx
		opts.EventPublisher = pub
	})
	taskID := bindIssue154Lease(t, srv, h)

	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, qcRunStatus(t, h))
	srv.store.confirmAllReleases(taskID)

	hook := &pausedSaveFailure{failAt: 1}
	h.runSM.mu.Lock()
	h.runSM.saveHook = hook.hook
	h.runSM.mu.Unlock()

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "confirm_release"})
	require.Error(t, err, "the rejected PAUSED transaction is surfaced")
	assert.Equal(t, 1, hook.count())

	assert.Equal(t, run.RunStatusPausing, qcRunStatus(t, h),
		"a rejected save must leave the durable run PAUSING despite the staged value")
	assert.Equal(t, run.RunStatusPausing, issue154ListedStatus(t, h),
		"an uncommitted PAUSED must never update the OperatorActor index")
	assert.Zero(t, idx.successCount(run.RunStatusPaused))
	assert.Zero(t, pub.successCount(run.RunStatusPaused))
	assert.Nil(t, issue154PersistedPendingProjection(t, h),
		"a rejected PAUSED transaction must not leave a projection marker")
	assert.True(t, h.remSched.isRegistered(run.DefaultReconcileReminderName),
		"the reminder must stay armed to retry the rejected pause settle")

	h.runSM.mu.Lock()
	h.runSM.saveHook = nil
	h.runSM.mu.Unlock()
	h.runActor.ReminderCall(run.DefaultReconcileReminderName, nil, "", "")

	assert.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
	assert.Equal(t, run.RunStatusPaused, issue154ListedStatus(t, h))
	assert.Equal(t, 1, idx.successCount(run.RunStatusPaused))
	assert.Equal(t, 1, pub.successCount(run.RunStatusPaused))
	assert.Nil(t, issue154PersistedPendingProjection(t, h))
}

// TestIssue154_PausedCrashAfterCommitReplaysProjectionFromFreshActor reproduces QC-006: the
// PAUSED transaction commits its pending projection intent atomically, so a process exit before
// any OperatorActor or PubSub call is replayed by a fresh actor on the next reminder.
func TestIssue154_PausedCrashAfterCommitReplaysProjectionFromFreshActor(t *testing.T) {
	srv := newRealNibTestServer(t)
	h := newRealNibTunedHarness(t, "run-issue154-qc006", srv, nil)
	taskID := bindIssue154Lease(t, srv, h)

	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	srv.store.confirmAllReleases(taskID)

	crashed := false
	h.runSM.mu.Lock()
	h.runSM.postSaveHook = func(_ string, data []byte) error {
		var snap struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(data, &snap); err != nil || snap.Status != string(run.RunStatusPaused) {
			return nil
		}
		if !crashed {
			crashed = true
			panic("simulated process exit after PAUSED commit before projection")
		}
		return nil
	}
	h.runSM.mu.Unlock()

	recovered := func() (panicked any) {
		defer func() { panicked = recover() }()
		_, _ = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "confirm_release"})
		return nil
	}()
	require.NotNil(t, recovered, "the commit hook must interrupt the actor before projection")

	persisted := issue154PersistedPendingProjection(t, h)
	require.NotNil(t, persisted, "PAUSED commit must persist its projection intent atomically")
	assert.Equal(t, string(run.RunStatusPaused), persisted["status"])
	assert.Equal(t, true, persisted["upsert"])
	assert.Equal(t, true, persisted["publish"])
	assert.Equal(t, run.RunStatusPausing, issue154ListedStatus(t, h),
		"the crash happened before any projection call")
	assert.False(t, issue154PublishedStatus(h.events, h.runID, run.RunStatusPaused))

	h.rebuildColdRunActor(t)
	h.runActor.ReminderCall(run.DefaultReconcileReminderName, nil, "", "")

	assert.Equal(t, run.RunStatusPaused, issue154ListedStatus(t, h),
		"a fresh actor must replay the pending PAUSED upsert from the durable marker")
	assert.True(t, issue154PublishedStatus(h.events, h.runID, run.RunStatusPaused),
		"a fresh actor must replay the pending PAUSED event from the durable marker")
	assert.Nil(t, issue154PersistedPendingProjection(t, h),
		"the projection marker clears only after delivery completes")
}

// TestIssue154_AfterStepPausedCrashAfterCommitReplaysProjectionFromFreshActor reproduces the
// remaining QC-006 crash window: the after-chain settle commits PAUSED without an intent marker.
// A process exit immediately after that save must leave replayable projection work for a fresh
// actor once the marker is written atomically with the PAUSED state transaction.
func TestIssue154_AfterStepPausedCrashAfterCommitReplaysProjectionFromFreshActor(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-issue154-qc006-after", `
action "tool" "publish" {
  tool = go_tool.list.id
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [action.tool.publish]
}
`)

	release, _ := blockActionDispatches(h)
	defer close(release)

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitAfterDispatches(t, h, 1)
	host := afterChainNode(t, h, "worker.w1")
	require.Len(t, host.AfterSteps, 1)
	require.Equal(t, run.StatusRunning, host.AfterSteps[0].Status)

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, afterChainState(t, h).Status)
	require.Equal(t, run.RunStatusPausing, issue154ListedStatus(t, h))

	crashed := false
	h.runSM.mu.Lock()
	h.runSM.postSaveHook = func(_ string, data []byte) error {
		var snap struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(data, &snap); err != nil || snap.Status != string(run.RunStatusPaused) {
			return nil
		}
		if !crashed {
			crashed = true
			panic("simulated process exit after after-step PAUSED commit before projection")
		}
		return nil
	}
	h.runSM.mu.Unlock()

	recovered := func() (panicked any) {
		defer func() { panicked = recover() }()
		_, _ = h.runActor.OnAfterStepResult(h.ctx, &run.AfterStepResultNotification{
			RunID:        h.runID,
			HostNodeAddr: "worker.w1",
			Epoch:        host.CurrentEpoch,
			StepIndex:    0,
			Succeeded:    true,
		})
		return nil
	}()
	require.NotNil(t, recovered, "the commit hook must interrupt the actor before projection")

	h.runSM.mu.Lock()
	h.runSM.postSaveHook = nil
	h.runSM.mu.Unlock()

	persisted := issue154PersistedPendingProjection(t, h)
	require.NotNil(t, persisted, "the after-step PAUSED commit must persist its projection intent atomically")
	assert.Equal(t, string(run.RunStatusPaused), persisted["status"])
	assert.Equal(t, true, persisted["upsert"])
	assert.Equal(t, true, persisted["publish"])
	assert.Equal(t, run.RunStatusPausing, issue154ListedStatus(t, h),
		"the crash happened before any projection call")
	assert.False(t, issue154PublishedStatus(h.events, h.runID, run.RunStatusPaused))

	h.rebuildColdRunActor(t)
	h.runActor.ReminderCall(run.DefaultReconcileReminderName, nil, "", "")

	assert.Equal(t, run.RunStatusPaused, issue154ListedStatus(t, h),
		"a fresh actor must replay the pending after-step PAUSED upsert from the durable marker")
	assert.True(t, issue154PublishedStatus(h.events, h.runID, run.RunStatusPaused),
		"a fresh actor must replay the pending after-step PAUSED event from the durable marker")
	assert.Nil(t, issue154PersistedPendingProjection(t, h),
		"the projection marker clears only after delivery completes")
}

// TestIssue154_EventOnlyCallbackPreservesDurablePausedUpsert reproduces QC-008: a forced pause
// commits PAUSED with an unattempted upsert leg while projection delivery fails. A cold actor's
// late successful after-step callback then fails only the event publication; that failure must
// merge with the durable marker instead of replacing it with publish-only work.
func TestIssue154_EventOnlyCallbackPreservesDurablePausedUpsert(t *testing.T) {
	t.Parallel()
	var idx *flakyOperatorIndex
	var pub *flakyEventPublisher
	h := startPauseGraceRun(t, "run-issue154-qc008", pauseSingleWorkerHCL, func(opts *run.RunOptions) {
		idx = &flakyOperatorIndex{inner: opts.OperatorIndex}
		pub = &flakyEventPublisher{inner: opts.EventPublisher}
		idx.setFailures(run.RunStatusPaused, 1)
		pub.setFailures(run.RunStatusPaused, 1)
		opts.OperatorIndex = idx
		opts.EventPublisher = pub
	})
	patchPauseSingleState(t, h, func(doc map[string]any) {
		rec := pauseSingleNodeDoc(t, doc, "worker.w1")
		rec["status"] = string(run.StatusRunning)
		rec["after_steps"] = []any{
			map[string]any{
				"index": 0, "address": "action.tool.publish", "kind": "action",
				"status": string(run.StatusRunning), "dispatch_in_flight": true,
			},
		}
	})
	markPauseGracePausing(t, h, h.clock.Now().Add(-time.Second))

	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)
	persisted := issue154PersistedPendingProjection(t, h)
	require.NotNil(t, persisted)
	assert.Equal(t, true, persisted["upsert"])
	assert.Equal(t, true, persisted["publish"])
	assert.NotEqual(t, run.RunStatusPaused, issue154ListedStatus(t, h),
		"the failed upsert must leave the OperatorActor index stale")
	assert.False(t, issue154PublishedStatus(h.events, h.runID, run.RunStatusPaused))

	failuresLeft := 2
	h.events.mu.Lock()
	h.events.failHook = func(data any) error {
		if failuresLeft > 0 {
			if status, ok := eventRunStatus(data); ok && status == run.RunStatusPaused {
				failuresLeft--
				return errors.New("transient publish failure")
			}
		}
		return nil
	}
	h.events.mu.Unlock()

	h.rebuildColdRunActor(t)
	host := afterChainNode(t, h, "worker.w1")
	resp, err := h.runActor.OnAfterStepResult(h.ctx, &run.AfterStepResultNotification{
		RunID:        h.runID,
		HostNodeAddr: "worker.w1",
		Epoch:        host.CurrentEpoch,
		StepIndex:    0,
		Succeeded:    true,
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)

	assert.Equal(t, run.RunStatusPaused, issue154ListedStatus(t, h),
		"the event-only callback must not erase the durable upsert leg")
	assert.False(t, issue154PublishedStatus(h.events, h.runID, run.RunStatusPaused))
	pending := issue154PersistedPendingProjection(t, h)
	require.NotNil(t, pending)
	assert.Equal(t, true, pending["publish"])

	h.events.mu.Lock()
	h.events.failHook = nil
	h.events.mu.Unlock()
	h.runActor.ReminderCall(run.DefaultReconcileReminderName, nil, "", "")

	assert.Equal(t, run.RunStatusPaused, issue154ListedStatus(t, h))
	assert.True(t, issue154PublishedStatus(h.events, h.runID, run.RunStatusPaused))
	assert.Nil(t, issue154PersistedPendingProjection(t, h))
}
