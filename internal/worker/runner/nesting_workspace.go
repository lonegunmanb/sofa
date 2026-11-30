package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lonegunmanb/sofa/internal/git"
)

// Directory names inside the per-attempt exec root for container_nesting runs. The trusted repo is
// the only directory that produces security verdicts or published commits and is never mounted into
// a container; the work workspace is the directory a privileged nested engine may corrupt.
const (
	trustedRepoDirName   = "trusted-repo"
	workWorkspaceDirName = "work-workspace"
	qcWorkspaceDirFormat = "qc-workspace-r%d"
)

// nestingRepoGit is the narrow git surface the trusted-repo dual-directory layout requires. It is
// implemented by *git.CLIAdapter and kept separate from git.Adapter so the Stage 4 host helpers
// (CloneShallowSnapshot, SyncWorktreeChanges) keep their existing signatures and semantics.
type nestingRepoGit interface {
	// CloneLocalIsolated clones srcRepoDir into dstDir with full current-branch history and
	// physically independent objects (no hardlinks, no alternates).
	CloneLocalIsolated(ctx context.Context, srcRepoDir, dstDir string) error
	// SyncWorktreeFiles mirrors srcWorktree into dstWorktree, deleting stale paths and skipping
	// the top-level `.git` and `.sofa` entries.
	SyncWorktreeFiles(ctx context.Context, srcWorktree, dstWorktree string) error
	// FastForwardWorktree moves repoDir onto srcRepoDir's HEAD.
	FastForwardWorktree(ctx context.Context, repoDir, srcRepoDir string) error
	// ResetHardClean discards every worktree and untracked change in repoDir.
	ResetHardClean(ctx context.Context, repoDir string) error
	// EnsureSofaExclude makes the clone ignore `/.sofa/`. Clones never inherit
	// `.git/info/exclude`, so without this the `git clean -fd` inside FastForwardWorktree and
	// ResetHardClean would delete the host artifact/import bookkeeping that lives in the work
	// workspace as untracked files.
	EnsureSofaExclude(ctx context.Context, workspaceDir string) error
}

// nestingRepoGitFor narrows a git.Adapter to the nesting surface, failing closed instead of
// silently degrading when an adapter cannot provide isolated clones.
func nestingRepoGitFor(adapter git.Adapter) (nestingRepoGit, error) {
	repoGit, ok := adapter.(nestingRepoGit)
	if !ok {
		return nil, fmt.Errorf("worker runner: git adapter %T cannot create the isolated trusted repo required by container_nesting", adapter)
	}
	return repoGit, nil
}

// nestingWorkspace owns the dual-directory isolation for one worker attempt.
//
//	ledgerDir (trusted-repo)  <- host-only; every verdict, checkpoint commit and publish happens here
//	workDir  (work-workspace) <- mounted as /workspace for Work and shared with the nesting sidecar
//
// The work directory is treated as hostile: a privileged inner container can rewrite or destroy it,
// so no security verdict is ever derived from it.
type nestingWorkspace struct {
	repoGit   nestingRepoGit
	execRoot  string
	ledgerDir string
	workDir   string
}

// newNestingWorkspace seeds the work workspace from the already prepared trusted repo.
func newNestingWorkspace(ctx context.Context, execRoot, ledgerDir string, adapter git.Adapter) (*nestingWorkspace, error) {
	repoGit, err := nestingRepoGitFor(adapter)
	if err != nil {
		return nil, err
	}
	n := &nestingWorkspace{
		repoGit:   repoGit,
		execRoot:  execRoot,
		ledgerDir: ledgerDir,
		workDir:   filepath.Join(execRoot, workWorkspaceDirName),
	}
	if err := n.repoGit.CloneLocalIsolated(ctx, n.ledgerDir, n.workDir); err != nil {
		return nil, fmt.Errorf("clone isolated work workspace: %w", err)
	}
	if err := n.repoGit.EnsureSofaExclude(ctx, n.workDir); err != nil {
		return nil, fmt.Errorf("exclude .sofa in work workspace: %w", err)
	}
	return n, nil
}

// WorkDir is the directory mounted into the Work container. It is nil-safe so callers can route
// every phase through the same helper without branching.
func (n *nestingWorkspace) WorkDir() string {
	if n == nil {
		return ""
	}
	return n.workDir
}

// LedgerDir is the trusted repo that owns every verdict and published commit.
func (n *nestingWorkspace) LedgerDir() string {
	if n == nil {
		return ""
	}
	return n.ledgerDir
}

// SyncWorktree mirrors the work worktree into the trusted repo. Every verdict and every checkpoint
// must be preceded by a sync so the trusted repo -- not the corruptible work directory -- is the
// state that gets judged and committed.
func (n *nestingWorkspace) SyncWorktree(ctx context.Context) error {
	if n == nil {
		return nil
	}
	if err := n.repoGit.SyncWorktreeFiles(ctx, n.workDir, n.ledgerDir); err != nil {
		return fmt.Errorf("sync work workspace into trusted repo: %w", err)
	}
	return nil
}

