package minimaldomain

import (
	"context"

	"github.com/lonegunmanb/sofa/internal/git"
	nibspec "github.com/lonegunmanb/sofa/internal/spec"
)

// stubGitAdapter satisfies the substrate's Git seams without ever touching a repository or spawning a
// process. The example's checkpoints and artifacts live exclusively in the BlobStore; the adapter
// exists only because RunActor keeps branch-anchor/promotion responsibilities in the host boundary.
type stubGitAdapter struct{}

var _ git.GitAdapter = stubGitAdapter{}

func (stubGitAdapter) ResolveBranchSHA(context.Context, string, string, git.AuthConfig) (string, error) {
	return miniBaseSHA, nil
}

func (stubGitAdapter) PrepareWorkspace(context.Context, string, string, string, string, git.AuthConfig) error {
	return nil
}

func (stubGitAdapter) HeadSHA(context.Context, string) (string, error) { return miniCommitSHA, nil }

func (stubGitAdapter) StatusPaths(context.Context, string) ([]nibspec.ChangedPath, error) {
	return nil, nil
}

func (stubGitAdapter) RevertPaths(context.Context, string, []string) error { return nil }

func (stubGitAdapter) CommitAllAndPush(context.Context, string, string, string, string, git.AuthConfig) (string, bool, error) {
	return miniCommitSHA, true, nil
}

func (stubGitAdapter) PushCommit(context.Context, string, string, string, string, string, git.AuthConfig) error {
	return nil
}

func (stubGitAdapter) BranchContainsSHA(_ context.Context, _ string, _ string, targetSHA string, _ git.AuthConfig) (string, bool, error) {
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

func (stubGitAdapter) DeleteRemoteBranch(context.Context, string, string, git.AuthConfig) error {
	return nil
}

func (stubGitAdapter) RebaseCandidate(_ context.Context, _, _, candidateBranch, _ string, _ git.AuthConfig) (git.RebaseOutcome, error) {
	return git.RebaseOutcome{TargetSHA: miniBaseSHA, RebasedSHA: candidateBranch}, nil
}

func (stubGitAdapter) IntegrateCandidate(_ context.Context, _, _, candidateBranch, _ string, _ git.MergeStrategy, _ string, _ git.AuthConfig) (git.RebaseOutcome, error) {
	return git.RebaseOutcome{TargetSHA: miniBaseSHA, RebasedSHA: candidateBranch}, nil
}

// AnchorBranchAtCommit is the narrow anchor seam RunActor type-asserts. A no-op success is exactly
// what a blob-only domain needs: the branch token is only a durable identity, never a Git ref.
func (stubGitAdapter) AnchorBranchAtCommit(context.Context, string, string, string, string, git.AuthConfig) error {
	return nil
}
