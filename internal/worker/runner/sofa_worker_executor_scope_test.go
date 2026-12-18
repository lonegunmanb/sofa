package runner

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAttemptScopeRejectsCrossAttemptWritesButPreservesReads(t *testing.T) {
	ctx := context.Background()
	scope := newAttemptScope(1, 1)
	newerBranch := "sofa/candidate/run/node/g1-a2/e1"
	assert.Equal(t, newerBranch, scope.scopeBranch(newerBranch), "reads must preserve a prior attempt prefix")
	_, err := scope.scopeBranchWrite(newerBranch)
	require.ErrorContains(t, err, "g1-a2")
	scopedBranch, err := scope.scopeBranchWrite("sofa/candidate/run/node/e1")
	require.NoError(t, err)
	assert.Equal(t, "sofa/candidate/run/node/g1-a1/e1", scopedBranch)

	newerKey := "g1-a2/runs/run/artifacts/report.json"
	assert.Equal(t, newerKey, scope.scopeBlobKey(newerKey), "reads must preserve a prior attempt prefix")
	_, err = scope.scopeBlobKeyWrite(newerKey)
	require.ErrorContains(t, err, "g1-a2")

	local, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	_, err = local.Put(ctx, newerKey, strings.NewReader("newer-attempt"), "")
	require.NoError(t, err)
	store := &attemptScopedBlobStore{inner: local, scope: scope}
	_, err = store.Put(ctx, newerKey, strings.NewReader("stale-attempt"), "")
	require.ErrorContains(t, err, "g1-a2")
	reader, _, err := local.Get(ctx, newerKey, "")
	require.NoError(t, err)
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	assert.Equal(t, "newer-attempt", string(data), "a stale attempt must not overwrite the newer destination")

	meta, err := store.Put(ctx, "runs/run/artifacts/report.json", strings.NewReader("attempt-one"), "")
	require.NoError(t, err)
	assert.Equal(t, "g1-a1/runs/run/artifacts/report.json", meta.Key)
}

func TestDefaultSessionLauncherPreservesHostRouting(t *testing.T) {
	launcher := (&SofaWorkerExecutor{}).resolveSessionLauncher(nil)
	wrapped, ok := launcher.(*llmProxySessionLauncher)
	require.True(t, ok)
	dispatch, ok := wrapped.inner.(*DispatchSessionLauncher)
	require.True(t, ok, "default launcher must dispatch by sandbox runtime instead of forcing containers")
	assert.IsType(t, &HostSessionLauncher{}, dispatch.Host)
	assert.IsType(t, &ContainerSessionLauncher{}, dispatch.Container)
}

func TestAttemptScopePreservesSharedSofaBaseAndWorkBranches(t *testing.T) {
	scope := newAttemptScope(2, 1)

	sharedBranches := []string{
		git.BaseBranchName("run-1", "merge.m1"),
		git.WorkBranchName("run-1", "worker.a"),
		git.WorkBranchName("run-1", "merge.m1"),
	}
	for _, branch := range sharedBranches {
		require.Equal(t, branch, scope.scopeBranch(branch), "shared read ref must stay attempt-unscoped")
		scopedWrite, err := scope.scopeBranchWrite(branch)
		require.NoError(t, err)
		require.Equal(t, branch, scopedWrite, "shared write ref must stay attempt-unscoped")
	}

	candidate := git.CandidateBranchName("run-1", "worker.a", 2)
	scopedCandidateExpected := strings.TrimSuffix(candidate, "/e2") + "/g2-a1/e2"
	require.Equal(t, scopedCandidateExpected, scope.scopeBranch(candidate))
	scopedCandidate, err := scope.scopeBranchWrite(candidate)
	require.NoError(t, err)
	require.Equal(t, scopedCandidateExpected, scopedCandidate)
	require.Equal(t, scopedCandidateExpected, AttemptScopedBranch(candidate, 2, 1))

	checkpoint := git.CheckpointBranchName("run-1", "worker.a", 2)
	scopedCheckpointExpected := strings.TrimSuffix(checkpoint, "/e2") + "/g2-a1/e2"
	require.Equal(t, scopedCheckpointExpected, scope.scopeBranch(checkpoint))
	scopedCheckpoint, err := scope.scopeBranchWrite(checkpoint)
	require.NoError(t, err)
	require.Equal(t, scopedCheckpointExpected, scopedCheckpoint)

	require.Equal(t, "main", scope.scopeBranch("main"))
	unchanged, err := scope.scopeBranchWrite("main")
	require.NoError(t, err)
	require.Equal(t, "main", unchanged)
}

func TestAttemptScopeRejectsStaleCandidateWrite(t *testing.T) {
	scope := newAttemptScope(2, 1)
	_, err := scope.scopeBranchWrite("sofa/candidate/run-1/worker.a/g1-a1/e2")
	require.Error(t, err)
	require.Contains(t, err.Error(), "g1-a1")
}

func TestScopedMergeTargetBranchReturnsSharedWorkRef(t *testing.T) {
	scope := newAttemptScope(2, 1)
	req := MergeCandidateRequest{
		RunID:         "run-1",
		MergeNodeAddr: "merge.m1",
		AttemptScope:  &scope,
	}
	target, err := scopedMergeTargetBranch(req)
	require.NoError(t, err)
	require.Equal(t, git.WorkBranchName("run-1", "merge.m1"), target)
}

func TestMergeDigestPreservesSharedTargetAndScopesCandidate(t *testing.T) {
	scope := newAttemptScope(2, 1)
	sharedTarget := git.WorkBranchName("run-1", "merge.m1")
	candidate := git.CandidateBranchName("run-1", "worker.a", 2)
	payload := SofaMergeTaskPayload{
		RunID:           "run-1",
		MergeNodeAddr:   "merge.m1",
		BasedSource:     git.BaseBranchName("run-1", "merge.m1"),
		CandidateBranch: candidate,
	}
	result := MergeCandidateResult{
		Status:       MergeStatusSucceeded,
		TargetBranch: sharedTarget,
	}
	input := mergeDigestFor(payload, scope, result, nil, model.TaskStatusSucceeded, nil)
	require.Equal(t, sharedTarget, input.TargetBranch)
	require.Equal(t, strings.TrimSuffix(candidate, "/e2")+"/g2-a1/e2", input.CandidateBranch)
}
