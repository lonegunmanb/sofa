package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"sync"
)

const (
	// GitignoreFileName is the only workspace file the gitignore host tool may touch.
	GitignoreFileName = ".gitignore"

	// GitignoreActionRead returns the current file without mutating it.
	GitignoreActionRead = "read"
	// GitignoreActionAdd appends patterns that are not already present.
	GitignoreActionAdd = "add"
	// GitignoreActionRemove deletes exact pattern lines.
	GitignoreActionRemove = "remove"

	// maxGitignoreBytes bounds how much of a .gitignore the host is willing to read; a file that
	// large is not a real ignore list and is rejected instead of loaded into memory.
	maxGitignoreBytes       = 8 << 20
	maxGitignorePatterns    = 256
	maxGitignorePatternLen  = 512
	maxTrackedIgnoreMatches = 20
)

// GitignoreReadResult is the host-side view of a workspace .gitignore.
type GitignoreReadResult struct {
	Path     string   `json:"path"`
	Content  string   `json:"content"`
	Patterns []string `json:"patterns"`
	Trusted  bool     `json:"trusted"`
}

// GitignoreUpdateResult describes one add/remove mutation and its warnings.
type GitignoreUpdateResult struct {
	Path     string   `json:"path"`
	Action   string   `json:"action"`
	Added    []string `json:"added,omitempty"`
	Removed  []string `json:"removed,omitempty"`
	Skipped  []string `json:"skipped,omitempty"`
	Patterns []string `json:"patterns"`
	Warnings []string `json:"warnings,omitempty"`
	SHA256   string   `json:"sha256"`
	Trusted  bool     `json:"trusted"`
}

// hostGitignoreTrust records the SHA-256 of every .gitignore the host itself wrote. The registry is
// process memory only: it is never persisted, so a restarted epoch falls back to "not trusted" and
// re-checks writable_paths until the Agent calls sofa_gitignore again.
var hostGitignoreTrust = struct {
	mu      sync.Mutex
	digests map[string]struct{}
}{digests: make(map[string]struct{})}

func recordHostGitignoreDigest(digest string) {
	if digest == "" {
		return
	}
	hostGitignoreTrust.mu.Lock()
	hostGitignoreTrust.digests[digest] = struct{}{}
	hostGitignoreTrust.mu.Unlock()
}

func hostWroteGitignoreDigest(digest string) bool {
	if digest == "" {
		return false
	}
	hostGitignoreTrust.mu.Lock()
	_, ok := hostGitignoreTrust.digests[digest]
	hostGitignoreTrust.mu.Unlock()
	return ok
}

// resetHostGitignoreTrustForTests clears the host-memory trust registry.
func resetHostGitignoreTrustForTests() {
	hostGitignoreTrust.mu.Lock()
	hostGitignoreTrust.digests = make(map[string]struct{})
	hostGitignoreTrust.mu.Unlock()
}

// GitignoreTrusted reports whether the on-disk .gitignore of workspaceDir is byte-for-byte the file a
// host tool last wrote. A missing file, a symlink, an unreadable file, or any direct Agent edit
// (bash/edit/chmod) hashes differently and is therefore not trusted.
func GitignoreTrusted(workspaceDir string) bool {
	content, err := readGitignoreFile(workspaceDir)
	if err != nil {
		return false
	}
	return hostWroteGitignoreDigest(gitignoreDigest(content))
}

// FilterTrustedGitignore removes ".gitignore" from unauthorized paths only when the workspace file
// still matches a host-written digest.
func FilterTrustedGitignore(unauth []string, workspaceDir string) []string {
	if len(unauth) == 0 {
		return unauth
	}
	hasGitignore := false
	for _, rel := range unauth {
		if rel == GitignoreFileName {
			hasGitignore = true
			break
		}
	}
	if !hasGitignore || !GitignoreTrusted(workspaceDir) {
		return unauth
	}
	filtered := make([]string, 0, len(unauth)-1)
	for _, rel := range unauth {
		if rel == GitignoreFileName {
			continue
		}
		filtered = append(filtered, rel)
	}
	return filtered
}

// ReadGitignore returns the current .gitignore content and effective pattern lines.
func (a *CLIAdapter) ReadGitignore(ctx context.Context, workspaceDir string) (GitignoreReadResult, error) {
	_ = ctx
	content, err := readGitignoreFile(workspaceDir)
	if err != nil {
		return GitignoreReadResult{}, err
	}
	return GitignoreReadResult{
		Path:     GitignoreFileName,
		Content:  string(content),
		Patterns: gitignorePatterns(content),
		Trusted:  hostWroteGitignoreDigest(gitignoreDigest(content)),
	}, nil
}

