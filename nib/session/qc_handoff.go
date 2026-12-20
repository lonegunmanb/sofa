package session

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const qcHandoffGraceExhaustedDenyReason = "QC context pressure handoff grace exhausted: call sofa_qc_handoff now with audited_files, verified_findings, open_issue_ids, overlay_test_design, overlay_test_status, and remaining_checks"

const qcHandoffCheckpointReadyDenyReason = "QC handoff recorded: finish your final response without additional tool calls; the host will open a fresh read-only QC session in the same QC round"

const (
	maxQCHandoffFiles         = 64
	maxQCHandoffFindings      = 32
	maxQCHandoffIssueIDs      = 32
	maxQCHandoffRemaining     = 32
	maxQCHandoffItemChars     = 1024
	maxQCHandoffOverlayChars  = 4096
	maxQCHandoffPromptItems   = 12
	maxQCHandoffPromptChars   = 320
	maxQCHandoffLedgerIssues  = 40
	maxQCHandoffHistoryRuling = 5
)

// QCHandoffSummary is the structured, workspace-mutation-free handoff payload recorded by a
// read-only QC session at the 80% context-pressure watermark.
type QCHandoffSummary struct {
	AuditedFiles      []string `json:"audited_files"`
	VerifiedFindings  []string `json:"verified_findings"`
	OpenIssueIDs      []string `json:"open_issue_ids"`
	OverlayTestDesign string   `json:"overlay_test_design"`
	OverlayTestStatus string   `json:"overlay_test_status"`
	RemainingChecks   []string `json:"remaining_checks"`
}

// NormalizeAndValidate trims, bounds, and validates the QC handoff summary in place.
func (s *QCHandoffSummary) NormalizeAndValidate() error {
	if s == nil {
		return errors.New("qc handoff summary is required")
	}
	s.AuditedFiles = normalizeQCHandoffList(s.AuditedFiles, maxQCHandoffFiles, maxQCHandoffItemChars)
	s.VerifiedFindings = normalizeQCHandoffList(s.VerifiedFindings, maxQCHandoffFindings, maxQCHandoffItemChars)
	s.OpenIssueIDs = normalizeQCHandoffList(s.OpenIssueIDs, maxQCHandoffIssueIDs, 128)
	s.RemainingChecks = normalizeQCHandoffList(s.RemainingChecks, maxQCHandoffRemaining, maxQCHandoffItemChars)
	s.OverlayTestDesign = truncateQCHandoffText(strings.TrimSpace(s.OverlayTestDesign), maxQCHandoffOverlayChars)
	s.OverlayTestStatus = truncateQCHandoffText(strings.TrimSpace(s.OverlayTestStatus), maxQCHandoffItemChars)
	if len(s.AuditedFiles) == 0 {
		return errors.New("audited_files must contain at least one file already audited")
	}
	if len(s.RemainingChecks) == 0 {
		return errors.New("remaining_checks must contain at least one remaining audit step")
	}
	return nil
}

// Clone returns a defensive copy of the summary.
func (s QCHandoffSummary) Clone() QCHandoffSummary {
	return QCHandoffSummary{
		AuditedFiles:      slices.Clone(s.AuditedFiles),
		VerifiedFindings:  slices.Clone(s.VerifiedFindings),
		OpenIssueIDs:      slices.Clone(s.OpenIssueIDs),
		OverlayTestDesign: s.OverlayTestDesign,
		OverlayTestStatus: s.OverlayTestStatus,
		RemainingChecks:   slices.Clone(s.RemainingChecks),
	}
}

func sanitizeQCHandoffSummary(s QCHandoffSummary, scrub func(string) string) QCHandoffSummary {
	if scrub == nil {
		return s.Clone()
	}
	out := QCHandoffSummary{
		AuditedFiles:      scrubQCHandoffList(s.AuditedFiles, scrub),
		VerifiedFindings:  scrubQCHandoffList(s.VerifiedFindings, scrub),
		OpenIssueIDs:      scrubQCHandoffList(s.OpenIssueIDs, scrub),
		OverlayTestDesign: scrub(s.OverlayTestDesign),
		OverlayTestStatus: scrub(s.OverlayTestStatus),
		RemainingChecks:   scrubQCHandoffList(s.RemainingChecks, scrub),
	}
	return out
}

func scrubQCHandoffList(items []string, scrub func(string) string) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = scrub(item)
	}
	return out
}

