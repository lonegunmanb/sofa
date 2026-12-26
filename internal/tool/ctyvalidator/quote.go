package ctyvalidator

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/nib/model"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/zclconf/go-cty/cty"
)

type extractedQuote struct {
	Path       string
	ExactQuote string
}

func verifyQuotePaths(qc toolruntime.QuoteContext, outputVal cty.Value, quotePaths [][]string) []model.Issue {
	var quotes []extractedQuote
	for _, qp := range quotePaths {
		extracted, issue := collectQuotesAlongPath(outputVal, qp, strings.Join(qp, "."))
		if issue != nil {
			return []model.Issue{*issue}
		}
		quotes = append(quotes, extracted...)
	}

	for _, q := range quotes {
		if err := verifySingleQuote(qc, q); err != nil {
			p := q.Path
			return []model.Issue{{
				Code:    "quote_verification_failed",
				Message: err.Error(),
				Path:    &p,
			}}
		}
	}
	return nil
}

func collectQuotesAlongPath(val cty.Value, steps []string, label string) ([]extractedQuote, *model.Issue) {
	if val == cty.NilVal || val.IsNull() {
		return nil, nil
	}
	if len(steps) == 0 {
		return collectQuoteAtLeaf(val, label)
	}

	step := steps[0]
	rest := steps[1:]
	switch step {
	case "[]":
		return collectQuotesFromElements(val, rest, label)
	case "*":
		return collectQuotesFromMapValues(val, rest, label)
	default:
		return collectQuotesFromField(val, step, rest, label)
	}
}

func collectQuoteAtLeaf(val cty.Value, label string) ([]extractedQuote, *model.Issue) {
	valueType := val.Type()
	if !valueType.IsObjectType() && !valueType.IsMapType() {
		return nil, quoteIssue(label, "quote entry must be an object with path and exact_quote")
	}
	values := val.AsValueMap()
	pathVal, hasPath := values["path"]
	quoteVal, hasQuote := values["exact_quote"]
	if !hasPath || !hasQuote || pathVal.IsNull() || quoteVal.IsNull() ||
		!pathVal.Type().Equals(cty.String) || !quoteVal.Type().Equals(cty.String) {
		return nil, quoteIssue(label, "quote entry must contain string 'path' and 'exact_quote'")
	}
	return []extractedQuote{{
		Path:       pathVal.AsString(),
		ExactQuote: quoteVal.AsString(),
	}}, nil
}

func collectQuotesFromElements(val cty.Value, steps []string, label string) ([]extractedQuote, *model.Issue) {
	valueType := val.Type()
	if !valueType.IsListType() && !valueType.IsTupleType() && !valueType.IsSetType() {
		return nil, quoteIssue(label, fmt.Sprintf("expected list/tuple/set at %s", label))
	}
	var out []extractedQuote
	for iterator := val.ElementIterator(); iterator.Next(); {
		_, element := iterator.Element()
		sub, issue := collectQuotesAlongPath(element, steps, label)
		if issue != nil {
			return nil, issue
		}
		out = append(out, sub...)
	}
	return out, nil
}

func collectQuotesFromMapValues(val cty.Value, steps []string, label string) ([]extractedQuote, *model.Issue) {
	valueType := val.Type()
	if !valueType.IsMapType() && !valueType.IsObjectType() {
		return nil, quoteIssue(label, fmt.Sprintf("expected map/object at %s", label))
	}
	values := val.AsValueMap()
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var out []extractedQuote
	for _, key := range keys {
		sub, issue := collectQuotesAlongPath(values[key], steps, label)
		if issue != nil {
			return nil, issue
		}
		out = append(out, sub...)
	}
	return out, nil
}

func collectQuotesFromField(val cty.Value, field string, steps []string, label string) ([]extractedQuote, *model.Issue) {
	valueType := val.Type()
	if !valueType.IsObjectType() && !valueType.IsMapType() {
		return nil, quoteIssue(label, fmt.Sprintf("expected object/map at %s", label))
	}
	child, exists := val.AsValueMap()[field]
	if !exists || child.IsNull() {
		return nil, nil
	}
	return collectQuotesAlongPath(child, steps, label)
}

