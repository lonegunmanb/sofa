package run_test

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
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
		name string
		run  func(*testing.T, *issue169Harness)
	}{
		{"force_succeeded_epoch_one_integrates", issue169ForceAcceptedEpochOne},
		{"rerun_does_not_reuse_epoch_one", issue169ForceAcceptedEpochTwo},
		{"same_sha_rerun_publishes_epoch_two_candidate", issue169SameSHARerun},
		{"work_only_promotion_replays_candidate", issue169WorkOnlyPromotionReplay},
		{"ordinary_success_uses_attempt_candidate", issue169OrdinarySuccess},
		{"failed_worker_without_override_is_not_enqueued", issue169FailedWithoutOverride},
		{"delete_removes_registered_candidate", issue169DeleteCandidate},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, newIssue169Harness(t))
		})
	}
}

// TestIssue169ForceSucceedMerge_AfterChainPRMerge covers QC-002's end-to-end shape: a
// force-accepted worker whose after-chain PR merge returns commit M must queue a managed
// candidate ref pinned at M, so advancing the PR base branch to N before merge execution
// cannot break candidate integration or weaken the exact merge SHA check.
func TestIssue169ForceSucceedMerge_AfterChainPRMerge(t *testing.T) {
	t.Setenv("GIT_AUTHOR_NAME", "sofa-test")
	t.Setenv("GIT_AUTHOR_EMAIL", "sofa-test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "sofa-test")
	t.Setenv("GIT_COMMITTER_EMAIL", "sofa-test@example.com")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "safe.bareRepository")
	t.Setenv("GIT_CONFIG_VALUE_0", "all")

	issue169ForceAcceptedAfterChainPRMerge(t, newIssue169HarnessWithPlan(t, issue169AfterChainPlan))
}

