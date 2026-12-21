// Package qualityscope derives incremental quality-gate selections from
// changed file paths without touching git or the filesystem.
package qualityscope

import "strings"

// Selection describes the checks and candidate root directories implied by
// changed workspace files before existence checks and reverse-dependency
// expansion.
type Selection struct {
	Full           bool
	NonDocChanged  bool
	LintCodex      bool
	LintCopilot    bool
	LintHarnessSDK bool
	RunNibBoundary bool
	AddDirs        []string
}

// IsDocOnly reports whether the root-relative path is documentation-only.
func IsDocOnly(path string) bool {
	return strings.HasSuffix(path, ".md") || strings.HasPrefix(path, "docs/") || strings.HasPrefix(path, "specs/")
}

// Select classifies changed root-relative paths into incremental gate
// selections. The caller still verifies AddDirs exist and expands their
// reverse-dependency closure.
func Select(changed []string) Selection {
	var sel Selection
	seenDirs := make(map[string]struct{})
	addDir := func(dir string) {
		if _, ok := seenDirs[dir]; ok {
			return
		}
		seenDirs[dir] = struct{}{}
		sel.AddDirs = append(sel.AddDirs, dir)
	}
	for _, f := range changed {
		if isFullTrigger(f) {
			sel.Full = true
			return sel
		}
		if !IsDocOnly(f) {
			sel.NonDocChanged = true
		}
		switch {
		case strings.HasPrefix(f, "plugins/sofa-harness-codex/"):
			sel.LintCodex = true
			// Plugin modules are excluded from nearestGoPackageDir, so include
			// the root packages that host cross-plugin guards and examples.
			addDir("examples")
			addDir("scripts")
		case strings.HasPrefix(f, "plugins/sofa-harness-copilot/"):
			sel.LintCopilot = true
			addDir("examples")
			addDir("scripts")
		case strings.HasPrefix(f, "nib/sdk/go/"):
			sel.LintHarnessSDK = true
		case strings.HasPrefix(f, "plugins/") || strings.HasPrefix(f, "scripts/"):
			addDir("examples")
			addDir("scripts")
		case strings.HasPrefix(f, "contracts/"):
			addDir("internal/specgen")
			addDir("cmd/sofa-spec-gen")
			addDir("nib/specgen")
		}
		if strings.HasPrefix(f, "nib/") ||
			strings.HasPrefix(f, "cmd/nibboundary/") ||
			strings.HasPrefix(f, "tools/linters/nibboundary/") {
			sel.RunNibBoundary = true
		}
	}
	return sel
}

func isFullTrigger(path string) bool {
	switch path {
	case "go.mod", "go.sum", ".golangci.yml", "scripts/check-go-quality.go":
		return true
	default:
		return false
	}
}
