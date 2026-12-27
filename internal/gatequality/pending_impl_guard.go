package gatequality

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

const pendingImplMarker = "PENDING_IMPL"

type pendingImplFinding struct {
	file string
	line int
	text string
}

// RejectPendingImpl walks Go test sources below root and fails when any file
// still contains the PENDING_IMPL marker. excludedDirs lists root-relative
// directories to ignore; matching is per path segment so excluding "testdata"
// never excludes "testdata-live".
func RejectPendingImpl(root string, excludedDirs ...string) error {
	exclusions := make(map[string]struct{}, len(excludedDirs))
	for _, dir := range excludedDirs {
		if normalized := normalizeExcludedDir(root, dir); normalized != "" {
			exclusions[normalized] = struct{}{}
		}
	}
	findings, err := collectPendingImplFindings(root, exclusions)
	if err != nil {
		return err
	}
	if len(findings) == 0 {
		return nil
	}
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].file != findings[j].file {
			return findings[i].file < findings[j].file
		}
		return findings[i].line < findings[j].line
	})
	return formatPendingImplFindings(findings)
}

func collectPendingImplFindings(root string, exclusions map[string]struct{}) ([]pendingImplFinding, error) {
	var findings []pendingImplFinding
	err := filepath.WalkDir(root, func(filePath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return pendingImplWalkDir(root, filePath, d.Name(), exclusions)
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		return appendPendingImplFileFindings(&findings, root, filePath, exclusions)
	})
	if err != nil {
		return nil, fmt.Errorf("scan %s for PENDING_IMPL: %w", root, err)
	}
	return findings, nil
}

func pendingImplWalkDir(root, filePath, name string, exclusions map[string]struct{}) error {
	if shouldSkipPendingImplDir(name) {
		return filepath.SkipDir
	}
	rel, err := filepath.Rel(root, filePath)
	if err != nil {
		return err
	}
	if pendingImplPathExcluded(rel, exclusions) {
		return filepath.SkipDir
	}
	return nil
}

func shouldSkipPendingImplDir(name string) bool {
	switch name {
	case ".git", ".agents", ".specify", ".erya", "node_modules", "vendor", ".venv":
		return true
	default:
		return strings.HasPrefix(name, ".sofa")
	}
}

func appendPendingImplFileFindings(
	findings *[]pendingImplFinding,
	root, filePath string,
	exclusions map[string]struct{},
) error {
	rel, err := filepath.Rel(root, filePath)
	if err != nil {
		return err
	}
	if pendingImplPathExcluded(filepath.Dir(rel), exclusions) {
		return nil
	}
	//nolint:gosec // G304: filePath is discovered by WalkDir under the caller's root.
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return err
	}
	relSlash := filepath.ToSlash(rel)
	for i, line := range strings.Split(string(raw), "\n") {
		if !strings.Contains(line, pendingImplMarker) {
			continue
		}
		*findings = append(*findings, pendingImplFinding{
			file: relSlash,
			line: i + 1,
			text: strings.TrimSpace(strings.TrimSuffix(line, "\r")),
		})
	}
	return nil
}

func pendingImplPathExcluded(rel string, exclusions map[string]struct{}) bool {
	if len(exclusions) == 0 {
		return false
	}
	normalized := path.Clean(filepath.ToSlash(rel))
	if normalized == "." || normalized == "" {
		return false
	}
	for excluded := range exclusions {
		if normalized == excluded || strings.HasPrefix(normalized, excluded+"/") {
			return true
		}
	}
	return false
}

func normalizeExcludedDir(root, raw string) string {
	dir := strings.TrimSpace(raw)
	if dir == "" {
		return ""
	}
	if filepath.IsAbs(dir) {
		rel, err := filepath.Rel(root, dir)
		if err != nil {
			return ""
		}
		dir = rel
	}
	normalized := path.Clean(filepath.ToSlash(dir))
	if normalized == "." || normalized == ".." || strings.HasPrefix(normalized, "../") {
		return ""
	}
	return strings.TrimPrefix(normalized, "/")
}

