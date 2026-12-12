package run_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/sofaorchestrator"
)

func TestRunActor_RestartResumesPendingPublicationAndDuplicatesDoNotReleaseTwice(t *testing.T) {
	t.Parallel()
	h := newRunHarnessTunedWithDeps(t, "run-pub-restart-1", nil, func(opts *run.RunOptions) {
		opts.PublicationFactory = sofaorchestrator.NewPublicationControllerFactory(opts.GitAdapter)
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

	branch := git.WorkBranchName(h.runID, "worker.w1")
	repoURL := "https://example.test/sofa.git"
	// Git already carries the published candidate, but the control plane cannot
	// read the remote during this turn, so confirmation is lost.
	h.gitAdapter.setBranchSHA(repoURL, branch, shaW2)
	h.gitAdapter.setReadErr(errors.New("remote temporarily unreadable"))

	h.completeNode(t, "worker.w1", branch, shaW2, []byte(`{"ok":true}`))
	assert.Empty(t, h.mergeCtrl.enqueuedSnapshots(),
		"an unconfirmed publication must not release the Merge candidate")

	// RunActor restart: the pending publication survives in the same run state
	// store; once the remote is readable the next reconcile must confirm it.
	h.gitAdapter.setReadErr(nil)
	h.rebuildColdRunActor(t)
	_, err = h.runActor.Reconcile(context.Background(), &run.ReconcileReq{Reason: "restart_retry"})
	require.NoError(t, err)

	enqueued := h.mergeCtrl.enqueuedSnapshots()
	require.Len(t, enqueued, 1, "the confirmed publication must release Merge exactly once")
	assert.Equal(t, shaW2, enqueued[0].CandidateCommitSHA,
		"Merge must receive the exact confirmed commit SHA")

	note := &run.PublicationNotification{RunID: h.runID, NodeAddr: "worker.w1", CommitSHA: shaW2}
	confirmed, err := h.runActor.OnPublicationConfirmed(context.Background(), note)
	require.NoError(t, err)
	assert.True(t, confirmed.Duplicate)

	released, err := h.runActor.OnPublicationReleased(context.Background(), note)
	require.NoError(t, err)
	assert.True(t, released.Duplicate)

	_, err = h.runActor.Reconcile(context.Background(), &run.ReconcileReq{Reason: "duplicate_callbacks"})
	require.NoError(t, err)
	assert.Len(t, h.mergeCtrl.enqueuedSnapshots(), 1,
		"duplicate release callbacks/reconciles must not enqueue the candidate twice")
}

func TestRunActor_OldExecutionCannotReleaseAfterNewerConfirmation(t *testing.T) {
	t.Parallel()
	h := newRunHarnessTunedWithDeps(t, "run-pub-stale-1", nil, func(opts *run.RunOptions) {
		opts.PublicationFactory = sofaorchestrator.NewPublicationControllerFactory(opts.GitAdapter)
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

	branch := git.WorkBranchName(h.runID, "worker.w1")
	repoURL := "https://example.test/sofa.git"
	h.gitAdapter.setBranchSHA(repoURL, branch, shaW2)
	h.completeNode(t, "worker.w1", branch, shaW2, nil)
	require.Len(t, h.mergeCtrl.enqueuedSnapshots(), 1)

	// A stale execution reports an older commit for the same node. It must be
	// rejected by the confirmed-SHA fence, not treated as a duplicate release.
	resp, err := h.runActor.OnPublicationReleased(context.Background(), &run.PublicationNotification{
		RunID: h.runID, NodeAddr: "worker.w1", CommitSHA: shaBase,
	})
	require.NoError(t, err)
	assert.False(t, resp.Accepted)
	assert.False(t, resp.Duplicate)

	_, err = h.runActor.Reconcile(context.Background(), &run.ReconcileReq{Reason: "stale_release"})
	require.NoError(t, err)
	assert.Len(t, h.mergeCtrl.enqueuedSnapshots(), 1,
		"a stale release callback must not add another Merge candidate")
}
