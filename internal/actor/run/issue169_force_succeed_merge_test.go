package run_test

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/checkpoint"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	issue169Worker = "worker.build"
	issue169Merge  = "merge.integrate"
)

func TestIssue169ForceSucceedMerge_Adversarial(t *testing.T) {
	t.Setenv("GIT_AUTHOR_NAME", "sofa-test")
	t.Setenv("GIT_AUTHOR_EMAIL", "sofa-test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "sofa-test")
	t.Setenv("GIT_COMMITTER_EMAIL", "sofa-test@example.com")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "safe.bareRepository")
	t.Setenv("GIT_CONFIG_VALUE_0", "all")

	cases := []struct {
		name    string
		run     func(*testing.T, *issue169Harness)
		pending bool
	}{
		{"force_succeeded_epoch_one_integrates", issue169ForceAcceptedEpochOne, true},
		{"rerun_does_not_reuse_epoch_one", issue169ForceAcceptedEpochTwo, true},
		{"ordinary_success_uses_attempt_candidate", issue169OrdinarySuccess, false},
		{"failed_worker_without_override_is_not_enqueued", issue169FailedWithoutOverride, false},
		{"delete_removes_registered_candidate", issue169DeleteCandidate, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.pending {
				t.Skip("pending implementation in next worker")
			}
			tc.run(t, newIssue169Harness(t))
		})
	}
}

func issue169ForceAcceptedEpochOne(t *testing.T, h *issue169Harness) {
	sha := h.failWithCheckpoint(t, h.waitForWorker(t, 1), "accepted checkpoint")
	h.forceSucceed(t, sha)
	enq := h.waitForEnqueue(t)
	// Exercise the exact enqueue payload first: before the fix Git reports
	// "couldn't find remote ref refs/heads/sofa/candidate/.../e1".
	h.requireMerged(t, enq, sha)
	require.Equal(t, uint64(1), enq.SourceEpoch)
	require.Equal(t, git.CandidateBranchName(h.runID, issue169Worker, 1), enq.CandidateBranch)
}

func issue169ForceAcceptedEpochTwo(t *testing.T, h *issue169Harness) {
	first := h.waitForWorker(t, 1)
	staleSHA := h.failWithCheckpoint(t, first, "stale epoch one")
	staleRef := git.CandidateBranchName(h.runID, issue169Worker, 1)
	h.setRef(t, staleRef, staleSHA)

	resp, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: issue169Worker, Reason: "rework"})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)
	second := h.waitForWorker(t, 2)
	require.NotEqual(t, first.TaskID, second.TaskID)
	sha := h.failWithCheckpoint(t, second, "accepted epoch two")
	h.forceSucceed(t, sha)

	enq := h.waitForEnqueue(t)
	require.Equal(t, uint64(2), enq.SourceEpoch)
	require.Equal(t, git.CandidateBranchName(h.runID, issue169Worker, 2), enq.CandidateBranch)
	h.requireMerged(t, enq, sha)
	assert.Equal(t, staleSHA, h.refTip(t, staleRef), "force promotion must not rewrite the previous epoch")
}

func issue169OrdinarySuccess(t *testing.T, h *issue169Harness) {
	worker := h.waitForWorker(t, 1)
	candidate := runner.AttemptScopedBranch(git.CandidateBranchName(h.runID, issue169Worker, 1), worker.Generation, 1)
	sha := issue169Commit(t, h.repo, h.base, "ordinary worker candidate")
	h.setRef(t, candidate, sha)
	h.nib.markTerminal(worker.TaskID, model.TaskStatusSucceeded)

	enq := h.waitForEnqueue(t)
	require.Equal(t, candidate, enq.CandidateBranch)
	assert.False(t, qcNodeSummary(t, h.runHarness, issue169Worker).ForceAccepted)
	h.requireMerged(t, enq, sha)
}

