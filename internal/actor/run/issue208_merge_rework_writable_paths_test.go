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

const issue208Config = `
source "repo" {
  url = "https://github.com/example/sofa.git"
  branch = "main"
}
sandbox "go_env" {
  runtime = "podman"
  image = "ghcr.io/example/go:1.27"
}
harness "copilot" {}
worker "b" {
  upstream = source.repo
  model = "gpt-5"
  system_prompt = "B"
  writable_paths = ["src/"]
}
worker "c" {
  upstream = source.repo
  model = "gpt-5"
  system_prompt = "C"
  writable_paths = ["tests/"]
}
merge "integrate" {
  upstream = source.repo
  sources = [worker.b, worker.c]
  max_reworks = 3
}
`

func TestIssue208MergeReworkWritablePathsAdversarial(t *testing.T) {
	// Probe 1: sibling worker C is reworked while B has temporary grants.
	// Probe 2: B and C share one run/task bridge but keep node-scoped grants.
	// Probe 3: compare decoded serialized submissions with independently loaded persisted node state.
	// Probe 4: repeated B rework with a new epoch-2 grant must retain both grants.
	// Probe 5: use real HCL, RunActor.OnMergeCandidateResult, Reconcile, and NibTaskBridge payload bytes.
	t.Run("grants_survive_epoch_1_to_epoch_2_dispatch", func(t *testing.T) {
		f := newIssue208Fixture(t)
		require.Equal(t, []string{"src/"}, f.payload(t, "worker.b", 1).Worker.WritablePaths)
		f.grant(t, "worker.b", "docs/")
		f.complete(t, "worker.c", shaW3)
		f.complete(t, "worker.b", shaW2)
		f.rework(t, "worker.b", 1, shaW2, shaMerge)

		// Issue #208 must carry B's accumulated grant through epoch 2.
		got := f.payload(t, "worker.b", 2)
		require.Equal(t, []string{"src/"}, got.Worker.WritablePaths)
		require.Equal(t, []string{"docs/"}, got.GrantedWritablePaths)
		require.Equal(t, []string{"src/"}, f.node(t, "worker.b")["initial_writable_paths"])
		require.Equal(t, []string{"docs/"}, f.node(t, "worker.b")["granted_writable_paths"])
	})

	t.Run("same_run_sibling_does_not_inherit_grant", func(t *testing.T) {
		f := newIssue208Fixture(t)
		f.grant(t, "worker.b", "docs/")
		f.complete(t, "worker.c", shaW3)
		f.complete(t, "worker.b", shaW2)
		f.rework(t, "worker.c", 1, shaW3, shaMerge)

		// The C epoch-2 dispatch must not inherit B's grants.
		got := f.payload(t, "worker.c", 2)
		require.Equal(t, []string{"tests/"}, got.Worker.WritablePaths)
		require.Empty(t, got.GrantedWritablePaths)
		require.Empty(t, f.node(t, "worker.c")["granted_writable_paths"])
	})

	t.Run("grants_accumulated_across_two_epochs_reach_epoch_3", func(t *testing.T) {
		f := newIssue208Fixture(t)
		f.grant(t, "worker.b", "docs/")
		f.complete(t, "worker.c", shaW3)
		f.complete(t, "worker.b", shaW2)
		f.rework(t, "worker.b", 1, shaW2, shaMerge)
		f.grant(t, "worker.b", "generated/")
		f.completeEpoch(t, "worker.b", 2, shaRew)
		f.rework(t, "worker.b", 2, shaRew, shaMerge2)

		// Epoch 3 must contain the ordered union of epoch-1 and epoch-2 grants.
		got := f.payload(t, "worker.b", 3)
		require.Equal(t, []string{"src/"}, got.Worker.WritablePaths)
		require.Equal(t, []string{"docs/", "generated/"}, got.GrantedWritablePaths)
		require.Equal(t, []string{"src/"}, f.node(t, "worker.b")["initial_writable_paths"])
		require.Equal(t, []string{"docs/", "generated/"}, f.node(t, "worker.b")["granted_writable_paths"])
	})
}

type issue208Fixture struct{ issue194Fixture }

