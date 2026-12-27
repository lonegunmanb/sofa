package session

import (
	"fmt"
	"slices"
	"strings"

	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
)

const (
	// DefaultRecentDiaryMaxEntries bounds how many recent checkpoint diaries are re-injected.
	DefaultRecentDiaryMaxEntries = 2
	// DefaultRecentDiaryMaxBytes caps every formatted recent diary summary to 4 KiB.
	DefaultRecentDiaryMaxBytes = 4096
	// DefaultHandoffDiaryMaxBytes caps controlled-handoff diary summaries to 16 KiB so dense
	// file:line:symbol coordinates survive without truncation.
	DefaultHandoffDiaryMaxBytes = 16 * 1024

	recentDiaryHeader          = "## Recent Checkpoint Diaries"
	recentDiaryTruncatedSuffix = "\n... [truncated]"
)

// CheckpointDiary is a prompt-only projection of a persisted checkpoint diary. It does not replace
// DiaryInput or checkpoint.CheckpointEnvelope and adds sequence identity for recent-window prompts.
type CheckpointDiary struct {
	Seq       uint64
	Completed []string
	NextSteps []string
	Decisions []string
	Blockers  []string
	Notes     []string
}

// CheckpointDiaryFromInput maps the persisted DiaryInput schema into a prompt-only CheckpointDiary.
// Open questions become blockers; hypotheses and test evidence become notes.
func CheckpointDiaryFromInput(seq uint64, diary DiaryInput) CheckpointDiary {
	notes := make([]string, 0, len(diary.Hypotheses)+len(diary.TestEvidence))
	notes = append(notes, diary.Hypotheses...)
	notes = append(notes, diary.TestEvidence...)
	return CheckpointDiary{
		Seq:       seq,
		Completed: slices.Clone(diary.Completed),
		NextSteps: slices.Clone(diary.NextSteps),
		Decisions: slices.Clone(diary.Decisions),
		Blockers:  slices.Clone(diary.OpenQuestions),
		Notes:     notes,
	}
}

// CheckpointDiaryFromTimeline converts a timeline checkpoint projection.
func CheckpointDiaryFromTimeline(checkpoint TimelineCheckpoint) CheckpointDiary {
	return CheckpointDiaryFromInput(checkpoint.Seq, checkpoint.Diary)
}

// CheckpointDiaryFromRecord converts a persisted checkpoint envelope.
func CheckpointDiaryFromRecord(record nibcheckpoint.CheckpointEnvelope) CheckpointDiary {
	return CheckpointDiaryFromInput(record.Seq, record.Diary)
}

// FormatRecentDiarySummary formats the latest two checkpoint diaries within the default 4 KiB budget.
func FormatRecentDiarySummary(diaries []CheckpointDiary) string {
	return FormatRecentDiarySummaryWithLimit(diaries, DefaultRecentDiaryMaxEntries, DefaultRecentDiaryMaxBytes)
}

// FormatHandoffDiarySummary formats the latest two checkpoint diaries within an expanded 16 KiB
// budget for controlled 80%-watermark session handoffs so exact file:line:symbol coordinates survive.
func FormatHandoffDiarySummary(diaries []CheckpointDiary) string {
	return FormatRecentDiarySummaryWithLimit(diaries, DefaultRecentDiaryMaxEntries, DefaultHandoffDiaryMaxBytes)
}

// FormatRecentDiarySummaryWithLimit formats the latest maxEntries checkpoint diaries in
// oldest-to-newest order within maxBytes. The newest entry is budgeted first so its next_steps
// survive truncation. The returned string is always valid UTF-8 and at most maxBytes long.
func FormatRecentDiarySummaryWithLimit(diaries []CheckpointDiary, maxEntries, maxBytes int) string {
	selected := selectRecentDiaries(diaries, maxEntries)
	if len(selected) == 0 || maxBytes <= 0 {
		return ""
	}
	if maxBytes <= len(recentDiaryHeader)+2 {
		return truncateUTF8(recentDiaryHeader, maxBytes)
	}
	blocks := budgetRecentDiaryBlocks(selected, maxBytes-len(recentDiaryHeader)-2)
	if !slices.ContainsFunc(blocks, func(block string) bool { return block != "" }) {
		return truncateUTF8(recentDiaryHeader, maxBytes)
	}
	var b strings.Builder
	b.WriteString(recentDiaryHeader)
	for _, block := range blocks {
		if block == "" {
			continue
		}
		b.WriteString("\n\n")
		b.WriteString(block)
	}
	return b.String()
}