func issue169FailedWithoutOverride(t *testing.T, h *issue169Harness) {
	h.failWithCheckpoint(t, h.waitForWorker(t, 1), "verified but not accepted")
	h.pump(t)
	assert.Equal(t, run.RunStatusFailed, qcRunStatus(t, h.runHarness))
	assert.Empty(t, h.mergeCtrl.enqueuedSnapshots())
	assert.Empty(t, h.refTip(t, git.WorkBranchName(h.runID, issue169Worker)))
	assert.Empty(t, h.refTip(t, git.CandidateBranchName(h.runID, issue169Worker, 1)))
}

func issue169DeleteCandidate(t *testing.T, h *issue169Harness) {
	sha := h.failWithCheckpoint(t, h.waitForWorker(t, 1), "accepted before delete")
	h.forceSucceed(t, sha)
	enq := h.waitForEnqueue(t)
	candidate := git.CandidateBranchName(h.runID, issue169Worker, 1)
	require.Equal(t, candidate, enq.CandidateBranch)

	state, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	// A run-prefix sweep could remove the ref even if promotion forgot to register it.
	require.True(t, h.hasCandidateEntry(state, candidate), "published candidate must have a ledger entry before DeleteRun")
	require.Equal(t, sha, h.refTip(t, candidate))

	sibling := git.CandidateBranchName(h.runID+"-sibling", issue169Worker, 1)
	h.setRef(t, sibling, sha)
	deleted, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{})
	require.NoError(t, err)
	require.True(t, deleted.Deleted, deleted.ErrorMessage)
	assert.Contains(t, deleted.DeletedBranches, git.BranchTarget{RepoURL: h.repo, Branch: candidate})
	assert.Empty(t, h.refTip(t, candidate))
	assert.Empty(t, h.refTip(t, git.WorkBranchName(h.runID, issue169Worker)))
	assert.Equal(t, sha, h.refTip(t, sibling))
	assert.Equal(t, h.base, h.refTip(t, "main"))
}

// Only the nib worker status and merge transport are substituted. The dispatched Git
// tasks, their callbacks, and integration run against a real bare repository.
type issue169Harness struct {
	*runHarness
	nib        *issue169NibClient
	adapter    *git.CLIAdapter
	dispatcher *run.DefaultTaskDispatcher
	repo       string
	base       string
	// The enqueue hook records the remote tip under mergeCtrl.mu.
	enqueueTip string
	enqueueErr error
}

type issue169NibClient struct{ *issue157NibClient }

func (c *issue169NibClient) GetTask(ctx context.Context, id string, generation uint64) (*task.GetTaskResp, error) {
	resp, err := c.issue157NibClient.GetTask(ctx, id, generation)
	if resp != nil && resp.Found {
		resp.Attempt = 1 // Match the worker's real attempt-scoped publication path.
	}
	return resp, err
}

func newIssue169Harness(t *testing.T) *issue169Harness {
	t.Helper()
	h := &issue169Harness{
		nib:     &issue169NibClient{newIssue157NibClient()},
		adapter: git.NewCLIAdapter(git.CLIAdapterOptions{}),
		repo:    t.TempDir(),
	}
	issue169Git(t, h.repo, "", "init", "--bare", "--initial-branch=main")
	h.base = issue169Commit(t, h.repo, "", "base")
	h.setRef(t, "main", h.base)
	const runID = "run-issue169"
	callback := &run.LocalRunCallbackInvoker{}
	h.runHarness = newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		h.dispatcher = run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{
			GitAdapter:    h.adapter,
			ConfigManager: opts.ConfigManager,
			Callbacks:     callback,
			Clock:         opts.Clock,
		})
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(h.nib, opts.Clock)
		opts.GitAdapter = h.adapter
		opts.RelayPublisher = &relayAsyncPublisher{}
		opts.TaskDispatcher = h.dispatcher
	})
	callback.Actor = h.runActor
	h.mergeCtrl.enqueueHook = func(req merge.EnqueueCandidateReq) (*merge.EnqueueCandidateResp, error, bool) {
		h.enqueueTip, h.enqueueErr = h.adapter.ResolveBranchSHA(h.ctx, req.RepoURL, req.CandidateBranch, req.Auth)
		return nil, nil, false // Record the enqueue even if the ref is missing.
	}
	t.Cleanup(h.dispatcher.Wait)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl": fmt.Sprintf(issue169Plan, h.repo),
	})
	resp, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{RunID: runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256})
	require.NoError(t, err)
	require.Empty(t, resp.ErrorCode, resp.ErrorMessage)
	return h
}

