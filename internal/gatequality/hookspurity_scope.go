package gatequality

import (
	"path/filepath"
	"strings"
)

// HookspurityAffected reports whether changed workspace-relative files require
// the hookspurity gate: actor/turn/harness/worker domain trees, the analyzer
// itself, or any generated adapter logic.go under **/gen/<actor>/ anywhere in
// the root module.
func HookspurityAffected(changedFiles []string) bool {
	for _, raw := range changedFiles {
		p := normalizeWorkspacePath(raw)
		if strings.HasPrefix(p, "internal/actor/") ||
			strings.HasPrefix(p, "nib/") ||
			strings.HasPrefix(p, "tools/linters/hookspurity/") ||
			strings.HasPrefix(p, "cmd/hookspurity/") ||
			IsGeneratedAdapterLogicPath(p) {
			return true
		}
	}
	return false
}

// IsGeneratedAdapterLogicPath reports whether p is a root-relative
// **/gen/<actor>/logic.go path.
func IsGeneratedAdapterLogicPath(p string) bool {
	p = normalizeWorkspacePath(p)
	parts := strings.Split(p, "/")
	if len(parts) < 3 || parts[len(parts)-1] != "logic.go" {
		return false
	}
	return parts[len(parts)-2] != "" && parts[len(parts)-3] == "gen"
}

func normalizeWorkspacePath(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	p = filepath.ToSlash(p)
	return strings.TrimPrefix(p, "./")
}
