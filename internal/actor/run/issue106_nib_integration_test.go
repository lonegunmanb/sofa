//go:build integration

package run_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	actormerge "github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type issue106ObservingGitAdapter struct {
	*git.CLIAdapter

	mu           sync.Mutex
	anchors      []string
	failTarget   string
	failAttempts int
	onAnchor     func(targetBranch string)
}

func (a *issue106ObservingGitAdapter) AnchorBranchAtCommit(
	ctx context.Context, repoURL, commitSHA, targetBranch, expectedOldSHA string, auth git.AuthConfig,
) error {
	a.mu.Lock()
	if a.failTarget != "" && targetBranch == a.failTarget {
		a.failAttempts++
		a.mu.Unlock()
		return fmt.Errorf("injected promotion failure for %s", targetBranch)
	}
	a.mu.Unlock()
	if err := a.CLIAdapter.AnchorBranchAtCommit(ctx, repoURL, commitSHA, targetBranch, expectedOldSHA, auth); err != nil {
		return err
	}
	a.mu.Lock()
	a.anchors = append(a.anchors, targetBranch)
	observer := a.onAnchor
	a.mu.Unlock()
	if observer != nil {
		observer(targetBranch)
	}
	return nil
}

func (a *issue106ObservingGitAdapter) setFailTarget(target string) {
	a.mu.Lock()
	a.failTarget = target
	a.mu.Unlock()
}

func (a *issue106ObservingGitAdapter) failureCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.failAttempts
}

func issue106RefExists(t *testing.T, bareDir, ref string) bool {
	t.Helper()
	cmd := exec.Command("git", "-C", bareDir, "-c", "safe.bareRepository=all", "show-ref", "--verify", "--quiet", ref)
	err := cmd.Run()
	if err == nil {
		return true
	}
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	require.Equal(t, 1, exitErr.ExitCode(), "git show-ref must answer 0/1 for %s", ref)
	return false
}

func issue106BareRevParse(t *testing.T, bareDir, ref string) string {
	t.Helper()
	if !issue106RefExists(t, bareDir, ref) {
		return ""
	}
	return itBareRevParse(t, bareDir, ref)
}

func issue106RefsUnder(t *testing.T, bareDir, prefix string) []string {
	t.Helper()
	out := runGitCLI(t, bareDir, "-c", "safe.bareRepository=all", "for-each-ref", "--format=%(refname)", prefix)
	if strings.TrimSpace(out) == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

func issue106AssertNoScopedBaseRefs(t *testing.T, bareDir, runID, baseAnchor string) {
	t.Helper()
	refs := issue106RefsUnder(t, bareDir, "refs/heads/sofa/base/"+git.RunBranchSegment(runID)+"/")
	assert.Contains(t, refs, "refs/heads/"+baseAnchor, "the durable merge base anchor must exist verbatim")
	for _, ref := range refs {
		assert.NotRegexp(t, `/g[0-9]+-a[0-9]+`, ref,
			"durable sofa/base anchors must never carry an attempt suffix")
	}
}

func newIssue106IntegrationHarness(
	t *testing.T, runID, hclBody string, adapter git.Adapter, nibFake *issue106NibClient,
) (*runHarness, *run.DefaultTaskDispatcher) {
	t.Helper()
	invoker := &run.LocalRunCallbackInvoker{}
	var dispatcher *run.DefaultTaskDispatcher
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		dispatcher = run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{
			GitAdapter:       adapter,
			ConfigManager:    opts.ConfigManager,
			ActionDispatcher: opts.ActionDispatcher,
			ProcessLister:    opts.ProcessLister,
			Callbacks:        invoker,
		})
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(nibFake, func() time.Time { return time.Now().UTC() })
		opts.GitAdapter = adapter
		opts.TaskDispatcher = dispatcher
	})
	invoker.Actor = h.runActor
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl": hclBody,
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	return h, dispatcher
}

