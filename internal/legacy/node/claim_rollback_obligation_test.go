package node_test

import (
	"context"
	"testing"

	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedQueuedRollbackNode puts the persisted node back into the exact state a
// dispatch starts from: QUEUED_SLOT under e1/c1 with no lease and ClaimSeq 1.
func seedQueuedRollbackNode(t *testing.T, rig *testRig, runID, nodeAddr string) {
	t.Helper()
	_, err := rig.actor.StartOrResume(context.Background(), baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	patchCommittedPauseState(t, rig, "status", string(node.StatusQueuedSlot))
	patchCommittedPauseState(t, rig, "lease_key", runID+"/"+nodeAddr+"/e1/c1")
	patchCommittedPauseState(t, rig, "lease_id", "")
	patchCommittedPauseState(t, rig, "claim_seq", 1)
	patchCommittedPauseState(t, rig, "worker_process_id", "")
	patchCommittedPauseState(t, rig, "worker_app_id", "")
	resetSlotCalls(rig)
}

// TestRunningSaveRollbackRetainsReleaseObligation proves QC-016: a transient
// registry release failure after the failed RUNNING save keeps the retired key
// durably pending, retries it through node-claim-release-retry and still lets
// the replacement key dispatch.
func TestRunningSaveRollbackRetainsReleaseObligation(t *testing.T) {
	t.Parallel()

	const runID, nodeAddr = "run-rollback-obligation", "worker.rollback-obligation"
	rig := newTestRig(t, runID, nodeAddr)
	seedQueuedRollbackNode(t, rig, runID, nodeAddr)
	retiredKey := runID + "/" + nodeAddr + "/e1/c1"

	rig.sm.mu.Lock()
	rig.sm.failSaves = 1
	rig.sm.mu.Unlock()
	rig.slots.mu.Lock()
	rig.slots.failReleases = 96
	rig.slots.mu.Unlock()

	rig.actor.ReminderCall(node.DefaultSlotRetryReminderName, nil, "", "")

	state := readGuardState(t, rig)
	assert.Equal(t, uint64(2), state.ClaimSeq)
	require.Contains(t, state.PendingReleaseKeys, retiredKey,
		"a failed release must stay durable instead of being discarded")
	assert.Contains(t, rig.reminders.registeredNames, node.DefaultClaimReleaseRetryReminderName,
		"the retained release must arm its own retry reminder")

	// The registry recovers: the retained-release sweep confirms the old key.
	rig.slots.mu.Lock()
	rig.slots.failReleases = 0
	rig.slots.mu.Unlock()
	rig.actor.ReminderCall(node.DefaultClaimReleaseRetryReminderName, nil, "", "")

	state = readGuardState(t, rig)
	assert.NotContains(t, state.PendingReleaseKeys, retiredKey,
		"a confirmed release must clear the durable obligation")

	rig.actor.ReminderCall(node.DefaultSlotRetryReminderName, nil, "", "")
	state = readGuardState(t, rig)
	assert.Equal(t, node.StatusRunning, state.Status)
	assert.Equal(t, runID+"/"+nodeAddr+"/e1/c2", state.LeaseKey,
		"the replacement dispatch must use the fresh sequence")
}

// TestRunningSaveRollbackDropsStagedRunningEvent proves QC-017: rolling back a
// failed RUNNING save must not persist a RUNNING notification for a worker that
// StartNode never reached.
func TestRunningSaveRollbackDropsStagedRunningEvent(t *testing.T) {
	t.Parallel()

	const runID, nodeAddr = "run-rollback-event", "worker.rollback-event"
	rig := newTestRig(t, runID, nodeAddr)
	seedQueuedRollbackNode(t, rig, runID, nodeAddr)

	rig.sm.mu.Lock()
	rig.sm.failSaves = 1
	rig.sm.mu.Unlock()

	rig.actor.ReminderCall(node.DefaultSlotRetryReminderName, nil, "", "")

	state := readGuardState(t, rig)
	assert.Equal(t, node.StatusQueuedSlot, state.Status)
	for _, event := range state.PendingEventAcks {
		assert.NotEqual(t, node.StatusRunning, event.Status,
			"a rolled-back RUNNING commit must not publish a RUNNING event")
	}
}

// TestPostGrantStateReadFailureKeepsGrantIdempotent proves QC-018: a transient
// state read failure after the slot grant must not release (and thereby
// tombstone) the key the retry will derive again.
func TestPostGrantStateReadFailureKeepsGrantIdempotent(t *testing.T) {
	t.Parallel()

	const runID, nodeAddr = "run-read-failure", "worker.read-failure"
	rig := newTestRig(t, runID, nodeAddr)
	seedQueuedRollbackNode(t, rig, runID, nodeAddr)
	grantedKey := runID + "/" + nodeAddr + "/e1/c1"

	rig.slots.mu.Lock()
	rig.slots.claimHook = func() {
		rig.sm.mu.Lock()
		rig.sm.failReads = true
		rig.sm.mu.Unlock()
	}
	rig.slots.mu.Unlock()

	rig.actor.ReminderCall(node.DefaultSlotRetryReminderName, nil, "", "")

	rig.slots.mu.Lock()
	assert.Empty(t, rig.slots.releaseCalls,
		"a state read failure must keep the grant for an idempotent retry")
	rig.slots.claimHook = nil
	rig.slots.mu.Unlock()

	rig.sm.mu.Lock()
	rig.sm.failReads = false
	rig.sm.mu.Unlock()

	rig.actor.ReminderCall(node.DefaultSlotRetryReminderName, nil, "", "")

	rig.slots.mu.Lock()
	require.GreaterOrEqual(t, len(rig.slots.claimCalls), 2)
	assert.Equal(t, grantedKey, rig.slots.claimCalls[len(rig.slots.claimCalls)-1].LeaseKey,
		"the retry must re-claim the same key rather than a freshly minted one")
	rig.slots.mu.Unlock()

	state := readGuardState(t, rig)
	assert.Equal(t, node.StatusRunning, state.Status)
	assert.Equal(t, grantedKey, state.LeaseKey)
}
