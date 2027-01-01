package session

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var neutralForbiddenControlDirs = []string{".git", ".nib"}

// ValidateEphemeralWritablePathGrant validates a batch of ephemeral_writable_paths entries while
// applying the same path-safety rules as temporary writable_paths grants.
func ValidateEphemeralWritablePathGrant(paths []string) ([]string, error) {
	if len(paths) > MaxWritablePathGrants {
		return nil, fmt.Errorf("ephemeral_writable_paths accepts at most %d entries, got %d", MaxWritablePathGrants, len(paths))
	}
	return validateStaticWritableGlobs(paths, neutralForbiddenControlDirs, "ephemeral_writable_paths")
}

// ResolveWritablePathCandidate admits a concrete host write candidate through the independent
// persistent and ephemeral writable scopes. It fails closed on invalid grants, traversal,
// reserved control directories, candidates outside the workspace, and symlink components.
func ResolveWritablePathCandidate(
	workspaceRoot string,
	persistentGlobs, ephemeralGlobs []string,
	candidate string,
) (string, error) {
	return ResolveWritablePathCandidateWithControlDirs(
		workspaceRoot, persistentGlobs, ephemeralGlobs, candidate, neutralForbiddenControlDirs,
	)
}

// ResolveWritablePathCandidateWithControlDirs is ResolveWritablePathCandidate with an explicit
// reserved control-directory deny-list for product-specific control roots.
func ResolveWritablePathCandidateWithControlDirs(
	workspaceRoot string,
	persistentGlobs, ephemeralGlobs []string,
	candidate string,
	forbiddenControlDirs []string,
) (string, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return "", fmt.Errorf("%w: workspace root is required", os.ErrPermission)
	}
	rootAbs, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return "", fmt.Errorf("resolve workspace root: %w", err)
	}
	rootAbs = filepath.Clean(rootAbs)
	if _, err := validateStaticWritableGlobs(persistentGlobs, forbiddenControlDirs, "writable_paths"); err != nil {
		return "", fmt.Errorf("invalid persistent writable scope: %w", err)
	}
	if _, err := validateStaticWritableGlobs(ephemeralGlobs, forbiddenControlDirs, "ephemeral_writable_paths"); err != nil {
		return "", fmt.Errorf("invalid ephemeral writable scope: %w", err)
	}
	if strings.ContainsRune(candidate, 0) {
		return "", fmt.Errorf("%w: candidate must not contain NUL", os.ErrPermission)
	}
	for _, segment := range strings.Split(strings.ReplaceAll(candidate, `\`, "/"), "/") {
		if segment == ".." {
			return "", fmt.Errorf("%w: candidate %q contains parent traversal", os.ErrPermission, candidate)
		}
	}
	rel, artifact, ok := ResolvePathScope(candidate, PathScopeRoots{WorkspaceRoot: rootAbs})
	if !ok || artifact || rel == "" {
		return "", fmt.Errorf("%w: candidate %q is outside the workspace", os.ErrPermission, candidate)
	}
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("%w: candidate %q escapes the workspace", os.ErrPermission, candidate)
	}
	for _, segment := range strings.Split(rel, "/") {
		if matchesForbiddenControlDir(segment, forbiddenControlDirs) {
			return "", fmt.Errorf("%w: candidate %q targets a reserved control path", os.ErrPermission, candidate)
		}
	}
	allowed := persistentGlobs == nil ||
		PathWithinWritablePaths(persistentGlobs, rel) ||
		PathWithinWritablePaths(ephemeralGlobs, rel)
	if !allowed {
		return "", fmt.Errorf("%w: candidate %q is outside writable scopes", os.ErrPermission, candidate)
	}
	hostPath := filepath.Clean(filepath.Join(rootAbs, filepath.FromSlash(rel)))
	if err := rejectSymlinkComponents(rootAbs, hostPath); err != nil {
		return "", err
	}
	return hostPath, nil
}

func validateStaticWritableGlobs(globs, forbiddenControlDirs []string, label string) ([]string, error) {
	if len(globs) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(globs))
	seen := make(map[string]struct{}, len(globs))
	for index, raw := range globs {
		normalized, err := validateWritablePathGrantEntry(raw, forbiddenControlDirs)
		if err != nil {
			return nil, fmt.Errorf("%s[%d]: %w", label, index, err)
		}
		if _, duplicate := seen[normalized]; duplicate {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	return out, nil
}

func rejectSymlinkComponents(rootAbs, candidatePath string) error {
	rel, err := filepath.Rel(rootAbs, candidatePath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("%w: candidate %q escapes workspace root %q", os.ErrPermission, candidatePath, rootAbs)
	}
	current := rootAbs
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for index, part := range parts {
		current = filepath.Join(current, filepath.FromSlash(part))
		info, statErr := os.Lstat(current)
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("inspect candidate component %q: %w", current, statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: candidate component %q is a symlink", os.ErrPermission, current)
		}
		if index < len(parts)-1 && !info.IsDir() {
			return fmt.Errorf("%w: candidate component %q is not a directory", os.ErrPermission, current)
		}
	}
	return nil
}