const issue169Plan = `
source "project" {
  url    = %q
  branch = "main"
}
sandbox "local" {
  runtime = "host"
}
harness "copilot" {}
worker "build" {
  upstream      = source.project
  sandbox       = sandbox.local
  model         = "fake-model"
  system_prompt = "Build"
}
merge "integrate" {
  upstream = source.project
  sources  = [worker.build]
}
`

func issue169Git(t *testing.T, repo, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = repo
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

func issue169Commit(t *testing.T, repo, parent, content string) string {
	t.Helper()
	blob := issue169Git(t, repo, content+"\n", "hash-object", "-w", "--stdin")
	tree := issue169Git(t, repo, "100644 blob "+blob+"\tfeature.txt\n", "mktree")
	args := []string{"commit-tree", tree, "-m", content}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	return issue169Git(t, repo, "", args...)
}

func (h *issue169Harness) setRef(t *testing.T, branch, sha string) {
	t.Helper()
	issue169Git(t, h.repo, "", "update-ref", "refs/heads/"+branch, sha)
}

func (h *issue169Harness) refTip(t *testing.T, branch string) string {
	t.Helper()
	out := issue169Git(t, h.repo, "", "ls-remote", "--heads", h.repo, "refs/heads/"+branch)
	sha, _, _ := strings.Cut(out, "\t")
	return sha
}

func (h *issue169Harness) pump(t *testing.T) {
	t.Helper()
	h.pumpAsync(t, "issue169")
	h.dispatcher.Wait()
}

func (h *issue169Harness) waitForWorker(t *testing.T, epoch uint64) run.NodeRunSummary {
	t.Helper()
	for range 20 {
		h.pump(t)
		node := qcNodeSummary(t, h.runHarness, issue169Worker)
		if node.CurrentEpoch == epoch && node.TaskID != "" && node.Status == run.StatusQueuedSlot {
			return node
		}
	}
	t.Fatalf("worker did not enter the queue for epoch %d: %+v", epoch, qcNodeSummary(t, h.runHarness, issue169Worker))
	return run.NodeRunSummary{}
}

func (h *issue169Harness) failWithCheckpoint(t *testing.T, worker run.NodeRunSummary, content string) string {
	t.Helper()
	sha := issue169Commit(t, h.repo, h.base, content)
	ckpt := runner.AttemptScopedBranch(git.CheckpointBranchName(h.runID, issue169Worker, worker.CurrentEpoch), worker.Generation, 1)
	h.setRef(t, ckpt, sha)
	seq := worker.CurrentEpoch
	key := issue158BlobKey(h.runID, issue169Worker, seq)
	digest, key := putIssue157CheckpointRecord(t, h.runHarness, key, checkpoint.CheckpointRecord{
		Seq: seq, Epoch: worker.CurrentEpoch, Status: checkpoint.StatusComplete, Branch: ckpt, FinalSHA: sha,
	})
	h.nib.setCheckpoint(worker.TaskID, issue157Checkpoint{seq: seq, digest: digest, blobKey: key})
	issue158PutVerifiedMarker(t, h.runHarness, key, seq, sha)
	h.nib.markTerminal(worker.TaskID, model.TaskStatusFailed)
	for range 20 {
		h.pump(t)
		if qcNodeSummary(t, h.runHarness, issue169Worker).Status == run.StatusFailed {
			return sha
		}
	}
	t.Fatal("run did not adopt the terminal worker failure")
	return ""
}

func (h *issue169Harness) forceSucceed(t *testing.T, sha string) {
	t.Helper()
	resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: issue169Worker, Reason: "accept gatekeeper-verified checkpoint", ExpectedCheckpointSHA: sha,
	})
	require.NoError(t, err)
	require.True(t, resp.Pending, resp.ErrorMessage)
	require.Empty(t, h.mergeCtrl.enqueuedSnapshots(), "merge must wait for async promotion")
}

