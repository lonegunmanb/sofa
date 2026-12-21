// Package qualityscope derives incremental quality-gate selections from
// changed file paths without touching git or the filesystem.
package qualityscope

import "strings"

// PureGoEnv returns env with CGO_ENABLED=0 so go list, lint, vet, build,
// deadcode, and test invocations share a single Go build cache.
func PureGoEnv(env []string) []string {
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, "CGO_ENABLED") {
			if !replaced {
				out = append(out, "CGO_ENABLED=0")
				replaced = true
			}
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, "CGO_ENABLED=0")
	}
	return out
}

// BoundaryEnv returns env with CGO_ENABLED restored to the caller's host
// value so boundary analysis still sees cgo-tagged files while lint, vet,
// build, deadcode, and tests share a CGO_ENABLED=0 build cache. When the host
// did not set CGO_ENABLED, the variable is removed so Go's native default
// applies.
func BoundaryEnv(env, hostEnv []string) []string {
	hostValue, hostSet := lookupEnv(hostEnv, "CGO_ENABLED")
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, "CGO_ENABLED") {
			if hostSet && !replaced {
				out = append(out, "CGO_ENABLED="+hostValue)
				replaced = true
			}
			continue
		}
		out = append(out, kv)
	}
	if hostSet && !replaced {
		out = append(out, "CGO_ENABLED="+hostValue)
	}
	return out
}

func lookupEnv(env []string, key string) (string, bool) {
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, key) {
			return v, true
		}
	}
	return "", false
}

// OverlapChecks describes whole-program checks that can run concurrently with
// go test instead of blocking the lint/vet/build stage.
type OverlapChecks struct {
	NibBoundary bool
	Deadcode    bool
}

// PlanOverlapChecks selects which whole-program checks overlap go test.
func PlanOverlapChecks(full, nibTriggered, hasNib bool) OverlapChecks {
	return OverlapChecks{
		NibBoundary: hasNib && (full || nibTriggered),
		Deadcode:    true,
	}
}

// Selection describes the checks and candidate root directories implied by
// changed workspace files before existence checks and reverse-dependency
// expansion.
type Selection struct {
	Full           bool
	LintAll        bool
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
		if isFullTestTrigger(f) {
			sel.Full = true
			return sel
		}
		if isFullLintTrigger(f) {
			// Lint-config and gate-script changes affect every module's lint
			// verdict, so force a full lint pass without forcing tests on
			// unrelated packages whose behavior did not change.
			sel.LintAll = true
			sel.LintCodex = true
			sel.LintCopilot = true
			sel.LintHarnessSDK = true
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
		case strings.HasPrefix(f, "contracts/") || strings.HasPrefix(f, "nib/contracts/"):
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

func isFullTestTrigger(path string) bool {
	switch path {
	case "go.mod", "go.sum":
		return true
	default:
		return false
	}
}

func isFullLintTrigger(path string) bool {
	switch path {
	case ".golangci.yml", "scripts/check-go-quality.go":
		return true
	default:
		return false
	}
}
