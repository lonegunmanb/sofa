package runner_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
)

type issue108PrepareCall struct {
	fetchBranch string
	pinSHA      string
	destDir     string
}

// issue108RecordingGit is a strict recorded Git fixture: resolve/fetch only see explicitly seeded
// refs, HEAD is tracked per workspace, and BuildMigrationStart records the source branch passed by
// the runner while returning the unchanged target for a no-change replay.
type issue108RecordingGit struct {
	*fakeGitAdapter
	evMu                sync.Mutex
	resolveBranches     []string
	prepareCalls        []issue108PrepareCall
	commitBranches      []string
	pushBranches        []string
	rebaseTargets       []string
	rebaseCandidates    []string
	integrateTargets    []string
	integrateCandidates []string
	heads               map[string]string
	migrationSources    []string
}

func newIssue108RecordingGit(baseSHA string) *issue108RecordingGit {
	fake := newFakeGitAdapter(baseSHA)
	fake.nextCommitSHAs = sofaExecCommitSHAs(64)
	return &issue108RecordingGit{fakeGitAdapter: fake, heads: make(map[string]string)}
}

func (g *issue108RecordingGit) ResolveBranchSHA(ctx context.Context, repoURL, branch string, auth git.AuthConfig) (string, error) {
	g.evMu.Lock()
	g.resolveBranches = append(g.resolveBranches, branch)
	g.evMu.Unlock()
	return g.fakeGitAdapter.ResolveBranchSHA(ctx, repoURL, branch, auth)
}

func (g *issue108RecordingGit) PrepareWorkspace(ctx context.Context, repoURL, fetchBranch, pinSHA, destDir string, auth git.AuthConfig) error {
	g.evMu.Lock()
	g.prepareCalls = append(g.prepareCalls, issue108PrepareCall{fetchBranch: fetchBranch, pinSHA: pinSHA, destDir: destDir})
	g.heads[destDir] = pinSHA
	g.evMu.Unlock()
	if err := os.MkdirAll(filepath.Join(destDir, ".git"), 0o755); err != nil {
		return err
	}
	if g.onPrepare != nil {
		g.onPrepare(destDir)
	}
	return nil
}

func (g *issue108RecordingGit) HeadSHA(ctx context.Context, workspaceDir string) (string, error) {
	g.evMu.Lock()
	sha, ok := g.heads[workspaceDir]
	g.evMu.Unlock()
	if ok && sha != "" {
		return sha, nil
	}
	return g.fakeGitAdapter.HeadSHA(ctx, workspaceDir)
}

func (g *issue108RecordingGit) CommitAllAndPush(ctx context.Context, workspaceDir, repoURL, remoteBranch, message string, auth git.AuthConfig) (string, bool, error) {
	g.evMu.Lock()
	g.commitBranches = append(g.commitBranches, remoteBranch)
	g.evMu.Unlock()
	sha, committed, err := g.fakeGitAdapter.CommitAllAndPush(ctx, workspaceDir, repoURL, remoteBranch, message, auth)
	if err == nil {
		g.evMu.Lock()
		g.heads[workspaceDir] = sha
		g.evMu.Unlock()
	}
	return sha, committed, err
}

func (g *issue108RecordingGit) PushCommit(ctx context.Context, workspaceDir, repoURL, remoteBranch, commitSHA, expectedOldRemoteSHA string, auth git.AuthConfig) error {
	g.evMu.Lock()
	g.pushBranches = append(g.pushBranches, remoteBranch)
	g.evMu.Unlock()
	return g.fakeGitAdapter.PushCommit(ctx, workspaceDir, repoURL, remoteBranch, commitSHA, expectedOldRemoteSHA, auth)
}

func (g *issue108RecordingGit) RebaseCandidate(ctx context.Context, repoURL, targetBranch, candidateBranch, workDir string, auth git.AuthConfig) (git.RebaseOutcome, error) {
	g.evMu.Lock()
	g.rebaseTargets = append(g.rebaseTargets, targetBranch)
	g.rebaseCandidates = append(g.rebaseCandidates, candidateBranch)
	g.evMu.Unlock()
	return g.fakeGitAdapter.RebaseCandidate(ctx, repoURL, targetBranch, candidateBranch, workDir, auth)
}

func (g *issue108RecordingGit) IntegrateCandidate(ctx context.Context, repoURL, targetBranch, candidateBranch, candidateCommitSHA string, strategy git.MergeStrategy, workDir string, auth git.AuthConfig) (git.RebaseOutcome, error) {
	g.evMu.Lock()
	g.integrateTargets = append(g.integrateTargets, targetBranch)
	g.integrateCandidates = append(g.integrateCandidates, candidateBranch)
	g.evMu.Unlock()
	return g.fakeGitAdapter.IntegrateCandidate(ctx, repoURL, targetBranch, candidateBranch, candidateCommitSHA, strategy, workDir, auth)
}

