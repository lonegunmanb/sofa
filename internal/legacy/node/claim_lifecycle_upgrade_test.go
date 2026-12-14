package node_test

import (
	"context"
	"testing"

	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// queueLegacyState rewrites a persisted node into a pre-Slice-202 QUEUED_SLOT
// shape: the acquisition key has no /c<seq> suffix and ClaimSeq is unset.
func queueLegacyState(t *testing.T, rig *testRig, runID, nodeAddr, leaseKey string) {
	t.Helper()
	patchCommittedPauseState(t, rig, "status", string(node.StatusQueuedSlot))
	patchCommittedPauseState(t, rig, "lease_key", leaseKey)
	patchCommittedPauseState(t, rig, "lease_id", "")
	patchCommittedPauseState(t, rig, "claim_seq", 0)
	patchCommittedPauseState(t, rig, "worker_process_id", "")
	patchCommittedPauseState(t, rig, "worker_app_id", "")
}

func resetSlotCalls(rig *testRig) {
	rig.slots.mu.Lock()
	defer rig.slots.mu.Unlock()
	rig.slots.claimCalls = nil
	rig.slots.claimResponses = nil
	rig.slots.releaseCalls = nil
}

// TestLegacyQueuedClaimResumesOriginalKey proves QC-013: an upgraded node that
// was queued under the pre-Slice-202 key keeps claiming that exact key, so it
// consumes its own pending entry/reservation instead of creating a second key
// the old reservation blocks forever.
func TestLegacyQueuedClaimResumesOriginalKey(t *testing.T) {
	t.Parallel()

	const runID, nodeAddr = "run-legacy-queue", "worker.legacy"
	rig := newTestRig(t, runID, nodeAddr)
	_, err := rig.actor.StartOrResume(context.Background(), baseStartReq(runID, nodeAddr))
	require.NoError(t, err)

	legacyKey := runID + "/" + nodeAddr + "/e1"
	queueLegacyState(t, rig, runID, nodeAddr, legacyKey)
	resetSlotCalls(rig)
	rig.slots.claimResponses = []registry.ClaimSlotResp{{Granted: false, Pending: true, RetryAfter: node.DefaultSlotRetryInterval}}

	restarted := rig.freshActor()
	restarted.ReminderCall(node.DefaultSlotRetryReminderName, nil, "", "")

	rig.slots.mu.Lock()
	require.Len(t, rig.slots.claimCalls, 1)
	assert.Equal(t, legacyKey, rig.slots.claimCalls[0].LeaseKey,
		"an upgraded queued node must keep its persisted claim key")
	rig.slots.mu.Unlock()

	state := readGuardState(t, rig)
	assert.Equal(t, node.StatusQueuedSlot, state.Status)
	assert.Equal(t, legacyKey, state.LeaseKey,
		"the queued fallback must not rename the persisted acquisition key")
	assert.Equal(t, uint64(1), state.ClaimSeq)

	resetSlotCalls(rig)
	restarted.ReminderCall(node.DefaultSlotRetryReminderName, nil, "", "")
	rig.slots.mu.Lock()
	require.Len(t, rig.slots.claimCalls, 1)
	assert.Equal(t, legacyKey, rig.slots.claimCalls[0].LeaseKey)
	rig.slots.mu.Unlock()

	state = readGuardState(t, rig)
	assert.Equal(t, node.StatusRunning, state.Status)
	assert.Equal(t, legacyKey, state.LeaseKey)
	assert.Equal(t, uint64(1), state.ClaimSeq)
}

// TestRunningSaveFailureRetiresClaimSequence proves QC-015: if the registry
// grants a slot but the RUNNING commit cannot be persisted, the rollback
// durably advances ClaimSeq. The retired key stays fenced by its release while
// the next legitimate dispatch derives a fresh key instead of livelocking on
// the closed one.
func TestRunningSaveFailureRetiresClaimSequence(t *testing.T) {
	t.Parallel()

	const runID, nodeAddr = "run-rollback-retry", "worker.rollback"
	rig := newTestRig(t, runID, nodeAddr)
	_, err := rig.actor.StartOrResume(context.Background(), baseStartReq(runID, nodeAddr))
	require.NoError(t, err)

	patchCommittedPauseState(t, rig, "status", string(node.StatusQueuedSlot))
	patchCommittedPauseState(t, rig, "lease_key", runID+"/"+nodeAddr+"/e1/c1")
	patchCommittedPauseState(t, rig, "lease_id", "")
	patchCommittedPauseState(t, rig, "claim_seq", 1)
	patchCommittedPauseState(t, rig, "worker_process_id", "")
	patchCommittedPauseState(t, rig, "worker_app_id", "")
	resetSlotCalls(rig)

	rig.sm.mu.Lock()
	rig.sm.failSaves = 1
	rig.sm.mu.Unlock()

	rig.actor.ReminderCall(node.DefaultSlotRetryReminderName, nil, "", "")

	state := readGuardState(t, rig)
	assert.Equal(t, node.StatusQueuedSlot, state.Status,
		"a failed RUNNING commit must leave the node retryable")
	assert.Equal(t, uint64(2), state.ClaimSeq,
		"the rollback must durably retire the granted claim sequence")
	assert.Empty(t, state.LeaseKey)

	releases := snapshotReleaseCalls(rig)
	require.NotEmpty(t, releases)
	assert.Equal(t, runID+"/"+nodeAddr+"/e1/c1", releases[len(releases)-1].LeaseKey,
		"the granted key must be closed")
	assert.Contains(t, rig.reminders.registeredNames, node.DefaultSlotRetryReminderName,
		"the rollback must schedule the next retry")

	rig.actor.ReminderCall(node.DefaultSlotRetryReminderName, nil, "", "")
	rig.slots.mu.Lock()
	require.Len(t, rig.slots.claimCalls, 2)
	assert.Equal(t, runID+"/"+nodeAddr+"/e1/c2", rig.slots.claimCalls[1].LeaseKey,
		"the retry must use a fresh claim sequence, never the closed key")
	rig.slots.mu.Unlock()

	state = readGuardState(t, rig)
	assert.Equal(t, node.StatusRunning, state.Status)
	assert.Equal(t, uint64(2), state.ClaimSeq)
	assert.Equal(t, runID+"/"+nodeAddr+"/e1/c2", state.LeaseKey)
}
