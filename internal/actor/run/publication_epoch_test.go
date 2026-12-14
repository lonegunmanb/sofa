package run_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	"github.com/lonegunmanb/sofa/internal/git"
)

// TestRunActor_PublicationSucceedsAfterPauseResumeToEpochThree reproduces the
// production issue #80 shape: a node pauses and resumes to epoch 3, finishes QC,
// and must still publish. The generated publication model stays finite; the
// production adapter fences real epochs and starts a fresh model generation.
func TestRunActor_PublicationSucceedsAfterPauseResumeToEpochThree(t *testing.T) {
	t.Parallel()
	h := newRunHarnessTunedWithDeps(t, "run-pub-epoch3-1", nil, func(opts *run.RunOptions) {
		opts.PublicationFactory = sofahooks.NewPublicationControllerFactory(opts.GitAdapter)
	})
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://example.test/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W"
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.w1]
  strategy = "rebase"
}
`,
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		Namespace:   "default",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	// Immediate pause force-increments the epoch to 2; the following resume
	// starts the node again and force-increments it to 3, exactly the pause /
	// resume path that produced the production failure.
	_, err = h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Immediate: true})
	require.NoError(t, err)
	_, err = h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	require.Equal(t, uint64(3), h.nodeCtrl.snapshot(h.runID, "worker.w1").epoch)

	branch := git.WorkBranchName(h.runID, "worker.w1")
	repoURL := "https://example.test/sofa.git"
	h.gitAdapter.setBranchSHA(repoURL, branch, shaW2)
	h.completeNode(t, "worker.w1", branch, shaW2, []byte(`{"ok":true}`))

	enqueued := h.mergeCtrl.enqueuedSnapshots()
	require.Len(t, enqueued, 1, "epoch 3 publication must release the Merge candidate")
	assert.Equal(t, shaW2, enqueued[0].CandidateCommitSHA,
		"Merge must receive the exact confirmed epoch-3 commit SHA")

	state, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.NotEqual(t, run.RunStatusFailed, state.Status,
		"epoch 3 publication must not fail the run")

	note := &run.PublicationNotification{RunID: h.runID, NodeAddr: "worker.w1", CommitSHA: shaW2}
	confirmed, err := h.runActor.OnPublicationConfirmed(h.ctx, note)
	require.NoError(t, err)
	assert.True(t, confirmed.Duplicate, "a repeated release callback must be idempotent")
}