// UpdateGitignore performs an add/remove mutation, preserving every existing rule and comment, then
// records the SHA-256 of the exact bytes the host wrote.
func (a *CLIAdapter) UpdateGitignore(ctx context.Context, workspaceDir, action string, patterns []string) (GitignoreUpdateResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return GitignoreUpdateResult{}, err
	}
	clean, err := normalizeGitignorePatterns(patterns)
	if err != nil {
		return GitignoreUpdateResult{}, err
	}

	content, err := readGitignoreFile(workspaceDir)
	if errors.Is(err, fs.ErrNotExist) {
		content = nil
		err = nil
	}
	if err != nil {
		return GitignoreUpdateResult{}, err
	}

	result := GitignoreUpdateResult{Path: GitignoreFileName, Action: action}
	switch action {
	case GitignoreActionAdd:
		updated, added, skipped := addGitignorePatterns(content, clean)
		result.Added = added
		result.Skipped = skipped
		content = updated
	case GitignoreActionRemove:
		updated, removed := removeGitignorePatterns(content, clean)
		result.Removed = removed
		content = updated
	default:
		return GitignoreUpdateResult{}, fmt.Errorf("unsupported gitignore action %q", action)
	}

	// Tracked files that already matched before the change are pre-existing noise; only the delta
	// caused by this call is worth warning about.
	before := map[string]struct{}{}
	if action == GitignoreActionAdd && len(result.Added) > 0 {
		for _, rel := range a.gitignoreTrackedMatches(ctx, workspaceDir) {
			before[rel] = struct{}{}
		}
	}

	previousMode, statErr := gitignoreMode(workspaceDir)
	if statErr != nil {
		return GitignoreUpdateResult{}, statErr
	}
	if err := writeGitignoreFile(workspaceDir, content, previousMode); err != nil {
		return GitignoreUpdateResult{}, err
	}
	digest := gitignoreDigest(content)
	recordHostGitignoreDigest(digest)
	result.SHA256 = digest
	result.Trusted = true
	result.Patterns = gitignorePatterns(content)

	if action == GitignoreActionAdd && len(result.Added) > 0 {
		newMatches := make([]string, 0, len(result.Added))
		for _, rel := range a.gitignoreTrackedMatches(ctx, workspaceDir) {
			if _, seen := before[rel]; seen {
				continue
			}
			newMatches = append(newMatches, rel)
		}
		result.Warnings = gitignoreTrackedWarnings(result.Added, newMatches)
	}
	return result, nil
}

// gitignoreTrackedWarnings renders at most maxReportedGitignoreWarnings warning lines.
func gitignoreTrackedWarnings(added, matches []string) []string {
	if len(matches) == 0 {
		return nil
	}
	sample := matches
	if len(sample) > maxTrackedIgnoreMatches {
		sample = sample[:maxTrackedIgnoreMatches]
	}
	warning := fmt.Sprintf(
		"gitignore pattern(s) [%s] also match %d tracked file(s); Git keeps tracking those files until they are removed from the index: %s",
		strings.Join(added, ", "), len(matches), strings.Join(sample, ", "))
	if len(matches) > len(sample) {
		warning += fmt.Sprintf(" (and %d more)", len(matches)-len(sample))
	}
	return []string{warning}
}

// gitignoreTrackedMatches lists tracked files that are currently ignored. It is best effort: an
// older Git or a repository without an index simply yields no warnings.
func (a *CLIAdapter) gitignoreTrackedMatches(ctx context.Context, workspaceDir string) []string {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil
		}
	}
	stdout, _, _, err := a.runGit(ctx, workspaceDir, nil, nil,
		"-c", "core.quotepath=false", "ls-files", "-i", "-c", "--exclude-standard", "-z")
	if err != nil {
		return nil
	}
	var matches []string
	for _, rel := range strings.Split(stdout, "\x00") {
		if rel == "" {
			continue
		}
		matches = append(matches, rel)
		if len(matches) > 10*maxTrackedIgnoreMatches {
			break
		}
	}
	return matches
}

// readGitignoreFile reads the workspace .gitignore through an os.Root and rejects symlinks,
// non-regular files, and oversized content.
func readGitignoreFile(workspaceDir string) ([]byte, error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return nil, errors.New("workspace directory is required")
	}
	root, err := os.OpenRoot(workspaceDir)
	if err != nil {
		return nil, fmt.Errorf("gitignore: open workspace %q: %w", workspaceDir, err)
	}
	defer func() { _ = root.Close() }()

	info, err := root.Lstat(GitignoreFileName)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fs.ErrNotExist
		}
		return nil, fmt.Errorf("gitignore: stat %s: %w", GitignoreFileName, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, errors.New("gitignore: .gitignore must not be a symlink")
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("gitignore: .gitignore must be a regular file")
	}
	if info.Size() > maxGitignoreBytes {
		return nil, fmt.Errorf("gitignore: .gitignore exceeds the %s limit", FormatBytes(maxGitignoreBytes))
	}

	f, err := root.Open(GitignoreFileName)
	if err != nil {
		return nil, fmt.Errorf("gitignore: open %s: %w", GitignoreFileName, err)
	}
	defer func() { _ = f.Close() }()
	content, err := io.ReadAll(io.LimitReader(f, maxGitignoreBytes+1))
	if err != nil {
		return nil, fmt.Errorf("gitignore: read %s: %w", GitignoreFileName, err)
	}
	if len(content) > maxGitignoreBytes {
		return nil, fmt.Errorf("gitignore: .gitignore exceeds the %s limit", FormatBytes(maxGitignoreBytes))
	}
	return content, nil
}

