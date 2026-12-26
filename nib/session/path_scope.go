package session

import (
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode"
)

const (
	qcDefaultWorkspaceRoot              = "/workspace"
	qcDefaultArtifactsRoot              = "/.sofa/artifacts"
	qcCanonicalArtifactsRoot            = "/.sofa/rw/artifacts"
	qcRelativeArtifactsPrefix           = ".sofa/artifacts/"
	qcRelativeArtifactsDirName          = ".sofa/artifacts"
	qcRelativeCanonicalArtifactsPrefix  = ".sofa/rw/artifacts/"
	qcRelativeCanonicalArtifactsDirName = ".sofa/rw/artifacts"

	// QCCanonicalArtifactsTarget is the root-independent canonical repair target recorded for
	// QC issues whose reported path resolves under the declared artifacts root.
	QCCanonicalArtifactsTarget = qcRelativeArtifactsDirName

	// MaxWritablePathGrants is the maximum number of temporary writable path grants accepted for
	// a single node execution (Issue #167).
	MaxWritablePathGrants = 32
	// MaxWritablePathEntryBytes is the maximum normalized byte length of one writable path entry.
	MaxWritablePathEntryBytes = 512
)

var (
	qcPathLineSuffixPattern = regexp.MustCompile(`:\d+(?::\d+)?(?:-\d+)?$`)
	windowsAbsPathPattern   = regexp.MustCompile(`^[A-Za-z]:/`)
	windowsDrivePathPattern = regexp.MustCompile(`^[A-Za-z]:`)
)

// PathScopeRoots identifies the absolute workspace and artifacts roots reported QC paths may
// reference. Empty fields fall back to the standard container mount roots (/workspace and
// /.sofa/artifacts); the canonical dual-root artifacts root (/.sofa/rw/artifacts) is always
// recognized.
type PathScopeRoots struct {
	WorkspaceRoot string
	ArtifactsRoot string
}

// ResolveQCPathScope maps a reported QC issue path (optionally carrying a :line suffix) into a
// workspace-relative path or an artifact indicator. Relative artifact paths under
// `.sofa/artifacts/` or `.sofa/rw/artifacts/` and absolute paths under the configured or standard
// workspace/artifact roots (including the canonical `/.sofa/rw/artifacts` root) are accepted.
// Explicit absolute workspace paths under `.sofa/rw/artifacts` remain workspace paths; only the
// legacy `.sofa/artifacts` spelling keeps its historical compatibility classification under a
// workspace root. Absolute paths outside those roots report ok=false so they stay out of scope.
func ResolveQCPathScope(rawPath string, roots PathScopeRoots) (relPath string, artifact bool, ok bool) {
	trimmed := TrimPathLineSuffix(rawPath)
	if trimmed == "" {
		return "", false, true
	}
	normalized := strings.ReplaceAll(trimmed, "\\", "/")
	if isAbsoluteQCPath(normalized) {
		cleaned := path.Clean(normalized)
		if isQCAbsoluteUnderAnyRoot(cleaned, roots.ArtifactsRoot, qcDefaultArtifactsRoot) ||
			isQCAbsoluteUnderAnyRoot(cleaned, "", qcCanonicalArtifactsRoot) {
			return "", true, true
		}
		for _, root := range qcRootCandidates(roots.WorkspaceRoot, qcDefaultWorkspaceRoot) {
			rel, matched := qcRelativeUnderRoot(cleaned, root)
			if !matched {
				continue
			}
			if isQCRelativeLegacyArtifactPath(rel) {
				return "", true, true
			}
			return rel, false, true
		}
		return "", false, false
	}
	cleaned := cleanRelPath(normalized)
	if cleaned == "" {
		return "", false, true
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false, false
	}
	if isQCRelativeArtifactPath(cleaned) {
		return "", true, true
	}
	return cleaned, false, true
}

func isAbsoluteQCPath(p string) bool {
	return strings.HasPrefix(p, "/") || windowsAbsPathPattern.MatchString(p)
}

// CanonicalQCPath maps an accepted QC issue path into a root-independent repair target that
// remains valid when a host QC workspace rotates to a new round. Workspace paths become
// workspace-relative paths; artifact paths become QCCanonicalArtifactsTarget; pathless issues
// return an empty target. Unresolvable paths report ok=false.
func CanonicalQCPath(rawPath string, roots PathScopeRoots) (string, bool) {
	relPath, artifact, ok := ResolveQCPathScope(rawPath, roots)
	if !ok {
		return "", false
	}
	if artifact {
		return QCCanonicalArtifactsTarget, true
	}
	return relPath, true
}

