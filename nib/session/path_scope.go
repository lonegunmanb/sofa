package session

import (
	"path"
	"regexp"
	"strings"
)

const (
	qcDefaultWorkspaceRoot     = "/workspace"
	qcDefaultArtifactsRoot     = "/.sofa/artifacts"
	qcRelativeArtifactsPrefix  = ".sofa/artifacts/"
	qcRelativeArtifactsDirName = ".sofa/artifacts"

	// QCCanonicalArtifactsTarget is the root-independent canonical repair target recorded for
	// QC issues whose reported path resolves under the declared artifacts root.
	QCCanonicalArtifactsTarget = qcRelativeArtifactsDirName
)

var (
	qcPathLineSuffixPattern = regexp.MustCompile(`:\d+(?::\d+)?(?:-\d+)?$`)
	windowsAbsPathPattern   = regexp.MustCompile(`^[A-Za-z]:/`)
)

// PathScopeRoots identifies the absolute workspace and artifacts roots reported QC paths may
// reference. Empty fields fall back to the standard container mount roots (/workspace and
// /.sofa/artifacts), which are always recognized.
type PathScopeRoots struct {
	WorkspaceRoot string
	ArtifactsRoot string
}

// ResolveQCPathScope maps a reported QC issue path (optionally carrying a :line suffix) into a
// workspace-relative path or an artifact indicator. Relative artifact paths under
// `.sofa/artifacts/` and absolute paths under the configured or standard workspace/artifact
// roots are accepted; absolute paths outside those roots report ok=false so they stay out of
// scope.
func ResolveQCPathScope(rawPath string, roots PathScopeRoots) (relPath string, artifact bool, ok bool) {
	trimmed := TrimPathLineSuffix(rawPath)
	if trimmed == "" {
		return "", false, true
	}
	normalized := strings.ReplaceAll(trimmed, "\\", "/")
	if isAbsoluteQCPath(normalized) {
		cleaned := path.Clean(normalized)
		if isQCAbsoluteUnderAnyRoot(cleaned, roots.ArtifactsRoot, qcDefaultArtifactsRoot) {
			return "", true, true
		}
		for _, root := range qcRootCandidates(roots.WorkspaceRoot, qcDefaultWorkspaceRoot) {
			rel, matched := qcRelativeUnderRoot(cleaned, root)
			if !matched {
				continue
			}
			if isQCRelativeArtifactPath(rel) {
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
	cleaned := cleanRelPath(rel)
	return cleaned == qcRelativeArtifactsDirName || strings.HasPrefix(cleaned, qcRelativeArtifactsPrefix)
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
