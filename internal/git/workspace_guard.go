package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Pre-stage workspace guard limits. A checkpoint stages the whole worktree with `git add -A`, so a
// runaway build output or generated corpus turns one checkpoint into a multi-gigabyte commit/push
// that can never succeed. The limits are far above any legitimate source change but stop the two
// failure modes that dead-lock a session: a single huge file and a flood of small files.
const (
	// MaxStagedFileBytes is the largest single untracked/modified regular file a checkpoint accepts.
	MaxStagedFileBytes int64 = 50 << 20
	// MaxStagedFiles is the largest number of untracked/modified paths a checkpoint accepts.
	MaxStagedFiles = 5000

	maxReportedOversizedFiles = 10
	maxReportedTopDirectories = 5
	maxReportedSamplePaths    = 10
)

// OversizedWorkspaceFile names one workspace path that exceeds MaxStagedFileBytes.
type OversizedWorkspaceFile struct {
	Path string
	Size int64
}

// WorkspaceDirCount summarizes how many changed files live under one top-level directory.
type WorkspaceDirCount struct {
	Dir   string
	Files int
}

// WorkspaceLimitError reports a workspace that must not be staged. It implements
// RemediableWorkspaceFailure so the session gates can treat it as an Agent-fixable failure and grant
// the remediation grace budget instead of dead-locking on Gate 2.
type WorkspaceLimitError struct {
	// ChangedFiles is the number of untracked/modified paths observed.
	ChangedFiles int
	// FileLimit is the configured MaxStagedFiles limit.
	FileLimit int
	// MaxFileBytes is the configured MaxStagedFileBytes limit.
	MaxFileBytes int64
	// OversizedCount is the total number of regular files over MaxFileBytes.
	OversizedCount int
	// OversizedFiles lists the first maxReportedOversizedFiles offending paths.
	OversizedFiles []OversizedWorkspaceFile
	// TopDirectories summarizes the changed files by first path segment when the count is exceeded.
	TopDirectories []WorkspaceDirCount
	// SamplePaths lists sample changed paths when the count is exceeded.
	SamplePaths []string
}

// RemediableWorkspaceFailure marks the error as an Agent-fixable workspace problem.
func (e *WorkspaceLimitError) RemediableWorkspaceFailure() bool { return true }

// Error renders a deterministic, actionable description that names oversized paths and their sizes
// and summarizes an excessive file count together with the busiest directories.
func (e *WorkspaceLimitError) Error() string {
	if e == nil {
		return "workspace limit exceeded"
	}
	parts := make([]string, 0, 2)
	if e.OversizedCount > 0 {
		names := make([]string, 0, len(e.OversizedFiles))
		for _, f := range e.OversizedFiles {
			names = append(names, fmt.Sprintf("%q (%s)", f.Path, FormatBytes(f.Size)))
		}
		detail := strings.Join(names, ", ")
		if e.OversizedCount > len(e.OversizedFiles) {
			detail = fmt.Sprintf("%s, and %d more", detail, e.OversizedCount-len(e.OversizedFiles))
		}
		parts = append(parts, fmt.Sprintf(
			"%d untracked/modified file(s) exceed the %s per-file limit: %s. Delete them or add ignore rules with sofa_gitignore.",
			e.OversizedCount, FormatBytes(e.MaxFileBytes), detail))
	}
	if e.FileLimit > 0 && e.ChangedFiles > e.FileLimit {
		summary := ""
		if len(e.TopDirectories) > 0 {
			buckets := make([]string, 0, len(e.TopDirectories))
			for _, d := range e.TopDirectories {
				buckets = append(buckets, fmt.Sprintf("%s (%d files)", d.Dir, d.Files))
			}
			summary = "; top directories: " + strings.Join(buckets, ", ")
		}
		samples := ""
		if len(e.SamplePaths) > 0 {
			samples = "; sample paths: " + strings.Join(e.SamplePaths, ", ")
		}
		parts = append(parts, fmt.Sprintf(
			"%d untracked/modified files exceed the %d file limit%s%s. Remove generated output or add ignore rules with sofa_gitignore.",
			e.ChangedFiles, e.FileLimit, summary, samples))
	}
	if len(parts) == 0 {
		return "workspace limit exceeded"
	}
	return "workspace guard rejected staging: " + strings.Join(parts, " ")
}

// remediableWorkspaceFailure is implemented by errors the Agent can fix from inside the workspace
// (for example by deleting generated output or adding an ignore rule), as opposed to host-side
// failures such as a rejected `git push` that retrying can never resolve.
type remediableWorkspaceFailure interface {
	RemediableWorkspaceFailure() bool
}

// IsRemediableWorkspaceFailure reports whether err is an Agent-fixable workspace problem. The
// session gates use it to decide between granting the remediation grace budget and escalating to the
// human operator.
func IsRemediableWorkspaceFailure(err error) bool {
	var remediable remediableWorkspaceFailure
	if !errors.As(err, &remediable) {
		return false
	}
	return remediable.RemediableWorkspaceFailure()
}

// FormatBytes renders a byte count with a binary unit suffix.
func FormatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// WorkspaceLimiter is the narrow pre-stage guard surface consumed by checkpoint, worker-runner, and
// session boundary code. It is deliberately separate from Adapter so host-only fakes stay untouched.
type WorkspaceLimiter interface {
	// ValidateWorkspaceLimits rejects a worktree with a single untracked/modified file over
	// MaxStagedFileBytes or more than MaxStagedFiles untracked/modified files.
	ValidateWorkspaceLimits(ctx context.Context, workspaceDir string) error
}

