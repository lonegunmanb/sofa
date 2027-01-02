package run_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func issue212FailedNodeWithCheckpoint(t *testing.T, runID string) (*issue157NibClient, *runHarness, run.NodeRunSummary) {
	t.Helper()
	fake := newIssue157NibClient()
	h := startIssue157Run(t, runID, fake)
	failed := failIssue157Node(t, h, fake, "worker.w1", "first failure")
	blobKey := "runs/" + h.runID + "/checkpoints/worker.w1/seq-000006.json"
	digest, key := putIssue157Checkpoint(t, h, blobKey, 6)
	fake.setCheckpoint(failed.TaskID, issue157Checkpoint{seq: 6, digest: digest, blobKey: key})
	return fake, h, failed
}

// TestIssue212NodeResumeCounterexampleStaleGenerationAfterSecondFailure pins the exact race from
// Issue #212: a delayed auto-resume observed generation 1, a human resume advanced the node and
// it failed again at generation 2. The delayed request must be rejected with STALE_GENERATION
// instead of resuming the second failure.
func TestIssue212NodeResumeCounterexampleStaleGenerationAfterSecondFailure(t *testing.T) {
	fake, h, _ := issue212FailedNodeWithCheckpoint(t, "run-212-counterexample")

	human, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{
		NodeAddr:           "worker.w1",
		Message:            "human guidance",
		GuidanceID:         "human-guidance-1",
		ExpectedStatus:     string(run.StatusFailed),
		ExpectedGeneration: 1,
	})
	require.NoError(t, err)
	require.True(t, human.Accepted, human.ErrorMessage)
	require.Equal(t, uint64(2), human.Generation)

	// Generation 2 runs and fails again; the delayed auto-resume still carries expected_generation=1.
	failIssue157Node(t, h, fake, "worker.w1", "second failure")
	submissionsBefore := len(fake.submissions())
	delayed, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{
		NodeAddr:           "worker.w1",
		Message:            "delayed auto guidance",
		GuidanceID:         "auto-guidance-1",
		ExpectedStatus:     string(run.StatusFailed),
		ExpectedGeneration: 1,
	})
	require.NoError(t, err)
	require.False(t, delayed.Accepted, "delayed auto-resume must not resume a new failure generation")
	assert.Equal(t, run.ErrCodeStaleGeneration, delayed.StableCode)
	require.NotNil(t, delayed.ErrorMeta)
	require.NotNil(t, delayed.ErrorMeta.ExpectedGeneration)
	assert.Equal(t, uint64(1), *delayed.ErrorMeta.ExpectedGeneration)
	require.NotNil(t, delayed.ErrorMeta.ActualGeneration)
	assert.Equal(t, uint64(2), *delayed.ErrorMeta.ActualGeneration)
	require.NotNil(t, delayed.ErrorMeta.Retryable)
	assert.False(t, *delayed.ErrorMeta.Retryable)
	assert.Equal(t, submissionsBefore, len(fake.submissions()), "stale resume must not dispatch a new task")
	assert.Equal(t, run.StatusFailed, qcNodeSummary(t, h, "worker.w1").Status)
}

func TestIssue212NodeResumePreconditions(t *testing.T) {
	t.Run("stale expected generation", func(t *testing.T) {
		_, h, _ := issue212FailedNodeWithCheckpoint(t, "run-212-stale-gen")
		resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{
			NodeAddr:           "worker.w1",
			ExpectedGeneration: 7,
		})
		require.NoError(t, err)
		require.False(t, resp.Accepted)
		assert.Equal(t, run.ErrCodeStaleGeneration, resp.StableCode)
		require.NotNil(t, resp.ErrorMeta)
		assert.Equal(t, uint64(7), *resp.ErrorMeta.ExpectedGeneration)
		assert.Equal(t, uint64(1), *resp.ErrorMeta.ActualGeneration)
		require.NotNil(t, resp.ErrorMeta.Retryable)
		assert.False(t, *resp.ErrorMeta.Retryable)
		assert.Equal(t, run.StatusFailed, qcNodeSummary(t, h, "worker.w1").Status)
	})

	t.Run("unexpected status", func(t *testing.T) {
		_, h, _ := issue212FailedNodeWithCheckpoint(t, "run-212-stale-status")
		resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{
			NodeAddr:       "worker.w1",
			ExpectedStatus: string(run.StatusRunning),
		})
		require.NoError(t, err)
		require.False(t, resp.Accepted)
		assert.Equal(t, run.ErrCodeInvalidState, resp.StableCode)
		require.NotNil(t, resp.ErrorMeta)
		assert.Equal(t, string(run.StatusRunning), resp.ErrorMeta.ExpectedStatus)
		assert.Equal(t, string(run.StatusFailed), resp.ErrorMeta.ActualStatus)
		require.NotNil(t, resp.ErrorMeta.Retryable)
		assert.False(t, *resp.ErrorMeta.Retryable)
	})

	t.Run("stale control version", func(t *testing.T) {
		_, h, _ := issue212FailedNodeWithCheckpoint(t, "run-212-stale-control")
		resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{
			NodeAddr:               "worker.w1",
			ExpectedControlVersion: 9,
		})
		require.NoError(t, err)
		require.False(t, resp.Accepted)
		assert.Equal(t, run.ErrCodeStaleGeneration, resp.StableCode)
		require.NotNil(t, resp.ErrorMeta)
		assert.Equal(t, uint64(9), *resp.ErrorMeta.ExpectedControlVersion)
		assert.Equal(t, uint64(0), *resp.ErrorMeta.ActualControlVersion)
		require.NotNil(t, resp.ErrorMeta.Retryable)
		assert.False(t, *resp.ErrorMeta.Retryable)
	})

	t.Run("stale run revision", func(t *testing.T) {
		_, h, _ := issue212FailedNodeWithCheckpoint(t, "run-212-stale-revision")
		state, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
		require.NoError(t, err)
		resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{
			NodeAddr:         "worker.w1",
			ExpectedRevision: state.Revision + 5,
		})
		require.NoError(t, err)
		require.False(t, resp.Accepted)
		assert.Equal(t, run.ErrCodeStaleGeneration, resp.StableCode)
		require.NotNil(t, resp.ErrorMeta)
		assert.Equal(t, state.Revision+5, *resp.ErrorMeta.ExpectedRevision)
		assert.Equal(t, state.Revision, *resp.ErrorMeta.ActualRevision)
		require.NotNil(t, resp.ErrorMeta.Retryable)
		assert.False(t, *resp.ErrorMeta.Retryable)
	})

	t.Run("matching preconditions and omitted preconditions stay compatible", func(t *testing.T) {
		_, h, _ := issue212FailedNodeWithCheckpoint(t, "run-212-match")
		state, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
		require.NoError(t, err)
		resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{
			NodeAddr:           "worker.w1",
			ExpectedStatus:     string(run.StatusFailed),
			ExpectedGeneration: 1,
			ExpectedRevision:   state.Revision,
		})
		require.NoError(t, err)
		require.True(t, resp.Accepted, resp.ErrorMessage)

		// A second run proves an omitted-precondition caller keeps the legacy behavior.
		_, h2, _ := issue212FailedNodeWithCheckpoint(t, "run-212-legacy")
		legacy, err := h2.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{NodeAddr: "worker.w1"})
		require.NoError(t, err)
		require.True(t, legacy.Accepted, legacy.ErrorMessage)
	})
}

