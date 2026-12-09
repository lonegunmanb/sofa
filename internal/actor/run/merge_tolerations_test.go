package run_test

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/diverge"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const mergeTolerationsPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "plan_target" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "PLAN"
}

worker "exec" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "EXEC"
}

merge "join" {
  upstream    = source.project
  sources     = [worker.exec]
  tolerations = [worker.plan_target.work_branch]
}
`

// Slice 146 scenario C: a merge whose `tolerations` reads a runtime output of a node outside its
// `sources` set must not race the evaluator — the enqueue waits for that node and carries the
// resolved token set.
func TestRunActor_MergeTolerationsWaitForRuntimeReferenceThenEnqueueResolved(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-146-merge-tol")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": mergeTolerationsPlan,
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	// worker.plan_target is not a source of merge.join, so only the tolerations reference gates it.
	h.completeNode(t, "worker.exec", git.WorkBranchName(h.runID, "worker.exec"), shaW1, nil)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "sources done but tolerations unresolved"})
	require.NoError(t, err)
	assert.Empty(t, h.mergeCtrl.enqueuedSnapshots(),
		"merge.join must wait for the node its tolerations expression reads")

	h.completeNode(t, "worker.plan_target", git.WorkBranchName(h.runID, "worker.plan_target"), shaW1, nil)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "tolerations now evaluable"})
	require.NoError(t, err)

	enqueued := h.mergeCtrl.enqueuedSnapshots()
	require.Len(t, enqueued, 1)
	assert.Equal(t, []string{git.WorkBranchName(h.runID, "worker.plan_target")}, enqueued[0].Tolerations,
		"the enqueued ticket must carry the dynamically evaluated tolerations")
}

// Slice 146: a diverged merge takes its tolerations from the operator overlay, exactly like its
// other editable merge policy fields.
func TestRunActor_DivergedMergeTolerationsComeFromOverlay(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-146-merge-diverge")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": mergeTolerationsPlan,
	})
	overlay := "tolerations = [\"override-zone\"]\n"
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		NodeOverrides: map[string]run.PersistedNodeOverride{
			"merge.join": {OverlayHCL: overlay, Mode: diverge.OverrideModeMerge},
		},
	})
	require.NoError(t, err)

	h.completeNode(t, "worker.plan_target", git.WorkBranchName(h.runID, "worker.plan_target"), shaW1, nil)
	h.completeNode(t, "worker.exec", git.WorkBranchName(h.runID, "worker.exec"), shaW1, nil)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "overridden merge dispatch"})
	require.NoError(t, err)

	enqueued := h.mergeCtrl.enqueuedSnapshots()
	require.Len(t, enqueued, 1)
	assert.Equal(t, []string{"override-zone"}, enqueued[0].Tolerations,
		"a diverged merge must dispatch with the overlay tolerations")
}
