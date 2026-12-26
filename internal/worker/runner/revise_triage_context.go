package runner

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/redact"
)

const (
	reviseTriageDowngradeAction = "downgrade_to_nit"
	reviseTriageSummaryLineMax  = 160
	reviseTriageReasonMax       = 512
	reviseTriageOpenedLimit     = 4
)

// ReviseTriageDowngradedIssue records a blocker adjudicated as a non-blocking nit by
// revise_triage so later QC rounds cannot resurrect it under an old or new ID.
type ReviseTriageDowngradedIssue struct {
	ID     string
	Code   string
	Path   string
	Reason string
}

func isTriageDowngradeEntry(entry session.QCNegotiationEntry) bool {
	return strings.EqualFold(strings.TrimSpace(entry.Actor), reviseTriageAuditActor) &&
		strings.EqualFold(strings.TrimSpace(entry.Action), reviseTriageDowngradeAction)
}

func triageRoundInScope(entryRound, currentRound int) bool {
	if entryRound <= 0 || currentRound <= 0 {
		return true
	}
	return entryRound < currentRound
}

func issueOpenedRound(issue session.QCIssue) int {
	if issue.OpenedRound > 0 {
		return issue.OpenedRound
	}
	return 1
}

func triageDowngradedIssuesFromLedger(ledger *session.QCLedger, currentRound int, redactor *redact.Redactor) []ReviseTriageDowngradedIssue {
	if ledger == nil {
		return nil
	}
	issues := ledger.AllIssues()
	records := make([]ReviseTriageDowngradedIssue, 0)
	indices := make(map[string]int)
	for _, rawIssue := range issues {
		issue := scrubIssueForTriage(rawIssue, redactor)
		for _, entry := range issue.NegotiationHistory {
			if !isTriageDowngradeEntry(entry) || !triageRoundInScope(entry.Round, currentRound) {
				continue
			}
			record := ReviseTriageDowngradedIssue{
				ID:     strings.TrimSpace(issue.ID),
				Code:   strings.TrimSpace(issue.Code),
				Path:   strings.TrimSpace(issue.Path),
				Reason: sanitizeTriageNoticeField(entry.Rationale, reviseTriageReasonMax),
			}
			if idx, ok := indices[record.ID]; ok {
				records[idx] = record
				continue
			}
			indices[record.ID] = len(records)
			records = append(records, record)
		}
	}
	return records
}

func formatTriageAntiResurrectionNotice(records []ReviseTriageDowngradedIssue) string {
	if len(records) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Binding Anti-Resurrection Notice\n\n")
	b.WriteString("The following issues were adjudicated as non-blocking `nit` by `revise_triage`. They MUST NOT be re-escalated to `blocker`, neither under the same ID nor re-filed under a new ID:\n")
	for _, record := range records {
		fmt.Fprintf(&b, "- %s", record.ID)
		if record.Code != "" {
			fmt.Fprintf(&b, " [%s]", record.Code)
		}
		if record.Path != "" {
			fmt.Fprintf(&b, " (path: %s)", record.Path)
		}
		if record.Reason != "" {
			fmt.Fprintf(&b, " — reason: %s", record.Reason)
		}
		b.WriteByte('\n')
	}
	return strings.TrimSpace(b.String())
}

// collectReviseTriageOperatorBoardMessages gathers operator-authored node board messages
// addressed to the QC session. It fails open: a fetch error logs a warning and yields no
// context so revise_triage still runs.
func (r *WorkerRunner) collectReviseTriageOperatorBoardMessages(ctx context.Context, st *runState, redactor *redact.Redactor) string {
	if st == nil {
		return ""
	}
	entries, err := r.loadReviseTriageBoardConversation(ctx, st)
	if err != nil {
		st.emitReviseTriageWarning("revise triage: operator board messages unavailable, continuing without them: " + err.Error())
		return ""
	}
	return formatReviseTriageOperatorBoardMessages(entries, st.req.Epoch, redactor)
}

