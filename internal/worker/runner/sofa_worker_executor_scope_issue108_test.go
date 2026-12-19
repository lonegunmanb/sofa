package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/git"
)

func issue108RunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return strings.TrimSpace(string(out))
}

func issue108InitBareRepo(t *testing.T) (bareDir, baseSHA string) {
	t.Helper()
	root := t.TempDir()
	bareDir = filepath.Join(root, "remote.git")
	seedDir := filepath.Join(root, "seed")
	issue108RunGit(t, "", "init", "--bare", "--initial-branch=main", bareDir)
	require.NoError(t, os.MkdirAll(seedDir, 0o755))
	issue108RunGit(t, seedDir, "init", "--initial-branch=main")
	issue108RunGit(t, seedDir, "config", "user.name", "seed")
	issue108RunGit(t, seedDir, "config", "user.email", "seed@sofa.local")
	issue108RunGit(t, seedDir, "config", "commit.gpgsign", "false")
	issue108RunGit(t, seedDir, "remote", "add", "origin", bareDir)
	require.NoError(t, os.MkdirAll(filepath.Join(seedDir, "allowed"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "allowed", "base.txt"), []byte("base\n"), 0o644))
	issue108RunGit(t, seedDir, "add", "-A")
	issue108RunGit(t, seedDir, "commit", "-q", "-m", "initial")
	issue108RunGit(t, seedDir, "push", "-q", "origin", "HEAD:refs/heads/main")
	baseSHA = issue108RunGit(t, seedDir, "rev-parse", "HEAD")
	return bareDir, baseSHA
}

func issue108PushBranchCommit(t *testing.T, bareDir, parentSHA, branch, file, content, message string) string {
	t.Helper()
	workDir := filepath.Join(t.TempDir(), "work")
	issue108RunGit(t, "", "clone", "-q", bareDir, workDir)
	issue108RunGit(t, workDir, "config", "user.name", "sofa-test")
	issue108RunGit(t, workDir, "config", "user.email", "sofa-test@sofa.local")
	issue108RunGit(t, workDir, "config", "commit.gpgsign", "false")
	issue108RunGit(t, workDir, "checkout", "-q", "-B", branch, parentSHA)
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(workDir, file)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workDir, file), []byte(content), 0o644))
	issue108RunGit(t, workDir, "add", "-A")
	issue108RunGit(t, workDir, "commit", "-q", "-m", message)
	sha := issue108RunGit(t, workDir, "rev-parse", "HEAD")
	issue108RunGit(t, workDir, "push", "-q", "origin", branch+":refs/heads/"+branch)
	return sha
}