func qcRootCandidates(configured, fallback string) []string {
	cleanedFallback := path.Clean(strings.ReplaceAll(strings.TrimSpace(fallback), "\\", "/"))
	cleanedConfigured := path.Clean(strings.ReplaceAll(strings.TrimSpace(configured), "\\", "/"))
	if strings.TrimSpace(configured) == "" || cleanedConfigured == "." {
		return []string{cleanedFallback}
	}
	if cleanedConfigured == cleanedFallback {
		return []string{cleanedConfigured}
	}
	return []string{cleanedConfigured, cleanedFallback}
}

func isQCAbsoluteUnderAnyRoot(p, configured, fallback string) bool {
	for _, root := range qcRootCandidates(configured, fallback) {
		if root == "" || root == "." {
			continue
		}
		if p == root || strings.HasPrefix(p, root+"/") {
			return true
		}
	}
	return false
}

func qcRelativeUnderRoot(p, root string) (string, bool) {
	if root == "" || root == "." {
		return "", false
	}
	if p == root {
		return "", true
	}
	if strings.HasPrefix(p, root+"/") {
		return strings.TrimPrefix(p, root+"/"), true
	}
	return "", false
}

func isQCRelativeArtifactPath(rel string) bool {
	return isQCRelativeLegacyArtifactPath(rel) || isQCRelativeCanonicalArtifactPath(rel)
}

func isQCRelativeLegacyArtifactPath(rel string) bool {
	cleaned := cleanRelPath(rel)
	return cleaned == qcRelativeArtifactsDirName ||
		strings.HasPrefix(cleaned, qcRelativeArtifactsPrefix)
}

func isQCRelativeCanonicalArtifactPath(rel string) bool {
	cleaned := cleanRelPath(rel)
	return cleaned == qcRelativeCanonicalArtifactsDirName ||
		strings.HasPrefix(cleaned, qcRelativeCanonicalArtifactsPrefix)
}

// WritablePathsUnrestricted reports whether the configured writable_paths allowlist
// imposes no effective workspace scope restriction on the Worker. A nil (unset) list
// allows ordinary workspace edits, and a list containing the universal "**" glob does
// too. An explicitly empty list forbids all workspace writes and is therefore
// restricted.
func WritablePathsUnrestricted(writablePaths []string) bool {
	if writablePaths == nil {
		return true
	}
	for _, raw := range writablePaths {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if normalizeWritableGlob(trimmed) == "**" {
			return true
		}
	}
	return false
}

// CompactWritablePaths returns the non-blank writable_paths globs in declaration order.
func CompactWritablePaths(writablePaths []string) []string {
	out := make([]string, 0, len(writablePaths))
	for _, raw := range writablePaths {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// ValidateWritablePathGrant trims, normalizes, and strictly validates a batch of dynamic temporary
// writable_paths grants (Issue #167). It rejects blank entries, backslashes, absolute paths, `..`
// traversal segments, `.git`/`.sofa` control paths, NUL/control characters, oversized entries, and
// batches larger than MaxWritablePathGrants. Duplicates are removed preserving input order.
func ValidateWritablePathGrant(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	if len(paths) > MaxWritablePathGrants {
		return nil, fmt.Errorf("writable_paths grant accepts at most %d entries, got %d", MaxWritablePathGrants, len(paths))
	}
	out := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for i, raw := range paths {
		normalized, err := validateWritablePathGrantEntry(raw)
		if err != nil {
			return nil, fmt.Errorf("writable_paths grant[%d]: %w", i, err)
		}
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	return out, nil
}

func validateWritablePathGrantEntry(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("entry must not be empty")
	}
	if strings.ContainsRune(raw, '\\') {
		return "", fmt.Errorf("entry %q must not contain backslashes; use workspace-relative POSIX paths", trimmed)
	}
	if hasWritablePathControlChar(raw) {
		return "", fmt.Errorf("entry must not contain NUL or control characters")
	}
	if err := rejectAbsoluteWritablePathGrant(trimmed); err != nil {
		return "", err
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("entry %q must not contain '..' traversal segments", trimmed)
		}
	}
	// A trailing slash grants the directory recursively (matching normalizeWritableGlob and
	// PathWithinWritablePaths). path.Clean strips it, which would silently turn "docs/" into the
	// literal pattern "docs"; preserve the recursive directory suffix across normalization.
	recursiveDir := strings.HasSuffix(trimmed, "/")
	normalized := path.Clean(trimmed)
	normalized = strings.TrimPrefix(normalized, "./")
	if normalized == "" || normalized == "." {
		return "", fmt.Errorf("entry %q must not resolve to the workspace root", trimmed)
	}
	if err := rejectAbsoluteWritablePathGrant(normalized); err != nil {
		return "", err
	}
	if recursiveDir {
		normalized += "/"
	}
	if len(normalized) > MaxWritablePathEntryBytes {
		return "", fmt.Errorf("entry exceeds %d bytes", MaxWritablePathEntryBytes)
	}
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return "", fmt.Errorf("entry %q must not contain '..' traversal segments", trimmed)
		}
		if strings.EqualFold(seg, ".git") || strings.EqualFold(seg, ".sofa") {
			return "", fmt.Errorf("entry %q must not grant access to .git or .sofa control paths", trimmed)
		}
	}
	return normalized, nil
}

