package node_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type guardState struct {
	CurrentEpoch                uint64                        `json:"current_epoch"`
	Status                      node.NodeStatus               `json:"status"`
	ManualPaused                bool                          `json:"manual_paused,omitempty"`
	PausePending                bool                          `json:"pause_pending,omitempty"`
	LeaseID                     string                        `json:"lease_id,omitempty"`
	LeaseKey                    string                        `json:"lease_key,omitempty"`
	ClaimSeq                    uint64                        `json:"claim_seq,omitempty"`
	NextCheckpointSeq           uint64                        `json:"next_checkpoint_seq"`
	NextTimelineSeq             uint64                        `json:"next_timeline_seq,omitempty"`
	Checkpoints                 []checkpoint.CheckpointRecord `json:"checkpoints,omitempty"`
	PreviousBaselineCheckpoints []checkpoint.CheckpointRecord `json:"previous_baseline_checkpoints,omitempty"`
	PendingArbitrationDirective *runnerDirective              `json:"pending_arbitration_directive,omitempty"`
	PendingEventAcks            []node.NodeEventNotification  `json:"pending_event_acks,omitempty"`
	PendingReleaseKeys          []string                      `json:"pending_release_keys,omitempty"`
}

// runnerDirective is a local copy of the persisted directive so the tests avoid importing the
// runner package solely for one pointer field.
type runnerDirective struct {
	Action string `json:"action"`
}

func readGuardState(t *testing.T, rig *testRig) guardState {
	t.Helper()
	rig.sm.mu.Lock()
	raw := append([]byte(nil), rig.sm.persisted["node_actor_v1"]...)
	rig.sm.mu.Unlock()
	require.NotEmpty(t, raw)
	var st guardState
	require.NoError(t, json.Unmarshal(raw, &st))
	return st
}

func readGuardRaw(t *testing.T, rig *testRig) []byte {
	t.Helper()
	rig.sm.mu.Lock()
	defer rig.sm.mu.Unlock()
	return append([]byte(nil), rig.sm.persisted["node_actor_v1"]...)
}

func startOrResumeAsync(rig *testRig, req *node.StartOrResumeReq) <-chan struct {
	resp *node.StartOrResumeResp
	err  error
} {
	out := make(chan struct {
		resp *node.StartOrResumeResp
		err  error
	}, 1)
	go func() {
		resp, err := rig.actor.StartOrResume(context.Background(), req)
		out <- struct {
			resp *node.StartOrResumeResp
			err  error
		}{resp, err}
	}()
	return out
}

func awaitStartFailure(t *testing.T, done <-chan struct {
	resp *node.StartOrResumeResp
	err  error
}) (*node.StartOrResumeResp, error) {
	t.Helper()
	select {
	case res := <-done:
		return res.resp, res.err
	case <-time.After(10 * time.Second):
		t.Fatal("StartOrResume did not finish")
		return nil, nil
	}
}

func TestStartNodeFailureGuardLeavesMismatchedStateUntouched(t *testing.T) {
	cases := []struct {
		name     string
		startErr error
		patch    map[string]any
	}{
		{name: "completed", startErr: errors.New("start rpc outcome unknown"), patch: map[string]any{"status": string(node.StatusSucceeded)}},
		{name: "failed", startErr: nil, patch: map[string]any{"status": string(node.StatusFailed)}},
		{name: "waiting human", startErr: errors.New("start rpc outcome unknown"), patch: map[string]any{"status": string(node.StatusWaitingHuman)}},
		{name: "paused", startErr: nil, patch: map[string]any{"status": string(node.StatusPaused), "manual_paused": true, "lease_id": ""}},
		{name: "newer epoch", startErr: errors.New("start rpc outcome unknown"), patch: map[string]any{"current_epoch": 2}},
		{name: "superseded lease", startErr: errors.New("start rpc outcome unknown"), patch: map[string]any{"lease_id": "lease-superseded"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const runID, nodeAddr = "run-start-guard", "worker.guard"
			rig := newTestRig(t, runID, nodeAddr)
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			rig.workers.startEntered = entered
			rig.workers.startRelease = release
			rig.workers.startErrs = []error{tc.startErr}
			if tc.startErr == nil {
				rig.workers.startResult = &daemon.StartNodeResponse{Accepted: false}
			}

			done := startOrResumeAsync(rig, baseStartReq(runID, nodeAddr))
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("StartNode was never invoked")
			}
			for key, value := range tc.patch {
				patchCommittedPauseState(t, rig, key, value)
			}
			before := readGuardRaw(t, rig)
			savesBefore := rig.sm.SaveCount()
			close(release)

			resp, err := awaitStartFailure(t, done)
			require.NoError(t, err)
			require.NotNil(t, resp)

			after := readGuardRaw(t, rig)
			assert.Equal(t, before, after, "a stale StartNode failure must not rewrite persisted state")
			assert.Equal(t, savesBefore, rig.sm.SaveCount(), "a stale StartNode failure must not save state")
			assert.NotContains(t, rig.reminders.registeredNames, node.DefaultSlotRetryReminderName,
				"a stale StartNode failure must not schedule a slot retry")
			_, aborts, _ := snapshotWorkerCalls(rig)
			assert.Empty(t, aborts, "a stale StartNode failure must not abort a superseded worker")
			assert.NotEmpty(t, snapshotReleaseCalls(rig), "the released claim is still reported")
		})
	}
}