func issue108BareRefSHA(t *testing.T, bareDir, ref string) string {
	t.Helper()
	cmd := exec.Command("git", "--git-dir="+bareDir, "rev-parse", "--verify", "--quiet", "refs/heads/"+ref)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func TestIssue108_ChainedWorkerFetchesPromotedUpstreamWorkRefWithoutSuffix(t *testing.T) {
	ctx := context.Background()
	bareDir, baseSHA := issue108InitBareRepo(t)
	runID := "run-1"
	workerBNode := "worker.b"

	upstreamWorkRef := "sofa/work/run-1/worker_a_1234"
	upstreamSHA := issue108PushBranchCommit(t, bareDir, baseSHA, upstreamWorkRef, "allowed/upstream.txt", "from worker a\n", "worker a")
	require.Equal(t, upstreamSHA, issue108BareRefSHA(t, bareDir, upstreamWorkRef))
	require.Empty(t, issue108BareRefSHA(t, bareDir, upstreamWorkRef+"/g1-a1"), "upstream promoted work ref has no attempt suffix")

	baseAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{})
	worker := &SofaWorkerExecutor{GitAdapter: baseAdapter}

	for _, tc := range []struct {
		generation uint64
		attempt    uint64
	}{
		{generation: 1, attempt: 1},
		{generation: 2, attempt: 2},
	} {
		scope := newAttemptScope(tc.generation, tc.attempt).withOwnership(runID, workerBNode)
		adapter := worker.resolveGitAdapter(nil, scope, nil)
		segment := fmt.Sprintf("g%d-a%d", tc.generation, tc.attempt)

		sha, err := adapter.ResolveBranchSHA(ctx, bareDir, upstreamWorkRef, git.AuthConfig{})
		require.NoError(t, err, "worker.b %s must resolve promoted upstream work ref %q verbatim", segment, upstreamWorkRef)
		require.Equal(t, upstreamSHA, sha)

		workspace := filepath.Join(t.TempDir(), "worker-b-ws")
		require.NoError(t, adapter.PrepareWorkspace(ctx, bareDir, upstreamWorkRef, upstreamSHA, workspace, git.AuthConfig{}),
			"worker.b %s must fetch promoted upstream work ref %q without an attempt suffix", segment, upstreamWorkRef)
		content, err := os.ReadFile(filepath.Join(workspace, "allowed", "upstream.txt"))
		require.NoError(t, err)
		require.Equal(t, "from worker a\n", string(content))

		require.NoError(t, os.WriteFile(filepath.Join(workspace, "allowed", "worker_b.txt"), []byte(segment+"\n"), 0o644))
		candidateBranch := git.CandidateBranchName(runID, workerBNode, 1)
		candidateSHA, pushed, err := adapter.CommitAllAndPush(ctx, workspace, bareDir, candidateBranch, "worker b "+segment, git.AuthConfig{})
		require.NoError(t, err)
		require.True(t, pushed)

		expectedCandidate := AttemptScopedBranch(candidateBranch, tc.generation, tc.attempt)
		assert.Contains(t, expectedCandidate, "/"+segment+"/", "own candidate branch must carry the active attempt segment")
		assert.Equal(t, candidateSHA, issue108BareRefSHA(t, bareDir, expectedCandidate))
		assert.Empty(t, issue108BareRefSHA(t, bareDir, candidateBranch), "unscoped own candidate branch must not be pushed")

		checkpointBranch := git.CheckpointBranchName(runID, workerBNode, 1)
		require.NoError(t, adapter.PushCommit(ctx, workspace, bareDir, checkpointBranch, candidateSHA, "", git.AuthConfig{}),
			"worker.b %s must publish its own checkpoint under its attempt scope", segment)
		expectedCheckpoint := AttemptScopedBranch(checkpointBranch, tc.generation, tc.attempt)
		assert.Contains(t, expectedCheckpoint, "/"+segment+"/", "own checkpoint branch must carry the active attempt segment")
		assert.Equal(t, candidateSHA, issue108BareRefSHA(t, bareDir, expectedCheckpoint))
		assert.Empty(t, issue108BareRefSHA(t, bareDir, checkpointBranch), "unscoped own checkpoint branch must not be pushed")

		assert.Equal(t, upstreamSHA, issue108BareRefSHA(t, bareDir, upstreamWorkRef), "upstream promoted work ref must remain unchanged")
		assert.Empty(t, issue108BareRefSHA(t, bareDir, upstreamWorkRef+"/"+segment), "upstream ref must never gain an attempt suffix")
	}
}

