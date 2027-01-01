package git

import (
	"fmt"
	"path"
	"sort"
	"strings"

	nibspec "github.com/lonegunmanb/sofa/internal/spec"
)

// ChangedPath describes one changed entry reported by git status in a workspace.
//
// Deprecated: use nibspec.ChangedPath instead; this alias keeps existing
// callers compiling while the substrate import rewrite lands.
type ChangedPath = nibspec.ChangedPath

// FindUnauthorizedPaths returns a sorted, deduplicated list of changed workspace paths
// that do not match any glob in writableGlobs.
//
// Semantics:
//   - writableGlobs == nil: allow all paths (returns nil).
//   - writableGlobs != nil && len(writableGlobs) == 0: forbid all paths.
//   - For renames (OldPath != ""), both OldPath and Path must satisfy writableGlobs.
func FindUnauthorizedPaths(changed []ChangedPath, writableGlobs []string) []string {
	return FindUnauthorizedPathsWithForbidden(changed, writableGlobs, nil)
}

// FindUnauthorizedPathsWithForbidden is FindUnauthorizedPaths plus a hard deny-list: any changed
// path (or rename OldPath) whose first "/"-segment matches one of forbiddenPrefixes is always
// unauthorized, even when it matches writableGlobs such as "**". A trailing "/" on a forbidden
// prefix is ignored, so ".sofa/" and ".sofa" are equivalent.
func FindUnauthorizedPathsWithForbidden(changed []ChangedPath, writableGlobs, forbiddenPrefixes []string) []string {
	return findUnauthorizedPaths(changed, writableGlobs, forbiddenPrefixes, nil)
}

// FindUnauthorizedPathsWithForbiddenAndEphemeral is FindUnauthorizedPathsWithForbidden with a
// separate ephemeral_writable_paths exclusion list. Ephemeral paths are writable during an attempt
// but are never treated as part of the persistent workspace: they are excluded from authorization
// and staging before persistent writable_paths matching. An ephemeral glob containing traversal or
// an absolute path is ignored (fail closed) rather than exempting arbitrary changes.
func FindUnauthorizedPathsWithForbiddenAndEphemeral(
	changed []ChangedPath,
	writableGlobs, forbiddenPrefixes, ephemeralGlobs []string,
) []string {
	return findUnauthorizedPaths(changed, writableGlobs, forbiddenPrefixes, ephemeralGlobs)
}