func issue169ForceAcceptedAfterChainPRMerge(t *testing.T, h *issue169Harness) {
	h.procLister.mu.Lock()
	h.procLister.processes[0].AllowHostSandbox = true
	h.procLister.mu.Unlock()
	worker := h.waitForWorker(t, 1)
	ckptSHA := h.failWithCheckpoint(t, worker, "accepted checkpoint")
	mergeSHA := issue169Commit(t, h.repo, ckptSHA, "pr squash merge")
	// GitHub squash-merges the PR into the base branch, so the remote serves M from `main`.
	h.setRef(t, "main", mergeSHA)
	h.actionDisp.queuePolls(runner.PollTrapResponse{
		State:         "PASS",
		Summary:       "merged",
		Output:        pollWireValue(t, cty.ObjectVal(map[string]cty.Value{"outcome": cty.StringVal("merged")})),
		UpdatedURL:    "https://github.com/example/sofa",
		UpdatedBranch: "main",
		UpdatedSHA:    mergeSHA,
	})
	h.forceSucceed(t, ckptSHA, 0)
	h.waitForPolls(t, 1)
	checkpointCandidate := git.CandidateBranchName(h.runID, issue169Worker, 1)
	pinnedRef := checkpointCandidate + "-after-" + mergeSHA[:12]
	enq := h.waitForEnqueue(t)
	require.Equal(t, pinnedRef, enq.CandidateBranch,
		"an after-chain PR merge must pin its final SHA under a distinct managed candidate ref")
	require.NotEqual(t, "main", enq.CandidateBranch)
	require.Equal(t, mergeSHA, enq.CandidateCommitSHA)
	require.Equal(t, mergeSHA, h.refTip(t, pinnedRef))
	require.Equal(t, ckptSHA, h.refTip(t, checkpointCandidate),
		"the accepted checkpoint's candidate ref must be preserved")
	require.Equal(t, ckptSHA, h.refTip(t, git.WorkBranchName(h.runID, issue169Worker)))

	// Advance the PR base branch before the merge executes; the pinned candidate must still
	// serve the exact force-accepted final SHA M.
	advancedBase := issue169CommitFile(t, h.repo, h.base, "other.txt", "base advanced")
	h.setRef(t, "main", advancedBase)
	require.Equal(t, advancedBase, h.refTip(t, "main"))

	result, err := runner.ExecuteMergeCandidate(h.ctx, runner.MergeCandidateRequest{
		RunID: enq.RunID, MergeNodeAddr: enq.MergeNodeAddr, Epoch: enq.MergeEpoch, RepoURL: enq.RepoURL,
		BasedSource: enq.BasedSource, BaseSHA: enq.BaseSHA, CandidateBranch: enq.CandidateBranch,
		CandidateCommitSHA: enq.CandidateCommitSHA, Strategy: enq.Strategy, Auth: enq.Auth,
		GitAdapter: h.adapter, TempRoot: t.TempDir(),
	})
	require.NoError(t, err, "merge must fetch the pinned candidate after the base branch advanced")
	require.Equal(t, runner.MergeStatusSucceeded, result.Status, result.FailureReport)
	h.mergeCtrl.mu.Lock()
	tip, probeErr := h.enqueueTip, h.enqueueErr
	h.mergeCtrl.mu.Unlock()
	require.NoError(t, probeErr, "the pinned candidate must be fetchable when enqueued")
	require.Equal(t, mergeSHA, tip, "the merge SHA check must stay exact")
	require.Equal(t, mergeSHA, h.refTip(t, enq.CandidateBranch))
	require.Equal(t, result.MergedCommitSHA, h.refTip(t, result.TargetBranch))
	assert.Equal(t, issue169Git(t, h.repo, "", "rev-parse", mergeSHA+"^{tree}"),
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

func issue169ForceAcceptedEpochOne(t *testing.T, h *issue169Harness) {
	sha := h.failWithCheckpoint(t, h.waitForWorker(t, 1), "accepted checkpoint")
	h.forceSucceed(t, sha, 0)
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
	h.forceSucceed(t, sha, 0)

	enq := h.waitForEnqueue(t)
	require.Equal(t, uint64(2), enq.SourceEpoch)
	require.Equal(t, git.CandidateBranchName(h.runID, issue169Worker, 2), enq.CandidateBranch)
	h.requireMerged(t, enq, sha)
	assert.Equal(t, staleSHA, h.refTip(t, staleRef), "force promotion must not rewrite the previous epoch")
}

func issue169SameSHARerun(t *testing.T, h *issue169Harness) {
	first := h.waitForWorker(t, 1)
	sha := h.failWithCheckpoint(t, first, "unchanged head checkpoint")
	h.forceSucceed(t, sha, 0)
	enq1 := h.waitForEnqueue(t)
	epochOneCandidate := git.CandidateBranchName(h.runID, issue169Worker, 1)
	require.Equal(t, epochOneCandidate, enq1.CandidateBranch)
	require.Equal(t, sha, h.refTip(t, epochOneCandidate))

	resp, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: issue169Worker, Reason: "rework"})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)
	second := h.waitForWorker(t, 2)
	h.failWithCheckpointAt(t, second, sha)
	h.forceSucceed(t, sha, 1)

	enq2 := h.waitForEnqueueCount(t, 2)
	require.Equal(t, uint64(2), enq2.SourceEpoch)
	epochTwoCandidate := git.CandidateBranchName(h.runID, issue169Worker, 2)
	require.Equal(t, epochTwoCandidate, enq2.CandidateBranch)
	require.Equal(t, sha, h.refTip(t, epochTwoCandidate),
		"same-SHA rerun must publish its own epoch candidate ref")
	assert.Equal(t, sha, h.refTip(t, epochOneCandidate), "older candidate ref must remain unchanged")
	h.requireMerged(t, enq2, sha)
}

func issue169WorkOnlyPromotionReplay(t *testing.T, h *issue169Harness) {
	worker := h.waitForWorker(t, 1)
	attempt := runner.AttemptScopedBranch(git.CandidateBranchName(h.runID, issue169Worker, 1), worker.Generation, 1)
	sha := issue169Commit(t, h.repo, h.base, "work-only promotion")
	h.setRef(t, attempt, sha)
	h.nib.markTerminal(worker.TaskID, model.TaskStatusSucceeded)
	enq1 := h.waitForEnqueue(t)
	require.Equal(t, attempt, enq1.CandidateBranch)
	require.Equal(t, sha, h.refTip(t, git.WorkBranchName(h.runID, issue169Worker)),
		"ordinary promotion must confirm the shared work ref")
	require.Empty(t, h.refTip(t, git.CandidateBranchName(h.runID, issue169Worker, 1)),
		"ordinary promotion must not publish an epoch candidate")

	resp, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: issue169Worker, Reason: "rework"})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)
	second := h.waitForWorker(t, 2)
	h.failWithCheckpointAt(t, second, sha)
	h.forceSucceed(t, sha, 1)

	enq2 := h.waitForEnqueueCount(t, 2)
	require.Equal(t, uint64(2), enq2.SourceEpoch)
	epochTwoCandidate := git.CandidateBranchName(h.runID, issue169Worker, 2)
	require.Equal(t, epochTwoCandidate, enq2.CandidateBranch)
	require.Equal(t, sha, h.refTip(t, epochTwoCandidate),
		"a shared-ref-only promotion record must replay candidate creation")
	assert.Equal(t, sha, h.refTip(t, attempt), "older attempt candidate must remain unchanged")
	h.requireMerged(t, enq2, sha)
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
	h.forceSucceed(t, sha, 0)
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
	return newIssue169HarnessWithPlan(t, issue169Plan)
}

