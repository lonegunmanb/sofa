package node_test

import (
	"context"
	"testing"

	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNodeActor_EnqueueInterjectionDefaultsToWorkerTarget(t *testing.T) {
	ctx := context.Background()
	runID := "run-target-default"
	nodeAddr := "worker.target-default"
	rig := newTestRig(t, runID, nodeAddr)
	_, _ = startRunningNode(t, rig, runID, nodeAddr)

	resp, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "steer the code"})
	require.NoError(t, err)
	assert.Equal(t, session.InterjectionTargetWorker, resp.Target, "an omitted target defaults to the worker session")

	drained, err := rig.actor.DrainInterjections(ctx, &node.DrainInterjectionsReq{})
	require.NoError(t, err)
	require.Len(t, drained.Items, 1)
	assert.Equal(t, session.InterjectionTargetWorker, drained.Items[0].Target)

	qcDrained, err := rig.actor.DrainInterjections(ctx, &node.DrainInterjectionsReq{Role: session.InterjectionTargetQC})
	require.NoError(t, err)
	assert.Empty(t, qcDrained.Items, "worker-only guidance must never reach the review session")
}

func TestNodeActor_EnqueueInterjectionQCOnlySkipsWorkerSession(t *testing.T) {
	ctx := context.Background()
	runID := "run-target-qc"
	nodeAddr := "worker.target-qc"
	rig := newTestRig(t, runID, nodeAddr)
	_, _ = startRunningNode(t, rig, runID, nodeAddr)

	resp, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{
		Message: "double check the migration", Target: "QC",
	})
	require.NoError(t, err)
	assert.Equal(t, session.InterjectionTargetQC, resp.Target, "the response echoes the canonical target")

	workerDrained, err := rig.actor.DrainInterjections(ctx, &node.DrainInterjectionsReq{})
	require.NoError(t, err)
	assert.Empty(t, workerDrained.Items, "a qc-only message must never be consumed by the worker session")

	pending, err := rig.actor.HasPendingInterjections(ctx, &node.HasPendingInterjectionsReq{})
	require.NoError(t, err)
	assert.False(t, pending.HasPending, "the worker still owes no reply to a qc-only message")

	qcPending, err := rig.actor.HasPendingInterjections(ctx, &node.HasPendingInterjectionsReq{Role: session.InterjectionTargetQC})
	require.NoError(t, err)
	assert.True(t, qcPending.HasPending, "the review session still has guidance waiting")

	qcDrained, err := rig.actor.DrainInterjections(ctx, &node.DrainInterjectionsReq{Role: session.InterjectionTargetQC})
	require.NoError(t, err)
	require.Len(t, qcDrained.Items, 1)
	assert.Equal(t, "double check the migration", qcDrained.Items[0].Message)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.Conversation, 1)
	assert.Equal(t, session.InterjectionTargetQC, state.Conversation[0].Target)
	assert.Equal(t, 0, state.PendingUnrepliedHumanCount,
		"a qc-only message is not a worker board message, so it cannot arm the worker reply gate")
}

func TestNodeActor_EnqueueInterjectionBothTargetsAreConsumedIndependently(t *testing.T) {
	ctx := context.Background()
	runID := "run-target-both"
	nodeAddr := "worker.target-both"
	rig := newTestRig(t, runID, nodeAddr)
	_, _ = startRunningNode(t, rig, runID, nodeAddr)

	resp, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{
		Message: "keep the API stable", Target: session.InterjectionTargetBoth,
	})
	require.NoError(t, err)
	assert.Equal(t, session.InterjectionTargetBoth, resp.Target)

	workerDrained, err := rig.actor.DrainInterjections(ctx, &node.DrainInterjectionsReq{})
	require.NoError(t, err)
	require.Len(t, workerDrained.Items, 1)

	qcPending, err := rig.actor.HasPendingInterjections(ctx, &node.HasPendingInterjectionsReq{Role: session.InterjectionTargetQC})
	require.NoError(t, err)
	assert.True(t, qcPending.HasPending,
		"the worker consuming a `both` message must not steal it from the review session")

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.InterjectionLog, 1)
	assert.Equal(t, node.InterjectionStatusPartiallyDrained, state.InterjectionLog[0].Status)
	assert.Equal(t, []string{session.InterjectionTargetWorker}, state.InterjectionLog[0].DeliveredTo)

	qcDrained, err := rig.actor.DrainInterjections(ctx, &node.DrainInterjectionsReq{Role: session.InterjectionTargetQC})
	require.NoError(t, err)
	require.Len(t, qcDrained.Items, 1)
	assert.Equal(t, "keep the API stable", qcDrained.Items[0].Message)

	state, err = rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, node.InterjectionStatusDrained, state.InterjectionLog[0].Status,
		"the record is drained only once every target role consumed it")
	assert.Equal(t, []string{session.InterjectionTargetWorker, session.InterjectionTargetQC}, state.InterjectionLog[0].DeliveredTo)
	require.NotNil(t, state.InterjectionLog[0].DrainedAt)

	again, err := rig.actor.DrainInterjections(ctx, &node.DrainInterjectionsReq{Role: session.InterjectionTargetQC})
	require.NoError(t, err)
	assert.Empty(t, again.Items, "a role never receives the same message twice")
}

