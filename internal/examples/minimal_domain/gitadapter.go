package minimaldomain

import (
	"context"

	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	nibspec "github.com/lonegunmanb/sofa/internal/spec"
)

// stubGitAdapter satisfies the substrate's Git seams without ever touching a repository or spawning a
// process. The example's checkpoints and artifacts live exclusively in the BlobStore; the adapter
// exists only because RunActor keeps branch-anchor/promotion responsibilities in the host boundary.
type stubGitAdapter struct{}

var _ nibexecutor.GitAdapter = stubGitAdapter{}

func (stubGitAdapter) ResolveBranchSHA(context.Context, string, string, nibexecutor.AuthConfig) (string, error) {
	return miniBaseSHA, nil
}

func (stubGitAdapter) PrepareWorkspace(context.Context, string, string, string, string, nibexecutor.AuthConfig) error {
	return nil
}

func (stubGitAdapter) HeadSHA(context.Context, string) (string, error) { return miniCommitSHA, nil }

func (stubGitAdapter) StatusPaths(context.Context, string) ([]nibspec.ChangedPath, error) {
	return nil, nil
}

func (stubGitAdapter) RevertPaths(context.Context, string, []string) error { return nil }

func (stubGitAdapter) CommitAllAndPush(context.Context, string, string, string, string, nibexecutor.AuthConfig) (string, bool, error) {
	return miniCommitSHA, true, nil
}

func (stubGitAdapter) PushCommit(context.Context, string, string, string, string, string, nibexecutor.AuthConfig) error {
	return nil
}

func (stubGitAdapter) BranchContainsSHA(_ context.Context, _ string, _ string, targetSHA string, _ nibexecutor.AuthConfig) (string, bool, error) {
	if targetSHA == "" {
		targetSHA = miniCommitSHA
	}
	return targetSHA, true, nil
}

func (stubGitAdapter) SquashCommitsSinceBase(_ context.Context, _ string, _ string, headSHA string, _ string) (string, bool, error) {
	if headSHA == "" {
		headSHA = miniCommitSHA
	}
	return headSHA, false, nil
}

func (stubGitAdapter) DeleteRemoteBranch(context.Context, string, string, nibexecutor.AuthConfig) error {
	return nil
}

func (stubGitAdapter) RebaseCandidate(_ context.Context, _, _, candidateBranch, _ string, _ nibexecutor.AuthConfig) (nibexecutor.RebaseOutcome, error) {
	return nibexecutor.RebaseOutcome{TargetSHA: miniBaseSHA, RebasedSHA: candidateBranch}, nil
}

func (stubGitAdapter) IntegrateCandidate(_ context.Context, _, _, candidateBranch, _ string, _ nibexecutor.MergeStrategy, _ string, _ nibexecutor.AuthConfig) (nibexecutor.RebaseOutcome, error) {
	return nibexecutor.RebaseOutcome{TargetSHA: miniBaseSHA, RebasedSHA: candidateBranch}, nil
}

// AnchorBranchAtCommit is the narrow anchor seam RunActor type-asserts. A no-op success is exactly
// what a blob-only domain needs: the branch token is only a durable identity, never a Git ref.
func (stubGitAdapter) AnchorBranchAtCommit(context.Context, string, string, string, string, nibexecutor.AuthConfig) error {
	return nil
}