func (r *WorkerRunner) loadReviseTriageBoardConversation(ctx context.Context, st *runState) ([]session.ConversationEntry, error) {
	if st == nil {
		return nil, nil
	}
	if r == nil || r.deps.ControlPlane == nil {
		return nil, nil
	}
	entries, _, err := r.deps.ControlPlane.ListConversation(ctx, 0)
	if err != nil {
		return nil, err
	}
	return entries, nil
}

// formatReviseTriageOperatorBoardMessages filters to current-epoch operator messages that
// reach QC, scrubs secrets from every full message before any truncation, and keeps the
// newest messages within the byte budget in chronological order.
func formatReviseTriageOperatorBoardMessages(entries []session.ConversationEntry, epoch uint64, redactor *redact.Redactor) string {
	filtered := filterReviseTriageOperatorBoardEntries(entries, epoch)
	if len(filtered) == 0 {
		return ""
	}
	sort.SliceStable(filtered, func(i, j int) bool { return filtered[i].TimelineSeq < filtered[j].TimelineSeq })
	lines := formatReviseTriageOperatorBoardLines(filtered, redactor)
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(selectNewestReviseTriageBoardLines(lines), "\n")
}

func filterReviseTriageOperatorBoardEntries(entries []session.ConversationEntry, epoch uint64) []session.ConversationEntry {
	filtered := make([]session.ConversationEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.Archived || entry.Kind != session.ConversationKindHumanMessage {
			continue
		}
		if epoch > 0 && entry.Epoch != epoch {
			continue
		}
		if entry.Source.EffectiveKind() == session.CallerKindMCP {
			continue
		}
		if !session.InterjectionTargetIncludesRole(entry.Target, session.InterjectionTargetQC) {
			continue
		}
		if strings.TrimSpace(entry.Text) == "" {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

func formatReviseTriageOperatorBoardLines(entries []session.ConversationEntry, redactor *redact.Redactor) []string {
	lines := make([]string, 0, len(entries))
	for _, entry := range entries {
		text := strings.TrimSpace(entry.Text)
		if redactor != nil {
			text = strings.TrimSpace(redactor.Scrub(text))
		}
		if text == "" {
			continue
		}
		// Escape closing tags before measuring so the newest-first budget reflects the final
		// prompt bytes and escaping expansion cannot evict the latest operator ruling later.
		line := escapeUntrustedContent(fmt.Sprintf("[seq %d, epoch %d] %s", entry.TimelineSeq, entry.Epoch, text), reviseTriageOperatorBoardMessagesMaxBytes)
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func selectNewestReviseTriageBoardLines(lines []string) []string {
	selected := make([]string, 0, len(lines))
	total := 0
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		add := len(line)
		if len(selected) > 0 {
			add++
		}
		if total+add > reviseTriageOperatorBoardMessagesMaxBytes {
			if len(selected) == 0 {
				selected = append(selected, line)
			}
			break
		}
		selected = append(selected, line)
		total += add
	}
	for i, j := 0, len(selected)-1; i < j; i, j = i+1, j-1 {
		selected[i], selected[j] = selected[j], selected[i]
	}
	return selected
}

const reviseTriagePriorQCRoundCap = 64

func formatPriorQCRoundsForTriage(ledger *session.QCLedger, currentRound int, redactor *redact.Redactor) string {
	if ledger == nil || currentRound <= 1 {
		return ""
	}
	issues := ledger.AllIssues()
	if len(issues) == 0 {
		return ""
	}
	lines := make([]string, 0, min(currentRound-1, reviseTriagePriorQCRoundCap))
	for round := 1; round < currentRound; round++ {
		if line, ok := formatPriorQCRoundLine(issues, round, redactor); ok {
			lines = append(lines, line)
		}
	}
	return joinPriorRoundLinesWithinBudget(lines, reviseTriagePriorQCRoundsMaxBytes)
}

// scrubIssueForTriage redacts every free-text field before whitespace normalization,
// per-issue clipping, or round selection so a credential spanning a clip boundary can
// never survive as an unmatched fragment.
func scrubIssueForTriage(issue session.QCIssue, redactor *redact.Redactor) session.QCIssue {
	if redactor == nil {
		return issue
	}
	issue.Code = redactor.Scrub(issue.Code)
	issue.Message = redactor.Scrub(issue.Message)
	issue.Path = redactor.Scrub(issue.Path)
	issue.CanonicalPath = redactor.Scrub(issue.CanonicalPath)
	issue.Evidence = redactor.Scrub(issue.Evidence)
	issue.RepairHint = redactor.Scrub(issue.RepairHint)
	issue.RealisticTrigger = redactor.Scrub(issue.RealisticTrigger)
	issue.ReproSnippet = redactor.Scrub(issue.ReproSnippet)
	issue.ReproFile = redactor.Scrub(issue.ReproFile)
	issue.ResolutionEvidence = redactor.Scrub(issue.ResolutionEvidence)
	if len(issue.NegotiationHistory) > 0 {
		history := make([]session.QCNegotiationEntry, len(issue.NegotiationHistory))
		copy(history, issue.NegotiationHistory)
		for i := range history {
			history[i].Rationale = redactor.Scrub(history[i].Rationale)
		}
		issue.NegotiationHistory = history
	}
	return issue
}

// issueResolvedByRound reconstructs whether an issue was closed as of the given round.
// Legacy snapshots persisted before ResolvedRound existed carry Resolved=true with
// ResolvedRound==0; those are treated explicitly as resolved for every round.
func issueResolvedByRound(issue session.QCIssue, round int) bool {
	if issue.ResolvedRound > 0 {
		return issue.ResolvedRound <= round
	}
	return issue.Resolved
}

func formatPriorQCRoundLine(issues []session.QCIssue, round int, redactor *redact.Redactor) (string, bool) {
	openIDs, closedIDs, downgradedIDs := make([]string, 0), make([]string, 0), make([]string, 0)
	openedSummaries := make([]string, 0)
	for _, rawIssue := range issues {
		issue := scrubIssueForTriage(rawIssue, redactor)
		opened := issueOpenedRound(issue)
		if opened > round {
			continue
		}
		downgraded := issueTriageDowngradedBy(issue, round)
		switch {
		case issueResolvedByRound(issue, round):
			closedIDs = append(closedIDs, issue.ID)
		case downgraded:
			downgradedIDs = append(downgradedIDs, issue.ID)
		default:
			openIDs = append(openIDs, issue.ID)
		}
		if opened == round {
			openedSummaries = append(openedSummaries, summarizeTriageIssue(issue))
		}
	}
	if len(openIDs) == 0 && len(closedIDs) == 0 && len(downgradedIDs) == 0 && len(openedSummaries) == 0 {
		return "", false
	}
	summary := "no new issues opened"
	if len(openedSummaries) > 0 {
		summary = compactOpenedSummaries(openedSummaries)
	}
	line := fmt.Sprintf("Round %d: open=[%s] closed=[%s] triage_downgraded=[%s] summary=%s",
		round, strings.Join(openIDs, ","), strings.Join(closedIDs, ","), strings.Join(downgradedIDs, ","), summary)
	return line, true
}

func compactOpenedSummaries(summaries []string) string {
	if len(summaries) <= reviseTriageOpenedLimit {
		return strings.Join(summaries, "; ")
	}
	kept := strings.Join(summaries[:reviseTriageOpenedLimit], "; ")
	return fmt.Sprintf("%s (+%d more)", kept, len(summaries)-reviseTriageOpenedLimit)
}

// joinPriorRoundLinesWithinBudget keeps the newest prior rounds when the full
// ledger exceeds the triage context budget, preserving chronological order.
func joinPriorRoundLinesWithinBudget(lines []string, maxBytes int) string {
	if len(lines) == 0 {
		return ""
	}
	selected := make([]string, 0, len(lines))
	total := 0
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if len(selected) == 0 && len(line) > maxBytes {
			line = truncateUTF8Bytes(line, maxBytes)
		}
		add := len(line)
		if len(selected) > 0 {
			add++
		}
		if total+add > maxBytes {
			break
		}
		selected = append(selected, line)
		total += add
	}
	for i, j := 0, len(selected)-1; i < j; i, j = i+1, j-1 {
		selected[i], selected[j] = selected[j], selected[i]
	}
	return strings.Join(selected, "\n")
}

func issueTriageDowngradedBy(issue session.QCIssue, round int) bool {
	for _, entry := range issue.NegotiationHistory {
		if !isTriageDowngradeEntry(entry) {
			continue
		}
		if entry.Round <= 0 || entry.Round <= round {
			return true
		}
	}
	return false
}

func summarizeTriageIssue(issue session.QCIssue) string {
	summary := strings.TrimSpace(issue.Code)
	message := sanitizeTriageNoticeField(issue.Message, reviseTriageSummaryLineMax)
	switch {
	case summary != "" && message != "":
		summary = summary + ": " + message
	case message != "":
		summary = message
	}
	if issue.Path != "" {
		summary = summary + " (" + strings.TrimSpace(issue.Path) + ")"
	}
	return truncateUTF8Bytes(summary, reviseTriageSummaryLineMax)
}

func sanitizeTriageNoticeField(value string, maxBytes int) string {
	cleaned := strings.Join(strings.Fields(value), " ")
	return truncateUTF8Bytes(cleaned, maxBytes)
}

func loadReviseTriageReproExcerpts(qcReprosDir string, issues []session.QCIssue, redactor *redact.Redactor) []string {
	if len(issues) == 0 {
		return nil
	}
	dir := strings.TrimSpace(qcReprosDir)
	if dir == "" {
		return nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()

	excerpts := make([]string, len(issues))
	remaining := reviseTriageTotalReproExcerptsMaxBytes
	for i, issue := range issues {
		if remaining <= 0 {
			break
		}
		excerpt := readReviseTriageReproExcerpt(root, issue.ReproFile, redactor, remaining)
		if excerpt == "" {
			continue
		}
		excerpts[i] = excerpt
		remaining -= len(excerpt)
	}
	return excerpts
}

func readReviseTriageReproExcerpt(root *os.Root, rawReproFile string, redactor *redact.Redactor, remainingBudget int) string {
	if root == nil || remainingBudget <= 0 {
		return ""
	}
	rel, err := session.ValidateQCReproFileLexical(rawReproFile)
	if err != nil || rel == "" {
		return ""
	}
	if hasSymlinkSegment(root, rel) {
		return ""
	}
	info, err := root.Lstat(rel)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || info.IsDir() || !info.Mode().IsRegular() {
		return ""
	}
	raw, readTruncated, ok := readBoundedRegularFile(root, rel, reviseTriageReproFileReadMaxBytes)
	if !ok {
		return ""
	}
	text := strings.ToValidUTF8(string(raw), "\uFFFD")
	if redactor != nil {
		text = redactor.Scrub(text)
	}
	if strings.TrimSpace(text) == "" {
		return ""
	}
	return boundReviseTriageReproExcerpt(text, readTruncated, minInt(reviseTriageReproFileExcerptMaxBytes, remainingBudget))
}

func hasSymlinkSegment(root *os.Root, rel string) bool {
	parts := strings.Split(rel, "/")
	for i := range parts {
		cur := strings.Join(parts[:i+1], "/")
		info, err := root.Lstat(cur)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

func readBoundedRegularFile(root *os.Root, rel string, maxBytes int) ([]byte, bool, bool) {
	f, err := root.Open(rel)
	if err != nil {
		return nil, false, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, false, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, false, false
	}
	if len(raw) > maxBytes {
		return raw[:maxBytes], true, true
	}
	return raw, false, true
}

func boundReviseTriageReproExcerpt(text string, forceTruncated bool, limit int) string {
	if limit <= 0 {
		return ""
	}
	escaped := escapeUntrustedContent(text, len(text)*4+64)
	if !forceTruncated && len(escaped) <= limit {
		return escaped
	}
	if limit <= len(reviseTriageReproExcerptTruncatedMark) {
		return ""
	}
	prefix := escapeUntrustedContent(text, limit-len(reviseTriageReproExcerptTruncatedMark))
	return prefix + reviseTriageReproExcerptTruncatedMark
}