func quoteIssue(quotePath, msg string) *model.Issue {
	return &model.Issue{
		Code:    "quote_verification_failed",
		Message: msg,
		Path:    &quotePath,
	}
}

func verifySingleQuote(qc toolruntime.QuoteContext, q extractedQuote) error {
	if q.ExactQuote == "" {
		return fmt.Errorf("exact_quote for %q must not be empty", q.Path)
	}
	rootDir, relPath, err := resolveQuoteRootAndRel(qc, q.Path)
	if err != nil {
		return err
	}
	if rootDir == "" {
		return fmt.Errorf("host root directory is not configured for quote path %q", q.Path)
	}

	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return fmt.Errorf("open root %q for quote %q: %w", rootDir, q.Path, err)
	}
	defer func() { _ = root.Close() }()

	info, err := root.Lstat(relPath)
	if err != nil {
		return fmt.Errorf("quote file %q not accessible: %w", q.Path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("quote path %q must not be a symlink", q.Path)
	}
	if info.IsDir() {
		return fmt.Errorf("quote path %q must be a regular file", q.Path)
	}

	f, err := root.Open(relPath)
	if err != nil {
		return fmt.Errorf("open quote file %q: %w", q.Path, err)
	}
	defer func() { _ = f.Close() }()

	content, err := io.ReadAll(f)
	if err != nil {
		return fmt.Errorf("read quote file %q: %w", q.Path, err)
	}
	if !utf8.Valid(content) {
		return fmt.Errorf("quote file %q is not valid UTF-8", q.Path)
	}
	if !strings.Contains(string(content), q.ExactQuote) {
		return fmt.Errorf("exact_quote not found in %q", q.Path)
	}
	return nil
}

