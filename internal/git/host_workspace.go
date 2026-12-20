package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// SofaExcludePattern is the standalone line written into <workspace>/.git/info/exclude so that
// .sofa/** can never be staged by "git add -A" (or even "git add -f .sofa/...").
const SofaExcludePattern = "/.sofa/"

// hostSyncForbiddenRoots are path segments that SyncWorktreeChanges never copies into the QC clone.
var hostSyncForbiddenRoots = map[string]struct{}{
	".git":  {},
	".sofa": {},
}

// EnsureSofaExclude idempotently ensures <workspaceDir>/.git/info/exclude contains
// SofaExcludePattern as a standalone line. Existing lines are preserved, CRLF endings are
// normalised to LF, duplicate patterns are not added, and a symlinked .git, .git/info, or
// .git/info/exclude is rejected. The file is written atomically (temp file + rename) with mode
// 0644. .gitignore is never touched.
func (a *CLIAdapter) EnsureSofaExclude(ctx context.Context, workspaceDir string) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if strings.TrimSpace(workspaceDir) == "" {
		return errors.New("sofa exclude: workspace directory is required")
	}
	gitDir := filepath.Join(filepath.Clean(workspaceDir), ".git")
	if err := rejectSymlinkPath(gitDir, ".git"); err != nil {
		return err
	}
	infoDir := filepath.Join(gitDir, "info")
	if err := rejectSymlinkPath(infoDir, ".git/info"); err != nil {
		return err
	}
	if err := os.MkdirAll(infoDir, 0o755); err != nil { //nolint:gosec // G301: .git metadata must be traversable by sandbox git processes
		return fmt.Errorf("sofa exclude: create %q: %w", infoDir, err)
	}
	if err := rejectSymlinkPath(infoDir, ".git/info"); err != nil {
		return err
	}
	excludePath := filepath.Join(infoDir, "exclude")
	if err := rejectSymlinkPath(excludePath, ".git/info/exclude"); err != nil {
		return err
	}

	existing, err := os.ReadFile(excludePath) //nolint:gosec // G304: excludePath is symlink-checked under the supplied workspace
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("sofa exclude: read %q: %w", excludePath, err)
	}
	lines := splitExcludeLines(string(existing))
	for _, line := range lines {
		if line == SofaExcludePattern {
			return nil
		}
	}
	lines = append(lines, SofaExcludePattern)
	content := strings.Join(lines, "\n") + "\n"

	tmp, err := os.CreateTemp(infoDir, "exclude-*.tmp")
	if err != nil {
		return fmt.Errorf("sofa exclude: create temp file in %q: %w", infoDir, err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sofa exclude: write %q: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("sofa exclude: close %q: %w", tmpName, err)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil { //nolint:gosec // G302: .git/info/exclude is deliberately 0644 git metadata per contract
		return fmt.Errorf("sofa exclude: chmod %q: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, excludePath); err != nil {
		return fmt.Errorf("sofa exclude: rename %q: %w", excludePath, err)
	}
	return nil
}

func rejectSymlinkPath(p, label string) error {
	info, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("sofa exclude: stat %q: %w", p, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("sofa exclude: %s %q must not be a symlink", label, p)
	}
	return nil
}

func splitExcludeLines(raw string) []string {
	normalised := strings.ReplaceAll(raw, "\r\n", "\n")
	normalised = strings.TrimRight(normalised, "\n")
	if normalised == "" {
		return nil
	}
	return strings.Split(normalised, "\n")
}

// CloneShallowSnapshot creates a depth-1, non-local clone of srcWorkspaceDir at destDir.
//
// It runs "git clone --depth=1 --no-local file://<abs-src> <destDir>" and then asserts
// <destDir>/.git/shallow exists. destDir must not exist or must be an empty directory.
// --no-local guarantees no object hardlinks into the source repository.
func (a *CLIAdapter) CloneShallowSnapshot(ctx context.Context, srcWorkspaceDir, destDir string) error {
	if strings.TrimSpace(srcWorkspaceDir) == "" {
		return errors.New("git shallow clone: source workspace directory is required")
	}
	if strings.TrimSpace(destDir) == "" {
		return errors.New("git shallow clone: destination directory is required")
	}
	srcAbs, err := filepath.Abs(srcWorkspaceDir)
	if err != nil {
		return fmt.Errorf("git shallow clone: resolve source %q: %w", srcWorkspaceDir, err)
	}
	if err := ensureDirEmptyOrAbsent(destDir); err != nil {
		return err
	}

	fileURL := fileURLForPath(srcAbs)
	if _, _, _, err := a.runGit(ctx, "", nil, nil, "clone", "--depth=1", "--no-local", fileURL, destDir); err != nil {
		return fmt.Errorf("git shallow clone: %w", err)
	}
	if _, statErr := os.Stat(filepath.Join(destDir, ".git", "shallow")); statErr != nil {
		return fmt.Errorf("git shallow clone: %q is not a shallow clone (missing .git/shallow); --depth=1 was not honoured", destDir)
	}
	return nil
}

func ensureDirEmptyOrAbsent(destDir string) error {
	entries, err := os.ReadDir(destDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("git shallow clone: destination %q must not exist or must be empty", destDir)
	}
	if len(entries) > 0 {
		return fmt.Errorf("git shallow clone: destination %q must not exist or must be empty", destDir)
	}
	return nil
}

// fileURLForPath converts an absolute filesystem path into a file:// URL, producing
// file:///home/u/ws on Unix and file:///C:/ws on Windows.
//
// Each path segment is percent-escaped so URL-sensitive characters (a literal "%", "#", "?" or
// space) survive the URL round trip: git decodes percent escapes in file:// URLs, so an unescaped
// "%41" in a real directory name would otherwise resolve to "A" and break the clone.
func fileURLForPath(abs string) string {
	slash := filepath.ToSlash(abs)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	segments := strings.Split(slash, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return "file://" + strings.Join(segments, "/")
}

// SyncWorktreeChanges copies the uncommitted add/modify/delete set reported by
// StatusPaths(ctx, srcDir) into destDir. Paths whose first segment is ".git" or ".sofa" are
// skipped, so .sofa is never copied. Modified/added/untracked regular files are copied with the
// source permission bits; deletions remove the path inside destDir with strict containment.
func (a *CLIAdapter) SyncWorktreeChanges(ctx context.Context, srcDir, destDir string) error {
	if strings.TrimSpace(srcDir) == "" || strings.TrimSpace(destDir) == "" {
		return errors.New("git worktree sync: source and destination directories are required")
	}
	srcAbs, err := filepath.Abs(srcDir)
	if err != nil {
		return fmt.Errorf("git worktree sync: resolve source %q: %w", srcDir, err)
	}
	if _, statErr := os.Stat(srcAbs); statErr != nil {
		return fmt.Errorf("git worktree sync: source workspace %q does not exist", srcDir)
	}

	changed, err := a.StatusPaths(ctx, srcAbs)
	if err != nil {
		return err
	}

	destRoot, err := os.OpenRoot(destDir)
	if err != nil {
		return fmt.Errorf("git worktree sync: open destination %q: %w", destDir, err)
	}
	defer func() { _ = destRoot.Close() }()

	for _, change := range changed {
		if change.OldPath != "" {
			if err := removeSyncedPath(destRoot, change.OldPath); err != nil {
				return err
			}
		}
		if err := copySyncedPath(srcAbs, destRoot, change.Path); err != nil {
			return err
		}
	}
	return nil
}

// removeSyncedPath removes rel inside destRoot, skipping .git/.sofa paths.
func removeSyncedPath(destRoot *os.Root, raw string) error {
	rel, err := syncRelPath(raw)
	if err != nil {
		return err
	}
	if rel == "" {
		return nil
	}
	if err := removePathInRoot(destRoot, rel); err != nil {
		return fmt.Errorf("git worktree sync: remove %q: %w", raw, err)
	}
	pruneEmptyParentsInRoot(destRoot, path.Dir(rel))
	return nil
}

// copySyncedPath copies a modified/added/untracked regular file into destRoot, skipping .git/.sofa.
func copySyncedPath(srcAbs string, destRoot *os.Root, raw string) error {
	rel, err := syncRelPath(raw)
	if err != nil {
		return err
	}
	if rel == "" {
		return nil
	}
	srcPath := filepath.Join(srcAbs, filepath.FromSlash(rel))
	if err := ensureContained(srcAbs, srcPath); err != nil {
		return fmt.Errorf("git worktree sync: path %q escapes the workspace", raw)
	}
	info, err := os.Lstat(srcPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// Deleted by the agent; remove the counterpart in the clone.
			return removeSyncedPath(destRoot, raw)
		}
		return fmt.Errorf("git worktree sync: stat %q: %w", raw, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("git worktree sync: source path %q is a symlink", raw)
	}
	if info.IsDir() {
		// "status -uall" reports files, never directories; nothing to copy.
		return nil
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("git worktree sync: source path %q is not a regular file", raw)
	}

	perms := info.Mode().Perm()
	if dir := path.Dir(rel); dir != "." {
		if err := destRoot.MkdirAll(filepath.FromSlash(dir), 0o755); err != nil {
			return fmt.Errorf("git worktree sync: create %q: %w", dir, err)
		}
	}
	if err := copyFileIntoRoot(srcPath, destRoot, rel); err != nil {
		return err
	}
	if err := destRoot.Chmod(filepath.FromSlash(rel), perms); err != nil {
		return fmt.Errorf("git worktree sync: chmod %q: %w", rel, err)
	}
	return nil
}

func copyFileIntoRoot(srcPath string, destRoot *os.Root, rel string) error {
	src, err := os.Open(srcPath) //nolint:gosec // G304: srcPath is a vetted worktree source path within the sync root
	if err != nil {
		return fmt.Errorf("git worktree sync: open %q: %w", srcPath, err)
	}
	defer func() { _ = src.Close() }()

	dst, err := destRoot.OpenFile(filepath.FromSlash(rel), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("git worktree sync: open destination %q: %w", rel, err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return fmt.Errorf("git worktree sync: copy %q: %w", rel, err)
	}
	if err := dst.Close(); err != nil {
		return fmt.Errorf("git worktree sync: close %q: %w", rel, err)
	}
	return nil
}

// syncRelPath normalises a git-visible path and returns "" for paths that must never be synced
// (.git/.sofa first segment, empty result).
func syncRelPath(raw string) (string, error) {
	cleaned := cleanRelPOSIXPath(raw)
	if cleaned == "" {
		return "", nil
	}
	if strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("git worktree sync: path %q escapes the workspace", raw)
	}
	first, _, _ := strings.Cut(cleaned, "/")
	if _, forbidden := hostSyncForbiddenRoots[first]; forbidden {
		return "", nil
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".." || seg == "." {
			return "", fmt.Errorf("git worktree sync: path %q escapes the workspace", raw)
		}
	}
	return cleaned, nil
}

// ensureContained reports an error when target is not inside root.
func ensureContained(root, target string) error {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("%q is outside %q", target, root)
	}
	return nil
}
