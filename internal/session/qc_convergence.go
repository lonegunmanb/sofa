package session

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	// AutoDowngradeReasonFrozenRound marks blockers silently downgraded during frozen verification rounds.
	AutoDowngradeReasonFrozenRound = "frozen_round"
	// AutoDowngradeReasonOutsideDeltaDiff marks blockers silently downgraded in Round 2..F when outside delta spans.
	AutoDowngradeReasonOutsideDeltaDiff = "outside_delta_diff"
	// AutoDowngradeReasonRoundQuotaExceeded marks blockers silently downgraded once the round quota is reached.
	AutoDowngradeReasonRoundQuotaExceeded = "round_quota_exceeded"

	// DefaultDeltaLineMargin is the default +/- line margin applied around unified diff hunks.
	DefaultDeltaLineMargin = 10

	// DefaultIncrementalQCNonHostToolCap is the non-host tool call cap for incremental rounds (2..F)
	// when no custom Round 1 baseline is configured (half of the 40-step Round 1 baseline).
	DefaultIncrementalQCNonHostToolCap = 20
	// FrozenQCNonHostToolCap is the static fallback verification-level non-host tool call cap
	// for frozen rounds (> F) when open blocker count is unknown.
	FrozenQCNonHostToolCap = 10
	// MinFrozenQCNonHostToolCap is the minimum scaled non-host tool call cap for frozen rounds.
	MinFrozenQCNonHostToolCap = 12
	// MaxFrozenQCNonHostToolCap is the maximum scaled non-host tool call cap for frozen rounds.
	MaxFrozenQCNonHostToolCap = 24
)

// ConvergencePolicy defines the N-round deterministic QC convergence schedule.
type ConvergencePolicy struct {
	MaxQCRounds      int
	FreezeAfterRound int
	BlockerQuotas    []int
}

// EffectiveFreezeRound returns the relative round F after which QC enters frozen verification mode.
// If 0 < FreezeAfterRound < MaxQCRounds, it returns FreezeAfterRound; otherwise max(1, MaxQCRounds-1).
func (p ConvergencePolicy) EffectiveFreezeRound() int {
	if p.MaxQCRounds <= 1 {
		return 1
	}
	if p.FreezeAfterRound > 0 && p.FreezeAfterRound < p.MaxQCRounds {
		return p.FreezeAfterRound
	}
	return p.MaxQCRounds - 1
}

// IsFrozenRelRound reports whether the given 1-based relative effective round is frozen (relRound > F).
func (p ConvergencePolicy) IsFrozenRelRound(relRound int) bool {
	if relRound <= 0 {
		return false
	}
	return relRound > p.EffectiveFreezeRound()
}

// QuotaForRelRound returns the maximum number of new blockers allowed in the given 1-based
// relative effective round. limited == false means unlimited (Round 1 default, or explicit <= 0
// at index 0). Frozen rounds (relRound > F) always return (0, true).
func (p ConvergencePolicy) QuotaForRelRound(relRound int) (limit int, limited bool) {
	if relRound <= 0 {
		relRound = 1
	}
	freezeRound := p.EffectiveFreezeRound()
	if relRound > freezeRound {
		return 0, true
	}
	if len(p.BlockerQuotas) == 0 {
		switch relRound {
		case 1:
			return 0, false
		case 2:
			return 2, true
		default:
			return 1, true
		}
	}
	idx := relRound - 1
	if relRound == 1 {
		if p.BlockerQuotas[0] <= 0 {
			return 0, false
		}
		return p.BlockerQuotas[0], true
	}
	if idx < len(p.BlockerQuotas) {
		q := p.BlockerQuotas[idx]
		if q < 0 {
			q = 0
		}
		return q, true
	}
	return 1, true
}

// NonHostToolCapForRelRound computes the per-session non-host tool call cap for relRound.
// Round 1 preserves round1Baseline (0 = uncapped); Round 2..F halves round1Baseline (or uses
// DefaultIncrementalQCNonHostToolCap when round1Baseline <= 0); Frozen rounds (> F) always use
// FrozenQCNonHostToolCap (10).
func (p ConvergencePolicy) NonHostToolCapForRelRound(relRound, round1Baseline int) int {
	if relRound <= 1 {
		if round1Baseline > 0 {
			return round1Baseline
		}
		return 0
	}
	if p.IsFrozenRelRound(relRound) {
		return FrozenQCNonHostToolCap
	}
	if round1Baseline > 0 {
		return max(1, round1Baseline/2)
	}
	return DefaultIncrementalQCNonHostToolCap
}

// FrozenNonHostToolCap scales the verification-level non-host tool call cap for frozen rounds
// based on the number of currently open blockers: min(24, max(12, 4*openBlockers+4)).
func FrozenNonHostToolCap(openBlockers int) int {
	if openBlockers < 0 {
		openBlockers = 0
	}
	return min(MaxFrozenQCNonHostToolCap, max(MinFrozenQCNonHostToolCap, 4*openBlockers+4))
}

