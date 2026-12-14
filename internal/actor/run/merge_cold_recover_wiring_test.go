package run_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
)

// TestRecoverActiveRunsDrivesMergeRecoverForNonTerminalTracks pins Slice 2e's
// RunActor wiring: a cold operator recovery wakes the Run, whose reconcile sees
// an ENQUEUED merge track and invokes MergeActor.Recover outside the actor lock.
// A MERGED track is terminal and must not schedule another recovery.
func TestRecoverActiveRunsDrivesMergeRecoverForNonTerminalTracks(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-57-s29-wiring")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

worker "b" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "B"
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.a, worker.b]
}
`,
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	h.completeNode(t, "worker.a", git.WorkBranchName(h.runID, "worker.a"), shaW1, nil)
	h.pumpReconcile(t)
	require.Len(t, h.mergeCtrl.enqueuedSnapshots(), 1, "worker.a must be enqueued before recovery")

	h.mergeCtrl.mu.Lock()
	h.mergeCtrl.recoverCalls = nil
	h.mergeCtrl.mu.Unlock()

	resp, err := h.opActor.RecoverActiveRuns(h.ctx, &run.RecoverActiveRunsReq{Reason: "control-plane-restart"})
	require.NoError(t, err)
	assert.Contains(t, resp.RecoveredRunIDs, h.runID)

	recoveries := h.mergeCtrl.recoverSnapshots()
	require.Len(t, recoveries, 1, "the ENQUEUED track must trigger one MergeActor.Recover")
	assert.Equal(t, "https://github.com/example/sofa.git", recoveries[0].repoURL)
	assert.Equal(t, git.WorkBranchName(h.runID, "merge.integrate"), recoveries[0].targetBranch)

	// The candidate is now terminal: recovery must not keep poking MergeActor.
	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		nodes, _ := state["nodes"].(map[string]any)
		mergeRec, _ := nodes["merge.integrate"].(map[string]any)
		candidates, _ := mergeRec["merge_candidates"].(map[string]any)
		track, _ := candidates["worker.a"].(map[string]any)
		track["state"] = "MERGED"
		enqueued, _ := mergeRec["enqueued_sources"].(map[string]any)
		enqueued["worker.a"] = "MERGED"
	})
	h.mergeCtrl.mu.Lock()
	h.mergeCtrl.recoverCalls = nil
	h.mergeCtrl.mu.Unlock()
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "operator-recovery"})
	require.NoError(t, err)
	assert.Empty(t, h.mergeCtrl.recoverSnapshots(), "a terminal merge track must not schedule recovery")
}