func TestNodeActor_EnqueueInterjectionRejectsInvalidTarget(t *testing.T) {
	ctx := context.Background()
	runID := "run-target-invalid"
	nodeAddr := "worker.target-invalid"
	rig := newTestRig(t, runID, nodeAddr)
	_, _ = startRunningNode(t, rig, runID, nodeAddr)

	_, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "hello", Target: "gatekeeper"})
	require.ErrorIs(t, err, session.ErrInvalidInterjectionTarget)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Empty(t, state.Conversation, "a rejected target must not be recorded")
	assert.Empty(t, state.InterjectionLog)
}

func TestNodeActor_QCOnlyInterjectionNeverAnswersAPendingDecision(t *testing.T) {
	ctx := context.Background()
	runID := "run-target-gate"
	nodeAddr := "worker.target-gate"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

	outResp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID: runID, NodeAddr: nodeAddr, Epoch: epoch,
		Outcome: runner.NodeOutcome{
			Status:          runner.StatusWaitingHuman,
			DecisionRequest: &session.DecisionRequest{Question: "REST or gRPC?"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, node.StatusWaitingHuman, outResp.Status)

	resp, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{
		Message: "review the error handling too", Target: session.InterjectionTargetQC,
	})
	require.NoError(t, err)
	assert.False(t, resp.AutoResumed, "review guidance can never settle a human gate")

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, node.StatusWaitingHuman, state.Status)
	assert.Equal(t, epoch, state.CurrentEpoch, "a qc-only message must not open a new epoch")
	require.Len(t, state.DecisionCards, 1)
	assert.Equal(t, node.DecisionStatusPending, state.DecisionCards[0].Status,
		"the card stays pending so the operator still has to answer it")

	qcDrained, err := rig.actor.DrainInterjections(ctx, &node.DrainInterjectionsReq{Role: session.InterjectionTargetQC})
	require.NoError(t, err)
	assert.Len(t, qcDrained.Items, 1, "the parked guidance is delivered to the next review round")
}

func TestNodeActor_BootstrapSessionContextFiltersConversationByRole(t *testing.T) {
	ctx := context.Background()
	runID := "run-target-bootstrap"
	nodeAddr := "worker.target-bootstrap"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

	_, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "worker only", Target: session.InterjectionTargetWorker})
	require.NoError(t, err)
	_, err = rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "qc only", Target: session.InterjectionTargetQC})
	require.NoError(t, err)
	_, err = rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "everyone", Target: session.InterjectionTargetBoth})
	require.NoError(t, err)

	boot, err := rig.actor.BootstrapSessionContext(ctx, &node.BootstrapSessionContextReq{Epoch: epoch})
	require.NoError(t, err)
	require.True(t, boot.OK)
	texts := make([]string, 0, len(boot.Conversation))
	for _, entry := range boot.Conversation {
		texts = append(texts, entry.Text)
	}
	assert.Equal(t, []string{"worker only", "everyone"}, texts,
		"the worker session never sees guidance addressed only to the review session")
	require.Len(t, boot.PendingInterjections, 2, "the worker drains only the worker-targeted messages")
	assert.Equal(t, 2, boot.UnrepliedHumanCount, "only worker-targeted messages count against the reply gate")
}