func (g *issue108RecordingGit) BuildMigrationStart(_ context.Context, _ string, req git.MigrationStartRequest) (git.MigrationStartResult, error) {
	g.evMu.Lock()
	g.migrationSources = append(g.migrationSources, req.SourceBranch)
	g.evMu.Unlock()
	return git.MigrationStartResult{StartSHA: req.TargetSHA}, nil
}

func (g *issue108RecordingGit) CheckoutCommit(context.Context, string, string) error { return nil }

func (g *issue108RecordingGit) EnsureMigrationCommit(context.Context, string, string, string, string, git.AuthConfig) (bool, error) {
	return true, nil
}

func (g *issue108RecordingGit) prepareSnapshot() []issue108PrepareCall {
	g.evMu.Lock()
	defer g.evMu.Unlock()
	return append([]issue108PrepareCall(nil), g.prepareCalls...)
}

func (g *issue108RecordingGit) resolveSnapshot() []string {
	g.evMu.Lock()
	defer g.evMu.Unlock()
	return append([]string(nil), g.resolveBranches...)
}

func (g *issue108RecordingGit) migrationSourceSnapshot() []string {
	g.evMu.Lock()
	defer g.evMu.Unlock()
	return append([]string(nil), g.migrationSources...)
}

func (g *issue108RecordingGit) integrateTargetSnapshot() []string {
	g.evMu.Lock()
	defer g.evMu.Unlock()
	return append([]string(nil), g.integrateTargets...)
}

func (g *issue108RecordingGit) integrateCandidateSnapshot() []string {
	g.evMu.Lock()
	defer g.evMu.Unlock()
	return append([]string(nil), g.integrateCandidates...)
}

func (g *issue108RecordingGit) branchTip(branch string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.branchTips[branch]
}

func TestIssue108_WorkerOwnNamespaceCandidateAsUpstreamRefVerbatim(t *testing.T) {
	ctx := context.Background()
	runID := "run-1"
	nodeAddr := "worker.b"
	const generation, attempt uint64 = 2, 2

	upstreamRef := git.CandidateBranchName(runID, nodeAddr, 1)
	require.Equal(t, "sofa/candidate/run-1/worker_b_820e6e97/e1", upstreamRef)
	scopedWouldBe := runner.AttemptScopedBranch(upstreamRef, generation, attempt)
	require.Equal(t, "sofa/candidate/run-1/worker_b_820e6e97/g2-a2/e1", scopedWouldBe)

	rec := newIssue108RecordingGit(shaBase)
	sofaExecSeedBranch(rec.fakeGitAdapter, upstreamRef, shaBase)

	launcher := sofaExecSingleWorkLauncher("work-own-ns", func(_ runner.SessionLaunchRequest, _ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		return harnessruntime.TurnSummary{FinalContent: "done"}, nil
	})
	rig := newSofaExecRig(t, launcher)
	rig.executor.GitAdapter = rec

	req := newSofaExecWorkerRequest(t, runID, nodeAddr)
	req.Epoch = 2
	req.BasedSource = ""
	req.BaseSHA = ""
	req.Worker.UpstreamRef = upstreamRef
	req.Worker.UpstreamSHA = ""
	task := newSofaExecWorkerTask(t, req, "task-own-ns", generation, attempt, "lease-own-ns")

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSucceeded, outcome.Status)

	assert.Contains(t, rec.resolveSnapshot(), upstreamRef, "explicit UpstreamRef must be resolved verbatim")
	assert.NotContains(t, rec.resolveSnapshot(), scopedWouldBe, "own-namespace explicit input ref must not be rewritten to the active attempt")
	prepares := rec.prepareSnapshot()
	require.NotEmpty(t, prepares)
	assert.Equal(t, upstreamRef, prepares[0].fetchBranch, "workspace startup must fetch the explicit UpstreamRef verbatim")
	assert.NotContains(t, prepares, issue108PrepareCall{fetchBranch: scopedWouldBe, pinSHA: shaBase, destDir: prepares[0].destDir})

	expectedCandidate := runner.AttemptScopedBranch(git.CandidateBranchName(runID, nodeAddr, 2), generation, attempt)
	require.Equal(t, "sofa/candidate/run-1/worker_b_820e6e97/g2-a2/e2", expectedCandidate)
	expectedCheckpoint := runner.AttemptScopedBranch(git.CheckpointBranchName(runID, nodeAddr, 2), generation, attempt)
	require.Equal(t, "sofa/ckpt/run-1/worker_b_820e6e97/g2-a2/e2", expectedCheckpoint)
	assert.NotEmpty(t, rec.branchTip(expectedCandidate), "own candidate output must publish under g2-a2/e2")
	assert.NotEmpty(t, rec.branchTip(expectedCheckpoint), "own checkpoint output must publish under g2-a2/e2")
	assert.Empty(t, rec.branchTip(git.CandidateBranchName(runID, nodeAddr, 2)), "own candidate must not publish unscoped")
	assert.Empty(t, rec.branchTip(git.CheckpointBranchName(runID, nodeAddr, 2)), "own checkpoint must not publish unscoped")
	assert.Empty(t, rec.branchTip(scopedWouldBe), "explicit input ref must not become an output ref")
	assert.Equal(t, shaBase, rec.branchTip(upstreamRef), "input ref tip must stay unchanged")
}