// Refresh fast-forwards the work workspace onto the trusted commit. Any failure means the work
// workspace can no longer be trusted to track the trusted repo, so it is rebuilt from scratch.
func (n *nestingWorkspace) Refresh(ctx context.Context) error {
	if n == nil {
		return nil
	}
	if err := n.repoGit.FastForwardWorktree(ctx, n.workDir, n.ledgerDir); err == nil {
		return nil
	}
	return n.Rebuild(ctx)
}

// Rebuild deletes and re-clones the work workspace from the trusted repo.
func (n *nestingWorkspace) Rebuild(ctx context.Context) error {
	if n == nil {
		return nil
	}
	if err := os.RemoveAll(n.workDir); err != nil {
		return fmt.Errorf("remove work workspace: %w", err)
	}
	if err := n.repoGit.CloneLocalIsolated(ctx, n.ledgerDir, n.workDir); err != nil {
		return fmt.Errorf("rebuild work workspace from trusted repo: %w", err)
	}
	if err := n.repoGit.EnsureSofaExclude(ctx, n.workDir); err != nil {
		return fmt.Errorf("exclude .sofa in rebuilt work workspace: %w", err)
	}
	return nil
}

// ResetToTrusted discards worktree changes in both directories. The mirrored unauthorized write
// lives in the trusted repo until this reset, so both sides must be rolled back.
//
// The trusted repo is reset to its own HEAD, which is the last trusted commit. The work directory
// is deliberately NOT reset to its own HEAD: a privileged nested engine can rewrite work HEAD to an
// arbitrary commit, so resetting there would restore attacker-chosen content and silently leave the
// two trees divergent. Refresh re-aligns work onto the trusted commit via fetch/reset/clean and
// falls back to a full rebuild when the work repository is unusable.
func (n *nestingWorkspace) ResetToTrusted(ctx context.Context) error {
	if n == nil {
		return nil
	}
	if err := n.repoGit.ResetHardClean(ctx, n.ledgerDir); err != nil {
		return fmt.Errorf("reset trusted repo: %w", err)
	}
	return n.Refresh(ctx)
}

// removeQCWorkspaceDir deletes a disposable per-round QC workspace. It is a package variable so a
// test can inject a failing removal: the removal runs as root in CI, where permission tricks cannot
// make os.RemoveAll fail, and reporting a failed cleanup is a contract of this slice rather than an
// implementation detail.
var removeQCWorkspaceDir = os.RemoveAll

// qcWorkspace is one disposable per-round QC copy. Gatekeepers and the read-only QC session run
// against it so their writes can never reach the trusted repo or the work workspace.
type qcWorkspace struct {
	dir string
}

// Dir returns the disposable QC directory, or fallback when nesting is inactive.
func (q *qcWorkspace) Dir(fallback string) string {
	if q == nil || q.dir == "" {
		return fallback
	}
	return q.dir
}

// Close removes the disposable QC directory.
func (q *qcWorkspace) Close() error {
	if q == nil || q.dir == "" {
		return nil
	}
	return removeQCWorkspaceDir(q.dir)
}

// PrepareQCRound builds a clean clone of the trusted repo topped up with the uncommitted work
// deltas, so QC audits exactly the candidate state without touching either source directory.
func (n *nestingWorkspace) PrepareQCRound(ctx context.Context, round int) (*qcWorkspace, error) {
	if n == nil {
		return nil, nil
	}
	dir := filepath.Join(n.execRoot, fmt.Sprintf(qcWorkspaceDirFormat, round))
	if err := os.RemoveAll(dir); err != nil {
		return nil, fmt.Errorf("clear QC round workspace: %w", err)
	}
	if err := n.repoGit.CloneLocalIsolated(ctx, n.ledgerDir, dir); err != nil {
		return nil, fmt.Errorf("clone QC round workspace: %w", err)
	}
	if err := n.repoGit.SyncWorktreeFiles(ctx, n.workDir, dir); err != nil {
		return nil, fmt.Errorf("seed QC round workspace with work deltas: %w", err)
	}
	if err := n.repoGit.EnsureSofaExclude(ctx, dir); err != nil {
		return nil, fmt.Errorf("exclude .sofa in QC round workspace: %w", err)
	}
	return &qcWorkspace{dir: dir}, nil
}

// nestingVolumeName derives the stable, collision-resistant runtime volume name that carries the
// nested engine's image store across Work rework rounds of a single node attempt.
func nestingVolumeName(req NodeExecutionRequest) string {
	seed := fmt.Sprintf("%s\x00%s\x00%d", req.RunID, req.NodeAddr, req.Epoch)
	sum := sha256.Sum256([]byte(seed))
	return "sofa-work-store-" + hex.EncodeToString(sum[:])[:12]
}
