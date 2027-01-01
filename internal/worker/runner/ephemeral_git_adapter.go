package runner

import (
	"context"
	"fmt"

	"github.com/lonegunmanb/sofa/internal/git"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
)

// ephemeralExcludingGitAdapter hides ephemeral_writable_paths from status enumeration and
// persistent checkpoint publication. It fails closed when ephemeral exclusions are configured
// but the wrapped adapter cannot stage a persistent-only commit.
type ephemeralExcludingGitAdapter struct {
	git.Adapter
	ephemeralPaths []string
}

var (
	_ git.Adapter                   = (*ephemeralExcludingGitAdapter)(nil)
	_ git.EphemeralPathCommitter    = (*ephemeralExcludingGitAdapter)(nil)
	_ git.WorkspaceLimiter          = (*ephemeralExcludingGitAdapter)(nil)
	_ git.EphemeralWorkspaceLimiter = (*ephemeralExcludingGitAdapter)(nil)
	_ git.TreeHasher                = (*ephemeralExcludingGitAdapter)(nil)
	_ git.EphemeralTreeHasher       = (*ephemeralExcludingGitAdapter)(nil)
)

func withEphemeralExclusions(inner git.Adapter, ephemeralPaths []string) git.Adapter {
	if inner == nil || len(ephemeralPaths) == 0 {
		return inner
	}
	return &ephemeralExcludingGitAdapter{
		Adapter:        inner,
		ephemeralPaths: append([]string(nil), ephemeralPaths...),
	}
}

func (a *ephemeralExcludingGitAdapter) StatusPaths(ctx context.Context, workspaceDir string) ([]corespec.ChangedPath, error) {
	changed, err := a.Adapter.StatusPaths(ctx, workspaceDir)
	if err != nil {
		return nil, err
	}
	return filterSofaEphemeralChangedPaths(changed, a.ephemeralPaths), nil
}

func (a *ephemeralExcludingGitAdapter) CommitAllAndPush(ctx context.Context, workspaceDir, repoURL, remoteBranch, message string, auth git.AuthConfig) (string, bool, error) {
	committer, ok := a.Adapter.(git.EphemeralPathCommitter)
	if !ok || committer == nil {
		return "", false, fmt.Errorf("worker runner: git adapter %T does not support ephemeral_writable_paths exclusion", a.Adapter)
	}
	return committer.CommitAllAndPushExcluding(ctx, workspaceDir, repoURL, remoteBranch, message, auth, a.ephemeralPaths)
}

func (a *ephemeralExcludingGitAdapter) CommitAllAndPushExcluding(ctx context.Context, workspaceDir, repoURL, remoteBranch, message string, auth git.AuthConfig, ephemeralGlobs []string) (string, bool, error) {
	committer, ok := a.Adapter.(git.EphemeralPathCommitter)
	if !ok || committer == nil {
		return "", false, fmt.Errorf("worker runner: git adapter %T does not support ephemeral_writable_paths exclusion", a.Adapter)
	}
	combined := append(append([]string(nil), a.ephemeralPaths...), ephemeralGlobs...)
	return committer.CommitAllAndPushExcluding(ctx, workspaceDir, repoURL, remoteBranch, message, auth, combined)
}

func (a *ephemeralExcludingGitAdapter) ValidateWorkspaceLimits(ctx context.Context, workspaceDir string) error {
	if limiter, ok := a.Adapter.(git.EphemeralWorkspaceLimiter); ok && limiter != nil {
		return limiter.ValidateWorkspaceLimitsExcluding(ctx, workspaceDir, a.ephemeralPaths)
	}
	limiter, ok := a.Adapter.(git.WorkspaceLimiter)
	if !ok || limiter == nil {
		return nil
	}
	return limiter.ValidateWorkspaceLimits(ctx, workspaceDir)
}

func (a *ephemeralExcludingGitAdapter) ValidateWorkspaceLimitsExcluding(ctx context.Context, workspaceDir string, ephemeralGlobs []string) error {
	combined := append(append([]string(nil), a.ephemeralPaths...), ephemeralGlobs...)
	if limiter, ok := a.Adapter.(git.EphemeralWorkspaceLimiter); ok && limiter != nil {
		return limiter.ValidateWorkspaceLimitsExcluding(ctx, workspaceDir, combined)
	}
	limiter, ok := a.Adapter.(git.WorkspaceLimiter)
	if !ok || limiter == nil {
		return nil
	}
	return limiter.ValidateWorkspaceLimits(ctx, workspaceDir)
}

func (a *ephemeralExcludingGitAdapter) WorktreeTreeSHA(ctx context.Context, workspaceDir string) (string, error) {
	if hasher, ok := a.Adapter.(git.EphemeralTreeHasher); ok && hasher != nil {
		return hasher.WorktreeTreeSHAExcluding(ctx, workspaceDir, a.ephemeralPaths)
	}
	hasher, ok := a.Adapter.(git.TreeHasher)
	if !ok || hasher == nil {
		return "", fmt.Errorf("worker runner: git adapter %T does not support tree hashing", a.Adapter)
	}
	return hasher.WorktreeTreeSHA(ctx, workspaceDir)
}

func (a *ephemeralExcludingGitAdapter) WorktreeTreeSHAExcluding(ctx context.Context, workspaceDir string, ephemeralGlobs []string) (string, error) {
	combined := append(append([]string(nil), a.ephemeralPaths...), ephemeralGlobs...)
	if hasher, ok := a.Adapter.(git.EphemeralTreeHasher); ok && hasher != nil {
		return hasher.WorktreeTreeSHAExcluding(ctx, workspaceDir, combined)
	}
	hasher, ok := a.Adapter.(git.TreeHasher)
	if !ok || hasher == nil {
		return "", fmt.Errorf("worker runner: git adapter %T does not support tree hashing", a.Adapter)
	}
	return hasher.WorktreeTreeSHA(ctx, workspaceDir)
}

func (a *ephemeralExcludingGitAdapter) CommitTreeSHA(ctx context.Context, workspaceDir, commitSHA string) (string, error) {
	hasher, ok := a.Adapter.(git.TreeHasher)
	if !ok || hasher == nil {
		return "", fmt.Errorf("worker runner: git adapter %T does not support tree hashing", a.Adapter)
	}
	return hasher.CommitTreeSHA(ctx, workspaceDir, commitSHA)
}