func normalizeQCHandoffList(items []string, maxCount, maxChars int) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(items), maxCount))
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		out = append(out, truncateQCHandoffText(trimmed, maxChars))
		if len(out) >= maxCount {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func truncateQCHandoffText(text string, maxChars int) string {
	if maxChars <= 0 || len(text) <= maxChars {
		return text
	}
	cut := maxChars
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…[truncated]"
}

// SanitizeQCHandoffSummary scrubs the complete summary payload before any presentation bounds apply.
func (g *GateController) SanitizeQCHandoffSummary(summary QCHandoffSummary) QCHandoffSummary {
	if g == nil {
		return summary.Clone()
	}
	g.mu.Lock()
	scrub := g.scrub
	g.mu.Unlock()
	return sanitizeQCHandoffSummary(summary, scrub)
}

// scrubQCHandoffText applies the configured secret scrubber to a complete ledger string before
// presentation truncation limits are applied.
func (g *GateController) scrubQCHandoffText(text string) string {
	if g == nil {
		return text
	}
	g.mu.Lock()
	scrub := g.scrub
	g.mu.Unlock()
	if scrub == nil {
		return text
	}
	return scrub(text)
}

// FormatQCHandoffSummary renders a compact markdown representation of the structured QC handoff.
func FormatQCHandoffSummary(s QCHandoffSummary) string {
	var b strings.Builder
	writeQCHandoffList(&b, "Files Already Audited", s.AuditedFiles, "none recorded")
	writeQCHandoffList(&b, "Verified Findings / Draft Issues", s.VerifiedFindings, "none recorded")
	writeQCHandoffList(&b, "Open QC Issue Ledger IDs", s.OpenIssueIDs, "none recorded")
	b.WriteString("### Overlay Test\n")
	if s.OverlayTestDesign == "" {
		b.WriteString("- Design: none recorded\n")
	} else {
		b.WriteString("- Design: ")
		b.WriteString(s.OverlayTestDesign)
		b.WriteString("\n")
	}
	if s.OverlayTestStatus == "" {
		b.WriteString("- Status: none recorded\n")
	} else {
		b.WriteString("- Status: ")
		b.WriteString(s.OverlayTestStatus)
		b.WriteString("\n")
	}
	writeQCHandoffList(&b, "Remaining Checks", s.RemainingChecks, "none recorded")
	return strings.TrimSpace(b.String())
}

func writeQCHandoffList(b *strings.Builder, title string, items []string, empty string) {
	b.WriteString("### ")
	b.WriteString(title)
	b.WriteString("\n")
	if len(items) == 0 {
		b.WriteString("- ")
		b.WriteString(empty)
		b.WriteString("\n")
		return
	}
	for _, item := range items {
		b.WriteString("- ")
		b.WriteString(item)
		b.WriteString("\n")
	}
}

func buildQCHandoffPrompt(
	initialPrompt string,
	summary QCHandoffSummary,
	hasSummary bool,
	forcedLedgerHandoff bool,
	issues []QCIssue,
	scrub func(string) string,
) string {
	var b strings.Builder
	b.WriteString("[QC CONTEXT HANDOFF]\n")
	b.WriteString("A fresh 0%-load QC session continues the SAME QC round in read-only mode. ")
	b.WriteString("The frozen commit pin, workspace, QC issue ledger, and prior triage rulings were retained. ")
	b.WriteString("Do not restart the audit from scratch and do not mutate the workspace.\n\n")
	b.WriteString("## 1. Structured QC Handoff Summary\n")
	switch {
	case hasSummary:
		b.WriteString(FormatQCHandoffSummary(summary))
	case forcedLedgerHandoff:
		b.WriteString("The handoff grace window expired without a structured handoff; continue from the retained QC ledger below without repeating completed checks.\n")
	default:
		b.WriteString("No structured QC handoff was recorded; continue from the retained QC ledger below.\n")
	}
	b.WriteString("\n## 2. Retained QC Issue Ledger & Triage Rulings\n")
	b.WriteString(formatQCLedgerForHandoff(issues, scrub))
	b.WriteString("\n## 3. Original QC Goal & Criteria\n")
	b.WriteString(strings.TrimSpace(initialPrompt))
	b.WriteString("\n\n## 4. Next Steps\n")
	if hasSummary {
		b.WriteString(qcOverlayContinuationGuidance(summary))
		b.WriteString(" Address only the remaining checks, and update the ledger with ")
		b.WriteString("sofa_qc_open_issues")
		b.WriteString("/")
		b.WriteString("sofa_qc_resolve_issues")
		b.WriteString(" as needed. When the audit is complete, call ")
		b.WriteString("sofa_qc_submit_verdict")
		b.WriteString(". Do not open new issues that were already resolved or rejected by prior triage rulings.\n")
	} else {
		b.WriteString("Resume the remaining QC checks from the retained ledger, preserve all prior triage rulings, and call ")
		b.WriteString("sofa_qc_submit_verdict")
		b.WriteString(" only when the audit is complete.\n")
	}
	return strings.TrimSpace(b.String())
}

func qcOverlayContinuationGuidance(summary QCHandoffSummary) string {
	switch classifyQCOverlayTestStatus(summary.OverlayTestStatus) {
	case "completed":
		return "Reuse the recorded overlay test result from the handoff summary above; the single authorized overlay run is already complete, so do NOT run or restart the overlay test."
	case "running":
		return "The overlay test is already in flight under the recorded process/session ID; recover the existing process result instead of starting another overlay run."
	case "not_run":
		return "Run or finish the single already-designed overlay test once (do not repeat it if it has already run)."
	default:
		return "Use the submitted overlay test status above to decide what to do: reuse a completed result, recover an in-flight process result instead of starting another run, and start the single already-designed overlay test only if it has not run yet."
	}
}

func classifyQCOverlayTestStatus(status string) string {
	lower := strings.ToLower(strings.TrimSpace(status))
	if lower == "" {
		return "unknown"
	}
	containsAny := func(needles ...string) bool {
		for _, needle := range needles {
			if strings.Contains(lower, needle) {
				return true
			}
		}
		return false
	}
	switch {
	case containsAny(
		"not yet started", "not yet begun", "not yet run",
		"not started", "not run", "not-run", "not begun",
		"unrun", "unstarted", "never run", "never started",
	):
		return "not_run"
	case containsAny(
		"completed", "complete", "finished", "done", "passed", "failed", "succeeded",
		"no longer running",
	):
		return "completed"
	case containsAny(
		"running", "in progress", "in-progress", "in flight", "in-flight",
		"ongoing", "active", "executing", "started", "launched", "live",
	):
		return "running"
	case containsAny("designed", "planned", "pending", "todo", "design only", "design recorded"):
		return "not_run"
	default:
		return "unknown"
	}
}

func formatQCLedgerForHandoff(issues []QCIssue, scrub func(string) string) string {
	if len(issues) == 0 {
		return "No issues recorded in the QC ledger yet.\n"
	}
	scrubText := func(text string) string {
		if scrub == nil {
			return text
		}
		return scrub(text)
	}
	cloned := slices.Clone(issues)
	slices.SortStableFunc(cloned, func(a, b QCIssue) int {
		return strings.Compare(a.ID, b.ID)
	})
	var b strings.Builder
	if len(cloned) > maxQCHandoffLedgerIssues {
		cloned = cloned[:maxQCHandoffLedgerIssues]
		fmt.Fprintf(&b, "Showing first %d ledger issues.\n", maxQCHandoffLedgerIssues)
	}
	for _, issue := range cloned {
		status := "open"
		if issue.Resolved {
			status = "resolved"
		}
		fmt.Fprintf(&b, "- [%s] %s severity=%s criterion=%s code=%s", status, issue.ID, issue.Severity, issue.Criterion, issue.Code)
		if issue.Path != "" {
			fmt.Fprintf(&b, " path=%s", truncateQCHandoffText(scrubText(issue.Path), maxQCHandoffPromptChars))
		}
		if issue.ResolvedRound > 0 {
			fmt.Fprintf(&b, " resolved_round=%d", issue.ResolvedRound)
		}
		if issue.OpenedRound > 0 {
			fmt.Fprintf(&b, " opened_round=%d", issue.OpenedRound)
		}
		b.WriteString("\n")
		if msg := truncateQCHandoffText(strings.TrimSpace(scrubText(issue.Message)), maxQCHandoffPromptChars); msg != "" {
			fmt.Fprintf(&b, "  message: %s\n", msg)
		}
		if issue.Resolved && strings.TrimSpace(issue.ResolutionEvidence) != "" {
			fmt.Fprintf(&b, "  resolution_evidence: %s\n", truncateQCHandoffText(strings.TrimSpace(scrubText(issue.ResolutionEvidence)), maxQCHandoffPromptChars))
		}
		history := issue.NegotiationHistory
		if len(history) > maxQCHandoffHistoryRuling {
			history = history[len(history)-maxQCHandoffHistoryRuling:]
		}
		for _, ruling := range history {
			fmt.Fprintf(&b, "  ruling round=%d actor=%s action=%s rationale=%s\n",
				ruling.Round, ruling.Actor, ruling.Action,
				truncateQCHandoffText(strings.TrimSpace(scrubText(ruling.Rationale)), maxQCHandoffPromptChars))
		}
	}
	return b.String()
}