// RecentDiarySummaryForPrompt returns a formatted recent diary summary containing only entries whose
// non-empty items are not already present in prompt.
func RecentDiarySummaryForPrompt(prompt string, diaries []CheckpointDiary) string {
	missing := recentDiariesMissingFromText(prompt, diaries)
	if len(missing) == 0 {
		return ""
	}
	return FormatRecentDiarySummary(missing)
}

// AppendRecentDiarySummaryIfMissing appends a bounded recent diary summary when the prompt does not
// already contain every item of the recent entries.
func AppendRecentDiarySummaryIfMissing(prompt string, diaries []CheckpointDiary) string {
	summary := RecentDiarySummaryForPrompt(prompt, diaries)
	if summary == "" {
		return prompt
	}
	return appendPromptSection(prompt, summary)
}

func selectRecentDiaries(diaries []CheckpointDiary, maxEntries int) []CheckpointDiary {
	if len(diaries) == 0 || maxEntries <= 0 {
		return nil
	}
	start := len(diaries) - maxEntries
	if start < 0 {
		start = 0
	}
	selected := make([]CheckpointDiary, 0, len(diaries)-start)
	for _, diary := range diaries[start:] {
		normalized := normalizeCheckpointDiary(diary)
		if len(recentDiarySections(normalized)) == 0 {
			continue
		}
		selected = append(selected, normalized)
	}
	return selected
}

func budgetRecentDiaryBlocks(selected []CheckpointDiary, budget int) []string {
	blocks := make([]string, len(selected))
	remaining := budget
	placed := 0
	for i := len(selected) - 1; i >= 0; i-- {
		separator := 0
		if placed > 0 {
			separator = 2
		}
		alloc := remaining - separator
		if alloc <= 0 {
			break
		}
		entriesLeft := i + 1
		share := alloc / entriesLeft
		if share <= 0 {
			share = alloc
		}
		block := renderRecentDiaryBlock(selected[i], share)
		if block == "" {
			continue
		}
		blocks[i] = block
		remaining -= len(block) + separator
		placed++
	}
	return blocks
}

type recentDiarySection struct {
	title    string
	items    []string
	priority bool
}

func recentDiarySections(diary CheckpointDiary) []recentDiarySection {
	all := []recentDiarySection{
		{title: "Completed", items: diary.Completed},
		{title: "Next Steps", items: diary.NextSteps, priority: true},
		{title: "Decisions", items: diary.Decisions},
		{title: "Blockers", items: diary.Blockers},
		{title: "Notes", items: diary.Notes},
	}
	out := make([]recentDiarySection, 0, len(all))
	for _, section := range all {
		if len(section.items) > 0 {
			out = append(out, section)
		}
	}
	return out
}

func renderRecentDiaryBlock(diary CheckpointDiary, budget int) string {
	if budget <= 0 {
		return ""
	}
	sections := recentDiarySections(diary)
	if len(sections) == 0 {
		return ""
	}
	header := fmt.Sprintf("### Checkpoint #%d", diary.Seq)
	full := renderFullRecentDiaryBlock(header, sections)
	if len(full) <= budget {
		return full
	}
	return renderBudgetedRecentDiaryBlock(header, sections, budget)
}

func renderFullRecentDiaryBlock(header string, sections []recentDiarySection) string {
	var b strings.Builder
	b.WriteString(header)
	for _, section := range sections {
		b.WriteString("\n")
		b.WriteString(renderRecentDiarySection(section.title, section.items))
	}
	return b.String()
}

func renderBudgetedRecentDiaryBlock(header string, sections []recentDiarySection, budget int) string {
	if len(header) >= budget {
		return truncateUTF8(header, budget)
	}
	usable := budget
	suffix := recentDiaryTruncatedSuffix
	if budget-len(suffix) < len(header)+1 {
		suffix = ""
	} else {
		usable = budget - len(suffix)
	}
	remaining := usable - len(header)
	rendered := make([]string, len(sections))
	for i, section := range sections {
		if !section.priority {
			continue
		}
		rendered[i], remaining = takeRecentDiaryText("\n"+renderRecentDiarySection(section.title, section.items), remaining)
	}
	for i, section := range sections {
		if section.priority || remaining <= 0 {
			continue
		}
		rendered[i], remaining = takeRecentDiaryText("\n"+renderRecentDiarySection(section.title, section.items), remaining)
	}
	var b strings.Builder
	b.WriteString(header)
	for _, part := range rendered {
		b.WriteString(part)
	}
	out := strings.TrimRight(b.String(), "\n ")
	if suffix != "" && len(out)+len(suffix) <= budget {
		out += suffix
	}
	return out
}

func takeRecentDiaryText(text string, budget int) (string, int) {
	if budget <= 0 {
		return "", budget
	}
	if len(text) <= budget {
		return text, budget - len(text)
	}
	return strings.TrimRight(truncateUTF8(text, budget), "\n "), 0
}