func TestIssue212NodeResumeRetryBudgetAndGuidanceIdempotency(t *testing.T) {
	t.Run("sequential duplicate retry", func(t *testing.T) {
		fake, h, _ := issue212FailedNodeWithCheckpoint(t, "run-212-retry-seq")
		req := &run.ResumeFailedNodeReq{
			NodeAddr:           "worker.w1",
			Message:            "continue carefully",
			GuidanceID:         "guidance-retry-1",
			ExpectedStatus:     string(run.StatusFailed),
			ExpectedGeneration: 1,
			ExtraQCRounds:      2,
		}
		first, err := h.runActor.ResumeFailedNode(h.ctx, req)
		require.NoError(t, err)
		require.True(t, first.Accepted, first.ErrorMessage)
		assert.Equal(t, 6, first.QCRoundBudget, "configured 4 rounds plus 2 extra")

		submissionsAfterFirst := len(fake.submissions())
		retry, err := h.runActor.ResumeFailedNode(h.ctx, req)
		require.NoError(t, err)
		require.True(t, retry.Accepted, retry.ErrorMessage)
		assert.Equal(t, first.GuidanceID, retry.GuidanceID)
		assert.Equal(t, first.Generation, retry.Generation)
		assert.Equal(t, 6, retry.QCRoundBudget, "retry must not add extra QC rounds again")
		assert.Equal(t, submissionsAfterFirst, len(fake.submissions()), "retry must not redispatch the node")

		rec := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "worker.w1")
		assert.Equal(t, float64(6), rec["last_resume_qc_round_budget"])
		assert.Equal(t, "guidance-retry-1", rec["last_resume_guidance_id"])

		guidanceDispatches := 0
		for _, sub := range fake.submissions() {
			payload, decErr := runner.DecodeSofaWorkerTaskPayload(sub.Payload)
			require.NoError(t, decErr)
			if payload.ResumeGuidanceID != "guidance-retry-1" {
				continue
			}
			guidanceDispatches++
			assert.Equal(t, "continue carefully", payload.ResumeGuidance)
			assert.Equal(t, 6, payload.QCRoundBudget)
		}
		assert.Equal(t, 1, guidanceDispatches, "guidance must be injected into exactly one dispatch")
	})

	t.Run("concurrent duplicate retries are atomic", func(t *testing.T) {
		fake, h, _ := issue212FailedNodeWithCheckpoint(t, "run-212-retry-concurrent")
		req := run.ResumeFailedNodeReq{
			NodeAddr:           "worker.w1",
			Message:            "concurrent guidance",
			GuidanceID:         "guidance-concurrent-1",
			ExpectedStatus:     string(run.StatusFailed),
			ExpectedGeneration: 1,
			ExtraQCRounds:      2,
		}
		const callers = 2
		resps := make([]*run.ResumeFailedNodeResp, callers)
		errs := make([]error, callers)
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				copied := req
				resps[idx], errs[idx] = h.runActor.ResumeFailedNode(h.ctx, &copied)
			}(i)
		}
		wg.Wait()
		for i := 0; i < callers; i++ {
			require.NoError(t, errs[i])
			require.True(t, resps[i].Accepted, resps[i].ErrorMessage)
			assert.Equal(t, 6, resps[i].QCRoundBudget)
			assert.Equal(t, "guidance-concurrent-1", resps[i].GuidanceID)
		}

		rec := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "worker.w1")
		assert.Equal(t, float64(6), rec["last_resume_qc_round_budget"])
		assert.Equal(t, "guidance-concurrent-1", rec["last_resume_guidance_id"])
		guidanceDispatches := 0
		for _, sub := range fake.submissions() {
			payload, decErr := runner.DecodeSofaWorkerTaskPayload(sub.Payload)
			require.NoError(t, decErr)
			if payload.ResumeGuidanceID == "guidance-concurrent-1" {
				guidanceDispatches++
			}
		}
		assert.Equal(t, 1, guidanceDispatches, "concurrent retries must inject guidance exactly once")
	})
}