// gitignoreMode returns the mode to preserve for a rewrite. A missing file keeps 0644.
func gitignoreMode(workspaceDir string) (fs.FileMode, error) {
	root, err := os.OpenRoot(workspaceDir)
	if err != nil {
		return 0, fmt.Errorf("gitignore: open workspace %q: %w", workspaceDir, err)
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(GitignoreFileName)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0o644, nil
		}
		return 0, fmt.Errorf("gitignore: stat %s: %w", GitignoreFileName, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return 0, errors.New("gitignore: .gitignore must not be a symlink")
	}
	return info.Mode().Perm(), nil
}

func writeGitignoreFile(workspaceDir string, content []byte, mode fs.FileMode) error {
	root, err := os.OpenRoot(workspaceDir)
	if err != nil {
		return fmt.Errorf("gitignore: open workspace %q: %w", workspaceDir, err)
	}
	defer func() { _ = root.Close() }()

	tmpName := GitignoreFileName + ".sofa.tmp"
	if err := root.Remove(tmpName); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("gitignore: clear temporary file: %w", err)
	}
	f, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return fmt.Errorf("gitignore: create temporary file: %w", err)
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		_ = root.Remove(tmpName)
		return fmt.Errorf("gitignore: write temporary file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = root.Remove(tmpName)
		return fmt.Errorf("gitignore: close temporary file: %w", err)
	}
	if err := root.Rename(tmpName, GitignoreFileName); err != nil {
		_ = root.Remove(tmpName)
		return fmt.Errorf("gitignore: replace %s: %w", GitignoreFileName, err)
	}
	return nil
}

// normalizeGitignorePatterns validates Agent-supplied patterns and de-duplicates them in order.
func normalizeGitignorePatterns(patterns []string) ([]string, error) {
	if len(patterns) == 0 {
		return nil, errors.New("gitignore patterns are required")
	}
	if len(patterns) > maxGitignorePatterns {
		return nil, fmt.Errorf("gitignore accepts at most %d patterns per call", maxGitignorePatterns)
	}
	seen := make(map[string]struct{}, len(patterns))
	out := make([]string, 0, len(patterns))
	for _, raw := range patterns {
		pattern := strings.TrimRight(raw, " \t")
		if strings.TrimSpace(pattern) == "" {
			return nil, errors.New("gitignore pattern must not be blank")
		}
		if len(pattern) > maxGitignorePatternLen {
			return nil, fmt.Errorf("gitignore pattern exceeds %d bytes", maxGitignorePatternLen)
		}
		if strings.ContainsAny(pattern, "\n\r\x00") {
			return nil, errors.New("gitignore pattern must not contain newlines or NUL bytes")
		}
		if strings.HasPrefix(pattern, "#") {
			return nil, fmt.Errorf("gitignore pattern %q must not start with '#' (that is a comment)", pattern)
		}
		if _, dup := seen[pattern]; dup {
			continue
		}
		seen[pattern] = struct{}{}
		out = append(out, pattern)
	}
	return out, nil
}

// gitignorePatterns extracts non-blank, non-comment pattern lines.
func gitignorePatterns(content []byte) []string {
	patterns := make([]string, 0)
	for _, line := range strings.Split(string(content), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		patterns = append(patterns, trimmed)
	}
	return patterns
}

// addGitignorePatterns appends missing patterns, preserving every existing line byte-for-byte and
// ensuring the file ends with exactly one newline.
func addGitignorePatterns(content []byte, patterns []string) ([]byte, []string, []string) {
	existing := make(map[string]struct{})
	for _, pattern := range gitignorePatterns(content) {
		existing[pattern] = struct{}{}
	}
	added := make([]string, 0, len(patterns))
	skipped := make([]string, 0)
	for _, pattern := range patterns {
		if _, dup := existing[pattern]; dup {
			skipped = append(skipped, pattern)
			continue
		}
		existing[pattern] = struct{}{}
		added = append(added, pattern)
	}
	if len(added) == 0 {
		return content, added, skipped
	}
	updated := content
	if len(updated) > 0 && updated[len(updated)-1] != '\n' {
		updated = append(updated, '\n')
	}
	updated = append(updated, []byte(strings.Join(added, "\n"))...)
	updated = append(updated, '\n')
	return updated, added, skipped
}

// removeGitignorePatterns deletes lines whose trimmed content exactly matches one of patterns.
func removeGitignorePatterns(content []byte, patterns []string) ([]byte, []string) {
	if len(content) == 0 {
		return content, nil
	}
	remove := make(map[string]struct{}, len(patterns))
	for _, pattern := range patterns {
		remove[pattern] = struct{}{}
	}
	lines := strings.Split(string(content), "\n")
	kept := make([]string, 0, len(lines))
	removed := make([]string, 0)
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if _, ok := remove[trimmed]; ok {
			removed = append(removed, trimmed)
			continue
		}
		kept = append(kept, line)
	}
	if len(removed) == 0 {
		return content, nil
	}
	return []byte(strings.Join(kept, "\n")), removed
}

func gitignoreDigest(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}
