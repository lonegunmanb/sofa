package runtime

import (
	"path"
	"strings"

	"github.com/lonegunmanb/sofa/nib/brand"
	corespec "github.com/lonegunmanb/sofa/nib/spec"
)

// FilterChangedPathsExcludingEphemeral removes changed entries matched by
// ephemeral_writable_paths before persistent-worktree checks or restores run. Mixed renames keep
// only their persistent side so moving data across the ephemeral boundary cannot bypass source
// restoration or cause ephemeral files to be restored.
func FilterChangedPathsExcludingEphemeral(
	changed []corespec.ChangedPath,
	ephemeralGlobs []string,
) []corespec.ChangedPath {
	return FilterChangedPathsExcludingEphemeralWithControlDirs(
		changed, ephemeralGlobs, ReservedControlDirNames(brand.Config{}),
	)
}

// FilterChangedPathsExcludingEphemeralForBrand filters changed paths using the active brand's
// reserved control directories.
func FilterChangedPathsExcludingEphemeralForBrand(
	changed []corespec.ChangedPath,
	ephemeralGlobs []string,
	cfg brand.Config,
) []corespec.ChangedPath {
	return FilterChangedPathsExcludingEphemeralWithControlDirs(
		changed, ephemeralGlobs, ReservedControlDirNames(cfg),
	)
}

// FilterChangedPathsExcludingEphemeralWithControlDirs filters changed paths using an explicit
// reserved control-directory deny-list.
func FilterChangedPathsExcludingEphemeralWithControlDirs(
	changed []corespec.ChangedPath,
	ephemeralGlobs, controlDirs []string,
) []corespec.ChangedPath {
	if len(changed) == 0 || len(ephemeralGlobs) == 0 {
		return changed
	}
	out := make([]corespec.ChangedPath, 0, len(changed))
	for _, entry := range changed {
		keepNew := entry.Path != "" && !pathMatchesAnyEphemeralGlobWithControlDirs(entry.Path, ephemeralGlobs, controlDirs)
		keepOld := entry.OldPath != "" && !pathMatchesAnyEphemeralGlobWithControlDirs(entry.OldPath, ephemeralGlobs, controlDirs)
		switch {
		case keepNew && keepOld:
			out = append(out, entry)
		case keepNew:
			out = append(out, corespec.ChangedPath{Path: entry.Path})
		case keepOld:
			out = append(out, corespec.ChangedPath{Path: entry.OldPath})
		default:
			continue
		}
	}
	return out
}

func pathMatchesAnyEphemeralGlob(relPath string, globs []string) bool {
	return pathMatchesAnyEphemeralGlobWithControlDirs(relPath, globs, ReservedControlDirNames(brand.Config{}))
}

func pathMatchesAnyEphemeralGlobWithControlDirs(relPath string, globs, controlDirs []string) bool {
	cleaned := normalizeEphemeralRelPath(relPath)
	if cleaned == "" || pathTouchesControlDir(cleaned, controlDirs) {
		return false
	}
	for _, glob := range globs {
		if matchEphemeralGlobWithControlDirs(glob, cleaned, controlDirs) {
			return true
		}
	}
	return false
}

func normalizeEphemeralRelPath(raw string) string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/")
	if cleaned == "" {
		return ""
	}
	cleaned = path.Clean(cleaned)
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func matchEphemeralGlob(pattern, relPath string) bool {
	return matchEphemeralGlobWithControlDirs(pattern, relPath, ReservedControlDirNames(brand.Config{}))
}

func matchEphemeralGlobWithControlDirs(pattern, relPath string, controlDirs []string) bool {
	pat := strings.ReplaceAll(strings.TrimSpace(pattern), `\`, "/")
	if pat == "" || strings.ContainsRune(pat, 0) {
		return false
	}
	if strings.HasPrefix(pat, "/") || (len(pat) >= 2 && pat[1] == ':') {
		return false
	}
	for _, segment := range strings.Split(pat, "/") {
		if segment == ".." || pathTouchesControlDir(segment, controlDirs) {
			return false
		}
	}
	if strings.HasSuffix(pat, "/") {
		pat += "**"
	}
	pat = path.Clean(strings.TrimPrefix(pat, "./"))
	if pat == "." {
		return false
	}
	if pat == "**" {
		return relPath != ""
	}
	patSegs := strings.Split(pat, "/")
	pathSegs := strings.Split(relPath, "/")
	dp := make([][]bool, len(patSegs)+1)
	for i := range dp {
		dp[i] = make([]bool, len(pathSegs)+1)
	}
	dp[len(patSegs)][len(pathSegs)] = true
	for pi := len(patSegs) - 1; pi >= 0; pi-- {
		if patSegs[pi] == "**" {
			dp[pi][len(pathSegs)] = dp[pi+1][len(pathSegs)]
		}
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