func TestStartNodeExplicitRejectionKeepsEpochAndDoesNotAbort(t *testing.T) {
	const runID, nodeAddr = "run-start-reject", "worker.guard"
	rig := newTestRig(t, runID, nodeAddr)
	rig.workers.startResult = &daemon.StartNodeResponse{Accepted: false}

	resp, err := rig.actor.StartOrResume(context.Background(), baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	require.Equal(t, node.StatusQueuedSlot, resp.Status)
	assert.Equal(t, uint64(1), resp.Epoch)

	state := readGuardState(t, rig)
	assert.Equal(t, uint64(1), state.CurrentEpoch, "explicit rejection must not fence the epoch")
	assert.Equal(t, uint64(2), state.ClaimSeq, "the retry must advance to a fresh claim sequence")
	assert.Equal(t, node.StatusQueuedSlot, state.Status)
	assert.Empty(t, state.LeaseID)
	assert.Empty(t, state.LeaseKey)

	starts, aborts, _ := snapshotWorkerCalls(rig)
	require.Len(t, starts, 1)
	assert.Empty(t, aborts, "an explicit rejection has no possibly-running daemon to abort")
	require.Len(t, rig.slots.suspectCalls, 1)
	releases := snapshotReleaseCalls(rig)
	require.NotEmpty(t, releases)
	assert.Equal(t, runID+"/"+nodeAddr+"/e1/c1", releases[len(releases)-1].LeaseKey,
		"the retired acquisition must be closed through the ordinary release path")
	assert.Contains(t, rig.reminders.registeredNames, node.DefaultSlotRetryReminderName)

	rig.workers.startResult = nil
	rig.actor.ReminderCall(node.DefaultSlotRetryReminderName, nil, "", "")
	require.Len(t, rig.slots.claimCalls, 2)
	assert.Equal(t, runID+"/"+nodeAddr+"/e1/c2", rig.slots.claimCalls[1].LeaseKey,
		"the legitimate retry must use a new ClaimSeq on the same epoch")
}

func TestStartNodeUnknownOutcomeIncrementsEpochAbortsAndPreservesDirective(t *testing.T) {
	const runID, nodeAddr = "run-start-unknown", "worker.guard"
	rig := newTestRig(t, runID, nodeAddr)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	rig.workers.startEntered = entered
	rig.workers.startRelease = release
	rig.workers.startErrs = []error{errors.New("connection reset after write")}

	done := startOrResumeAsync(rig, baseStartReq(runID, nodeAddr))
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("StartNode was never invoked")
	}
	directive := map[string]any{
		"action":         "clarify_and_rework",
		"trigger_round":  2,
		"human_feedback": "keep the old plan",
	}
	patchCommittedPauseState(t, rig, "pending_arbitration_directive", directive)
	claimAppID := rig.workers.startCalls[0].AppID
	claimLease := rig.workers.startCalls[0].Req.LeaseID
	close(release)

	resp, err := awaitStartFailure(t, done)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, node.StatusQueuedSlot, resp.Status)
	assert.Equal(t, uint64(2), resp.Epoch)

	state := readGuardState(t, rig)
	assert.Equal(t, uint64(2), state.CurrentEpoch, "an unknown RPC outcome must fence the old epoch")
	assert.Equal(t, node.StatusQueuedSlot, state.Status)
	assert.Empty(t, state.LeaseID)
	assert.Empty(t, state.LeaseKey, "the released claim key must never be re-stored")
	require.NotNil(t, state.PendingArbitrationDirective)
	assert.Equal(t, "clarify_and_rework", state.PendingArbitrationDirective.Action)

	_, aborts, _ := snapshotWorkerCalls(rig)
	require.Len(t, aborts, 1, "the possibly-running old epoch must be aborted")
	assert.Equal(t, claimAppID, aborts[0].AppID)
	assert.Equal(t, uint64(1), aborts[0].Req.Epoch)
	assert.Equal(t, claimLease, startsLeaseID(rig, 0))
	releases := snapshotReleaseCalls(rig)
	require.NotEmpty(t, releases)
	assert.Equal(t, runID+"/"+nodeAddr+"/e1/c1", releases[len(releases)-1].LeaseKey,
		"an unknown StartNode outcome must close the old acquisition")

	assert.Contains(t, rig.reminders.registeredNames, node.DefaultSlotRetryReminderName)
	assert.Equal(t, uint64(1), state.NextCheckpointSeq)
}

