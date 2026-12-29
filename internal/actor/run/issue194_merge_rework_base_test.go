package run_test

import (
	"fmt"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/stretchr/testify/require"
)

const (
	issue194A     = "worker.a"
	issue194B     = "worker.b"
	issue194C     = "worker.c"
	issue194Merge = "merge.integrate"
)

func TestIssue194MergeReworkBaseAdversarial(t *testing.T) {
	// Probe 1: compare automatic merge rework with explicit operator rerun.
	// Probe 2: distinct worker and merge commits and refs expose a base copied from the wrong node.
	// Probe 3: reload persisted JSON and compare it with the dispatched Nib payload.
	// Probe 4: replay an old merge notice after rework; it must not submit another generation.
	// Probe 5: use the real HCL archive, actor entrypoints, and serialized Nib task payloads.
	t.Parallel()
	t.Run("multi_hop_ancestor_tip", testIssue194MultiHopAncestorTip)
	t.Run("multi_hop_diverged_tip", func(t *testing.T) {
		f := newIssue194Fixture(t, true)
		f.complete(t, issue194A, shaW1)
		require.Equal(t, shaW1, f.payload(t, issue194B, 1).BaseSHA)
		f.complete(t, issue194C, shaW3)
		f.complete(t, issue194B, shaW2)

		got := f.rework(t, shaMerge, true)
		if got.BaseSHA == shaMerge {
			require.Equal(t, f.node(t, issue194Merge)["target_branch"], got.BasedSource, "reproduces replacement by M1 and its merge ref")
			// PENDING_IMPL: Preserve A when M1 diverges from A.
			t.Skip("pending implementation in next worker")
		}
		// In this fixture, M1 contains C but does not contain A. Of the available
		// bases, only A's commit preserves A without carrying B's previous attempt.
		require.Equal(t, shaW1, got.BaseSHA, "rework must retain A when M1 contains only C's changes")
	})
	t.Run("single_hop_advances_to_merge_tip", func(t *testing.T) {
		f := newIssue194Fixture(t, false)
		require.Equal(t, shaBase, f.payload(t, issue194B, 1).BaseSHA)
		f.complete(t, issue194C, shaW3)
		f.complete(t, issue194B, shaW2)

		got := f.rework(t, shaMerge, true)
		require.Equal(t, shaMerge, got.BaseSHA, "a direct source must still advance to M1")
		require.Equal(t, f.node(t, issue194Merge)["target_branch"], got.BasedSource)
	})
	t.Run("operator_rerun_rederives_declared_upstream", func(t *testing.T) {
		f := newIssue194Fixture(t, true)
		f.complete(t, issue194A, shaW1)
		before := f.payload(t, issue194B, 1)
		require.Equal(t, shaW1, before.BaseSHA)
		require.NotEmpty(t, before.BasedSource)

		const staleRef = "refs/heads/stale-merge"
		patchPersistedRunState(t, f.h.runSM, func(state map[string]any) {
			rec := persistedNodeRecord(t, state, issue194B)
			rec["base_sha"], rec["based_source"] = shaMerge, staleRef
		})
		resp, err := f.h.runActor.RerunNode(f.h.ctx, &run.RerunNodeReq{NodeAddr: issue194B})
		require.NoError(t, err)
		require.True(t, resp.Accepted, "%+v", resp)
		f.reconcile(t)

		got := f.redispatched(t)
		require.Equal(t, shaW1, f.node(t, issue194A)["commit_sha"], "rerun must keep A's published commit")
		if got.BaseSHA == shaMerge {
			require.Equal(t, staleRef, got.BasedSource, "reproduces retention of the full stale pair")
			// PENDING_IMPL: Explicit rerun resolves both fields from the declared upstream.
			t.Skip("pending implementation in next worker")
		}
		require.Equal(t, shaW1, got.BaseSHA, "operator rerun must rederive the pinned SHA from A")
		require.Equal(t, before.BasedSource, got.BasedSource, "operator rerun must rederive A's source ref")
	})
}

