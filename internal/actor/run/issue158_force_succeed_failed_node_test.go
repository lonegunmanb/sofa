package run_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	issue158FinalSHA    = "1111111111111111111111111111111111111111"
	issue158TestTreeSHA = "2222222222222222222222222222222222222222"
	issue158Reason      = "operator verified the work manually"
)

func issue158BlobKey(runID, addr string, seq uint64) string {
	return fmt.Sprintf("runs/%s/checkpoints/%s/seq-%06d.json", runID, addr, seq)
}

func issue158PutCheckpoint(
	t *testing.T, h *runHarness, fake *issue157NibClient, taskID, blobKey string, seq uint64, sha string,
) string {
	t.Helper()
	record := checkpoint.CheckpointRecord{
		Seq:      seq,
		Epoch:    1,
		Status:   checkpoint.StatusComplete,
		Branch:   "candidate/" + taskID,
		FinalSHA: sha,
	}
	digest, key := putIssue157CheckpointRecord(t, h, blobKey, record)
	fake.setCheckpoint(taskID, issue157Checkpoint{seq: seq, digest: digest, blobKey: key})
	return key
}

func issue158PutVerifiedMarker(t *testing.T, h *runHarness, blobKey string, seq uint64, sha string) {
	t.Helper()
	raw, err := nibcheckpoint.EncodeGatekeeperVerification(nibcheckpoint.GatekeeperVerification{
		Verified:      true,
		CheckpointSeq: seq,
		CheckpointSHA: sha,
		TreeSHA:       issue158TestTreeSHA,
	})
	require.NoError(t, err)
	putIssue157RawBlob(t, h, nibcheckpoint.GatekeeperMarkerKey(blobKey), raw)
}

func issue158Anchors(g *fakeGitAdapter) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.anchors...)
}

func startIssue158RunGated(
	t *testing.T, runID string, fake *issue157NibClient, paused bool,
) (*runHarness, *gatedOperatorAdapter) {
	t.Helper()
	var gate *gatedOperatorAdapter
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(fake, func() time.Time { return time.Now().UTC() })
		gate = &gatedOperatorAdapter{inner: opts.OperatorIndex, paused: paused}
		opts.OperatorIndex = gate
	})
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl": issue157ThreeWorkerPlan,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID: runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
	})
	require.NoError(t, err)
	return h, gate
}