func issue106WorkerPlan(bareDir string) string {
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

worker "a" {
  upstream      = source.project
  model         = "fake-model"
  system_prompt = "A"
}

worker "b" {
  upstream      = worker.a
  model         = "fake-model"
  system_prompt = "B"
}
`, bareDir)
}

// TestIssue106_BareRepoNibWorkerPromotionBeforeDownstream drives a real bare local Git repo through
// nib terminal adoption: worker.a pushes only its attempt-scoped candidate, RunActor resolves and
// promotes it to sofa/work before worker.b may start, and worker.b observes the promoted ref at the
// exact commit before its TaskSpec is submitted.
func TestIssue106_BareRepoNibWorkerPromotionBeforeDownstream(t *testing.T) {
	runID := "run-it-106-worker-chain"
	bareDir, _, _ := initAnchorRepoIT(t)
	adapter := &issue106ObservingGitAdapter{CLIAdapter: git.NewCLIAdapter(git.CLIAdapterOptions{})}
	nibFake := newIssue106NibClient()
	h, dispatcher := newIssue106IntegrationHarness(t, runID, issue106WorkerPlan(bareDir), adapter, nibFake)
	pump := func(reason string) {
		t.Helper()
		_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: reason})
		require.NoError(t, err)
		dispatcher.Wait()
	}

	require.Eventually(t, func() bool {
		pump("issue106-start")
		return nibFake.submittedCount() == 1
	}, 20*time.Second, 20*time.Millisecond, "worker.a must be submitted through nib")

	candidateA := runner.AttemptScopedBranch(git.CandidateBranchName(runID, "worker.a", 1), 1, 1)
	workRefA := git.WorkBranchName(runID, "worker.a")
	shaA := track3DPushCommit(t, bareDir, "main", candidateA, "work/a.txt", "a-content\n", "worker a")

	var (
		obsMu          sync.Mutex
		promotedBefore bool
		bPayload       runner.SofaWorkerTaskPayload
		bWorkTip       string
	)
	adapter.onAnchor = func(targetBranch string) {
		if targetBranch != workRefA {
			return
		}
		obsMu.Lock()
		promotedBefore = true
		obsMu.Unlock()
	}
	nibFake.onSubmit = func(spec model.TaskSpec, _ int) {
		payload, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
		if err != nil || payload.NodeAddr != "worker.b" {
			return
		}
		obsMu.Lock()
		promotedBefore = promotedBefore && issue106BareRevParse(t, bareDir, "refs/heads/"+workRefA) == shaA
		bPayload = payload
		bWorkTip = issue106BareRevParse(t, bareDir, "refs/heads/"+workRefA)
		obsMu.Unlock()
	}

	nibFake.completeSubmitted(1)
	require.Eventually(t, func() bool {
		pump("issue106-promote")
		return nibFake.submittedCount() == 2
	}, 20*time.Second, 20*time.Millisecond,
		"worker.b must not start until worker.a's candidate is promoted to sofa/work")

	obsMu.Lock()
	defer obsMu.Unlock()
	assert.True(t, promotedBefore, "worker.a's shared work ref must exist at the candidate commit before worker.b submits")
	assert.Equal(t, workRefA, bPayload.BasedSource)
	assert.Equal(t, shaA, bPayload.BaseSHA)
	assert.Equal(t, shaA, bWorkTip)
	assert.Equal(t, node.StatusSucceeded, qcNodeSummary(t, h, "worker.a").Status)
	assert.Equal(t, shaA, itBareRevParse(t, bareDir, "refs/heads/"+workRefA))
}

// TestIssue106_BareRepoNibWorkerPromotionFailureBlocksDownstream proves a real promotion failure
// keeps worker.a non-SUCCEEDED and worker.b undispatched until a retry succeeds.
func TestIssue106_BareRepoNibWorkerPromotionFailureBlocksDownstream(t *testing.T) {
	runID := "run-it-106-promotion-fail"
	bareDir, _, _ := initAnchorRepoIT(t)
	adapter := &issue106ObservingGitAdapter{CLIAdapter: git.NewCLIAdapter(git.CLIAdapterOptions{})}
	nibFake := newIssue106NibClient()
	h, dispatcher := newIssue106IntegrationHarness(t, runID, issue106WorkerPlan(bareDir), adapter, nibFake)
	pump := func(reason string) {
		t.Helper()
		_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: reason})
		require.NoError(t, err)
		dispatcher.Wait()
	}
	workRefA := git.WorkBranchName(runID, "worker.a")
	adapter.setFailTarget(workRefA)

	require.Eventually(t, func() bool {
		pump("issue106-fail-start")
		return nibFake.submittedCount() == 1
	}, 20*time.Second, 20*time.Millisecond)
	candidateA := runner.AttemptScopedBranch(git.CandidateBranchName(runID, "worker.a", 1), 1, 1)
	shaA := track3DPushCommit(t, bareDir, "main", candidateA, "work/a.txt", "a-content\n", "worker a")

	var (
		obsMu          sync.Mutex
		promotedBefore bool
		bPayload       runner.SofaWorkerTaskPayload
	)
	nibFake.onSubmit = func(spec model.TaskSpec, _ int) {
		payload, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
		if err != nil || payload.NodeAddr != "worker.b" {
			return
		}
		obsMu.Lock()
		promotedBefore = issue106BareRevParse(t, bareDir, "refs/heads/"+workRefA) == shaA
		bPayload = payload
		obsMu.Unlock()
	}
	nibFake.completeSubmitted(1)

	require.Eventually(t, func() bool {
		pump("issue106-fail-promote")
		return adapter.failureCount() > 0
	}, 20*time.Second, 20*time.Millisecond, "the injected promotion failure must be attempted")
	for i := 0; i < 3; i++ {
		pump("issue106-fail-still-blocked")
	}
	assert.False(t, issue106RefExists(t, bareDir, "refs/heads/"+workRefA))
	assert.Equal(t, 1, nibFake.submittedCount(), "a failed promotion must never dispatch worker.b")
	assert.NotEqual(t, node.StatusSucceeded, qcNodeSummary(t, h, "worker.a").Status)
	assert.NotEqual(t, run.RunStatusSucceeded, qcRunStatus(t, h))

	adapter.setFailTarget("")
	for i := 0; i < 10; i++ {
		pump("issue106-fail-within-grace")
	}
	assert.Equal(t, 1, nibFake.submittedCount(),
		"within the in-flight grace window the uncertain push must not be retried or unblock worker.b")
	assert.False(t, issue106RefExists(t, bareDir, "refs/heads/"+workRefA),
		"within the in-flight grace window no replacement push may run")

	h.clock.Advance(36 * time.Second)
	require.Eventually(t, func() bool {
		pump("issue106-fail-recover")
		return nibFake.submittedCount() == 2
	}, 20*time.Second, 20*time.Millisecond,
		"after the in-flight grace window the reconciled promotion must unblock worker.b")

	obsMu.Lock()
	defer obsMu.Unlock()
	assert.True(t, promotedBefore, "worker.a's shared work ref must exist at shaA before worker.b submits")
	assert.Equal(t, workRefA, bPayload.BasedSource)
	assert.Equal(t, shaA, bPayload.BaseSHA)
	assert.Equal(t, 2, nibFake.submittedCount(), "a retried promotion must unblock worker.b once it succeeds")
	assert.Equal(t, shaA, itBareRevParse(t, bareDir, "refs/heads/"+workRefA))
	assert.Equal(t, node.StatusSucceeded, qcNodeSummary(t, h, "worker.a").Status)
}

type issue106MergeCheckpointStore struct {
	mu    sync.Mutex
	saved []nibworker.Checkpoint
}

func (s *issue106MergeCheckpointStore) Save(_ context.Context, cp nibworker.Checkpoint) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saved = append(s.saved, cp)
	return uint64(len(s.saved)), nil
}

type issue106MergeRuntime struct {
	store nibworker.CheckpointStore
}

func (r *issue106MergeRuntime) Sandboxes() nibworker.SandboxManager    { return nil }
func (r *issue106MergeRuntime) LLMProxy() nibworker.LLMProxyManager    { return nil }
func (r *issue106MergeRuntime) Sessions() nibworker.SessionManager     { return nil }
func (r *issue106MergeRuntime) Artifacts() nibworker.ArtifactStore     { return nil }
func (r *issue106MergeRuntime) Checkpoints() nibworker.CheckpointStore { return r.store }
func (r *issue106MergeRuntime) Events() nibworker.EventSink            { return nil }
func (r *issue106MergeRuntime) Decisions() nibworker.DecisionClient    { return nil }
func (r *issue106MergeRuntime) PauseRequested() <-chan struct{}        { return nil }

type issue106MergeDigest struct {
	Status          model.TaskStatus `json:"status"`
	MergeStatus     string           `json:"merge_status"`
	TargetBranch    string           `json:"target_branch"`
	LatestTargetSHA string           `json:"latest_target_sha"`
	MergedCommitSHA string           `json:"merged_commit_sha"`
	CandidateBranch string           `json:"candidate_branch"`
}

func issue106MergePlan(bareDir string) string {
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

worker "a" {
  upstream      = source.project
  model         = "fake-model"
  system_prompt = "A"
}

worker "b" {
  upstream      = source.project
  model         = "fake-model"
  system_prompt = "B"
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.a, worker.b]
}
`, bareDir)
}