// DeltaLineSet checks whether a workspace-relative file path and 1-based line number fall within
// the incremental diff window for the current QC round.
type DeltaLineSet interface {
	Contains(workspaceRelPath string, line int) bool
}

// LineSpan is an inclusive 1-based line range [Start, End].
type LineSpan struct {
	Start int
	End   int
}

// UnifiedDiffDeltaSpans is a DeltaLineSet parsed from `git diff -U0 <prev_round_sha>..HEAD`.
type UnifiedDiffDeltaSpans struct {
	spans map[string][]LineSpan
}

var unifiedDiffHunkRE = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

// ParseUnifiedDiffDeltaSpans parses unified diff output (typically `git diff -U0 prev..HEAD`)
// and expands each hunk's target-file line range by +/- margin lines.
func ParseUnifiedDiffDeltaSpans(diffText string, margin int) *UnifiedDiffDeltaSpans {
	if margin < 0 {
		margin = 0
	}
	out := &UnifiedDiffDeltaSpans{spans: make(map[string][]LineSpan)}
	var currentPath string
	for _, rawLine := range strings.Split(strings.ReplaceAll(diffText, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(rawLine, "+++ ") {
			currentPath = parseUnifiedDiffPlusPath(rawLine)
			continue
		}
		if currentPath == "" || !strings.HasPrefix(rawLine, "@@ ") {
			continue
		}
		m := unifiedDiffHunkRE.FindStringSubmatch(rawLine)
		if len(m) < 2 {
			continue
		}
		newStart, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		newCount := 1
		if len(m) >= 3 && m[2] != "" {
			if parsed, countErr := strconv.Atoi(m[2]); countErr == nil {
				newCount = parsed
			}
		}
		var start, end int
		if newCount <= 0 {
			anchor := max(1, newStart)
			start = max(1, anchor-margin)
			end = anchor + margin
		} else {
			start = max(1, newStart-margin)
			end = newStart + newCount - 1 + margin
		}
		out.spans[currentPath] = append(out.spans[currentPath], LineSpan{Start: start, End: end})
	}
	for file, list := range out.spans {
		out.spans[file] = mergeLineSpans(list)
	}
	return out
}

func parseUnifiedDiffPlusPath(line string) string {
	rest := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
	if rest == "" || rest == "/dev/null" {
		return ""
	}
	if idx := strings.IndexByte(rest, '\t'); idx >= 0 {
		rest = rest[:idx]
	}
	rest = strings.Trim(rest, `"`)
	rest = strings.TrimPrefix(rest, "b/")
	return normalizeDeltaPath(rest)
}

func normalizeDeltaPath(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), `\`, "/")
	if p == "" {
		return ""
	}
	cleaned := path.Clean(p)
	cleaned = strings.TrimPrefix(cleaned, "./")
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "." || cleaned == "" {
		return ""
	}
	return cleaned
}

func mergeLineSpans(spans []LineSpan) []LineSpan {
	if len(spans) <= 1 {
		return spans
	}
	slices.SortFunc(spans, func(a, b LineSpan) int {
		if a.Start != b.Start {
			if a.Start < b.Start {
				return -1
			}
			return 1
		}
		if a.End < b.End {
			return -1
		}
		if a.End > b.End {
			return 1
		}
		return 0
	})
	merged := make([]LineSpan, 0, len(spans))
	curr := spans[0]
	for _, s := range spans[1:] {
		if s.Start <= curr.End+1 {
			if s.End > curr.End {
				curr.End = s.End
			}
			continue
		}
		merged = append(merged, curr)
		curr = s
	}
	merged = append(merged, curr)
	return merged
}

// Contains reports whether line falls inside any expanded diff hunk for workspaceRelPath.
func (d *UnifiedDiffDeltaSpans) Contains(workspaceRelPath string, line int) bool {
	if d == nil || line <= 0 {
		return false
	}
	norm := normalizeDeltaPath(workspaceRelPath)
	if norm == "" {
		return false
	}
	for _, span := range d.spans[norm] {
		if line >= span.Start && line <= span.End {
			return true
		}
	}
	return false
}

// IsEmpty reports whether no changed file spans were parsed.
func (d *UnifiedDiffDeltaSpans) IsEmpty() bool {
	return d == nil || len(d.spans) == 0
}

// FormatSummary renders a deterministic bullet list of changed files and allowed line ranges
// for Round 2..F prompts.
func (d *UnifiedDiffDeltaSpans) FormatSummary() string {
	if d.IsEmpty() {
		return ""
	}
	files := make([]string, 0, len(d.spans))
	for f := range d.spans {
		files = append(files, f)
	}
	sort.Strings(files)
	var b strings.Builder
	for _, f := range files {
		spans := d.spans[f]
		parts := make([]string, 0, len(spans))
		for _, s := range spans {
			parts = append(parts, fmt.Sprintf("%d-%d", s.Start, s.End))
		}
		fmt.Fprintf(&b, "- `%s`: lines %s\n", f, strings.Join(parts, ", "))
	}
	return strings.TrimRight(b.String(), "\n")
}