func TestIssue158ForceSucceedNodePromotesCheckpointAndAwakensDownstream(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-158-e2e", fake)

	w1 := qcNodeSummary(t, h, "worker.w1")
	w2 := qcNodeSummary(t, h, "worker.w2")
	require.Equal(t, run.StatusQueuedSlot, w1.Status)
	require.Equal(t, run.StatusPending, qcNodeSummary(t, h, "worker.w3").Status)

	failIssue157Node(t, h, fake, "worker.w1", "qc negotiation exhausted")
	require.Equal(t, run.RunStatusFailed, qcRunStatus(t, h))

	const checkpointSeq = uint64(4)
	blobKey := issue158BlobKey(h.runID, "worker.w1", checkpointSeq)
	issue158PutCheckpoint(t, h, fake, w1.TaskID, blobKey, checkpointSeq, issue158FinalSHA)
	issue158PutVerifiedMarker(t, h, blobKey, checkpointSeq, issue158FinalSHA)

	eventMark := len(h.events.eventsSnapshot())
	resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: "worker.w1",
		Reason:   issue158Reason,
		Source:   session.CallerSource{Kind: session.CallerKindHuman, ClientName: "operator-a"},
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.Succeeded, "force-succeed rejected: %s", resp.ErrorMessage)
	assert.True(t, resp.ForceAccepted)
	assert.False(t, resp.AlreadySucceeded)
	assert.Equal(t, h.runID, resp.RunID)
	assert.Equal(t, "worker.w1", resp.NodeAddr)
	assert.Equal(t, run.StatusSucceeded, resp.Status)
	assert.Contains(t, resp.WorkBranch, "sofa/work/")
	assert.Contains(t, resp.WorkBranch, "run-158-e2e")
	assert.Equal(t, issue158FinalSHA, resp.CommitSHA)
	assert.Equal(t, checkpointSeq, resp.CheckpointSeq)
	assert.Equal(t, issue158FinalSHA, resp.CheckpointSHA)
	assert.True(t, resp.GatekeeperVerified)
	assert.Equal(t, run.RunStatusRunning, resp.RunStatus)
	assert.Contains(t, resp.AwakenedDownstream, "worker.w3")

	assert.Equal(t, run.RunStatusRunning, qcRunStatus(t, h))
	sum := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, run.StatusSucceeded, sum.Status)
	assert.Empty(t, sum.ErrorMessage)
	assert.True(t, sum.ForceAccepted)
	assert.Equal(t, issue158Reason, sum.ForceAcceptReason)
	assert.Equal(t, session.CallerKindHuman, sum.ForceAcceptSource.Kind)
	assert.Equal(t, checkpointSeq, sum.ForceAcceptCheckpointSeq)
	assert.Equal(t, issue158FinalSHA, sum.ForceAcceptCheckpointSHA)
	assert.True(t, sum.ForceAcceptGatekeeperVerified)
	assert.NotEmpty(t, sum.ForceAcceptedAt)

	w2After := qcNodeSummary(t, h, "worker.w2")
	assert.Equal(t, w2.Status, w2After.Status, "sibling node must not be disturbed")
	assert.Equal(t, w2.TaskID, w2After.TaskID)

	anchors := issue158Anchors(h.gitAdapter)
	foundAnchor := false
	for _, anchor := range anchors {
		if strings.HasSuffix(anchor, "\x00"+resp.WorkBranch+"\x00"+issue158FinalSHA) {
			foundAnchor = true
			break
		}
	}
	assert.True(t, foundAnchor, "checkpoint commit must be promoted to the shared work branch: %v", anchors)

	require.Eventually(t, func() bool { return qcNodeSummary(t, h, "worker.w3").Status == run.StatusQueuedSlot },
		2*time.Second, 5*time.Millisecond, "downstream worker.w3 must wake after promotion")

	events := h.events.eventsSnapshot()
	assert.True(t, hasEventSince(events, eventMark, func(p map[string]any) bool {
		return p["kind"] == "node_status" && p["node_addr"] == "worker.w1" &&
			p["status"] == string(run.StatusSucceeded) && p["prior_status"] == string(run.StatusFailed)
	}), "force-succeed must publish a node_status SUCCEEDED event")
	assert.True(t, hasEventSince(events, eventMark, func(p map[string]any) bool {
		return p["kind"] == "node_force_accepted" && p["node_addr"] == "worker.w1" &&
			p["reason"] == issue158Reason && p["commit_sha"] == issue158FinalSHA
	}), "force-succeed must publish an auditable node_force_accepted event")
	assert.True(t, hasEventSince(events, eventMark, func(p map[string]any) bool {
		return p["run_id"] == h.runID && p["status"] == run.RunStatusRunning
	}), "force-succeed must publish a run_status RUNNING event")

	// A second call is an idempotent success that never re-promotes or emits a new event.
	eventMark = len(h.events.eventsSnapshot())
	again, err := h.runClient.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: "worker.w1", Reason: issue158Reason,
	})
	require.NoError(t, err)
	require.NotNil(t, again)
	assert.True(t, again.Succeeded)
	assert.True(t, again.AlreadySucceeded)
	assert.True(t, again.ForceAccepted)
	assert.Equal(t, run.StatusSucceeded, again.Status)
	assert.Equal(t, issue158FinalSHA, again.CommitSHA)
	assert.Empty(t, again.AwakenedDownstream)
	assert.Len(t, h.events.eventsSnapshot(), eventMark, "idempotent force-succeed must not emit events")
}