func TestIssue108_WorkerHistoricalCheckpointInputVerbatimAndMigrated(t *testing.T) {
	ctx := context.Background()
	runID := "run-1"
	nodeAddr := "worker.b"
	const generation, attempt uint64 = 2, 2

	workRef := "sofa/work/run-1/worker_a_1234"
	histCkpt := git.CheckpointBranchName(runID, nodeAddr, 1)
	require.Equal(t, "sofa/ckpt/run-1/worker_b_820e6e97/e1", histCkpt)
	scopedWouldBe := runner.AttemptScopedBranch(histCkpt, generation, attempt)
	require.Equal(t, "sofa/ckpt/run-1/worker_b_820e6e97/g2-a2/e1", scopedWouldBe)

	rec := newIssue108RecordingGit(shaBase)
	sofaExecSeedBranch(rec.fakeGitAdapter, workRef, shaBase)
	sofaExecSeedBranch(rec.fakeGitAdapter, histCkpt, shaCkpt1)

	var previousEpochDir string
	launcher := sofaExecSingleWorkLauncher("work-hist-ckpt", func(launchReq runner.SessionLaunchRequest, _ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		previousEpochDir = launchReq.MountLayout.PreviousEpochDir
		invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		return harnessruntime.TurnSummary{FinalContent: "done"}, nil
	})
	rig := newSofaExecRig(t, launcher)
	rig.executor.GitAdapter = rec

	req := newSofaExecWorkerRequest(t, runID, nodeAddr)
	req.Epoch = 2
	req.BasedSource = workRef
	req.BaseSHA = shaBase
	req.PreviousBaselineCheckpoints = []checkpoint.CheckpointRecord{{
		Seq:        1,
		Epoch:      1,
		Branch:     histCkpt,
		BaseSHA:    shaBase,
		InitialSHA: shaBase,
		FinalSHA:   shaCkpt1,
		Status:     checkpoint.StatusComplete,
	}}
	task := newSofaExecWorkerTask(t, req, "task-hist-ckpt", generation, attempt, "lease-hist-ckpt")

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSucceeded, outcome.Status)

	prepares := rec.prepareSnapshot()
	baseIdx, ckptIdx := -1, -1
	for i, call := range prepares {
		if call.fetchBranch == workRef && call.pinSHA == shaBase && baseIdx == -1 {
			baseIdx = i
		}
		if call.fetchBranch == histCkpt && call.pinSHA == shaCkpt1 && ckptIdx == -1 {
			ckptIdx = i
		}
	}
	require.GreaterOrEqual(t, baseIdx, 0, "base fetch of explicit work source must be verbatim")
	require.GreaterOrEqual(t, ckptIdx, 0, "historical checkpoint fetch must be verbatim: %+v", prepares)
	assert.Greater(t, ckptIdx, baseIdx, "historical checkpoint must be fetched after the base workspace")
	for _, call := range prepares {
		assert.NotEqual(t, scopedWouldBe, call.fetchBranch, "historical checkpoint fetch must not be rewritten to the active attempt")
	}

	migrationSources := rec.migrationSourceSnapshot()
	require.NotEmpty(t, migrationSources, "BuildMigrationStart must be invoked with the previous epoch reference")
	assert.Equal(t, histCkpt, migrationSources[0], "BuildMigrationStart must receive the historical checkpoint source verbatim")

	require.NotEmpty(t, previousEpochDir, "preceding epoch mount must be provided to the session")
	assert.Equal(t, "prev-epoch-ref", filepath.Base(previousEpochDir))
	_, statErr := os.Stat(filepath.Join(previousEpochDir, "workspace", ".git"))
	require.NoError(t, statErr, "previous epoch mount must contain the restored workspace")
}