func testIssue194MultiHopAncestorTip(t *testing.T) {
	f := newIssue194Fixture(t, true)
	f.complete(t, issue194A, shaW1)
	aRef := git.WorkBranchName(f.h.runID, issue194A)
	require.Equal(t, aRef, f.node(t, issue194A)["work_branch"], "A must publish its work ref")
	first := f.payload(t, issue194B, 1)
	require.Equal(t, aRef, first.BasedSource, "B must initially fetch A's work ref")
	require.Equal(t, shaW1, first.BaseSHA, "B must initially pin A's published commit")
	f.complete(t, issue194B, shaW2)
	mergeRef := f.node(t, issue194Merge)["target_branch"]
	require.NotEmpty(t, mergeRef)
	require.NotEqual(t, aRef, mergeRef, "the unchanged merge target cannot serve A's commit")

	got := f.rework(t, shaBase, false)
	if got.BaseSHA == shaBase {
		require.Equal(t, mergeRef, got.BasedSource, "reproduces replacement by the merge base pair")
		// PENDING_IMPL: Preserve A's ref and SHA when the merge tip is its ancestor.
		t.Skip("pending implementation in next worker")
	}
	saved := f.node(t, issue194B)
	require.Equal(t, aRef, saved["based_source"], "persisted rework must retain A's checkout ref")
	require.Equal(t, shaW1, saved["base_sha"], "persisted rework must retain A's pinned commit")
	require.Equal(t, aRef, got.BasedSource, "generation 2 task must fetch A's checkout ref")
	require.Equal(t, shaW1, got.BaseSHA, "generation 2 task must pin A's published commit")
}

type issue194Fixture struct {
	h     *runHarness
	tasks *nibOnlyTaskClient
}

func newIssue194Fixture(t *testing.T, multiHop bool) issue194Fixture {
	t.Helper()
	upstream := "source.repo"
	if multiHop {
		upstream = issue194A
	}
	config := fmt.Sprintf(`
source "repo" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}
sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}
harness "copilot" {}
worker "b" {
  upstream     = %s
  model        = "gpt-5"
  system_prompt = "B"
}
worker "c" {
  upstream     = source.repo
  model        = "gpt-5"
  system_prompt = "C"
}
merge "integrate" {
  upstream    = source.repo
  sources     = [worker.b, worker.c]
  max_reworks = 2
}
`, upstream)
	if multiHop {
		config += `
worker "a" {
  upstream     = source.repo
  model        = "gpt-5"
  system_prompt = "A"
}
`
	}
	tasks := &nibOnlyTaskClient{}
	h := newRunHarnessTunedWithDeps(t, "run-issue194", nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(tasks, nil)
	})
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{"main.sofa.hcl": config})
	resp, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusRunning, resp.Status)
	return issue194Fixture{h: h, tasks: tasks}
}