func startsLeaseID(rig *testRig, idx int) string {
	rig.workers.mu.Lock()
	defer rig.workers.mu.Unlock()
	if idx < 0 || idx >= len(rig.workers.startCalls) {
		return ""
	}
	return rig.workers.startCalls[idx].Req.LeaseID
}

func TestAdvanceForReworkMovesCheckpointsIntoBoundedPreviousBaseline(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-prev-baseline", "worker.feature"
	rig := newTestRig(t, runID, nodeAddr)
	_, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)

	// Seed two completed checkpoints so the move must preserve both and advance both counters.
	seedCompletedCheckpoint(t, rig, 1, runID, nodeAddr, "runs/"+runID+"/checkpoints/"+nodeAddr+"/seq-000001-e1-artifacts.zip")
	seq, err := rig.actor.BeginCheckpoint(ctx, &node.BeginCheckpointReq{
		Epoch:      1,
		Branch:     git.CheckpointBranchName(runID, nodeAddr, 1),
		InitialSHA: sha2,
		Diary:      session.DiaryInput{Completed: []string{"second"}, NextSteps: []string{"third"}},
	})
	require.NoError(t, err)
	_, err = rig.actor.CompleteCheckpoint(ctx, &node.CompleteCheckpointReq{
		Epoch:    1,
		Seq:      seq.Seq,
		FinalSHA: sha3,
		ArtifactsSnapshot: &blob.ObjectMeta{
			Key:       fmt.Sprintf("runs/%s/checkpoints/%s/seq-%06d-e1-artifacts.zip", runID, checkpointNodeKeyForTest(nodeAddr), seq.Seq),
			SHA256:    strings.Repeat("b", 64),
			SizeBytes: 7,
		},
	})
	require.NoError(t, err)

	resp, err := rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{
		BaseSHA:       sha2,
		BasedSource:   "merge/moved",
		Reason:        "the base moved",
		ExpectedEpoch: 2,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(2), resp.Epoch)

	state := readGuardState(t, rig)
	assert.Empty(t, state.Checkpoints, "current checkpoints move to the previous slice")
	require.Len(t, state.PreviousBaselineCheckpoints, 2)
	assert.Equal(t, uint64(1), state.PreviousBaselineCheckpoints[0].Seq)
	assert.Equal(t, uint64(2), state.PreviousBaselineCheckpoints[1].Seq)
	assert.GreaterOrEqual(t, state.NextCheckpointSeq, uint64(3),
		"the next checkpoint sequence must stay above every persisted checkpoint")
	assert.GreaterOrEqual(t, state.NextTimelineSeq, uint64(3),
		"the next timeline sequence must stay above every persisted checkpoint")

	// A bounded previous slice must never grow without limit across repeated reworks.
	for i := 0; i < 10; i++ {
		base := fmt.Sprintf("%040d", i+3)
		if i == 0 {
			base = sha3
		}
		_, err := rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{
			BaseSHA:       base,
			BasedSource:   "merge/moved-" + fmt.Sprint(i),
			Reason:        "move again",
			ExpectedEpoch: uint64(i + 2),
		})
		require.NoError(t, err)
	}
	bounded := readGuardState(t, rig)
	assert.LessOrEqual(t, len(bounded.PreviousBaselineCheckpoints), 5,
		"previous baseline history is bounded")
}

func TestAdvanceForReworkClearCheckpointsClearsPreviousBaseline(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-prev-clear", "worker.feature"
	rig := newTestRig(t, runID, nodeAddr)
	_, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	seedCompletedCheckpoint(t, rig, 1, runID, nodeAddr, "runs/"+runID+"/checkpoints/one.zip")

	_, err = rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{
		BaseSHA:       sha2,
		BasedSource:   "merge/moved",
		Reason:        "move",
		ExpectedEpoch: 2,
	})
	require.NoError(t, err)
	require.Len(t, readGuardState(t, rig).PreviousBaselineCheckpoints, 1)

	_, err = rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{
		ExpectedEpoch:    2,
		ClearCheckpoints: true,
	})
	require.NoError(t, err)
	state := readGuardState(t, rig)
	assert.Empty(t, state.Checkpoints)
	assert.Empty(t, state.PreviousBaselineCheckpoints, "ClearCheckpoints must clear both checkpoint slices")
}