func TestIssue212RunResumePreconditions(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-212-run-resume", fake)
	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Immediate: true})
	require.NoError(t, err)
	state, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPaused, state.Status)

	stale, err := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{ExpectedRevision: state.Revision + 4})
	require.NoError(t, err)
	require.False(t, stale.Resumed)
	assert.Equal(t, run.ErrCodeStaleGeneration, stale.StableCode)
	require.NotNil(t, stale.ErrorMeta)
	assert.Equal(t, state.Revision+4, *stale.ErrorMeta.ExpectedRevision)
	assert.Equal(t, state.Revision, *stale.ErrorMeta.ActualRevision)
	require.NotNil(t, stale.ErrorMeta.Retryable)
	assert.False(t, *stale.ErrorMeta.Retryable)

	statusConflict, err := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{
		ExpectedStatus: string(run.RunStatusFailed),
	})
	require.NoError(t, err)
	require.False(t, statusConflict.Resumed)
	assert.Equal(t, run.ErrCodeInvalidState, statusConflict.StableCode)
	require.NotNil(t, statusConflict.ErrorMeta)
	assert.Equal(t, string(run.RunStatusFailed), statusConflict.ErrorMeta.ExpectedStatus)
	assert.Equal(t, string(run.RunStatusPaused), statusConflict.ErrorMeta.ActualStatus)
	require.NotNil(t, statusConflict.ErrorMeta.Retryable)
	assert.False(t, *statusConflict.ErrorMeta.Retryable)

	ok, err := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{
		ExpectedStatus:   string(run.RunStatusPaused),
		ExpectedRevision: state.Revision,
	})
	require.NoError(t, err)
	require.True(t, ok.Resumed, ok.ErrorMessage)

	// Omitted preconditions retain the legacy resume behavior.
	_, err = h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Immediate: true})
	require.NoError(t, err)
	legacy, err := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, legacy.Resumed, legacy.ErrorMessage)
}

func TestIssue212CheckControlPreconditions(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-212-check-preconditions", fake)
	state, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	node := qcNodeSummary(t, h, "worker.w1")

	ok, err := h.runActor.CheckControlPreconditions(h.ctx, &run.ControlPreconditionReq{
		NodeAddr:               "worker.w1",
		ExpectedStatus:         string(node.Status),
		ExpectedGeneration:     node.Generation,
		ExpectedControlVersion: node.ControlVersion,
		ExpectedRevision:       state.Revision,
	})
	require.NoError(t, err)
	require.True(t, ok.Accepted, ok.ErrorMessage)

	stale, err := h.runActor.CheckControlPreconditions(h.ctx, &run.ControlPreconditionReq{
		NodeAddr:           "worker.w1",
		ExpectedGeneration: node.Generation + 3,
	})
	require.NoError(t, err)
	require.False(t, stale.Accepted)
	assert.Equal(t, run.ErrCodeStaleGeneration, stale.StableCode)
	require.NotNil(t, stale.ErrorMeta)
	assert.Equal(t, node.Generation+3, *stale.ErrorMeta.ExpectedGeneration)
	require.NotNil(t, stale.ErrorMeta.Retryable)
	assert.False(t, *stale.ErrorMeta.Retryable)

	statusConflict, err := h.runActor.CheckControlPreconditions(h.ctx, &run.ControlPreconditionReq{
		NodeAddr:       "worker.w1",
		ExpectedStatus: string(run.StatusFailed),
	})
	require.NoError(t, err)
	require.False(t, statusConflict.Accepted)
	assert.Equal(t, run.ErrCodeInvalidState, statusConflict.StableCode)
	assert.Equal(t, string(run.StatusFailed), statusConflict.ErrorMeta.ExpectedStatus)
	assert.Equal(t, string(node.Status), statusConflict.ErrorMeta.ActualStatus)

	// Exercise the client decode path so the structured conflict keeps sentinel identity and
	// non-retryable metadata across the RPC boundary.
	client, okClient := h.runClient.(run.ControlPreconditionClient)
	require.True(t, okClient, "direct run client must expose the optional precondition check")
	_, decodeErr := client.CheckControlPreconditions(h.ctx, &run.ControlPreconditionReq{
		NodeAddr:           "worker.w1",
		ExpectedGeneration: node.Generation + 3,
	})
	require.Error(t, decodeErr)
	assert.ErrorIs(t, decodeErr, run.ErrStaleGeneration)
	assert.False(t, run.RetryableOf(decodeErr))
	meta := run.ErrorMetaOf(decodeErr)
	require.NotNil(t, meta.ExpectedGeneration)
	assert.Equal(t, node.Generation+3, *meta.ExpectedGeneration)
}

// TestIssue212DivergeAdmissionFenceCommitRejectsStaleSource pins the admission-time fence check:
// Begin observes generation 1, a concurrent resume advances the source to generation 2, and the
// child's Commit is rejected with a non-retryable STALE_GENERATION while deleting the reservation.
func TestIssue212DivergeAdmissionFenceCommitRejectsStaleSource(t *testing.T) {
	_, h, _ := issue212FailedNodeWithCheckpoint(t, "run-212-diverge-stale")
	begin, err := h.runActor.BeginDivergeAdmission(h.ctx, &run.DivergeAdmissionReq{
		NodeAddr:           "worker.w1",
		ChildRunID:         "run-212-diverge-stale-child",
		ExpectedStatus:     string(run.StatusFailed),
		ExpectedGeneration: 1,
	})
	require.NoError(t, err)
	require.True(t, begin.Accepted, begin.ErrorMessage)
	require.NotEmpty(t, begin.Token)
	assert.Equal(t, uint64(1), begin.Generation)

	resumed, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{
		NodeAddr:           "worker.w1",
		Message:            "human resume between begin and commit",
		GuidanceID:         "guidance-diverge-stale",
		ExpectedGeneration: 1,
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted, resumed.ErrorMessage)
	assert.Equal(t, uint64(2), resumed.Generation)

	commit, err := h.runActor.CommitDivergeAdmission(h.ctx, &run.DivergeAdmissionReq{
		Token:      begin.Token,
		ChildRunID: "run-212-diverge-stale-child",
	})
	require.NoError(t, err)
	require.False(t, commit.Accepted, "stale source generation must reject the admission commit")
	assert.Equal(t, run.ErrCodeStaleGeneration, commit.StableCode)
	require.NotNil(t, commit.ErrorMeta)
	require.NotNil(t, commit.ErrorMeta.ExpectedGeneration)
	assert.Equal(t, uint64(1), *commit.ErrorMeta.ExpectedGeneration)
	require.NotNil(t, commit.ErrorMeta.ActualGeneration)
	assert.Equal(t, uint64(2), *commit.ErrorMeta.ActualGeneration)
	require.NotNil(t, commit.ErrorMeta.Retryable)
	assert.False(t, *commit.ErrorMeta.Retryable)

	// A failed commit deletes the reservation, so a retry cannot resurrect the stale admission.
	hasReservations, err := h.runSM.Contains(h.ctx, "diverge_admissions_v1")
	require.NoError(t, err)
	assert.False(t, hasReservations, "stale commit must delete the diverge admission reservation")
	again, err := h.runActor.CommitDivergeAdmission(h.ctx, &run.DivergeAdmissionReq{
		Token:      begin.Token,
		ChildRunID: "run-212-diverge-stale-child",
	})
	require.NoError(t, err)
	assert.False(t, again.Accepted)
	assert.Equal(t, run.ErrCodeInvalidState, again.StableCode)
}