func TestIssue108_MergeOwnNamespaceHistoricalBaseAndForeignCandidateVerbatim(t *testing.T) {
	ctx := context.Background()
	runID := "run-1"
	mergeNode := "merge.integration"
	const generation, attempt uint64 = 2, 2

	baseRef := git.CandidateBranchName(runID, mergeNode, 1)
	require.Equal(t, "sofa/candidate/run-1/merge_integration_3924bf23/e1", baseRef)
	scopedBaseWouldBe := runner.AttemptScopedBranch(baseRef, generation, attempt)
	require.Equal(t, "sofa/candidate/run-1/merge_integration_3924bf23/g2-a2/e1", scopedBaseWouldBe)
	candidateRef := git.CandidateBranchName(runID, "worker.a", 1)
	require.Equal(t, "sofa/candidate/run-1/worker_a_51dc5787/e1", candidateRef)

	rec := newIssue108RecordingGit(shaBase)
	sofaExecSeedBranch(rec.fakeGitAdapter, baseRef, shaBase)
	sofaExecSeedBranch(rec.fakeGitAdapter, candidateRef, shaCkpt1)
	rec.rebaseOutcomes = []git.RebaseOutcome{{TargetSHA: shaBase, RebasedSHA: shaRebase}}

	rig := newSofaExecMergeRig(t)
	rig.executor.GitAdapter = rec
	rig.executor.Ledger = git.NewLedger()

	req := newSofaExecMergeRequest(t, runID)
	req.Epoch = 2
	req.BasedSource = baseRef
	req.BaseSHA = ""
	req.CandidateBranch = candidateRef
	req.CandidateCommitSHA = shaCkpt1
	req.Strategy = "rebase"
	req.Gatekeepers = nil
	req.TempRoot = t.TempDir()
	task := newSofaExecMergeTask(t, req, "task-merge-hist-base", generation, attempt, "lease-merge-hist-base")

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	require.NotEmpty(t, outcome.OutcomeDigest)

	assert.Contains(t, rec.resolveSnapshot(), baseRef, "historical own-namespace BasedSource must be resolved verbatim")
	assert.NotContains(t, rec.resolveSnapshot(), scopedBaseWouldBe, "historical base must not be rewritten to the active attempt")
	prepares := rec.prepareSnapshot()
	require.NotEmpty(t, prepares)
	assert.Equal(t, baseRef, prepares[0].fetchBranch, "merge workspace initialization must fetch the explicit base verbatim")
	for _, call := range prepares {
		assert.NotEqual(t, scopedBaseWouldBe, call.fetchBranch)
	}

	expectedTarget := runner.AttemptScopedBranch(git.CandidateBranchName(runID, mergeNode, 2), generation, attempt)
	require.Equal(t, "sofa/candidate/run-1/merge_integration_3924bf23/g2-a2/e2", expectedTarget)
	targets := rec.integrateTargetSnapshot()
	candidates := rec.integrateCandidateSnapshot()
	require.Len(t, targets, 1)
	require.Len(t, candidates, 1)
	assert.Equal(t, expectedTarget, targets[0], "merge target must be scoped to the active g2-a2 attempt")
	assert.Equal(t, candidateRef, candidates[0], "foreign candidate input must be consumed verbatim")
	assert.Equal(t, shaRebase, rec.branchTip(expectedTarget))
	assert.Empty(t, rec.branchTip(git.CandidateBranchName(runID, mergeNode, 2)), "merge target must not publish unscoped")
	assert.Empty(t, rec.branchTip(scopedBaseWouldBe), "historical base must not become an output ref")
	assert.Equal(t, shaBase, rec.branchTip(baseRef), "historical base source ref must stay unchanged")
	assert.Equal(t, shaCkpt1, rec.branchTip(candidateRef), "foreign candidate source ref must stay unchanged")

	saved := rig.checkpoints.snapshot()
	require.Len(t, saved, 1)
	checkpointData := sofaExecDecodeMap(t, saved[0].Data)
	assert.Equal(t, expectedTarget, checkpointData["target_branch"])
	assert.Equal(t, candidateRef, checkpointData["candidate_branch"])
	events := sofaExecEventPayloads(t, rig.events.snapshot(), "sofa.merge.outcome")
	require.Len(t, events, 1)
	assert.Equal(t, expectedTarget, events[0]["target_branch"])
	assert.Equal(t, candidateRef, events[0]["candidate_branch"])
}