func renderRecentDiarySection(title string, items []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- %s:", title)
	for _, item := range items {
		b.WriteString("\n  - ")
		b.WriteString(item)
	}
	return b.String()
}

func normalizeCheckpointDiary(diary CheckpointDiary) CheckpointDiary {
	return CheckpointDiary{
		Seq:       diary.Seq,
		Completed: normalizeRecentDiaryItems(diary.Completed),
		NextSteps: normalizeRecentDiaryItems(diary.NextSteps),
		Decisions: normalizeRecentDiaryItems(diary.Decisions),
		Blockers:  normalizeRecentDiaryItems(diary.Blockers),
		Notes:     normalizeRecentDiaryItems(diary.Notes),
	}
}

func normalizeRecentDiaryItems(items []string) []string {
	var out []string
	for _, item := range items {
		text := strings.Join(strings.Fields(strings.ToValidUTF8(item, "\uFFFD")), " ")
		if text != "" {
			out = append(out, text)
		}
	}
	return out
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || s == "" {
		return ""
	}
	valid := strings.ToValidUTF8(s, "\uFFFD")
	if len(valid) <= maxBytes {
		return valid
	}
	cut := 0
	for i := range valid {
		if i > maxBytes {
			break
		}
		cut = i
	}
	return valid[:cut]
}

func recentDiariesMissingFromText(prompt string, diaries []CheckpointDiary) []CheckpointDiary {
	if len(diaries) == 0 {
		return nil
	}
	start := len(diaries) - DefaultRecentDiaryMaxEntries
	if start < 0 {
		start = 0
	}
	normalizedPrompt := ""
	normalizedReady := false
	contains := func(item string) bool {
		if strings.Contains(prompt, item) {
			return true
		}
		if !normalizedReady {
			normalizedPrompt = strings.Join(strings.Fields(prompt), " ")
			normalizedReady = true
		}
		return strings.Contains(normalizedPrompt, item)
	}
	missing := make([]CheckpointDiary, 0, len(diaries)-start)
	for _, diary := range diaries[start:] {
		normalized := normalizeCheckpointDiary(diary)
		if !recentDiaryPresentInText(normalized, contains) {
			missing = append(missing, normalized)
		}
	}
	return missing
}

func recentDiaryPresentInText(diary CheckpointDiary, contains func(string) bool) bool {
	items := recentDiaryItems(diary)
	if len(items) == 0 {
		return true
	}
	for _, item := range items {
		if !contains(item) {
			return false
		}
	}
	return true
}

func recentDiaryItems(diary CheckpointDiary) []string {
	var items []string
	for _, group := range [][]string{
		diary.Completed,
		diary.NextSteps,
		diary.Decisions,
		diary.Blockers,
		diary.Notes,
	} {
		for _, item := range group {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				items = append(items, trimmed)
			}
		}
	}
	return items
}

func cloneCheckpointDiaries(diaries []CheckpointDiary) []CheckpointDiary {
	if len(diaries) == 0 {
		return nil
	}
	out := make([]CheckpointDiary, len(diaries))
	for i, diary := range diaries {
		out[i] = CheckpointDiary{
			Seq:       diary.Seq,
			Completed: slices.Clone(diary.Completed),
			NextSteps: slices.Clone(diary.NextSteps),
			Decisions: slices.Clone(diary.Decisions),
			Blockers:  slices.Clone(diary.Blockers),
			Notes:     slices.Clone(diary.Notes),
		}
	}
	return out
}

func seedRecentDiaryWindow(entries []TimelineCheckpoint) ([]CheckpointDiary, uint64) {
	diaries := make([]CheckpointDiary, 0, len(entries))
	var maxSeq uint64
	for _, entry := range entries {
		if entry.Seq > maxSeq {
			maxSeq = entry.Seq
		}
		diaries = append(diaries, CheckpointDiaryFromTimeline(entry))
	}
	if len(diaries) == 0 {
		return nil, maxSeq
	}
	start := len(diaries) - DefaultRecentDiaryMaxEntries
	if start < 0 {
		start = 0
	}
	window := make([]CheckpointDiary, 0, len(diaries)-start)
	for _, entry := range diaries[start:] {
		normalized := normalizeCheckpointDiary(entry)
		if len(recentDiarySections(normalized)) == 0 {
			continue
		}
		window = append(window, normalized)
	}
	return window, maxSeq
}

func appendGateRecentDiarySummary(prompt string, gates *GateController) string {
	if gates == nil {
		return prompt
	}
	return AppendRecentDiarySummaryIfMissing(prompt, recentDiariesForPrompt(gates))
}