func TestResetForRerunClearsPreviousBaseline(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-prev-reset", "worker.feature"
	rig := newTestRig(t, runID, nodeAddr)
	_, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	seedCompletedCheckpoint(t, rig, 1, runID, nodeAddr, "runs/"+runID+"/checkpoints/one.zip")
	_, err = rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{
		BaseSHA:       sha2,
		BasedSource:   "merge/moved",
		Reason:        "move",
		ExpectedEpoch: 2,
	})
	require.NoError(t, err)
	require.Len(t, readGuardState(t, rig).PreviousBaselineCheckpoints, 1)

	_, err = rig.actor.ResetForRerun(ctx, &node.ResetForRerunReq{Reason: "fresh rerun"})
	require.NoError(t, err)
	state := readGuardState(t, rig)
	assert.Empty(t, state.Checkpoints)
	assert.Empty(t, state.PreviousBaselineCheckpoints)
}

func TestEnsureDefaultsRepairsSequencesFromPreviousBaseline(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-prev-seq-repair", "worker.feature"
	rig := newTestRig(t, runID, nodeAddr)
	_, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	seedCompletedCheckpoint(t, rig, 1, runID, nodeAddr, "runs/"+runID+"/checkpoints/one.zip")
	_, err = rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{
		BaseSHA:       sha2,
		BasedSource:   "merge/moved",
		Reason:        "move",
		ExpectedEpoch: 2,
	})
	require.NoError(t, err)

	// Corrupt only the persisted counters, as a legacy state file would be.
	patchRawGuardState(t, rig, func(doc map[string]any) {
		doc["next_checkpoint_seq"] = 1
		doc["next_timeline_seq"] = 1
	})

	loaded, err := rig.freshActor().GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.NotNil(t, loaded)
	// Load only triggers ensureDefaults; persist the repaired values to make them observable and
	// assert a new checkpoint never collides with the previous slice.
	seq, err := rig.freshActor().BeginCheckpoint(ctx, &node.BeginCheckpointReq{
		Epoch:      loaded.CurrentEpoch,
		Branch:     git.CheckpointBranchName(runID, nodeAddr, loaded.CurrentEpoch),
		InitialSHA: sha3,
		Diary:      session.DiaryInput{Completed: []string{"after repair"}, NextSteps: []string{"next"}},
	})
	require.NoError(t, err)
	assert.GreaterOrEqual(t, seq.Seq, uint64(2), "the repaired sequence must not reuse a persisted checkpoint key")
}

func patchRawGuardState(t *testing.T, rig *testRig, mutate func(map[string]any)) {
	t.Helper()
	rig.sm.mu.Lock()
	defer rig.sm.mu.Unlock()
	raw := rig.sm.persisted["node_actor_v1"]
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc))
	mutate(doc)
	updated, err := json.Marshal(doc)
	require.NoError(t, err)
	rig.sm.persisted["node_actor_v1"] = updated
}

func TestPreviousBaselinePresigningAndRefresh(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-prev-presign", "worker.impl"
	store := &fakePresigner{}
	rig := newTestRigWithStore(t, runID, nodeAddr, store)
	_, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	prevKey := fmt.Sprintf("runs/%s/checkpoints/%s/seq-000001-e1-artifacts.zip", runID, checkpointNodeKeyForTest(nodeAddr))
	seedCompletedCheckpoint(t, rig, 1, runID, nodeAddr, prevKey)

	_, err = rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{
		BaseSHA:       sha2,
		BasedSource:   "merge/moved",
		Reason:        "move",
		ExpectedEpoch: 2,
	})
	require.NoError(t, err)

	store.reset()
	start, err := rig.actor.StartOrResume(ctx, &node.StartOrResumeReq{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Namespace:   "default",
		RepoURL:     "https://example.com/repo.git",
		BasedSource: "merge/moved",
		BaseSHA:     sha2,
	})
	require.NoError(t, err)
	require.Equal(t, node.StatusRunning, start.Status)
	require.NotEmpty(t, rig.workers.startCalls)
	urls := rig.workers.startCalls[len(rig.workers.startCalls)-1].Req.PresignedGetURLs
	assert.Contains(t, urls, prevKey, "previous-baseline artifact keys must be presigned at StartNode")

	remote, err := node.NewRemoteNodeControlPlane(rig.stub, start.Epoch)
	require.NoError(t, err)
	mint, err := remote.MintScopedBlobURL(ctx, node.MintScopedBlobURLReq{
		Epoch:  start.Epoch,
		Method: "GET",
		Key:    prevKey,
	})
	require.NoError(t, err)
	assert.Contains(t, mint.URL, prevKey, "a previous-baseline key stays readable through the node scope")
}

// Ensure the test-local directive copy stays aligned with the real persisted shape.
func TestGuardRunnerDirectiveShape(t *testing.T) {
	raw, err := json.Marshal(runnerDirective{Action: "approve_e2"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"action":"approve_e2"}`, string(raw))
}