func TestIssue108_MergeConsumesUpstreamRefsVerbatimAndScopesOwnTarget(t *testing.T) {
	ctx := context.Background()
	bareDir, baseSHA := issue108InitBareRepo(t)
	runID := "run-1"
	mergeNode := "merge.m1"

	upstreamWorkRef := git.WorkBranchName(runID, "worker.a")
	upstreamWorkSHA := issue108PushBranchCommit(t, bareDir, baseSHA, upstreamWorkRef, "allowed/upstream.txt", "from worker a\n", "worker a")
	upstreamCandidate := AttemptScopedBranch(git.CandidateBranchName(runID, "worker.a", 1), 1, 1)
	upstreamCandidateSHA := issue108PushBranchCommit(t, bareDir, upstreamWorkSHA, upstreamCandidate, "allowed/candidate.txt", "candidate a\n", "candidate a")

	scope := newAttemptScope(1, 1).withOwnership(runID, mergeNode)
	merge := &SofaMergeTaskExecutor{GitAdapter: git.NewCLIAdapter(git.CLIAdapterOptions{})}
	adapter := merge.mergeGitAdapter(nil, scope, nil, nil)
	result, err := ExecuteMergeCandidate(ctx, MergeCandidateRequest{
		RunID:              runID,
		MergeNodeAddr:      mergeNode,
		Epoch:              1,
		RepoURL:            bareDir,
		BasedSource:        upstreamWorkRef,
		CandidateBranch:    upstreamCandidate,
		CandidateCommitSHA: upstreamCandidateSHA,
		Strategy:           "merge",
		GitAdapter:         adapter,
		AttemptScope:       &scope,
		TempRoot:           t.TempDir(),
	})
	require.NoError(t, err)
	require.Equal(t, MergeStatusSucceeded, result.Status)

	expectedTarget := AttemptScopedBranch(git.CandidateBranchName(runID, mergeNode, 1), 1, 1)
	assert.Equal(t, expectedTarget, result.TargetBranch)
	assert.Equal(t, result.MergedCommitSHA, issue108BareRefSHA(t, bareDir, expectedTarget))
	assert.Equal(t, upstreamWorkSHA, issue108BareRefSHA(t, bareDir, upstreamWorkRef), "merge must not rewrite upstream work ref")
	assert.Equal(t, upstreamCandidateSHA, issue108BareRefSHA(t, bareDir, upstreamCandidate), "merge must not rewrite upstream candidate ref")
	assert.Empty(t, issue108BareRefSHA(t, bareDir, upstreamWorkRef+"/g1-a1"))
}

func TestIssue108_OwnershipScopedBranchAdversarial(t *testing.T) {
	scope := newAttemptScope(2, 1).withOwnership("run-1", "worker.b")
	ownCandidate := git.CandidateBranchName("run-1", "worker.b", 3)
	ownCheckpoint := git.CheckpointBranchName("run-1", "worker.b", 3)

	tests := []struct {
		name       string
		branch     string
		wantRead   string
		wantWrite  string
		writeFails bool
	}{
		{
			name:      "own unscoped candidate gets attempt suffix",
			branch:    ownCandidate,
			wantRead:  AttemptScopedBranch(ownCandidate, 2, 1),
			wantWrite: AttemptScopedBranch(ownCandidate, 2, 1),
		},
		{
			name:      "own already scoped candidate preserved",
			branch:    AttemptScopedBranch(ownCandidate, 2, 1),
			wantRead:  AttemptScopedBranch(ownCandidate, 2, 1),
			wantWrite: AttemptScopedBranch(ownCandidate, 2, 1),
		},
		{
			name:       "own stale attempt candidate rejected on write but readable",
			branch:     AttemptScopedBranch(ownCandidate, 9, 9),
			wantRead:   AttemptScopedBranch(ownCandidate, 9, 9),
			writeFails: true,
		},
		{
			name:      "own unscoped checkpoint gets attempt suffix",
			branch:    ownCheckpoint,
			wantRead:  AttemptScopedBranch(ownCheckpoint, 2, 1),
			wantWrite: AttemptScopedBranch(ownCheckpoint, 2, 1),
		},
		{
			name:      "own promoted work branch stays verbatim",
			branch:    git.WorkBranchName("run-1", "worker.b"),
			wantRead:  git.WorkBranchName("run-1", "worker.b"),
			wantWrite: git.WorkBranchName("run-1", "worker.b"),
		},
		{
			name:      "own base anchor stays verbatim",
			branch:    git.BaseBranchName("run-1", "worker.b"),
			wantRead:  git.BaseBranchName("run-1", "worker.b"),
			wantWrite: git.BaseBranchName("run-1", "worker.b"),
		},
		{
			name:      "upstream other node work ref fetched verbatim",
			branch:    "sofa/work/run-1/worker_a_1234",
			wantRead:  "sofa/work/run-1/worker_a_1234",
			wantWrite: "sofa/work/run-1/worker_a_1234",
		},
		{
			name:      "upstream other node candidate fetched verbatim",
			branch:    git.CandidateBranchName("run-1", "worker.a", 1) + "/g1-a1",
			wantRead:  git.CandidateBranchName("run-1", "worker.a", 1) + "/g1-a1",
			wantWrite: git.CandidateBranchName("run-1", "worker.a", 1) + "/g1-a1",
		},
		{
			name:      "upstream other node checkpoint fetched verbatim",
			branch:    git.CheckpointBranchName("run-1", "worker.a", 2),
			wantRead:  git.CheckpointBranchName("run-1", "worker.a", 2),
			wantWrite: git.CheckpointBranchName("run-1", "worker.a", 2),
		},
		{
			name:      "other run candidate with shared prefix is not owned",
			branch:    "sofa/candidate/run-10/worker_b/e1",
			wantRead:  "sofa/candidate/run-10/worker_b/e1",
			wantWrite: "sofa/candidate/run-10/worker_b/e1",
		},
		{
			name:      "non-managed branch stays verbatim",
			branch:    "main",
			wantRead:  "main",
			wantWrite: "main",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantRead, scope.scopeOwnedBranch("run-1", "worker.b", tc.branch))
			assert.Equal(t, tc.wantRead, scopeBranchIfOwned(scope, "run-1", "worker.b", tc.branch))
			gotWrite, err := scope.scopeOwnedBranchWrite("run-1", "worker.b", tc.branch)
			if tc.writeFails {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantWrite, gotWrite)
		})
	}
}