func resolveQuoteRootAndRel(qc toolruntime.QuoteContext, rawPath string) (string, string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", "", errors.New("quote path must not be empty")
	}
	if strings.Contains(trimmed, `\`) {
		return "", "", fmt.Errorf("quote path %q must use '/' separators", rawPath)
	}

	var hostRoot string
	var relCandidate string
	if qc.HostMode {
		if hasCanonicalContainerQuotePrefix(trimmed) {
			return "", "", fmt.Errorf("quote path %q uses a container path, which is invalid in host mode", rawPath)
		}
		hostRoot, relCandidate = resolveHostQuoteRoot(qc, trimmed)
		if hostRoot == "" && relCandidate == "" {
			if hasContainerQuotePrefix(trimmed) {
				return "", "", fmt.Errorf("quote path %q uses a container path, which is invalid in host mode", rawPath)
			}
			return "", "", fmt.Errorf("quote path %q is not inside the host bundle or a host skill directory", rawPath)
		}
	} else {
		switch {
		case strings.HasPrefix(trimmed, "/.sofa/imports/"), strings.HasPrefix(trimmed, "/.sofa/ro/imports/"):
			hostRoot = qc.ImportsDir
			relCandidate = trimQuoteContainerPrefix(trimmed, "/.sofa/imports/", "/.sofa/ro/imports/")
		case strings.HasPrefix(trimmed, "/.sofa/bundle/"), strings.HasPrefix(trimmed, "/.sofa/ro/bundle/"):
			hostRoot = qc.BundleDir
			relCandidate = trimQuoteContainerPrefix(trimmed, "/.sofa/bundle/", "/.sofa/ro/bundle/")
		case strings.HasPrefix(trimmed, "/workspace/"):
			hostRoot = qc.WorkspaceDir
			relCandidate = strings.TrimPrefix(trimmed, "/workspace/")
		case strings.HasPrefix(trimmed, "/"):
			return "", "", fmt.Errorf("quote path %q is outside /workspace, /.sofa/imports, and /.sofa/bundle", rawPath)
		default:
			hostRoot = qc.WorkspaceDir
			relCandidate = trimmed
		}
	}

	cleaned := path.Clean(relCandidate)
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", "", fmt.Errorf("invalid quote relative path %q", rawPath)
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".git" || seg == ".." {
			return "", "", fmt.Errorf("quote path %q references forbidden segment %q", rawPath, seg)
		}
	}
	return hostRoot, cleaned, nil
}

func trimQuoteContainerPrefix(raw, legacyPrefix, canonicalPrefix string) string {
	if strings.HasPrefix(raw, canonicalPrefix) {
		return strings.TrimPrefix(raw, canonicalPrefix)
	}
	return strings.TrimPrefix(raw, legacyPrefix)
}

// hasContainerQuotePrefix reports whether rawPath uses a container-only root that is meaningless on
// the host.
func hasContainerQuotePrefix(rawPath string) bool {
	if hasCanonicalContainerQuotePrefix(rawPath) {
		return true
	}
	for _, prefix := range []string{
		"/workspace/",
		"/.sofa/imports/",
		"/.sofa/bundle/",
	} {
		if strings.HasPrefix(rawPath, prefix) {
			return true
		}
	}
	return false
}

// hasCanonicalContainerQuotePrefix reports whether rawPath uses one of the dual-root canonical
// container prefixes. Host mode must reject these before host-root containment so a host
// deployment that happens to configure the same path cannot resolve them as host quotes.
func hasCanonicalContainerQuotePrefix(rawPath string) bool {
	return strings.HasPrefix(rawPath, "/.sofa/ro/imports/") ||
		strings.HasPrefix(rawPath, "/.sofa/ro/bundle/")
}

// resolveHostQuoteRoot maps a host-mode quote path to (rootDir, relCandidate). Both return values are
// empty when the path is not inside the host workspace, bundle, or a skill directory.
func resolveHostQuoteRoot(qc toolruntime.QuoteContext, trimmed string) (string, string) {
	if isAbsoluteHostPath(trimmed) {
		for _, root := range hostQuoteRoots(qc) {
			if root == "" {
				continue
			}
			if rel, ok := containedQuoteRel(root, filepath.FromSlash(trimmed)); ok {
				return root, filepath.ToSlash(rel)
			}
		}
		return "", ""
	}
	switch {
	case strings.HasPrefix(trimmed, ".sofa/imports/"):
		return qc.ImportsDir, strings.TrimPrefix(trimmed, ".sofa/imports/")
	case trimmed == ".sofa/imports":
		return "", ""
	case strings.HasPrefix(trimmed, ".sofa/artifacts/"):
		// Resolves workspace-relative to <WorkspaceDir>/.sofa/artifacts/<rel>, which *is* the host
		// artifacts directory. Kept explicit so the intent is documented (see
		// specs/040-.../contracts/quote-paths-host.md).
		return qc.WorkspaceDir, trimmed
	case trimmed == ".sofa/artifacts":
		return "", ""
	default:
		return qc.WorkspaceDir, trimmed
	}
}

func hostQuoteRoots(qc toolruntime.QuoteContext) []string {
	roots := make([]string, 0, 2+len(qc.SkillDirs))
	roots = append(roots, qc.WorkspaceDir, qc.BundleDir)
	roots = append(roots, qc.SkillDirs...)
	return roots
}

// isAbsoluteHostPath reports whether p is absolute on the host in a cross-platform deterministic
// way: either a POSIX leading '/' or a Windows drive prefix ("C:").
func isAbsoluteHostPath(p string) bool {
	if strings.HasPrefix(p, "/") {
		return true
	}
	return len(p) >= 2 && isASCIIAlpha(p[0]) && p[1] == ':'
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// containedQuoteRel returns target relative to root when target is strictly inside root.
func containedQuoteRel(root, target string) (string, bool) {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", false
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(rootAbs, targetAbs)
	if err != nil {
		return "", false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}