// node returns the persisted node record with JSON-decoded string arrays restored to []string so
// assertions compare the exact persisted slice values rather than their []any wrappers.
func (f issue208Fixture) node(t *testing.T, addr string) map[string]any {
	t.Helper()
	rec := f.issue194Fixture.node(t, addr)
	for _, key := range []string{"initial_writable_paths", "granted_writable_paths"} {
		values, ok := rec[key].([]any)
		if !ok {
			continue
		}
		typed := make([]string, len(values))
		for i, value := range values {
			text, ok := value.(string)
			require.True(t, ok, "%s[%d] must be a string", key, i)
			typed[i] = text
		}
		rec[key] = typed
	}
	return rec
}

func newIssue208Fixture(t *testing.T) issue208Fixture {
	t.Helper()
	tasks := &nibOnlyTaskClient{}
	h := newRunHarnessTunedWithDeps(t, fmt.Sprintf("run-issue208-%p", t), nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(tasks, nil)
	})
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{"main.sofa.hcl": issue208Config})
	resp, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusRunning, resp.Status)
	return issue208Fixture{issue194Fixture{h: h, tasks: tasks}}
}

func (f issue208Fixture) grant(t *testing.T, addr, path string) {
	t.Helper()
	resp, err := f.h.runActor.GrantNodeWritablePaths(f.h.ctx, &run.GrantNodeWritablePathsReq{RunID: f.h.runID, NodeAddr: addr, Paths: []string{path}, Reason: "issue 208 regression", GrantedBy: "operator", DecisionID: "issue208-" + addr + "-" + path})
	require.NoError(t, err)
	require.Contains(t, resp.GrantedWritablePaths, path)
}

func (f issue208Fixture) completeEpoch(t *testing.T, addr string, epoch uint64, sha string) {
	t.Helper()
	_, err := f.h.runActor.OnNodeEvent(f.h.ctx, &run.NodeEventNotification{RunID: f.h.runID, NodeAddr: addr, Epoch: epoch, Status: run.StatusSucceeded, OccurredAt: f.h.clock.Now(), Outcome: &runner.NodeOutcome{Status: runner.StatusSucceeded, WorkBranch: git.WorkBranchName(f.h.runID, addr), CommitSHA: sha}})
	require.NoError(t, err)
	f.reconcile(t)
}

func (f issue208Fixture) rework(t *testing.T, addr string, epoch uint64, candidate, tip string) {
	t.Helper()
	var req *merge.EnqueueCandidateReq
	for _, queued := range f.h.mergeCtrl.enqueuedSnapshots() {
		if queued.MergeNodeAddr == "merge.integrate" && queued.SourceNodeAddr == addr && queued.SourceEpoch == epoch {
			copy := queued
			req = &copy
			break
		}
	}
	require.NotNil(t, req, "merge candidate must be sent through the real merge queue")
	target, ok := f.node(t, "merge.integrate")["target_branch"].(string)
	require.True(t, ok)
	notice := merge.MergeCandidateNotification{RunID: f.h.runID, MergeNodeAddr: "merge.integrate", MergeEpoch: req.MergeEpoch, SourceNodeAddr: addr, SourceEpoch: epoch, TargetBranch: target, OccurredAt: f.h.clock.Now(), RequestID: fmt.Sprintf("issue208-%s-e%d", addr, epoch), Result: runner.MergeCandidateResult{Status: runner.MergeStatusReworkSource, TargetBranch: target, LatestTargetSHA: tip, FailureReport: "issue 208 rework"}}
	// The bridge's request candidate is the authoritative merge input; preserve the explicit
	// candidate argument as a guard against accidentally exercising another worker's request.
	require.Equal(t, candidate, req.CandidateCommitSHA)
	resp, err := f.h.runActor.OnMergeCandidateResult(f.h.ctx, &notice)
	require.NoError(t, err)
	require.True(t, resp.Accepted, "%+v", resp)
	f.reconcile(t)
}

func (f issue208Fixture) payload(t *testing.T, addr string, epoch uint64) runner.SofaWorkerTaskPayload {
	t.Helper()
	var found runner.SofaWorkerTaskPayload
	for _, spec := range f.tasks.snapshot() {
		payload, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
		require.NoError(t, err)
		if payload.NodeAddr != addr || payload.Epoch != epoch {
			continue
		}
		require.Empty(t, found.NodeAddr, "duplicate dispatch for %s epoch %d", addr, epoch)
		found = payload
	}
	require.Equal(t, addr, found.NodeAddr, "missing dispatch for epoch %d", epoch)
	return found
}