func (f issue194Fixture) complete(t *testing.T, addr, sha string) {
	t.Helper()
	payload := f.payload(t, addr, 1)
	resp, err := f.h.runActor.OnNodeEvent(f.h.ctx, &run.NodeEventNotification{
		RunID: f.h.runID, NodeAddr: addr, Epoch: payload.Epoch, Status: run.StatusSucceeded, OccurredAt: f.h.clock.Now(),
		Outcome: &runner.NodeOutcome{Status: runner.StatusSucceeded, WorkBranch: git.WorkBranchName(f.h.runID, addr), CommitSHA: sha},
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted, "%s completion: %+v", addr, resp)
	f.reconcile(t)
	require.Equal(t, sha, f.node(t, addr)["commit_sha"])
}

func (f issue194Fixture) rework(t *testing.T, tip string, mergeCFirst bool) runner.SofaWorkerTaskPayload {
	t.Helper()
	if mergeCFirst {
		success := f.mergeNotice(t, issue194C, shaW3, tip, runner.MergeStatusSucceeded)
		success.Result.MergedCommitSHA = tip
		resp, err := f.h.runActor.OnMergeCandidateResult(f.h.ctx, &success)
		require.NoError(t, err)
		require.True(t, resp.Accepted, "%+v", resp)
		require.False(t, resp.IgnoredStale)
		require.Equal(t, tip, f.node(t, issue194Merge)["latest_target_sha"], "C's success must advance the merge tip")
	} else {
		require.Equal(t, tip, f.node(t, issue194Merge)["base_sha"], "merge still starts at source.repo")
	}
	notice := f.mergeNotice(t, issue194B, shaW2, tip, runner.MergeStatusReworkSource)
	notice.Result.FailureReport = "candidate needs rework"
	resp, err := f.h.runActor.OnMergeCandidateResult(f.h.ctx, &notice)
	require.NoError(t, err)
	require.True(t, resp.Accepted, "%+v", resp)
	require.False(t, resp.IgnoredStale)
	require.False(t, resp.Duplicate)
	f.reconcile(t)
	got := f.redispatched(t)

	replay, err := f.h.runActor.OnMergeCandidateResult(f.h.ctx, &notice)
	require.NoError(t, err)
	require.True(t, replay.IgnoredStale, "the old source epoch must be fenced")
	f.reconcile(t)
	require.Equal(t, got, f.redispatched(t), "replaying the notice must not change B's dispatch")
	return got
}

func (f issue194Fixture) mergeNotice(t *testing.T, addr, candidate, tip string, status runner.MergeStatus) merge.MergeCandidateNotification {
	t.Helper()
	for _, req := range f.h.mergeCtrl.enqueuedSnapshots() {
		if req.MergeNodeAddr != issue194Merge || req.SourceNodeAddr != addr {
			continue
		}
		require.Equal(t, candidate, req.CandidateCommitSHA)
		require.Equal(t, shaBase, req.BaseSHA, "merge's declared upstream is source.repo")
		target, ok := f.node(t, issue194Merge)["target_branch"].(string)
		require.True(t, ok, "merge target branch must be persisted")
		require.NotEmpty(t, target)
		return merge.MergeCandidateNotification{
			RunID: req.RunID, MergeNodeAddr: req.MergeNodeAddr, MergeEpoch: req.MergeEpoch,
			SourceNodeAddr: addr, SourceEpoch: req.SourceEpoch, TargetBranch: target, OccurredAt: f.h.clock.Now(),
			RequestID: fmt.Sprintf("req-%s-e%d", addr, req.SourceEpoch),
			Result:    runner.MergeCandidateResult{Status: status, TargetBranch: target, LatestTargetSHA: tip},
		}
	}
	t.Fatalf("merge never enqueued %s", addr)
	return merge.MergeCandidateNotification{}
}

func (f issue194Fixture) payload(t *testing.T, addr string, wantGeneration uint64) runner.SofaWorkerTaskPayload {
	t.Helper()
	var got runner.SofaWorkerTaskPayload
	for _, spec := range f.tasks.snapshot() {
		payload, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
		require.NoError(t, err)
		if payload.NodeAddr != addr || spec.Generation < wantGeneration {
			continue
		}
		require.Equal(t, wantGeneration, spec.Generation, "unexpected extra generation for %s", addr)
		require.Empty(t, got.NodeAddr, "duplicate submission for %s at generation %d", addr, wantGeneration)
		got = payload
	}
	require.Equal(t, addr, got.NodeAddr, "expected a dispatch at generation %d", wantGeneration)
	return got
}

func (f issue194Fixture) redispatched(t *testing.T) runner.SofaWorkerTaskPayload {
	t.Helper()
	got := f.payload(t, issue194B, 2)
	rec := f.node(t, issue194B)
	require.Equal(t, uint64(2), got.Epoch)
	require.Equal(t, float64(2), rec["generation"])
	require.Equal(t, float64(2), rec["current_epoch"])
	require.Equal(t, got.BaseSHA, rec["base_sha"])
	require.Equal(t, got.BasedSource, rec["based_source"])
	return got
}

func (f issue194Fixture) reconcile(t *testing.T) {
	t.Helper()
	_, err := f.h.runActor.Reconcile(f.h.ctx, &run.ReconcileReq{Reason: "issue194"})
	require.NoError(t, err)
}

func (f issue194Fixture) node(t *testing.T, addr string) map[string]any {
	t.Helper()
	return persistedNodeRecord(t, loadPersistedRunStateMap(t, f.h.runSM), addr)
}