func findUnauthorizedPaths(changed []ChangedPath, writableGlobs, forbiddenPrefixes, ephemeralGlobs []string) []string {
	if len(changed) == 0 {
		return nil
	}
	safeEphemeral := make([]string, 0, len(ephemeralGlobs))
	for _, glob := range ephemeralGlobs {
		if ephemeralGlobIsSafe(glob) {
			safeEphemeral = append(safeEphemeral, glob)
		}
	}
	if writableGlobs == nil && len(forbiddenPrefixes) == 0 && len(safeEphemeral) == 0 {
		return nil
	}

	forbidden := make(map[string]struct{}, len(forbiddenPrefixes))
	for _, prefix := range forbiddenPrefixes {
		p := strings.Trim(strings.ReplaceAll(strings.TrimSpace(prefix), "\\", "/"), "/")
		if p == "" {
			continue
		}
		forbidden[p] = struct{}{}
	}

	unauthorized := make(map[string]struct{})
	addIfUnauthorized := func(raw string) {
		p := cleanRelPOSIXPath(raw)
		if p == "" {
			return
		}
		first, _, _ := strings.Cut(p, "/")
		if _, denied := forbidden[first]; denied {
			unauthorized[p] = struct{}{}
			return
		}
		if len(safeEphemeral) > 0 && !pathTouchesReservedControlDir(p) && matchesAnyGlob(p, safeEphemeral) {
			return
		}
		if writableGlobs == nil {
			return
		}
		if len(writableGlobs) == 0 || !matchesAnyGlob(p, writableGlobs) {
			unauthorized[p] = struct{}{}
		}
	}

	for _, c := range changed {
		addIfUnauthorized(c.Path)
		if c.OldPath != "" {
			addIfUnauthorized(c.OldPath)
		}
	}

	if len(unauthorized) == 0 {
		return nil
	}
	out := make([]string, 0, len(unauthorized))
	for p := range unauthorized {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func ephemeralGlobIsSafe(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) {
		return false
	}
	normalized := strings.ReplaceAll(trimmed, "\\", "/")
	if strings.HasPrefix(normalized, "/") || (len(normalized) >= 2 && normalized[1] == ':') {
		return false
	}
	for _, r := range normalized {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	for _, segment := range strings.Split(normalized, "/") {
		if segment == ".." {
			return false
		}
	}
	cleaned := path.Clean(normalized)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return false
	}
	for _, segment := range strings.Split(cleaned, "/") {
		if isReservedControlDirSegment(segment) {
			return false
		}
	}
	return true
}

func validateSafeEphemeralGlobs(globs []string) ([]string, error) {
	safe := make([]string, 0, len(globs))
	for index, raw := range globs {
		if !ephemeralGlobIsSafe(raw) {
			return nil, fmt.Errorf("ephemeral_writable_paths[%d] %q is unsafe for Git exclusion", index, raw)
		}
		safe = append(safe, raw)
	}
	return safe, nil
}

func filterChangedPathsExcludingEphemeral(changed []ChangedPath, safeGlobs []string) []ChangedPath {
	if len(changed) == 0 || len(safeGlobs) == 0 {
		return changed
	}
	out := make([]ChangedPath, 0, len(changed))
	for _, entry := range changed {
		keepNew := entry.Path != "" && !matchesAnyGlob(cleanRelPOSIXPath(entry.Path), safeGlobs)
		keepOld := entry.OldPath != "" && !matchesAnyGlob(cleanRelPOSIXPath(entry.OldPath), safeGlobs)
		switch {
		case keepNew:
			out = append(out, entry)
		case keepOld:
			out = append(out, ChangedPath{Path: entry.OldPath})
		}
	}
	return out
}

func pathTouchesReservedControlDir(relPath string) bool {
	cleaned := cleanRelPOSIXPath(relPath)
	if cleaned == "" {
		return false
	}
	for _, segment := range strings.Split(cleaned, "/") {
		if isReservedControlDirSegment(segment) {
			return true
		}
	}
	return false
}

func isReservedControlDirSegment(segment string) bool {
	return strings.EqualFold(segment, ".git") || strings.EqualFold(segment, ".sofa") || strings.EqualFold(segment, ".nib")
}

func cleanRelPOSIXPath(p string) string {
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

func matchesAnyGlob(relPath string, globs []string) bool {
	for _, g := range globs {
		if MatchGlob(g, relPath) {
			return true
		}
	}
	return false
}

// MatchGlob reports whether relPath matches a POSIX '/' glob pattern supporting *, ?, and ** (0+ segments).
func MatchGlob(pattern, relPath string) bool {
	pat := strings.ReplaceAll(strings.TrimSpace(pattern), "\\", "/")
	if pat == "" {
		return false
	}
	if strings.HasSuffix(pat, "/") {
		pat += "**"
	}
	pat = path.Clean(pat)
	pat = strings.TrimPrefix(pat, "./")
	if pat == "." || pat == "**" {
		return relPath != ""
	}

	rel := cleanRelPOSIXPath(relPath)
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

	// Trailing "**" segments can match zero remaining path segments.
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

// FindUnauthorizedPathsWithEphemeral returns changed paths outside writableGlobs after excluding
// changes matched by the independent ephemeral_writable_paths allowlist.
func FindUnauthorizedPathsWithEphemeral(changed []ChangedPath, writableGlobs, ephemeralGlobs []string) []string {
	return FindUnauthorizedPathsWithForbiddenAndEphemeral(changed, writableGlobs, nil, ephemeralGlobs)
}