// TestIssue212DivergeAdmissionRejectsDeletingSource ensures a source that is already DELETING or
// becomes DELETING before admission cannot keep a committing fence alive across finishDelete.
func TestIssue212DivergeAdmissionRejectsDeletingSource(t *testing.T) {
	t.Run("begin on deleting source", func(t *testing.T) {
		_, h, _ := issue212FailedNodeWithCheckpoint(t, "run-212-diverge-deleting-begin")
		patchPersistedRunState(t, h.runSM, func(state map[string]any) {
			state["status"] = string(run.RunStatusDeleting)
		})
		resp, err := h.runActor.BeginDivergeAdmission(h.ctx, &run.DivergeAdmissionReq{
			NodeAddr:           "worker.w1",
			ChildRunID:         "run-212-diverge-deleting-child",
			ExpectedGeneration: 1,
		})
		require.NoError(t, err)
		require.False(t, resp.Accepted, "a deleting source must not reserve a diverge admission")
		assert.Equal(t, run.ErrCodeConflict, resp.ErrorCode)
		assert.Equal(t, run.ErrCodeInvalidState, resp.StableCode)
		require.NotNil(t, resp.ErrorMeta)
		assert.Equal(t, string(run.RunStatusDeleting), resp.ErrorMeta.ActualStatus)
		require.NotNil(t, resp.ErrorMeta.Retryable)
		assert.False(t, *resp.ErrorMeta.Retryable)
	})

	t.Run("commit after source becomes deleting", func(t *testing.T) {
		_, h, _ := issue212FailedNodeWithCheckpoint(t, "run-212-diverge-deleting-commit")
		begin, err := h.runActor.BeginDivergeAdmission(h.ctx, &run.DivergeAdmissionReq{
			NodeAddr:           "worker.w1",
			ChildRunID:         "run-212-diverge-deleting-commit-child",
			ExpectedGeneration: 1,
		})
		require.NoError(t, err)
		require.True(t, begin.Accepted, begin.ErrorMessage)
		patchPersistedRunState(t, h.runSM, func(state map[string]any) {
			state["status"] = string(run.RunStatusDeleting)
		})
		commit, err := h.runActor.CommitDivergeAdmission(h.ctx, &run.DivergeAdmissionReq{
			Token:      begin.Token,
			ChildRunID: "run-212-diverge-deleting-commit-child",
		})
		require.NoError(t, err)
		require.False(t, commit.Accepted, "a source that became deleting must reject admission")
		assert.Equal(t, run.ErrCodeConflict, commit.ErrorCode)
		assert.Equal(t, run.ErrCodeInvalidState, commit.StableCode)
		require.NotNil(t, commit.ErrorMeta)
		assert.Equal(t, string(run.RunStatusDeleting), commit.ErrorMeta.ActualStatus)
		require.NotNil(t, commit.ErrorMeta.Retryable)
		assert.False(t, *commit.ErrorMeta.Retryable)
		hasReservations, err := h.runSM.Contains(h.ctx, "diverge_admissions_v1")
		require.NoError(t, err)
		assert.False(t, hasReservations, "deleting-source rejection must remove the reservation")
	})
}

// TestIssue212DivergeAdmissionCommittingFenceBlocksSourceControl proves that a committed fence
// rejects concurrent source control operations with a retryable conflict until it is released.
func TestIssue212DivergeAdmissionCommittingFenceBlocksSourceControl(t *testing.T) {
	fake, h, _ := issue212FailedNodeWithCheckpoint(t, "run-212-diverge-fence")
	begin, err := h.runActor.BeginDivergeAdmission(h.ctx, &run.DivergeAdmissionReq{
		NodeAddr:           "worker.w1",
		ChildRunID:         "run-212-diverge-fence-child",
		ExpectedStatus:     string(run.StatusFailed),
		ExpectedGeneration: 1,
	})
	require.NoError(t, err)
	require.True(t, begin.Accepted, begin.ErrorMessage)

	commit, err := h.runActor.CommitDivergeAdmission(h.ctx, &run.DivergeAdmissionReq{
		Token:      begin.Token,
		ChildRunID: "run-212-diverge-fence-child",
	})
	require.NoError(t, err)
	require.True(t, commit.Accepted, commit.ErrorMessage)

	submissionsBefore := len(fake.submissions())
	blocked, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{
		NodeAddr:           "worker.w1",
		Message:            "blocked while child admission commits",
		GuidanceID:         "guidance-diverge-fence",
		ExpectedGeneration: 1,
	})
	require.NoError(t, err)
	require.False(t, blocked.Accepted, "a committing diverge fence must block source control operations")
	assert.Equal(t, run.ErrCodeConflict, blocked.ErrorCode)
	assert.Equal(t, run.ErrCodeInvalidState, blocked.StableCode)
	require.NotNil(t, blocked.ErrorMeta)
	require.NotNil(t, blocked.ErrorMeta.Retryable)
	assert.True(t, *blocked.ErrorMeta.Retryable, "the fence conflict must be retryable")
	assert.Equal(t, submissionsBefore, len(fake.submissions()), "blocked resume must not dispatch a task")
	assert.Equal(t, run.StatusFailed, qcNodeSummary(t, h, "worker.w1").Status)
	blockedDelete, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{NoWait: true})
	require.NoError(t, err)
	require.False(t, blockedDelete.Deleted, "a committing diverge fence must block source delete")
	assert.Equal(t, run.ErrCodeConflict, blockedDelete.ErrorCode)
	assert.Equal(t, run.ErrCodeInvalidState, blockedDelete.StableCode)
	require.NotNil(t, blockedDelete.ErrorMeta)
	require.NotNil(t, blockedDelete.ErrorMeta.Retryable)
	assert.True(t, *blockedDelete.ErrorMeta.Retryable)
	blockedReconcile, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "fence_check"})
	require.NoError(t, err)
	require.NotNil(t, blockedReconcile)
	assert.Equal(t, run.ErrCodeConflict, blockedReconcile.ErrorCode)

	released, err := h.runActor.ReleaseDivergeAdmission(h.ctx, &run.DivergeAdmissionReq{
		Token:      begin.Token,
		ChildRunID: "run-212-diverge-fence-child",
	})
	require.NoError(t, err)
	require.True(t, released.Accepted)

	retried, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{
		NodeAddr:           "worker.w1",
		Message:            "retry after release",
		GuidanceID:         "guidance-diverge-fence",
		ExpectedGeneration: 1,
	})
	require.NoError(t, err)
	require.True(t, retried.Accepted, retried.ErrorMessage)
	assert.Equal(t, uint64(2), retried.Generation)
}