var _ WorkspaceLimiter = (*CLIAdapter)(nil)
var _ EphemeralWorkspaceLimiter = (*CLIAdapter)(nil)

// ValidateWorkspaceLimits implements WorkspaceLimiter.
//
// The check reads `git status --porcelain=v1 -z -uall` without `--ignored`, so `.gitignore`d build
// and test caches are never counted. Deleted paths are skipped, symlinks are never followed (a
// symlink to /dev/zero must not report an infinite size), and directories are ignored because
// porcelain status reports files only.
func (a *CLIAdapter) ValidateWorkspaceLimits(ctx context.Context, workspaceDir string) error {
	return a.validateWorkspaceLimits(ctx, workspaceDir, nil)
}

// ValidateWorkspaceLimitsExcluding implements EphemeralWorkspaceLimiter. Unsafe ephemeral globs
// fail closed rather than silently widening the pre-stage limits.
func (a *CLIAdapter) ValidateWorkspaceLimitsExcluding(ctx context.Context, workspaceDir string, ephemeralGlobs []string) error {
	safeGlobs, err := validateSafeEphemeralGlobs(ephemeralGlobs)
	if err != nil {
		return err
	}
	return a.validateWorkspaceLimits(ctx, workspaceDir, safeGlobs)
}

func (a *CLIAdapter) validateWorkspaceLimits(ctx context.Context, workspaceDir string, ephemeralGlobs []string) error {
	if strings.TrimSpace(workspaceDir) == "" {
		return errors.New("workspace directory is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	changed, err := a.StatusPaths(ctx, workspaceDir)
	if err != nil {
		// Not a git worktree (or git is unavailable): there is nothing to enumerate here, and the
		// caller's own git operation surfaces the real error with better context.
		return nil //nolint:nilerr // best-effort guard: the caller's git operation reports the real error
	}
	changed = filterChangedPathsExcludingEphemeral(changed, ephemeralGlobs)

	// The untracked/modified set is filtered to the paths a checkpoint would actually stage: the
	// `.sofa` host bookkeeping root is excluded on the host and `.git` never appears in status.
	staged := make([]ChangedPath, 0, len(changed))
	for _, change := range changed {
		if change.Path == "" || guardedWorkspaceSkipPath(change.Path) {
			continue
		}
		staged = append(staged, change)
	}

	if len(staged) > MaxStagedFiles {
		return &WorkspaceLimitError{
			ChangedFiles:   len(staged),
			FileLimit:      MaxStagedFiles,
			MaxFileBytes:   MaxStagedFileBytes,
			TopDirectories: summarizeWorkspaceDirectories(staged),
			SamplePaths:    sampleWorkspacePaths(staged),
		}
	}

	var oversized []OversizedWorkspaceFile
	oversizedCount := 0
	for _, change := range staged {
		full := filepath.Join(workspaceDir, filepath.FromSlash(change.Path))
		info, statErr := os.Lstat(full)
		if statErr != nil {
			if errors.Is(statErr, fs.ErrNotExist) {
				// Deleted by the Agent: nothing is staged for this path.
				continue
			}
			return fmt.Errorf("git workspace guard: stat %q: %w", change.Path, statErr)
		}
		if info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		if info.Size() <= MaxStagedFileBytes {
			continue
		}
		oversizedCount++
		if len(oversized) < maxReportedOversizedFiles {
			oversized = append(oversized, OversizedWorkspaceFile{Path: change.Path, Size: info.Size()})
		}
	}
	if oversizedCount > 0 {
		return &WorkspaceLimitError{
			ChangedFiles:   len(staged),
			FileLimit:      MaxStagedFiles,
			MaxFileBytes:   MaxStagedFileBytes,
			OversizedCount: oversizedCount,
			OversizedFiles: oversized,
		}
	}
	return nil
}

// guardedWorkspaceSkipPath reports whether a changed path belongs to host bookkeeping that is never
// staged or mirrored (`.git`/`.sofa` first segment).
func guardedWorkspaceSkipPath(rel string) bool {
	first, _, _ := strings.Cut(rel, "/")
	switch first {
	case ".git", ".sofa":
		return true
	default:
		return false
	}
}

// summarizeWorkspaceDirectories groups changed paths by first directory segment, busiest first.
func summarizeWorkspaceDirectories(changed []ChangedPath) []WorkspaceDirCount {
	counts := make(map[string]int, len(changed))
	for _, change := range changed {
		dir := path.Dir(change.Path)
		if dir == "." {
			dir = "(root)"
		}
		counts[dir]++
	}
	out := make([]WorkspaceDirCount, 0, len(counts))
	for dir, n := range counts {
		out = append(out, WorkspaceDirCount{Dir: dir, Files: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Files != out[j].Files {
			return out[i].Files > out[j].Files
		}
		return out[i].Dir < out[j].Dir
	})
	if len(out) > maxReportedTopDirectories {
		out = out[:maxReportedTopDirectories]
	}
	return out
}

// sampleWorkspacePaths returns up to maxReportedSamplePaths deterministic example paths.
func sampleWorkspacePaths(changed []ChangedPath) []string {
	paths := make([]string, 0, len(changed))
	for _, change := range changed {
		paths = append(paths, change.Path)
	}
	sort.Strings(paths)
	if len(paths) > maxReportedSamplePaths {
		paths = paths[:maxReportedSamplePaths]
	}
	return paths
}
