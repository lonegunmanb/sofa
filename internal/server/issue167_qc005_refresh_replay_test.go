package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actorrt"
)

type qc005PersistedRunState struct {
	Status                            run.RunStatus `json:"status"`
	ResumeQueued                      bool          `json:"resume_queued"`
	ResumeQueuedSource                string        `json:"resume_queued_source"`
	PendingWritablePathsRefreshResume bool          `json:"pending_writable_paths_refresh_resume"`
}

func readQC005State(t *testing.T, sm *actorrt.MemStateManager) qc005PersistedRunState {
	t.Helper()
	var raw qc005PersistedRunState
	require.NoError(t, sm.Get(context.Background(), "run_actor_v1", &raw))
	return raw
}

func TestIssue167QC005_IdenticalGrantReplayConvergesAfterTransientLookupFailure(t *testing.T) {
	t.Parallel()
	h, actor, worker, old, sm := newIssue167RefreshFixtureWithState(t)
	worker.mu.Lock()
	worker.autoSettlePause = true
	worker.failGetTaskRemaining = 1
	worker.mu.Unlock()

	grant := map[string]any{"paths": []string{"docs/"}, "reason": "Update the guides"}
	first := issue167Request(t, h, http.MethodPost, issue167NodeURL+issue167RefreshNode+"/writable-paths", issue167Token, grant)
	require.Equal(t, http.StatusInternalServerError, first.Code, first.Body.String())
	require.Contains(t, first.Body.String(), "resume failed")

	raw := readQC005State(t, sm)
	require.Equal(t, run.RunStatusPaused, raw.Status)
	require.True(t, raw.ResumeQueued, "the grant-owned refresh resume must be durably queued before the fallible lookup")
	require.Equal(t, run.PauseSourceManual, raw.ResumeQueuedSource)
	require.True(t, raw.PendingWritablePathsRefreshResume)
	submitted, _, _ := worker.capture()
	require.Len(t, submitted, 1, "the transient failure must not dispatch a replacement")
	require.Empty(t, worker.canceledTaskIDs(), "the transient failure must not retire the old task before capture")

	replay := issue167Request(t, h, http.MethodPost, issue167NodeURL+issue167RefreshNode+"/writable-paths", issue167Token, grant)
	payload := issue167JSON(t, replay, http.StatusOK)
	assert.JSONEq(t, "true", string(payload["refresh_needed"]))

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := actor.Reconcile(t.Context(), &run.ReconcileReq{Reason: "test replay convergence"})
		if !assert.NoError(c, err) {
			return
		}
		submitted, _, _ := worker.capture()
		assert.Len(c, submitted, 2, "exactly one replacement generation must be dispatched")
	}, 3*time.Second, 10*time.Millisecond)

	_, err := actor.Reconcile(t.Context(), &run.ReconcileReq{Reason: "test replay idempotency"})
	require.NoError(t, err)
	submitted, _, _ = worker.capture()
	require.Len(t, submitted, 2, "replayed reconcile must stay idempotent")
	next := submitted[1]
	assert.Greater(t, next.Generation, old.Generation)
	decoded, err := runner.DecodeSofaWorkerTaskPayload(next.Payload)
	require.NoError(t, err)
	assert.Equal(t, issue167RefreshNode, decoded.NodeAddr)
	assert.Equal(t, []string{"docs/"}, decoded.GrantedWritablePaths)
	assert.Equal(t, uint64(9), decoded.ResumeCheckpointSeq)
	assert.Equal(t, worker.handIn.Key, decoded.ResumeCheckpointBlobKey)
	assert.Equal(t, worker.handIn.SHA256, decoded.ResumeCheckpointDigest)
	assert.Contains(t, worker.canceledTaskIDs(), old.TaskID, "the superseded handed-in task must be retired")

	state, err := actor.GetRunState(t.Context(), &run.GetRunStateReq{})
	require.NoError(t, err)
	node := findNodeSummary(state, issue167RefreshNode)
	require.NotNil(t, node)
	assert.NotEqual(t, run.StatusPaused, node.Status)
	assert.Equal(t, []string{"docs/"}, node.GrantedWritablePaths)
	assert.Equal(t, next.TaskID, node.TaskID)
	assert.Equal(t, next.Generation, node.Generation)
	raw = readQC005State(t, sm)
	assert.False(t, raw.ResumeQueued)
	assert.False(t, raw.PendingWritablePathsRefreshResume)
}

func TestIssue167QC005_NewerManualPauseKeepsGrantReplayParked(t *testing.T) {
	t.Parallel()
	h, actor, worker, old, sm := newIssue167RefreshFixtureWithState(t)
	worker.mu.Lock()
	worker.autoSettlePause = true
	worker.failGetTaskRemaining = 1
	worker.mu.Unlock()

	grant := map[string]any{"paths": []string{"docs/"}, "reason": "Update the guides"}
	first := issue167Request(t, h, http.MethodPost, issue167NodeURL+issue167RefreshNode+"/writable-paths", issue167Token, grant)
	require.Equal(t, http.StatusInternalServerError, first.Code, first.Body.String())
	raw := readQC005State(t, sm)
	require.Equal(t, run.RunStatusPaused, raw.Status)
	require.True(t, raw.ResumeQueued)

	_, err := actor.PauseRun(t.Context(), &run.PauseRunReq{Reason: "newer operator pause"})
	require.NoError(t, err)
	raw = readQC005State(t, sm)
	require.Equal(t, run.RunStatusPaused, raw.Status)
	require.False(t, raw.ResumeQueued, "a newer manual pause must cancel the queued refresh resume")
	require.False(t, raw.PendingWritablePathsRefreshResume)

	replay := issue167Request(t, h, http.MethodPost, issue167NodeURL+issue167RefreshNode+"/writable-paths", issue167Token, grant)
	payload := issue167JSON(t, replay, http.StatusOK)
	if refresh, ok := payload["refresh_needed"]; ok {
		assert.JSONEq(t, "false", string(refresh), "a newer manual pause must clear the grant-owned refresh marker")
	}
	_, err = actor.Reconcile(t.Context(), &run.ReconcileReq{Reason: "test parked replay"})
	require.NoError(t, err)

	raw = readQC005State(t, sm)
	assert.Equal(t, run.RunStatusPaused, raw.Status)
	assert.False(t, raw.ResumeQueued)
	assert.False(t, raw.PendingWritablePathsRefreshResume)
	state, err := actor.GetRunState(t.Context(), &run.GetRunStateReq{})
	require.NoError(t, err)
	node := findNodeSummary(state, issue167RefreshNode)
	require.NotNil(t, node)
	assert.Equal(t, run.StatusPaused, node.Status)
	assert.Equal(t, old.TaskID, node.TaskID)
	assert.Equal(t, old.Generation, node.Generation)
	assert.Equal(t, []string{"docs/"}, node.GrantedWritablePaths)
	submitted, _, _ := worker.capture()
	assert.Len(t, submitted, 1, "the parked run must not dispatch a replacement")
	assert.Empty(t, worker.canceledTaskIDs(), "the parked run must not retire its task")
}