func (h *issue169Harness) waitForEnqueue(t *testing.T) merge.EnqueueCandidateReq {
	t.Helper()
	for range 20 {
		h.pump(t)
		enqueued := h.mergeCtrl.enqueuedSnapshots()
		if len(enqueued) > 0 {
			require.Len(t, enqueued, 1)
			require.Equal(t, issue169Merge, enqueued[0].MergeNodeAddr)
			require.Equal(t, issue169Worker, enqueued[0].SourceNodeAddr)
			return enqueued[0]
		}
	}
	t.Fatalf("merge never received a candidate: worker=%+v", qcNodeSummary(t, h.runHarness, issue169Worker))
	return merge.EnqueueCandidateReq{}
}

func (h *issue169Harness) requireMerged(t *testing.T, enq merge.EnqueueCandidateReq, sha string) {
	t.Helper()
	require.Equal(t, sha, enq.CandidateCommitSHA)
	require.Equal(t, sha, h.refTip(t, git.WorkBranchName(h.runID, issue169Worker)))
	result, err := runner.ExecuteMergeCandidate(h.ctx, runner.MergeCandidateRequest{
		RunID: enq.RunID, MergeNodeAddr: enq.MergeNodeAddr, Epoch: enq.MergeEpoch, RepoURL: enq.RepoURL,
		BasedSource: enq.BasedSource, BaseSHA: enq.BaseSHA, CandidateBranch: enq.CandidateBranch,
		CandidateCommitSHA: enq.CandidateCommitSHA, Strategy: enq.Strategy, Auth: enq.Auth,
		GitAdapter: h.adapter, TempRoot: t.TempDir(),
	})
	require.NoError(t, err, "merge must be able to fetch and integrate the enqueued candidate")
	require.Equal(t, runner.MergeStatusSucceeded, result.Status, result.FailureReport)
	h.mergeCtrl.mu.Lock()
	tip, probeErr := h.enqueueTip, h.enqueueErr
	h.mergeCtrl.mu.Unlock()
	require.NoError(t, probeErr, "candidate must be fetchable when it is enqueued")
	require.Equal(t, sha, tip)
	require.Equal(t, sha, h.refTip(t, enq.CandidateBranch))
	require.Equal(t, result.MergedCommitSHA, h.refTip(t, result.TargetBranch))
	assert.Equal(t, issue169Git(t, h.repo, "", "rev-parse", sha+"^{tree}"),
		issue169Git(t, h.repo, "", "rev-parse", result.MergedCommitSHA+"^{tree}"))
	ack, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID: enq.RunID, MergeNodeAddr: enq.MergeNodeAddr, MergeEpoch: enq.MergeEpoch,
		SourceNodeAddr: enq.SourceNodeAddr, SourceEpoch: enq.SourceEpoch, CandidateBranch: enq.CandidateBranch,
		TargetBranch: result.TargetBranch, Result: result, OccurredAt: h.clock.Now(),
	})
	require.NoError(t, err)
	require.True(t, ack.Accepted, ack.ErrorMessage)
	h.pump(t)
	assert.Equal(t, run.RunStatusSucceeded, qcRunStatus(t, h.runHarness))
}

func (h *issue169Harness) hasCandidateEntry(state *run.GetRunStateResp, branch string) bool {
	for _, e := range state.Ledger.Entries {
		if e.Branch == branch && e.RepoURL == h.repo && e.Kind == git.KindCandidateBranch && e.OwnerNode == issue169Worker && e.Epoch == 1 && e.Registered {
			return true
		}
	}
	return false
}
