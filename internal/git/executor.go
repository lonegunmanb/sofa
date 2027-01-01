package git

import (
	"context"
	"strings"

	nibspec "github.com/lonegunmanb/sofa/internal/spec"
)

// AuthConfig configures transient host-memory authentication for remote Git commands. The field
// names are part of the wire contract: a decodable struct uses the same two pointer fields, so a
// host may keep its own untagged struct and convert field for field.
type AuthConfig struct {
	TokenRef  *string
	SSHKeyRef *string
}

// Empty reports whether the config carries no credential reference.
func (c AuthConfig) Empty() bool {
	return c.TokenRef == nil && c.SSHKeyRef == nil
}

// RebaseOutcome describes the result of integrating a candidate branch onto a target branch.
type RebaseOutcome struct {
	Conflicted    bool
	TargetSHA     string
	RebasedSHA    string
	ConflictFiles []string
	Details       string
}

// MergeStrategy selects how a candidate branch is integrated onto the target branch.
type MergeStrategy string

const (
	// StrategyRebase replays candidate commits linearly onto the target tip (default).
	StrategyRebase MergeStrategy = "rebase"
	// StrategyMerge creates a real two-parent merge commit via `git merge --no-ff`.
	StrategyMerge MergeStrategy = "merge"
	// StrategySquash collapses the candidate diff into one commit via `git merge --squash`.
	StrategySquash MergeStrategy = "squash"
)

// NormalizeMergeStrategy canonicalizes a declared strategy, treating blank as the rebase default.
// Unknown values are passed through so the integration boundary can reject them fail-closed.
func NormalizeMergeStrategy(raw string) MergeStrategy {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return StrategyRebase
	}
	return MergeStrategy(trimmed)
}

// GitAdapter defines the host Git operations a merge execution needs. It never persists
// credentials and never shares a bare cache across executions.
type GitAdapter interface {
	ResolveBranchSHA(ctx context.Context, repoURL, branch string, auth AuthConfig) (string, error)
	PrepareWorkspace(ctx context.Context, repoURL, fetchBranch, pinSHA, destDir string, auth AuthConfig) error
	HeadSHA(ctx context.Context, workspaceDir string) (string, error)
	StatusPaths(ctx context.Context, workspaceDir string) ([]nibspec.ChangedPath, error)
	RevertPaths(ctx context.Context, workspaceDir string, paths []string) error
	CommitAllAndPush(ctx context.Context, workspaceDir, repoURL, remoteBranch, message string, auth AuthConfig) (newSHA string, committed bool, err error)
	PushCommit(ctx context.Context, workspaceDir, repoURL, remoteBranch, commitSHA, expectedOldRemoteSHA string, auth AuthConfig) error
	BranchContainsSHA(ctx context.Context, repoURL, remoteBranch, targetSHA string, auth AuthConfig) (headSHA string, contains bool, err error)
	SquashCommitsSinceBase(ctx context.Context, workspaceDir, baseSHA, headSHA, message string) (squashedSHA string, squashed bool, err error)
	DeleteRemoteBranch(ctx context.Context, repoURL, remoteBranch string, auth AuthConfig) error
	RebaseCandidate(ctx context.Context, repoURL, targetBranch, candidateBranch, workDir string, auth AuthConfig) (RebaseOutcome, error)
	IntegrateCandidate(ctx context.Context, repoURL, targetBranch, candidateBranch, candidateCommitSHA string, strategy MergeStrategy, workDir string, auth AuthConfig) (RebaseOutcome, error)
}

// EphemeralPathCommitter is an optional GitAdapter extension implemented by adapters that can
// publish a checkpoint while keeping ephemeral_writable_paths out of the Git index and commit.
// Callers may type-assert a GitAdapter to this interface; adapters without it can only use the
// regular CommitAllAndPush path.
type EphemeralPathCommitter interface {
	CommitAllAndPushExcluding(ctx context.Context, workspaceDir, repoURL, remoteBranch, message string, auth AuthConfig, ephemeralGlobs []string) (newSHA string, committed bool, err error)
}

// EphemeralWorkspaceLimiter is an optional GitAdapter extension that applies pre-stage file-count
// and size limits only to persistent changes, ignoring ephemeral_writable_paths cache/output trees.
type EphemeralWorkspaceLimiter interface {
	ValidateWorkspaceLimitsExcluding(ctx context.Context, workspaceDir string, ephemeralGlobs []string) error
}

// Adapter is the historical name of GitAdapter.
type Adapter = GitAdapter
