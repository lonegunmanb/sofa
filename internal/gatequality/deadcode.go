package gatequality

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// DeadcodeFinding is one unreachable function reported by `deadcode`.
type DeadcodeFinding struct {
	File   string
	Line   int
	Column int
	Symbol string
}

// Key returns the stable allowlist identity for the finding: the normalized
// file path and the function/method name. Line and column are intentionally
// excluded so unrelated edits that shift lines do not churn the allowlist.
func (f DeadcodeFinding) Key() string {
	return normalizeDeadcodeKey(f.File, f.Symbol)
}

// AllowlistEntry is one explicit line from scripts/deadcode-allowlist.txt.
type AllowlistEntry struct {
	Key    string
	Reason string
	Line   int
}

// DeadcodeReport is the diff between the observed unreachable functions and
// the explicit allowlist.
type DeadcodeReport struct {
	Unlisted []DeadcodeFinding
	Stale    []AllowlistEntry
}

// OK reports whether every finding is allowlisted and every allowlist entry is
// still backed by an observed finding.
func (r DeadcodeReport) OK() bool {
	return len(r.Unlisted) == 0 && len(r.Stale) == 0
}

// Error renders both failure classes so the gate can print one actionable diff.
func (r DeadcodeReport) Error() string {
	var b strings.Builder
	if len(r.Unlisted) > 0 {
		fmt.Fprintf(&b, "deadcode: %d new unlisted unreachable function(s):\n", len(r.Unlisted))
		for _, finding := range r.Unlisted {
			fmt.Fprintf(&b, "  %s:%d:%d: unreachable func: %s\n",
				finding.File, finding.Line, finding.Column, finding.Symbol)
		}
		fmt.Fprintln(&b, "Remove genuinely dead code, or justify a permanent exception with a commented entry in scripts/deadcode-allowlist.txt.")
	}
	if len(r.Stale) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "deadcode: %d stale allowlist entr", len(r.Stale))
		if len(r.Stale) == 1 {
			b.WriteString("y")
		} else {
			b.WriteString("ies")
		}
		b.WriteString(" (now reachable or deleted):\n")
		for _, entry := range r.Stale {
			fmt.Fprintf(&b, "  scripts/deadcode-allowlist.txt:%d: %s\n", entry.Line, entry.Key)
		}
		b.WriteString("Delete entries that no longer match an unreachable function.")
	}
	return b.String()
}

var deadcodeLinePattern = regexp.MustCompile(`^(.+):(\d+):(\d+): unreachable (?:func|method): (.+)$`)

// ParseDeadcodeOutput parses the text emitted by `deadcode ./cmd/sofa ./cmd/nib`.
func ParseDeadcodeOutput(output string) ([]DeadcodeFinding, error) {
	var findings []DeadcodeFinding
	for i, raw := range strings.Split(output, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		match := deadcodeLinePattern.FindStringSubmatch(line)
		if match == nil {
			return nil, fmt.Errorf("deadcode output line %d: unrecognized format %q", i+1, line)
		}
		lineNo, err := strconv.Atoi(match[2])
		if err != nil {
			return nil, fmt.Errorf("deadcode output line %d: invalid line number %q: %w", i+1, match[2], err)
		}
		column, err := strconv.Atoi(match[3])
		if err != nil {
			return nil, fmt.Errorf("deadcode output line %d: invalid column %q: %w", i+1, match[3], err)
		}
		findings = append(findings, DeadcodeFinding{
			File:   normalizeDeadcodePath(match[1]),
			Line:   lineNo,
			Column: column,
			Symbol: strings.TrimSpace(match[4]),
		})
	}
	return findings, nil
}

// ParseDeadcodeAllowlist parses the explicit allowlist file. Blank lines and
// `#` comments are ignored; an inline `# reason` comment is preserved.
func ParseDeadcodeAllowlist(text string) ([]AllowlistEntry, error) {
	var entries []AllowlistEntry
	seen := make(map[string]int)
	for i, raw := range strings.Split(text, "\n") {
		lineNo := i + 1
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		keyPart, reason, _ := strings.Cut(line, "#")
		fields := strings.Fields(keyPart)
		if len(fields) != 2 {
			return nil, fmt.Errorf("scripts/deadcode-allowlist.txt:%d: expected \"<file> <symbol>\" entry, got %q", lineNo, line)
		}
		entry := AllowlistEntry{
			Key:    normalizeDeadcodeKey(fields[0], fields[1]),
			Reason: strings.TrimSpace(reason),
			Line:   lineNo,
		}
		if entry.Reason == "" {
			return nil, fmt.Errorf("scripts/deadcode-allowlist.txt:%d: entry %q must include an inline \"# reason\" comment", lineNo, entry.Key)
		}
		if firstLine, duplicate := seen[entry.Key]; duplicate {
			return nil, fmt.Errorf("scripts/deadcode-allowlist.txt:%d: duplicate allowlist entry %q (first declared on line %d)",
				lineNo, entry.Key, firstLine)
		}
		seen[entry.Key] = lineNo
		entries = append(entries, entry)
	}
	return entries, nil
}

// DiffDeadcode compares observed unreachable functions against the allowlist.
// Any finding not listed is returned as Unlisted; any listed entry with no
// observed finding is returned as Stale.
func DiffDeadcode(findings []DeadcodeFinding, entries []AllowlistEntry) DeadcodeReport {
	allowed := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		allowed[entry.Key] = struct{}{}
	}
	used := make(map[string]struct{}, len(entries))
	var report DeadcodeReport
	for _, finding := range findings {
		key := finding.Key()
		if _, ok := allowed[key]; ok {
			used[key] = struct{}{}
			continue
		}
		report.Unlisted = append(report.Unlisted, finding)
	}
	for _, entry := range entries {
		if _, ok := used[entry.Key]; !ok {
			report.Stale = append(report.Stale, entry)
		}
	}
	return report
}

func normalizeDeadcodePath(file string) string {
	return filepath.ToSlash(strings.TrimSpace(file))
}

func normalizeDeadcodeKey(file, symbol string) string {
	return normalizeDeadcodePath(file) + " " + strings.TrimSpace(symbol)
}
