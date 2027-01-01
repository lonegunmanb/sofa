package git

import (
	"context"
	"fmt"
	"strings"
)

// ExpectedVersionIntegrator is the narrow production extension that lets Merge
// verify the fetched candidate commit before integrating it. It is deliberately
// separate from Adapter so existing host-only fakes stay source compatible.
type ExpectedVersionIntegrator interface {
	// IntegrateCandidateAt fetches candidateBranch once, rejects a fetched SHA
	// that differs from expectedCandidateSHA, and integrates the fetched object.
	// An empty expectedCandidateSHA keeps the legacy unverified behaviour.
	IntegrateCandidateAt(ctx context.Context, repoURL, targetBranch, candidateBranch, expectedCandidateSHA string, strategy MergeStrategy, workDir string, auth AuthConfig) (RebaseOutcome, error)
}

// CandidateVersionMismatchError reports a fetched candidate that is not the
// publication-confirmed commit.
type CandidateVersionMismatchError struct {
	Expected string
	Actual   string
}

func (e *CandidateVersionMismatchError) Error() string {
	return fmt.Sprintf("candidate commit mismatch: expected %s, actual %s", e.Expected, e.Actual)
}

// QCBoundary is the pre-round restore anchor of one audited container QC window.
//
// Anchor is the commit whose tree is exactly the pre-round worktree. When the worktree was dirty,
// Anchor is a local synthetic commit created for the window only; RestoreWorkspaceToCommit rewinds
// the branch pointer back to PreHead afterwards, so a boundary commit never enters the ancestry that
// checkpoints and work-branch publication push.
type QCBoundary struct {
	Anchor  string
	PreHead string
	// Synthetic reports whether Anchor is a boundary commit created for this window, i.e. whether
	// the restore must rewind HEAD back to PreHead to keep the anchor unpublished.
	Synthetic bool
}

// Empty reports whether the boundary has no usable restore target.
func (b QCBoundary) Empty() bool { return strings.TrimSpace(b.Anchor) == "" }

// QCWorkspaceRestorer is the narrow consumer-boundary surface the worker runner needs to audit a
// read-only container QC round: materialize the current worktree as a local QC boundary commit
// before the round, then restore the audited workspace to it afterwards.
//
// It is deliberately not part of Adapter so host-only fakes of Adapter stay untouched.
type QCWorkspaceRestorer interface {
	// CommitQCBoundary materializes the exact current worktree of workspaceDir as a local commit and
	// returns the resulting restore anchor, so it can later be used as a `git reset --hard` target
	// that preserves uncommitted Work changes. A clean worktree yields the unchanged HEAD SHA.
	CommitQCBoundary(ctx context.Context, workspaceDir string, round int) (QCBoundary, error)
	// RestoreWorkspaceToCommit reverts tracked edits and removes untracked non-ignored paths in
	// workspaceDir down to boundary.Anchor, returns the reverted workspace-relative paths, and
	// rewinds HEAD to boundary.PreHead so the anchor stays out of every published history.
	// `gitignore`d paths are preserved: the clean step never runs with -x/-X, so build and test
	// caches written by tooling survive the restore.
	RestoreWorkspaceToCommit(ctx context.Context, workspaceDir string, boundary QCBoundary) ([]string, error)
}

// ExecutableModeSetter is the narrow host-side surface for recording a Git executable bit on
// filesystems that cannot persist the POSIX mode (Windows). It is deliberately not part of Adapter
// so host-only fakes of Adapter stay untouched.
type ExecutableModeSetter interface {
	// SetExecutableMode stages the given workspace-relative paths and records `+x` or `-x` in the
	// index so a later commit materializes mode 100755 or 100644.
	SetExecutableMode(ctx context.Context, workspaceDir string, paths []string, executable bool) error
}

var _ QCWorkspaceRestorer = (*CLIAdapter)(nil)

// TreeHasher is the narrow consumer-boundary surface used to bind a gatekeeper verdict to the
// exact trusted tree it tested. It is deliberately not part of Adapter so host-only fakes of
// Adapter stay source compatible; callers that need it fail closed when it is absent.
type TreeHasher interface {
	// WorktreeTreeSHA returns the Git tree object SHA of workspaceDir's current worktree content,
	// using the same staging semantics as a checkpoint commit without mutating the real index.
	WorktreeTreeSHA(ctx context.Context, workspaceDir string) (string, error)
	// CommitTreeSHA returns the Git tree object SHA recorded by commitSHA in workspaceDir.
	CommitTreeSHA(ctx context.Context, workspaceDir, commitSHA string) (string, error)
}

var _ TreeHasher = (*CLIAdapter)(nil)

// EphemeralTreeHasher is an optional TreeHasher extension that excludes ephemeral_writable_paths
// from the throwaway-index tree hash so gatekeeper verdict proofs match checkpoint commits.
type EphemeralTreeHasher interface {
	WorktreeTreeSHAExcluding(ctx context.Context, workspaceDir string, ephemeralGlobs []string) (string, error)
}

var _ EphemeralTreeHasher = (*CLIAdapter)(nil)