// TestIssue212ChildStartRunRejectsStaleDivergeAdmission exercises the real child RunActor StartRun
// path: the child prepares its archive first, then commits the source fence immediately before
// durable admission, so a stale source precondition rejects admission and leaves no child run
// state behind.
func TestIssue212ChildStartRunRejectsStaleDivergeAdmission(t *testing.T) {
	_, sourceHarness, _ := issue212FailedNodeWithCheckpoint(t, "run-212-diverge-source")
	begin, err := sourceHarness.runActor.BeginDivergeAdmission(sourceHarness.ctx, &run.DivergeAdmissionReq{
		NodeAddr:           "worker.w1",
		ChildRunID:         "run-212-diverge-child",
		ExpectedStatus:     string(run.StatusFailed),
		ExpectedGeneration: 1,
	})
	require.NoError(t, err)
	require.True(t, begin.Accepted, begin.ErrorMessage)

	resumed, err := sourceHarness.runActor.ResumeFailedNode(sourceHarness.ctx, &run.ResumeFailedNodeReq{
		NodeAddr:           "worker.w1",
		ExpectedGeneration: 1,
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted, resumed.ErrorMessage)
	assert.Equal(t, uint64(2), resumed.Generation)

	child := newRunHarnessTunedWithDeps(t, "run-212-diverge-child", nil, func(opts *run.RunOptions) {
		opts.DivergeAdmissionCommitter = func(ctx context.Context, commit *run.DivergeAdmissionCommit) (*run.DivergeAdmissionResp, error) {
			return sourceHarness.runActor.CommitDivergeAdmission(ctx, &run.DivergeAdmissionReq{
				Token:      commit.Token,
				ChildRunID: commit.ChildRunID,
			})
		}
	})
	meta, _ := buildAndStoreSofaPlan(t, child.ctx, child.blobStore, "run-212-diverge-child", map[string]string{
		"main.sofa.hcl": issue157ThreeWorkerPlan,
	})
	startResp, err := child.runActor.StartRun(child.ctx, &run.StartRunReq{
		RunID:       "run-212-diverge-child",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		DivergeAdmission: &run.DivergeAdmissionCommit{
			SourceRunID: sourceHarness.runID,
			Token:       begin.Token,
			ChildRunID:  "run-212-diverge-child",
		},
	})
	require.NoError(t, err)
	require.NotNil(t, startResp)
	require.False(t, startResp.Accepted, "child StartRun must be rejected when the source fence is stale")
	assert.Equal(t, run.ErrCodeStaleGeneration, startResp.StableCode)
	require.NotNil(t, startResp.ErrorMeta)
	require.NotNil(t, startResp.ErrorMeta.ExpectedGeneration)
	assert.Equal(t, uint64(1), *startResp.ErrorMeta.ExpectedGeneration)
	require.NotNil(t, startResp.ErrorMeta.ActualGeneration)
	assert.Equal(t, uint64(2), *startResp.ErrorMeta.ActualGeneration)
	require.NotNil(t, startResp.ErrorMeta.Retryable)
	assert.False(t, *startResp.ErrorMeta.Retryable)

	// A rejected admission must not leave any child run state behind.
	state, err := child.runActor.GetRunState(child.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, run.ErrCodeNotFound, state.ErrorCode, "rejected diverge admission must not commit child run state")
}

// issue212BlockingBlobStore parks the first Get for one key so a test can deliver a source node
// event while the diverged child is still preparing its plan archive.
type issue212BlockingBlobStore struct {
	blob.Store
	blockKey string
	entered  chan struct{}
	release  chan struct{}
	once     sync.Once
}

func (s *issue212BlockingBlobStore) Get(ctx context.Context, key, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	if key == s.blockKey {
		s.once.Do(func() { close(s.entered) })
		<-s.release
	}
	return s.Store.Get(ctx, key, expectedSHA256)
}

// issue212DivergeChildHarness builds a child RunActor wired to commit and release the source
// diverge admission fence through the real source actor, mirroring a Dapr child-to-source call.
func issue212DivergeChildHarness(
	t *testing.T,
	source *runHarness,
	childRunID string,
	tune func(*run.RunOptions),
) (*runHarness, blob.ObjectMeta) {
	t.Helper()
	child := newRunHarnessTunedWithDeps(t, childRunID, nil, func(opts *run.RunOptions) {
		opts.DivergeAdmissionCommitter = func(ctx context.Context, commit *run.DivergeAdmissionCommit) (*run.DivergeAdmissionResp, error) {
			return source.runActor.CommitDivergeAdmission(ctx, &run.DivergeAdmissionReq{
				Token:      commit.Token,
				ChildRunID: commit.ChildRunID,
			})
		}
		opts.DivergeAdmissionReleaser = func(ctx context.Context, commit *run.DivergeAdmissionCommit) (*run.DivergeAdmissionResp, error) {
			return source.runActor.ReleaseDivergeAdmission(ctx, &run.DivergeAdmissionReq{
				Token:      commit.Token,
				ChildRunID: commit.ChildRunID,
			})
		}
		if tune != nil {
			tune(opts)
		}
	})
	meta, _ := buildAndStoreSofaPlan(t, child.ctx, child.blobStore, childRunID, map[string]string{
		"main.sofa.hcl": issue157ThreeWorkerPlan,
	})
	return child, meta
}

func issue212StartChildDiverge(
	t *testing.T,
	child *runHarness,
	meta blob.ObjectMeta,
	source *runHarness,
	begin *run.DivergeAdmissionResp,
	childRunID string,
) (<-chan *run.StartRunResp, <-chan error) {
	t.Helper()
	startResp := make(chan *run.StartRunResp, 1)
	startErr := make(chan error, 1)
	go func() {
		resp, err := child.runActor.StartRun(child.ctx, &run.StartRunReq{
			RunID:       childRunID,
			PlanBlobKey: meta.Key,
			PlanSHA256:  meta.SHA256,
			DivergeAdmission: &run.DivergeAdmissionCommit{
				SourceRunID: source.runID,
				Token:       begin.Token,
				ChildRunID:  childRunID,
			},
		})
		startResp <- resp
		startErr <- err
	}()
	return startResp, startErr
}

// TestIssue212DivergeArchiveDownloadWindowRejectsStaleSource pins the QC-002 regression: the child
// prepares its plan archive before committing the source fence. A valid source node event that
// lands during the archive fetch advances the source revision, so the admission-time fence commit
// must reject the child with STALE_GENERATION, leave no child state, and release the reservation
// instead of admitting a child from the stale snapshot.
func TestIssue212DivergeArchiveDownloadWindowRejectsStaleSource(t *testing.T) {
	_, source, _ := issue212FailedNodeWithCheckpoint(t, "run-212-diverge-archive-source")
	sourceState, err := source.runActor.GetRunState(source.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.NotNil(t, sourceState)
	expectedRevision := sourceState.Revision
	require.Greater(t, expectedRevision, uint64(0))

	const childRunID = "run-212-diverge-archive-child"
	childPlanKey := fmt.Sprintf("runs/%s/plan/plan.sofaplan", childRunID)
	entered := make(chan struct{})
	release := make(chan struct{})
	child, meta := issue212DivergeChildHarness(t, source, childRunID, func(opts *run.RunOptions) {
		opts.BlobStore = &issue212BlockingBlobStore{
			Store:    opts.BlobStore,
			blockKey: childPlanKey,
			entered:  entered,
			release:  release,
		}
	})

	begin, err := source.runActor.BeginDivergeAdmission(source.ctx, &run.DivergeAdmissionReq{
		NodeAddr:           "worker.w1",
		ChildRunID:         childRunID,
		ExpectedStatus:     string(run.StatusFailed),
		ExpectedGeneration: 1,
		ExpectedRevision:   expectedRevision,
	})
	require.NoError(t, err)
	require.True(t, begin.Accepted, begin.ErrorMessage)
	require.NotEmpty(t, begin.Token)

	startResp, startErr := issue212StartChildDiverge(t, child, meta, source, begin, childRunID)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("child archive fetch never started")
	}

	// A valid source node event lands while the child is still preparing its archive. The fence
	// is only reserved, so the event persists and advances the source revision.
	w2 := qcNodeSummary(t, source, "worker.w2")
	eventResp, err := source.runActor.OnNodeEvent(source.ctx, &run.NodeEventNotification{
		RunID: source.runID, NodeAddr: "worker.w2", Epoch: w2.CurrentEpoch, Status: run.StatusSucceeded,
	})
	require.NoError(t, err)
	require.NotNil(t, eventResp)
	require.True(t, eventResp.Accepted, "a reserved reservation must not freeze source node events")

	advanced, err := source.runActor.GetRunState(source.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.Greater(t, advanced.Revision, expectedRevision, "source node event must advance the source revision")

	close(release)
	resp := <-startResp
	require.NoError(t, <-startErr)
	require.NotNil(t, resp)
	require.False(t, resp.Accepted, "the child must reject a source that moved before its durable admission")
	assert.Equal(t, run.ErrCodeStaleGeneration, resp.StableCode)
	require.NotNil(t, resp.ErrorMeta)
	require.NotNil(t, resp.ErrorMeta.ExpectedRevision)
	assert.Equal(t, expectedRevision, *resp.ErrorMeta.ExpectedRevision)
	require.NotNil(t, resp.ErrorMeta.ActualRevision)
	assert.Equal(t, advanced.Revision, *resp.ErrorMeta.ActualRevision)
	require.NotNil(t, resp.ErrorMeta.Retryable)
	assert.False(t, *resp.ErrorMeta.Retryable)

	childState, err := child.runActor.GetRunState(child.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.NotNil(t, childState)
	assert.Equal(t, run.ErrCodeNotFound, childState.ErrorCode, "rejected diverge admission must not commit child run state")
	hasReservations, err := source.runSM.Contains(source.ctx, "diverge_admissions_v1")
	require.NoError(t, err)
	assert.False(t, hasReservations, "the rejected admission must release the source reservation")
}

// TestIssue212DivergeCommitToAdmissionFenceDefersNodeEvent pins the remaining QC-002 window: after
// the source fence commits and before the child's durable admission decision, source callbacks
// must be deferred so the precondition cannot go stale. Once the child admits and releases the
// fence, the deferred event is retried and succeeds.
func TestIssue212DivergeCommitToAdmissionFenceDefersNodeEvent(t *testing.T) {
	_, source, _ := issue212FailedNodeWithCheckpoint(t, "run-212-diverge-commit-source")
	sourceState, err := source.runActor.GetRunState(source.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	expectedRevision := sourceState.Revision

	const childRunID = "run-212-diverge-commit-child"
	commitCommitted := make(chan struct{})
	releaseAdmission := make(chan struct{})
	child, meta := issue212DivergeChildHarness(t, source, childRunID, func(opts *run.RunOptions) {
		opts.DivergeAdmissionCommitter = func(ctx context.Context, commit *run.DivergeAdmissionCommit) (*run.DivergeAdmissionResp, error) {
			resp, err := source.runActor.CommitDivergeAdmission(ctx, &run.DivergeAdmissionReq{
				Token:      commit.Token,
				ChildRunID: commit.ChildRunID,
			})
			if err == nil && resp != nil && resp.Accepted {
				close(commitCommitted)
				<-releaseAdmission
			}
			return resp, err
		}
	})

	begin, err := source.runActor.BeginDivergeAdmission(source.ctx, &run.DivergeAdmissionReq{
		NodeAddr:           "worker.w1",
		ChildRunID:         childRunID,
		ExpectedStatus:     string(run.StatusFailed),
		ExpectedGeneration: 1,
		ExpectedRevision:   expectedRevision,
	})
	require.NoError(t, err)
	require.True(t, begin.Accepted, begin.ErrorMessage)

	startResp, startErr := issue212StartChildDiverge(t, child, meta, source, begin, childRunID)
	select {
	case <-commitCommitted:
	case <-time.After(5 * time.Second):
		t.Fatal("child never committed the source diverge admission fence")
	}

	// The fence is committing and the child has not yet made its durable admission decision.
	w2 := qcNodeSummary(t, source, "worker.w2")
	deferred, err := source.runActor.OnNodeEvent(source.ctx, &run.NodeEventNotification{
		RunID: source.runID, NodeAddr: "worker.w2", Epoch: w2.CurrentEpoch, Status: run.StatusSucceeded,
	})
	require.NoError(t, err)
	require.NotNil(t, deferred)
	assert.False(t, deferred.Accepted, "a committing fence must defer source node events")
	assert.Equal(t, run.ErrCodeConflict, deferred.ErrorCode)

	stillStale, err := source.runActor.GetRunState(source.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, expectedRevision, stillStale.Revision, "deferred node event must not advance the fenced source")

	close(releaseAdmission)
	resp := <-startResp
	require.NoError(t, <-startErr)
	require.NotNil(t, resp)
	require.True(t, resp.Accepted, resp.ErrorMessage)

	hasReservations, err := source.runSM.Contains(source.ctx, "diverge_admissions_v1")
	require.NoError(t, err)
	assert.False(t, hasReservations, "the child must release the fence after durable admission")

	admitted, err := source.runActor.OnNodeEvent(source.ctx, &run.NodeEventNotification{
		RunID: source.runID, NodeAddr: "worker.w2", Epoch: w2.CurrentEpoch, Status: run.StatusSucceeded,
	})
	require.NoError(t, err)
	require.NotNil(t, admitted)
	assert.True(t, admitted.Accepted, "the deferred event must succeed after admission releases the fence")
	advanced, err := source.runActor.GetRunState(source.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Greater(t, advanced.Revision, expectedRevision)
}

// TestIssue212DivergeStaleCommitThroughClientPreservesStaleCode pins the production client path:
// the child commits the source fence through the RunClient stub rather than the raw actor, so a
// stale source rejection must still surface STALE_GENERATION with retryable=false.
func TestIssue212DivergeStaleCommitThroughClientPreservesStaleCode(t *testing.T) {
	_, source, _ := issue212FailedNodeWithCheckpoint(t, "run-212-diverge-client-source")
	sourceState, err := source.runActor.GetRunState(source.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	expectedRevision := sourceState.Revision

	const childRunID = "run-212-diverge-client-child"
	child, meta := issue212DivergeChildHarness(t, source, childRunID, func(opts *run.RunOptions) {
		opts.DivergeAdmissionCommitter = func(ctx context.Context, commit *run.DivergeAdmissionCommit) (*run.DivergeAdmissionResp, error) {
			client, ok := run.NewDirectRunClient(source.runActor).(run.DivergeAdmissionClient)
			if !ok {
				return nil, errors.New("direct run client does not implement DivergeAdmissionClient")
			}
			return client.CommitDivergeAdmission(ctx, &run.DivergeAdmissionReq{
				Token:      commit.Token,
				ChildRunID: commit.ChildRunID,
			})
		}
	})

	begin, err := source.runActor.BeginDivergeAdmission(source.ctx, &run.DivergeAdmissionReq{
		NodeAddr:           "worker.w1",
		ChildRunID:         childRunID,
		ExpectedStatus:     string(run.StatusFailed),
		ExpectedGeneration: 1,
		ExpectedRevision:   expectedRevision,
	})
	require.NoError(t, err)
	require.True(t, begin.Accepted, begin.ErrorMessage)

	w2 := qcNodeSummary(t, source, "worker.w2")
	eventResp, err := source.runActor.OnNodeEvent(source.ctx, &run.NodeEventNotification{
		RunID: source.runID, NodeAddr: "worker.w2", Epoch: w2.CurrentEpoch, Status: run.StatusSucceeded,
	})
	require.NoError(t, err)
	require.NotNil(t, eventResp)
	require.True(t, eventResp.Accepted)

	resp, err := child.runActor.StartRun(child.ctx, &run.StartRunReq{
		RunID:       childRunID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		DivergeAdmission: &run.DivergeAdmissionCommit{
			SourceRunID: source.runID,
			Token:       begin.Token,
			ChildRunID:  childRunID,
		},
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.False(t, resp.Accepted, resp.ErrorMessage)
	assert.Equal(t, run.ErrCodeStaleGeneration, resp.StableCode)
	require.NotNil(t, resp.ErrorMeta)
	require.NotNil(t, resp.ErrorMeta.Retryable)
	assert.False(t, *resp.ErrorMeta.Retryable)
}

// TestIssue212DivergeOnNodeEventArchiveLoadDefersAfterFenceCommit pins the QC-002 callback race:
// OnNodeEvent releases a.mu to download an uncached plan archive. If the child commits the source
// admission fence while that download is in flight, the callback must re-check the fence against
// the reloaded state and defer instead of saving a higher source revision while the child is still
// admitting from the validated snapshot. Once the child admits and settles the fence, the retry
// succeeds.
func TestIssue212DivergeOnNodeEventArchiveLoadDefersAfterFenceCommit(t *testing.T) {
	_, source, _ := issue212FailedNodeWithCheckpoint(t, "run-212-diverge-onnodeevent-source")
	sourceState, err := source.runActor.GetRunState(source.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.NotNil(t, sourceState)
	expectedRevision := sourceState.Revision
	require.Greater(t, expectedRevision, uint64(0))

	const childRunID = "run-212-diverge-onnodeevent-child"
	entered := make(chan struct{})
	releaseEvent := make(chan struct{})
	blockingStore := &issue212BlockingBlobStore{
		Store:    source.blobStore,
		blockKey: sourceState.PlanBlobKey,
		entered:  entered,
		release:  releaseEvent,
	}
	// Cold activation: no cachedArchive, so OnNodeEvent must drop a.mu to fetch the plan archive.
	cold := run.NewRunActor(withCompatNibClient(run.RunOptions{
		BlobStore:         blockingStore,
		BundleCacheRoot:   filepath.Join(t.TempDir(), "cold-bundles"),
		NodeController:    source.nodeCtrl,
		MergeController:   source.mergeCtrl,
		OperatorIndex:     &operatorAdapter{op: source.opActor},
		ConfigManager:     source.cfgMgr,
		EventPublisher:    source.events,
		ReminderScheduler: source.remSched,
		GitAdapter:        source.gitAdapter,
		ProcessLister:     source.procLister,
		ActionDispatcher:  source.actionDisp,
		SlotManager:       source.slotMgr,
		Clock:             source.clock.Now,
		Hooks:             sofahooks.SofaRunHooks{},
	}))
	cold.SetID(source.runID)
	cold.SetStateManager(source.runSM)
	source.runActor = cold
	source.runClient = run.NewDirectRunClient(cold)

	begin, err := source.runActor.BeginDivergeAdmission(source.ctx, &run.DivergeAdmissionReq{
		NodeAddr:           "worker.w1",
		ChildRunID:         childRunID,
		ExpectedStatus:     string(run.StatusFailed),
		ExpectedGeneration: 1,
		ExpectedRevision:   expectedRevision,
	})
	require.NoError(t, err)
	require.True(t, begin.Accepted, begin.ErrorMessage)

	w2 := qcNodeSummary(t, source, "worker.w2")
	eventRespCh := make(chan *run.OnNodeEventResp, 1)
	eventErrCh := make(chan error, 1)
	go func() {
		resp, eventErr := source.runActor.OnNodeEvent(source.ctx, &run.NodeEventNotification{
			RunID: source.runID, NodeAddr: "worker.w2", Epoch: w2.CurrentEpoch, Status: run.StatusSucceeded,
		})
		eventRespCh <- resp
		eventErrCh <- eventErr
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("source node event never started loading the plan archive")
	}

	commitCommitted := make(chan struct{})
	releaseAdmission := make(chan struct{})
	child, meta := issue212DivergeChildHarness(t, source, childRunID, func(opts *run.RunOptions) {
		opts.DivergeAdmissionCommitter = func(ctx context.Context, commit *run.DivergeAdmissionCommit) (*run.DivergeAdmissionResp, error) {
			resp, commitErr := source.runActor.CommitDivergeAdmission(ctx, &run.DivergeAdmissionReq{
				Token:      commit.Token,
				ChildRunID: commit.ChildRunID,
			})
			if commitErr == nil && resp != nil && resp.Accepted {
				close(commitCommitted)
				<-releaseAdmission
			}
			return resp, commitErr
		}
	})
	startResp, startErr := issue212StartChildDiverge(t, child, meta, source, begin, childRunID)
	select {
	case <-commitCommitted:
	case <-time.After(5 * time.Second):
		t.Fatal("child never committed the source diverge admission fence")
	}

	// Unblock the source callback while the child is still parked inside the committing fence.
	close(releaseEvent)
	eventResp := <-eventRespCh
	require.NoError(t, <-eventErrCh)
	require.NotNil(t, eventResp)
	assert.False(t, eventResp.Accepted, "callback must defer when the fence commits during archive load")
	assert.Equal(t, run.ErrCodeConflict, eventResp.ErrorCode)
	stillStale, err := source.runActor.GetRunState(source.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, expectedRevision, stillStale.Revision, "deferred callback must not advance the fenced source")

	// The child still admits from the validated snapshot and settles the fence.
	close(releaseAdmission)
	resp := <-startResp
	require.NoError(t, <-startErr)
	require.NotNil(t, resp)
	require.True(t, resp.Accepted, resp.ErrorMessage)

	hasReservations, err := source.runSM.Contains(source.ctx, "diverge_admissions_v1")
	require.NoError(t, err)
	assert.False(t, hasReservations, "child admission must settle the fence")

	admitted, err := source.runActor.OnNodeEvent(source.ctx, &run.NodeEventNotification{
		RunID: source.runID, NodeAddr: "worker.w2", Epoch: w2.CurrentEpoch, Status: run.StatusSucceeded,
	})
	require.NoError(t, err)
	require.NotNil(t, admitted)
	assert.True(t, admitted.Accepted, "callback must succeed after the fence settles")
	advanced, err := source.runActor.GetRunState(source.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Greater(t, advanced.Revision, expectedRevision)
}