func newIssue169HarnessWithPlan(t *testing.T, planBody string) *issue169Harness {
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
			GitAdapter:       h.adapter,
			ConfigManager:    opts.ConfigManager,
			ActionDispatcher: opts.ActionDispatcher,
			ProcessLister:    opts.ProcessLister,
			Callbacks:        callback,
			Clock:            opts.Clock,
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
		"main.sofa.hcl": fmt.Sprintf(planBody, h.repo),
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

const issue169AfterChainPlan = `
source "project" {
  url    = %q
  branch = "main"
}
sandbox "local" {
  runtime = "host"
}
harness "copilot" {}
trap "github_pr" "ship" {
  source    = source.project
  pr_number = 42
  pass_on   = ["merged"]
}
worker "build" {
  upstream      = source.project
  sandbox       = sandbox.local
  model         = "fake-model"
  system_prompt = "Build"
  after         = [trap.github_pr.ship]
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
	return issue169CommitFile(t, repo, parent, "feature.txt", content)
}

func issue169CommitFile(t *testing.T, repo, parent, filename, content string) string {
	t.Helper()
	blob := issue169Git(t, repo, content+"\n", "hash-object", "-w", "--stdin")
	tree := issue169Git(t, repo, "100644 blob "+blob+"\t"+filename+"\n", "mktree")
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
	return h.failWithCheckpointAt(t, worker, issue169Commit(t, h.repo, h.base, content))
}

func (h *issue169Harness) failWithCheckpointAt(t *testing.T, worker run.NodeRunSummary, sha string) string {
	t.Helper()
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

func (h *issue169Harness) forceSucceed(t *testing.T, sha string, wantPrior int) {
	t.Helper()
	require.Len(t, h.mergeCtrl.enqueuedSnapshots(), wantPrior,
		"unexpected merge enqueue before force-succeed")
	resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: issue169Worker, Reason: "accept gatekeeper-verified checkpoint", ExpectedCheckpointSHA: sha,
	})
	require.NoError(t, err)
	require.True(t, resp.Pending, resp.ErrorMessage)
	require.Len(t, h.mergeCtrl.enqueuedSnapshots(), wantPrior,
		"merge must wait for async promotion")
}

func (h *issue169Harness) waitForPolls(t *testing.T, want int) []pollTrapCall {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.pump(t)
		if calls := h.actionDisp.pollCallSnapshot(); len(calls) >= want {
			return calls
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("expected %d trap polls, got %d: worker=%+v", want, h.actionDisp.pollCount(), qcNodeSummary(t, h.runHarness, issue169Worker))
	return nil
}

func (h *issue169Harness) waitForEnqueue(t *testing.T) merge.EnqueueCandidateReq {
	t.Helper()
	return h.waitForEnqueueCount(t, 1)
}

func (h *issue169Harness) waitForEnqueueCount(t *testing.T, want int) merge.EnqueueCandidateReq {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.pump(t)
		enqueued := h.mergeCtrl.enqueuedSnapshots()
		if len(enqueued) >= want {
			require.Len(t, enqueued, want)
			last := enqueued[len(enqueued)-1]
			require.Equal(t, issue169Merge, last.MergeNodeAddr)
			require.Equal(t, issue169Worker, last.SourceNodeAddr)
			return last
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("merge never received %d candidates: worker=%+v", want, qcNodeSummary(t, h.runHarness, issue169Worker))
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