// TestIssue106_BareRepoNibMergeBaseParityAndWorkPromotion consumes two nib worker branches, runs the
// real attempt-scoped nib merge executor against the bare repo (proving it fetches the exact
// sofa/base/<run>/<node> ref), then drives RunActor's merge notification path so the scoped merged
// result is promoted to the shared sofa/work ref before merge SUCCEEDED.
func TestIssue106_BareRepoNibMergeBaseParityAndWorkPromotion(t *testing.T) {
	ctx := context.Background()
	runID := "run-it-106-merge-base"
	bareDir, _, baseSHA := initAnchorRepoIT(t)
	adapter := &issue106ObservingGitAdapter{CLIAdapter: git.NewCLIAdapter(git.CLIAdapterOptions{})}
	nibFake := newIssue106NibClient()
	h, dispatcher := newIssue106IntegrationHarness(t, runID, issue106MergePlan(bareDir), adapter, nibFake)
	pump := func(reason string) {
		t.Helper()
		_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: reason})
		require.NoError(t, err)
		dispatcher.Wait()
	}

	require.Eventually(t, func() bool {
		pump("issue106-merge-workers-start")
		return nibFake.submittedCount() == 2
	}, 20*time.Second, 20*time.Millisecond, "worker.a and worker.b must both be submitted")

	candidateA := runner.AttemptScopedBranch(git.CandidateBranchName(runID, "worker.a", 1), 1, 1)
	candidateB := runner.AttemptScopedBranch(git.CandidateBranchName(runID, "worker.b", 1), 1, 1)
	shaA := track3DPushCommit(t, bareDir, "main", candidateA, "work/a.txt", "a-content\n", "worker a")
	shaB := track3DPushCommit(t, bareDir, "main", candidateB, "work/b.txt", "b-content\n", "worker b")
	workRefA := git.WorkBranchName(runID, "worker.a")
	workRefB := git.WorkBranchName(runID, "worker.b")
	baseAnchor := git.BaseBranchName(runID, "merge.integrate")

	nibFake.completeSubmitted(1)
	require.Eventually(t, func() bool {
		pump("issue106-merge-workers-promote")
		return issue106BareRevParse(t, bareDir, "refs/heads/"+workRefA) == shaA &&
			issue106BareRevParse(t, bareDir, "refs/heads/"+workRefB) == shaB &&
			len(h.mergeCtrl.enqueuedSnapshots()) >= 2
	}, 20*time.Second, 20*time.Millisecond, "both workers must promote before merge candidates enqueue")

	enqueues := make(map[string]actormerge.EnqueueCandidateReq)
	for _, enq := range h.mergeCtrl.enqueuedSnapshots() {
		enqueues[enq.SourceNodeAddr] = enq
	}
	require.Contains(t, enqueues, "worker.a")
	require.Contains(t, enqueues, "worker.b")
	for source, wantCandidate := range map[string]string{"worker.a": candidateA, "worker.b": candidateB} {
		enq := enqueues[source]
		assert.Equal(t, baseAnchor, enq.BasedSource,
			"merge dispatch must reference the exact published sofa/base anchor without attempt suffix")
		assert.Equal(t, baseSHA, enq.BaseSHA)
		assert.Equal(t, wantCandidate, enq.CandidateBranch)
	}
	assert.Equal(t, shaA, enqueues["worker.a"].CandidateCommitSHA)
	assert.Equal(t, shaB, enqueues["worker.b"].CandidateCommitSHA)
	assert.Equal(t, baseSHA, itBareRevParse(t, bareDir, "refs/heads/"+baseAnchor))
	issue106AssertNoScopedBaseRefs(t, bareDir, runID, baseAnchor)

	mergeExec := &runner.SofaMergeTaskExecutor{
		GitAdapter:    git.NewCLIAdapter(git.CLIAdapterOptions{}),
		SandboxEngine: &itSandboxEngine{},
	}
	mergeDigests := make(map[string]issue106MergeDigest, 2)
	mergeGenerations := map[string]uint64{"worker.a": 101, "worker.b": 102}
	for _, source := range []string{"worker.a", "worker.b"} {
		enq := enqueues[source]
		generation := mergeGenerations[source]
		assigned := nibworker.AssignedTask{
			TaskID:     "issue106-merge-" + source,
			LeaseID:    "issue106-lease-" + source,
			LeaseKey:   "issue106-lease-key",
			Generation: generation,
			Attempt:    1,
			Spec:       model.TaskSpec{TaskID: "issue106-merge-" + source, Generation: generation},
		}
		basedSource := enq.BasedSource
		baseSHA := enq.BaseSHA
		if source == "worker.b" {
			// MergeActor chains each ticket in a merge epoch onto the previous ticket's target.
			basedSource = mergeDigests["worker.a"].TargetBranch
			baseSHA = mergeDigests["worker.a"].LatestTargetSHA
		}
		req := runner.MergeCandidateRequest{
			RunID:              runID,
			MergeNodeAddr:      "merge.integrate",
			Epoch:              1,
			RepoURL:            bareDir,
			BasedSource:        basedSource,
			BaseSHA:            baseSHA,
			CandidateBranch:    enq.CandidateBranch,
			CandidateCommitSHA: enq.CandidateCommitSHA,
			Strategy:           enq.Strategy,
			Auth:               git.AuthConfig{},
			TempRoot:           t.TempDir(),
		}
		payload := runner.NewSofaMergeTaskPayload(assigned, req)
		raw, err := runner.EncodeSofaMergeTaskPayload(payload)
		require.NoError(t, err)
		assigned.Spec.Payload = raw
		store := &issue106MergeCheckpointStore{}
		outcome, err := mergeExec.Execute(ctx, assigned, &issue106MergeRuntime{store: store})
		require.NoError(t, err, "nib merge for %s must fetch the exact sofa/base ref and integrate", source)
		require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
		require.Len(t, store.saved, 1)
		var digest issue106MergeDigest
		require.NoError(t, json.Unmarshal(store.saved[0].Data, &digest))
		wantTarget := runner.AttemptScopedBranch(git.CandidateBranchName(runID, "merge.integrate", 1), generation, 1)
		assert.Equal(t, wantTarget, digest.TargetBranch,
			"the nib merge executor must write an attempt-scoped target outside sofa/work")
		assert.Equal(t, enq.CandidateBranch, digest.CandidateBranch)
		assert.NotEmpty(t, digest.MergedCommitSHA)
		assert.Equal(t, digest.MergedCommitSHA, issue106BareRevParse(t, bareDir, "refs/heads/"+digest.TargetBranch))
		mergeDigests[source] = digest
	}

	for _, source := range []string{"worker.a", "worker.b"} {
		digest := mergeDigests[source]
		_, err := h.runActor.OnMergeCandidateResult(h.ctx, &actormerge.MergeCandidateNotification{
			RunID:           runID,
			MergeNodeAddr:   "merge.integrate",
			MergeEpoch:      1,
			SourceNodeAddr:  source,
			SourceEpoch:     1,
			CandidateBranch: enqueues[source].CandidateBranch,
			TargetBranch:    digest.TargetBranch,
			Result: runner.MergeCandidateResult{
				Status:          runner.MergeStatusSucceeded,
				TargetBranch:    digest.TargetBranch,
				LatestTargetSHA: digest.LatestTargetSHA,
				MergedCommitSHA: digest.MergedCommitSHA,
			},
			OccurredAt: time.Now().UTC(),
		})
		require.NoError(t, err)
		pump("issue106-merge-notice-" + source)
	}

	require.Eventually(t, func() bool {
		pump("issue106-merge-promote")
		return qcRunStatus(t, h) == run.RunStatusSucceeded
	}, 20*time.Second, 20*time.Millisecond,
		"the shared merge work ref must be promoted before the merge and run succeed")

	sharedMergeTarget := git.WorkBranchName(runID, "merge.integrate")
	finalMergedSHA := mergeDigests["worker.b"].MergedCommitSHA
	mergeSummary := qcNodeSummary(t, h, "merge.integrate")
	assert.Equal(t, node.StatusSucceeded, mergeSummary.Status)
	assert.Equal(t, finalMergedSHA, mergeSummary.CommitSHA)
	assert.Equal(t, finalMergedSHA, itBareRevParse(t, bareDir, "refs/heads/"+sharedMergeTarget),
		"the shared merge work branch must serve the final integrated commit")
	assert.Equal(t, baseSHA, itBareRevParse(t, bareDir, "refs/heads/"+baseAnchor))
	issue106AssertNoScopedBaseRefs(t, bareDir, runID, baseAnchor)

	verifyWS := filepath.Join(t.TempDir(), "merge-shared")
	verifyAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{})
	require.NoError(t, verifyAdapter.PrepareWorkspace(ctx, bareDir, sharedMergeTarget, finalMergedSHA, verifyWS, git.AuthConfig{}))
	contentA, err := os.ReadFile(filepath.Join(verifyWS, "work", "a.txt"))
	require.NoError(t, err)
	contentB, err := os.ReadFile(filepath.Join(verifyWS, "work", "b.txt"))
	require.NoError(t, err)
	assert.Equal(t, "a-content\n", string(contentA))
	assert.Equal(t, "b-content\n", string(contentB))
}
