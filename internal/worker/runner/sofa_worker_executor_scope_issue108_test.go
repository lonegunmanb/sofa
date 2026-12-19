package runner

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/git"
)

type issue108RebaseRecorder struct {
	git.GitAdapter
	targetBranch    string
	candidateBranch string
	outcome         git.RebaseOutcome
}

func (r *issue108RebaseRecorder) RebaseCandidate(
	_ context.Context,
	_, targetBranch, candidateBranch, _ string,
	_ git.AuthConfig,
) (git.RebaseOutcome, error) {
	r.targetBranch = targetBranch
	r.candidateBranch = candidateBranch
	return r.outcome, nil
}

func TestIssue108_RebaseCandidateHistoricalTargetStaysReadOnly(t *testing.T) {
	inner := &issue108RebaseRecorder{outcome: git.RebaseOutcome{
		TargetSHA:  "3333333333333333333333333333333333333333",
		RebasedSHA: "4444444444444444444444444444444444444444",
	}}
	scope := newAttemptScope(2, 2).withOwnership("run-1", "merge.integration")
	worker := &SofaWorkerExecutor{GitAdapter: inner}
	adapter := worker.resolveGitAdapter(nil, scope, nil)

	target := "sofa/candidate/run-1/merge_integration_3924bf23/g1-a1/e1"
	candidate := "sofa/candidate/run-1/worker_a_51dc5787/e1"
	outcome, err := adapter.RebaseCandidate(
		context.Background(), "https://github.com/acme/repo.git", target, candidate, t.TempDir(), git.AuthConfig{},
	)
	require.NoError(t, err, "historical already-scoped target is a read-only input to RebaseCandidate")
	assert.Equal(t, target, inner.targetBranch, "RebaseCandidate target must reach the inner adapter unchanged")
	assert.Equal(t, candidate, inner.candidateBranch, "RebaseCandidate candidate must reach the inner adapter unchanged")
	assert.Equal(t, "4444444444444444444444444444444444444444", outcome.RebasedSHA)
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
