//go:build integration

package run_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func issue106SerializedPlan(bareDir string) string {
	return fmt.Sprintf(`
source "project" {
  url    = %q
  branch = "main"
}

sandbox "local_env" {
  runtime = "podman"
  image   = "alpine:latest"
  network = "bridge"
}

harness "copilot" {}

serialized_worker "impl" {
  upstream = source.project

  workers = [
    {
      name          = "slice-0"
      model         = "fake-model"
      system_prompt = "Slice 0"
      prompt        = "Run slice 0"
    },
    {
      name          = "slice-1"
      model         = "fake-model"
      system_prompt = "Slice 1"
      prompt        = "Run slice 1"
    },
  ]
}
`, bareDir)
}

// TestIntegration_SerializedWorkerSequentialGitChaining ports the retained real-Git serialized
// chain scenario onto the canonical nib bridge: slice-1 must never be submitted until slice-0's
// attempt-scoped candidate is promoted to sofa/work, and it must receive that exact commit as
// its BaseSHA from slice-0's work branch.
func TestIntegration_SerializedWorkerSequentialGitChaining(t *testing.T) {
	runID := "run-it-serialized-git-chain"
	bareDir, _, _ := initAnchorRepoIT(t)
	adapter := &issue106ObservingGitAdapter{CLIAdapter: git.NewCLIAdapter(git.CLIAdapterOptions{})}
	nibFake := newIssue106NibClient()
	h, dispatcher := newIssue106IntegrationHarness(
		t, runID, issue106SerializedPlan(bareDir), adapter, nibFake,
	)
	pump := func(reason string) {
		t.Helper()
		_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: reason})
		require.NoError(t, err)
		dispatcher.Wait()
	}

	require.Eventually(t, func() bool {
		pump("serialized-start")
		return nibFake.submittedCount() == 1
	}, 20*time.Second, 20*time.Millisecond, "slice-0 must be submitted first")

	addr0 := serializedAddr("slice-0")
	addr1 := serializedAddr("slice-1")
	candidate0 := runner.AttemptScopedBranch(git.CandidateBranchName(runID, addr0, 1), 1, 1)
	workRef0 := git.WorkBranchName(runID, addr0)
	sha0 := track3DPushCommit(t, bareDir, "main", candidate0, "work/s0.txt", "slice 0\n", "slice 0")

	var (
		mu         sync.Mutex
		slice1Seen bool
		payload1   runner.SofaWorkerTaskPayload
		workTip0   string
		promoted   bool
	)
	adapter.onAnchor = func(targetBranch string) {
		if targetBranch == workRef0 {
			mu.Lock()
			promoted = true
			mu.Unlock()
		}
	}
	nibFake.onSubmit = func(spec model.TaskSpec, _ int) {
		payload, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
		if err != nil || payload.NodeAddr != addr1 {
			return
		}
		mu.Lock()
		slice1Seen = true
		payload1 = payload
		workTip0 = issue106BareRevParse(t, bareDir, "refs/heads/"+workRef0)
		promoted = promoted && workTip0 == sha0
		mu.Unlock()
	}

	nibFake.completeSubmitted(1)
	require.Eventually(t, func() bool {
		pump("serialized-promote")
		return nibFake.submittedCount() == 2
	}, 20*time.Second, 20*time.Millisecond,
		"slice-1 must not start before slice-0's candidate is promoted")

	mu.Lock()
	assert.True(t, slice1Seen)
	assert.True(t, promoted, "slice-0's sofa/work ref must exist at sha0 before slice-1 submits")
	assert.Equal(t, workRef0, payload1.BasedSource)
	assert.Equal(t, sha0, payload1.BaseSHA)
	assert.Equal(t, sha0, workTip0)
	mu.Unlock()

	candidate1 := runner.AttemptScopedBranch(git.CandidateBranchName(runID, addr1, 1), 1, 1)
	sha1 := track3DPushCommit(t, bareDir, "main", candidate1, "work/s1.txt", "slice 1\n", "slice 1")
	nibFake.completeSubmitted(1)
	ok := assert.Eventually(t, func() bool {
		pump("serialized-finish")
		return qcRunStatus(t, h) == run.RunStatusSucceeded
	}, 20*time.Second, 20*time.Millisecond, "serialized chain must succeed after slice-1 completes")
	if !ok {
		st := afterChainState(t, h)
		t.Logf("run status=%s err=%s nodes=%+v submitted=%d", st.Status, st.ErrorMessage, st.Nodes, nibFake.submittedCount())
		require.FailNow(t, "serialized chain did not finish")
	}

	parent := serializedNode(t, h, serializedParent)
	assert.Equal(t, run.StatusSucceeded, parent.Status)
	assert.Equal(t, sha1, parent.CommitSHA)
	assert.Equal(t, git.WorkBranchName(runID, addr1), parent.WorkBranch)
}