func rejectAbsoluteWritablePathGrant(value string) error {
	if strings.HasPrefix(value, "/") || windowsDrivePathPattern.MatchString(value) {
		return fmt.Errorf("entry %q must be a workspace-relative path, not absolute", value)
	}
	return nil
}

func hasWritablePathControlChar(value string) bool {
	for _, r := range value {
		if r == 0 || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// ComputeEffectiveWritablePaths merges the initial static writable_paths allowlist with dynamic
// temporary grants while preserving the Issue #47 tri-state contract: a nil initial allowlist
// means unrestricted and always stays nil, a non-nil empty allowlist remains restricted and
// expands to the grants, and a non-nil allowlist yields the deduplicated union. Input slices are
// never mutated and a non-nil initial list always yields a non-nil result.
func ComputeEffectiveWritablePaths(initial, granted []string) []string {
	if initial == nil {
		return nil
	}
	capacity := len(initial) + len(granted)
	out := make([]string, 0, capacity)
	seen := make(map[string]struct{}, capacity)
	for _, list := range [][]string{initial, granted} {
		for _, raw := range list {
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" {
				continue
			}
			if _, ok := seen[trimmed]; ok {
				continue
			}
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	return out
}

// TrimPathLineSuffix removes a trailing ":line", ":line-line", or ":line:col" suffix from a
// reported QC issue path so scope checks operate on the file path itself.
func TrimPathLineSuffix(rawPath string) string {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return ""
	}
	return qcPathLineSuffixPattern.ReplaceAllString(trimmed, "")
}

// PathWithinWritablePaths reports whether relPath matches at least one configured
// writable_paths glob using the repository's POSIX "*", "?", and "**" semantics.
func PathWithinWritablePaths(writablePaths []string, relPath string) bool {
	cleaned := cleanRelPath(relPath)
	if cleaned == "" {
		return false
	}
	for _, raw := range writablePaths {
		if matchWritableGlob(raw, cleaned) {
			return true
		}
	}
	return false
}

func cleanRelPath(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	if p == "" {
		return ""
	}
	p = path.Clean(p)
	p = strings.TrimPrefix(p, "./")
	if p == "." {
		return ""
	}
	return p
}

func normalizeWritableGlob(pattern string) string {
	pat := strings.ReplaceAll(strings.TrimSpace(pattern), "\\", "/")
	if pat == "" {
		return ""
	}
	if strings.HasSuffix(pat, "/") {
		pat += "**"
	}
	pat = path.Clean(pat)
	pat = strings.TrimPrefix(pat, "./")
	return pat
}

func matchWritableGlob(pattern, relPath string) bool {
	pat := normalizeWritableGlob(pattern)
	if pat == "" {
		return false
	}
	if pat == "." || pat == "**" {
		return relPath != ""
	}
	rel := cleanRelPath(relPath)
	if rel == "" {
		return false
	}
	patSegs := strings.Split(pat, "/")
	pathSegs := strings.Split(rel, "/")
	dp := make([][]bool, len(patSegs)+1)
	for i := range dp {
		dp[i] = make([]bool, len(pathSegs)+1)
	}
	dp[len(patSegs)][len(pathSegs)] = true
	for pi := len(patSegs) - 1; pi >= 0; pi-- {
		if patSegs[pi] == "**" {
			dp[pi][len(pathSegs)] = dp[pi+1][len(pathSegs)]
		}
	}
	for pi := len(patSegs) - 1; pi >= 0; pi-- {
		for si := len(pathSegs) - 1; si >= 0; si-- {
			if patSegs[pi] == "**" {
				dp[pi][si] = dp[pi+1][si] || dp[pi][si+1]
				continue
			}
			matched, err := path.Match(patSegs[pi], pathSegs[si])
			if err == nil && matched {
				dp[pi][si] = dp[pi+1][si+1]
			}
		}
	}
	return dp[0][0]
}