func formatPendingImplFindings(findings []pendingImplFinding) error {
	var b strings.Builder
	fmt.Fprintf(&b, "pending-impl guard failed (%d leftover PENDING_IMPL marker(s) in test sources):\n", len(findings))
	for _, finding := range findings {
		fmt.Fprintf(&b, "  %s:%d: %s\n", finding.file, finding.line, finding.text)
	}
	b.WriteString("Remove each PENDING_IMPL skip once the implementation exists.")
	return fmt.Errorf("%s", b.String())
}

type skipGoTestEvent struct {
	Action  string `json:"Action"`
	Package string `json:"Package"`
	Test    string `json:"Test"`
}

type unexpectedSkipFinding struct {
	pkg  string
	test string
}

// RejectUnexpectedSkips checks a go test -json stream. Allowlist keys are the
// full package import path and exact test name separated by a space, or the
// package import path alone for a skip with no Test field.
func RejectUnexpectedSkips(r io.Reader, allowlist map[string]struct{}) error {
	if r == nil {
		return nil
	}
	findings, err := collectUnexpectedSkips(r, allowlist)
	if err != nil {
		return err
	}
	if len(findings) == 0 {
		return nil
	}
	return formatUnexpectedSkips(findings)
}

func collectUnexpectedSkips(r io.Reader, allowlist map[string]struct{}) ([]unexpectedSkipFinding, error) {
	br := bufio.NewReader(r)
	var findings []unexpectedSkipFinding
	for {
		line, readErr := br.ReadString('\n')
		if finding, unexpected := parseUnexpectedSkip(line, allowlist); unexpected {
			findings = append(findings, finding)
		}
		if errors.Is(readErr, io.EOF) {
			return findings, nil
		}
		if readErr != nil {
			return nil, fmt.Errorf("read go test -json stream: %w", readErr)
		}
	}
}

func parseUnexpectedSkip(line string, allowlist map[string]struct{}) (unexpectedSkipFinding, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return unexpectedSkipFinding{}, false
	}
	var event skipGoTestEvent
	if err := json.Unmarshal([]byte(trimmed), &event); err != nil || event.Action != "skip" {
		return unexpectedSkipFinding{}, false
	}
	if _, allowed := allowlist[skipAllowlistKey(event.Package, event.Test)]; allowed {
		return unexpectedSkipFinding{}, false
	}
	return unexpectedSkipFinding{pkg: event.Package, test: event.Test}, true
}

func skipAllowlistKey(pkg, test string) string {
	pkg = strings.TrimSpace(pkg)
	test = strings.TrimSpace(test)
	if test == "" {
		return pkg
	}
	return pkg + " " + test
}

func formatUnexpectedSkips(findings []unexpectedSkipFinding) error {
	var b strings.Builder
	fmt.Fprintf(&b, "unexpected test skip(s) detected (%d):\n", len(findings))
	for _, finding := range findings {
		fmt.Fprintf(&b, "  %s\n", skipAllowlistKey(finding.pkg, finding.test))
	}
	b.WriteString("Remove t.Skip(...) or add the exact key above (one per line) to the skip allowlist file.")
	return fmt.Errorf("%s", b.String())
}

// ParseSkipAllowlistFile parses the skip allowlist file format: one exact
// "<package>" or "<package> <test>" key per line. Blank lines and full-line
// "#" comments are ignored. Keys are preserved verbatim apart from trimming
// surrounding whitespace, so legal Go test names containing "#" or "," remain
// exact and never authorize a shortened name.
func ParseSkipAllowlistFile(text string) map[string]struct{} {
	allowlist := make(map[string]struct{})
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		allowlist[line] = struct{}{}
	}
	return allowlist
}

// ParseSkipAllowlistInline parses the comma-separated SOFA_SKIP_ALLOWLIST
// environment variable. Entries are trimmed and kept verbatim, except that
// commas (and line breaks) separate entries; use ParseSkipAllowlistFile for
// test names that contain commas.
func ParseSkipAllowlistInline(text string) map[string]struct{} {
	allowlist := make(map[string]struct{})
	entries := strings.FieldsFunc(text, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r'
	})
	for _, raw := range entries {
		key := strings.TrimSpace(raw)
		if key == "" || strings.HasPrefix(key, "#") {
			continue
		}
		allowlist[key] = struct{}{}
	}
	return allowlist
}