func TestIssue158ForceSucceedNodeRecordsMCPSource(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-158-mcp-source", fake)
	w1 := failIssue157Node(t, h, fake, "worker.w1", "failed")
	const seq = uint64(2)
	blobKey := issue158BlobKey(h.runID, "worker.w1", seq)
	issue158PutCheckpoint(t, h, fake, w1.TaskID, blobKey, seq, issue158FinalSHA)

	resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr:                  "worker.w1",
		Reason:                    "approved by MCP agent",
		AllowUnverifiedGatekeeper: true,
		Source:                    session.CallerSource{Kind: session.CallerKindMCP, ClientName: "agent-1"},
	})
	require.NoError(t, err)
	require.True(t, resp.Succeeded, resp.ErrorMessage)
	assert.False(t, resp.GatekeeperVerified)

	sum := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, session.CallerKindMCP, sum.ForceAcceptSource.Kind)
	assert.Equal(t, "agent-1", sum.ForceAcceptSource.ClientName)
	assert.False(t, sum.ForceAcceptGatekeeperVerified)
}

func TestIssue158ForceSucceedNodeGuards(t *testing.T) {
	t.Run("invalid input", func(t *testing.T) {
		fake := newIssue157NibClient()
		h := startIssue157Run(t, "run-158-invalid", fake)

		empty, err := h.runActor.ForceSucceedNode(h.ctx, nil)
		require.NoError(t, err)
		assert.Equal(t, run.ErrCodeInvalidInput, empty.ErrorCode)

		noNode, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{Reason: "x"})
		require.NoError(t, err)
		assert.Equal(t, run.ErrCodeInvalidInput, noNode.ErrorCode)

		noReason, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{NodeAddr: "worker.w1"})
		require.NoError(t, err)
		assert.Equal(t, run.ErrCodeInvalidInput, noReason.ErrorCode)

		_, clientErr := h.runClient.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{NodeAddr: "worker.w1"})
		require.Error(t, clientErr)
		assert.True(t, errors.Is(clientErr, run.ErrInvalidInput), "want ErrInvalidInput, got %v", clientErr)
	})

	t.Run("unknown node returns not found", func(t *testing.T) {
		fake := newIssue157NibClient()
		h := startIssue157Run(t, "run-158-unknown", fake)
		resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: "worker.nope", Reason: issue158Reason,
		})
		require.NoError(t, err)
		assert.Equal(t, run.ErrCodeNotFound, resp.ErrorCode)
		_, clientErr := h.runClient.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: "worker.nope", Reason: issue158Reason,
		})
		assert.True(t, errors.Is(clientErr, run.ErrNodeNotFound), "want ErrNodeNotFound, got %v", clientErr)
	})

	t.Run("active and pending nodes return conflict", func(t *testing.T) {
		fake := newIssue157NibClient()
		h := startIssue157Run(t, "run-158-active", fake)
		for _, addr := range []string{"worker.w1", "worker.w3"} {
			resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
				NodeAddr: addr, Reason: issue158Reason,
			})
			require.NoError(t, err)
			assert.Equal(t, run.ErrCodeConflict, resp.ErrorCode, "node %s must be refused", addr)
			_, clientErr := h.runClient.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
				NodeAddr: addr, Reason: issue158Reason,
			})
			require.Error(t, clientErr)
			assert.True(t, errors.Is(clientErr, run.ErrRunConflict), "node %s: want ErrRunConflict, got %v", addr, clientErr)
		}
	})

	t.Run("manually paused run returns conflict", func(t *testing.T) {
		fake := newIssue157NibClient()
		h := startIssue157Run(t, "run-158-manual-paused", fake)
		_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
		require.NoError(t, err)
		node := qcNodeSummary(t, h, "worker.w1")
		fake.markTerminal(node.TaskID, model.TaskStatusFailed)
		_, _ = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
			RunID: h.runID, NodeAddr: "worker.w1", Epoch: node.CurrentEpoch, Status: run.StatusFailed,
			ErrorMessage: "failed while paused",
		})
		resp, ferr := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: "worker.w1", Reason: issue158Reason,
		})
		require.NoError(t, ferr)
		assert.Equal(t, run.ErrCodeConflict, resp.ErrorCode)
	})

	t.Run("missing and corrupt checkpoints return NO_CHECKPOINT", func(t *testing.T) {
		fake := newIssue157NibClient()
		h := startIssue157Run(t, "run-158-no-checkpoint", fake)
		failed := failIssue157Node(t, h, fake, "worker.w1", "failed without checkpoint")

		resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: "worker.w1", Reason: issue158Reason,
		})
		require.NoError(t, err)
		assert.Equal(t, run.ErrCodeNoCheckpoint, resp.ErrorCode)
		_, clientErr := h.runClient.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: "worker.w1", Reason: issue158Reason,
		})
		assert.True(t, errors.Is(clientErr, run.ErrNoCheckpoint), "want ErrNoCheckpoint, got %v", clientErr)

		fake.setCheckpoint(failed.TaskID, issue157Checkpoint{
			seq: 3, digest: "deadbeef", blobKey: "runs/missing/checkpoints/worker.w1/seq-000003.json",
		})
		missing, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: "worker.w1", Reason: issue158Reason,
		})
		require.NoError(t, err)
		assert.Equal(t, run.ErrCodeNoCheckpoint, missing.ErrorCode)

		corruptKey := "runs/" + h.runID + "/checkpoints/worker.w1/seq-000004.json"
		corruptDigest, corruptKey := putIssue157RawBlob(t, h, corruptKey, []byte("not-json"))
		fake.setCheckpoint(failed.TaskID, issue157Checkpoint{seq: 4, digest: corruptDigest, blobKey: corruptKey})
		corrupt, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: "worker.w1", Reason: issue158Reason,
		})
		require.NoError(t, err)
		assert.Equal(t, run.ErrCodeNoCheckpoint, corrupt.ErrorCode)

		badSHAKey := "runs/" + h.runID + "/checkpoints/worker.w1/seq-000005.json"
		badDigest, badSHAKey := putIssue157CheckpointRecord(t, h, badSHAKey, checkpoint.CheckpointRecord{
			Seq: 5, Status: checkpoint.StatusComplete, FinalSHA: "not-a-sha",
		})
		fake.setCheckpoint(failed.TaskID, issue157Checkpoint{seq: 5, digest: badDigest, blobKey: badSHAKey})
		badSHA, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: "worker.w1", Reason: issue158Reason,
		})
		require.NoError(t, err)
		assert.Equal(t, run.ErrCodeNoCheckpoint, badSHA.ErrorCode)
	})

	t.Run("gatekeeper unverified requires explicit override", func(t *testing.T) {
		fake := newIssue157NibClient()
		h := startIssue157Run(t, "run-158-gatekeeper", fake)
		failed := failIssue157Node(t, h, fake, "worker.w1", "failed")
		const seq = uint64(6)
		blobKey := issue158BlobKey(h.runID, "worker.w1", seq)
		issue158PutCheckpoint(t, h, fake, failed.TaskID, blobKey, seq, issue158FinalSHA)

		resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: "worker.w1", Reason: issue158Reason,
		})
		require.NoError(t, err)
		require.False(t, resp.Succeeded)
		assert.Equal(t, run.ErrCodeGatekeeperUnverified, resp.ErrorCode)
		assert.Contains(t, resp.ErrorMessage, "gatekeeper")
		assert.Contains(t, resp.ErrorMessage, "allow_unverified_gatekeeper=true")
		assert.Equal(t, seq, resp.CheckpointSeq)
		assert.Equal(t, issue158FinalSHA, resp.CheckpointSHA)
		_, clientErr := h.runClient.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: "worker.w1", Reason: issue158Reason,
		})
		assert.True(t, errors.Is(clientErr, run.ErrGatekeeperUnverified), "want ErrGatekeeperUnverified, got %v", clientErr)

		override, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: "worker.w1", Reason: issue158Reason, AllowUnverifiedGatekeeper: true,
		})
		require.NoError(t, err)
		require.True(t, override.Succeeded, override.ErrorMessage)
		assert.False(t, override.GatekeeperVerified)
		assert.False(t, qcNodeSummary(t, h, "worker.w1").ForceAcceptGatekeeperVerified)
	})

	t.Run("already succeeded node is idempotent", func(t *testing.T) {
		fake := newIssue157NibClient()
		h := startIssue157Run(t, "run-158-already", fake)
		w2 := qcNodeSummary(t, h, "worker.w2")
		_, err := h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
			RunID: h.runID, NodeAddr: "worker.w2", Epoch: w2.CurrentEpoch, Status: run.StatusSucceeded,
		})
		require.NoError(t, err)
		mark := len(h.events.eventsSnapshot())
		subsBefore := len(fake.submissions())

		resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: "worker.w2", Reason: issue158Reason,
		})
		require.NoError(t, err)
		require.True(t, resp.Succeeded)
		assert.True(t, resp.AlreadySucceeded)
		assert.False(t, resp.ForceAccepted)
		assert.Equal(t, run.StatusSucceeded, resp.Status)
		assert.Empty(t, resp.AwakenedDownstream)
		assert.Len(t, h.events.eventsSnapshot(), mark, "idempotent response must not emit events")
		assert.Len(t, fake.submissions(), subsBefore)
	})

	t.Run("global system pause returns SYSTEM_PAUSED", func(t *testing.T) {
		fake := newIssue157NibClient()
		h, gate := startIssue158RunGated(t, "run-158-system-paused", fake, false)
		failed := failIssue157Node(t, h, fake, "worker.w1", "failed")
		gate.setPaused(true, 1)
		const seq = uint64(2)
		blobKey := issue158BlobKey(h.runID, "worker.w1", seq)
		issue158PutCheckpoint(t, h, fake, failed.TaskID, blobKey, seq, issue158FinalSHA)
		issue158PutVerifiedMarker(t, h, blobKey, seq, issue158FinalSHA)

		resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: "worker.w1", Reason: issue158Reason,
		})
		require.NoError(t, err)
		require.False(t, resp.Succeeded)
		assert.Equal(t, run.ErrCodeSystemPaused, resp.ErrorCode)
		assert.Contains(t, strings.ToLower(resp.ErrorMessage), "globally paused")
		assert.Equal(t, run.StatusFailed, qcNodeSummary(t, h, "worker.w1").Status,
			"system-paused refusal must not mutate the node")
		_, clientErr := h.runClient.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: "worker.w1", Reason: issue158Reason,
		})
		assert.True(t, errors.Is(clientErr, run.ErrSystemPaused), "want ErrSystemPaused, got %v", clientErr)
	})

	t.Run("transient lookup error is retryable", func(t *testing.T) {
		fake := newIssue157NibClient()
		h := startIssue157Run(t, "run-158-transient", fake)
		failIssue157Node(t, h, fake, "worker.w1", "failed")
		fake.setGetTaskErr(errors.New("task store temporarily unavailable"))

		resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: "worker.w1", Reason: issue158Reason,
		})
		require.Error(t, err)
		assert.True(t, errors.Is(err, run.ErrForceSucceedLookupTransient), "want ErrForceSucceedLookupTransient, got %v", err)
		assert.Nil(t, resp)
		_, clientErr := h.runClient.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: "worker.w1", Reason: issue158Reason,
		})
		assert.True(t, errors.Is(clientErr, run.ErrForceSucceedLookupTransient), "want ErrForceSucceedLookupTransient, got %v", clientErr)
	})
}