func TestIssue108_OwnershipLegacyFallbackAndRunScoping(t *testing.T) {
	scope := newAttemptScope(2, 1)
	upstreamWork := "sofa/work/run-1/worker_a_1234"
	assert.Equal(t, upstreamWork+"/g2-a1", scope.scopeOwnedBranch("", "", upstreamWork),
		"legacy empty ownership context retains pre-existing generic scoping behavior")

	owned := scope.withOwnership("run-1", "worker.b")
	ownCheckpoint := git.CheckpointBranchName("run-1", "worker.b", 1)
	assert.Equal(t, AttemptScopedBranch(ownCheckpoint, 2, 1), owned.scopeOwnedBranch("", "", ownCheckpoint),
		"attached ownership context applies even when explicit arguments are omitted")
	assert.Equal(t, upstreamWork, owned.scopeOwnedBranch("", "", upstreamWork))
	_, err := owned.scopeOwnedBranchWrite("", "", AttemptScopedBranch(ownCheckpoint, 1, 1))
	require.Error(t, err, "stale own-attempt write must still be rejected")
}

func TestIssue108_MergeDigestPreservesUpstreamCandidateBranch(t *testing.T) {
	payload := SofaMergeTaskPayload{
		Fence:           taskFence{TaskID: "task-merge", Generation: 1},
		RunID:           "run-1",
		MergeNodeAddr:   "merge.m1",
		Epoch:           1,
		CandidateBranch: "sofa/candidate/run-1/worker.a/e1",
	}
	scope := newAttemptScope(1, 1)
	digest := mergeDigestFor(payload, scope, MergeCandidateResult{}, nil, "succeeded", nil)

	ownTarget := AttemptScopedBranch(git.CandidateBranchName(payload.RunID, payload.MergeNodeAddr, payload.Epoch), 1, 1)
	assert.Equal(t, ownTarget, digest.TargetBranch, "merge node's own target candidate must stay attempt-scoped")
	assert.Equal(t, payload.CandidateBranch, digest.CandidateBranch, "upstream candidate input branch must be reported verbatim")
}
