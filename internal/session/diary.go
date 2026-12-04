package session

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// DiaryInput captures the structured checkpoint diary submitted by the Agent via sofa_checkpoint.
type DiaryInput struct {
	Completed     []string `json:"completed"`
	Hypotheses    []string `json:"hypotheses,omitempty"`
	Decisions     []string `json:"decisions,omitempty"`
	TestEvidence  []string `json:"test_evidence,omitempty"`
	OpenQuestions []string `json:"open_questions,omitempty"`
	NextSteps     []string `json:"next_steps"`
}

// Validate checks that DiaryInput satisfies protocol invariants.
func (d DiaryInput) Validate() error {
	if err := validateStringSlice("completed", d.Completed); err != nil {
		return err
	}
	if err := validateStringSlice("hypotheses", d.Hypotheses); err != nil {
		return err
	}
	if err := validateStringSlice("decisions", d.Decisions); err != nil {
		return err
	}
	if err := validateStringSlice("test_evidence", d.TestEvidence); err != nil {
		return err
	}
	if err := validateStringSlice("open_questions", d.OpenQuestions); err != nil {
		return err
	}
	if err := validateStringSlice("next_steps", d.NextSteps); err != nil {
		return err
	}
	if len(d.Completed) == 0 && len(d.NextSteps) == 0 {
		return fmt.Errorf("diary must include at least one item in completed or next_steps")
	}
	return nil
}

// HumanInterjection represents a live operator message injected into an active session.
type HumanInterjection struct {
	ID                  string `json:"id"`
	Message             string `json:"message"`
	WaitForConfirmation bool   `json:"wait_for_confirmation"`
}

// DecisionRequest captures the payload submitted via sofa_request_decision.
type DecisionRequest struct {
	Question    string   `json:"question"`
	Context     string   `json:"context,omitempty"`
	Options     []string `json:"options,omitempty"`
	Recommended string   `json:"recommended,omitempty"`
}

// Validate checks that DecisionRequest has a non-blank question and non-blank options.
func (r DecisionRequest) Validate() error {
	if strings.TrimSpace(r.Question) == "" {
		return fmt.Errorf("decision question is required")
	}
	if err := validateStringSlice("options", r.Options); err != nil {
		return err
	}
	return nil
}

// EscalationRequest captures the payload submitted via sofa_escalate.
type EscalationRequest struct {
	FallbackName string `json:"fallback,omitempty"`
	Summary      string `json:"summary"`
}

// Validate checks that EscalationRequest includes a non-blank summary.
func (r EscalationRequest) Validate() error {
	if strings.TrimSpace(r.Summary) == "" {
		return fmt.Errorf("escalation summary is required")
	}
	return nil
}

// ControlHooks decouples session gates from host checkpoint persistence, Git workspace checks,
// and operator interjection queues (implemented in Slices 017/018 and Stage 3 NodeActor).
type ControlHooks interface {
	DrainInterjections(ctx context.Context) ([]HumanInterjection, error)
	OnCheckpointRequested(ctx context.Context, diary DiaryInput) error
	ValidateWorkspaceForHandoff(ctx context.Context) ([]string, error)
}

// NoopControlHooks provides default no-op implementations when hooks are omitted.
type NoopControlHooks struct{}

func (NoopControlHooks) DrainInterjections(context.Context) ([]HumanInterjection, error) {
	return nil, nil
}

func (NoopControlHooks) OnCheckpointRequested(context.Context, DiaryInput) error {
	return nil
}

func (NoopControlHooks) ValidateWorkspaceForHandoff(context.Context) ([]string, error) {
	return nil, nil
}

func (NoopControlHooks) PostBoardMessage(context.Context, string) error {
	return nil
}

// ConversationKind classifies one entry of the node board conversation.
type ConversationKind string

const (
	ConversationKindHumanMessage     ConversationKind = "human_message"
	ConversationKindAgentReply       ConversationKind = "agent_reply"
	ConversationKindDecisionRequest  ConversationKind = "decision_request"
	ConversationKindDecisionResponse ConversationKind = "decision_response"
	ConversationKindRerunDivider     ConversationKind = "rerun_divider"
)

// ConversationEntry is one persisted node board conversation record ordered by TimelineSeq.
type ConversationEntry struct {
	ID                  string           `json:"id"`
	TimelineSeq         uint64           `json:"timeline_seq"`
	Epoch               uint64           `json:"epoch"`
	CheckpointSeq       uint64           `json:"checkpoint_seq,omitempty"`
	Kind                ConversationKind `json:"kind"`
	Text                string           `json:"text,omitempty"`
	WaitForConfirmation bool             `json:"wait_for_confirmation,omitempty"`
	CardID              string           `json:"card_id,omitempty"`
	DecisionKind        string           `json:"decision_kind,omitempty"`
	Question            string           `json:"question,omitempty"`
	Context             string           `json:"context,omitempty"`
	Options             []string         `json:"options,omitempty"`
	Recommended         string           `json:"recommended,omitempty"`
	SelectedOption      string           `json:"selected_option,omitempty"`
	Archived            bool             `json:"archived,omitempty"`
	CreatedAt           time.Time        `json:"created_at"`
}

// TimelineCheckpoint projects checkpoint metadata needed for chronological prompt interleaving
// without creating an import cycle between internal/session and internal/checkpoint.
type TimelineCheckpoint struct {
	Seq         uint64
	TimelineSeq uint64
	Epoch       uint64
	FinalSHA    string
	Diary       DiaryInput
}

// BoardMessageHooks persists Agent board replies without widening the ControlHooks contract.
type BoardMessageHooks interface {
	PostBoardMessage(ctx context.Context, message string) error
}

// FormatInterleavedTimeline merges historical checkpoint diaries and node board conversation into
// one strictly ascending TimelineSeq view, marking the restored workspace watermark.
func FormatInterleavedTimeline(checkpoints []TimelineCheckpoint, entries []ConversationEntry, restoredCheckpointSeq uint64) string {
	type timelineItem struct {
		legacyCheckpoint bool
		seq              uint64
		timelineSeq      uint64
		checkpoint       *TimelineCheckpoint
		entry            *ConversationEntry
	}

	items := make([]timelineItem, 0, len(checkpoints)+len(entries))
	// Entries are appended first so a stable sort keeps them ahead of a checkpoint that shares the
	// same TimelineSeq, preserving the "agent asked, then checkpoint" narrative order.
	for i := range entries {
		if entries[i].Archived {
			continue
		}
		items = append(items, timelineItem{timelineSeq: entries[i].TimelineSeq, entry: &entries[i]})
	}
	for i := range checkpoints {
		cp := &checkpoints[i]
		items = append(items, timelineItem{
			legacyCheckpoint: cp.TimelineSeq == 0,
			seq:              cp.Seq,
			timelineSeq:      cp.TimelineSeq,
			checkpoint:       cp,
		})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].legacyCheckpoint != items[j].legacyCheckpoint {
			return items[i].legacyCheckpoint
		}
		if items[i].legacyCheckpoint {
			return items[i].seq < items[j].seq
		}
		return items[i].timelineSeq < items[j].timelineSeq
	})

	if len(items) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("## Interleaved Node Timeline")
	for _, item := range items {
		b.WriteString("\n\n")
		if item.checkpoint != nil {
			writeTimelineCheckpoint(&b, *item.checkpoint)
			if restoredCheckpointSeq > 0 && item.checkpoint.Seq == restoredCheckpointSeq {
				b.WriteString("\n\n")
				fmt.Fprintf(&b,
					"--- [Restored Workspace HEAD: Checkpoint #%d (%s) — uncommitted file edits after this point were rolled back on recovery, but all board messages below are authoritative and remain in effect] ---",
					item.checkpoint.Seq, item.checkpoint.FinalSHA)
			}
			continue
		}
		if item.entry != nil {
			writeConversationEntry(&b, *item.entry)
		}
	}
	return strings.TrimSpace(b.String())
}

func writeTimelineCheckpoint(b *strings.Builder, cp TimelineCheckpoint) {
	fmt.Fprintf(b, "### Checkpoint #%d (epoch %d, sha %s)\n", cp.Seq, cp.Epoch, cp.FinalSHA)
	writeDiarySection(b, "Completed", cp.Diary.Completed)
	writeDiarySection(b, "Decisions", cp.Diary.Decisions)
	writeDiarySection(b, "Hypotheses", cp.Diary.Hypotheses)
	writeDiarySection(b, "Test Evidence", cp.Diary.TestEvidence)
	writeDiarySection(b, "Open Questions", cp.Diary.OpenQuestions)
	writeDiarySection(b, "Next Steps", cp.Diary.NextSteps)
}

func writeConversationEntry(b *strings.Builder, entry ConversationEntry) {
	switch entry.Kind {
	case ConversationKindDecisionRequest:
		b.WriteString("### [Agent Question]\n")
		fmt.Fprintf(b, "Question: %s\n", strings.TrimSpace(entry.Question))
		if context := strings.TrimSpace(entry.Context); context != "" {
			fmt.Fprintf(b, "Context: %s\n", context)
		}
		if len(entry.Options) > 0 {
			b.WriteString("Options:\n")
			for _, option := range entry.Options {
				fmt.Fprintf(b, "- %s\n", strings.TrimSpace(option))
			}
		}
		if recommended := strings.TrimSpace(entry.Recommended); recommended != "" {
			fmt.Fprintf(b, "Recommended: %s\n", recommended)
		}
	case ConversationKindDecisionResponse:
		b.WriteString("### [Human Decision Reply]\n")
		if selected := strings.TrimSpace(entry.SelectedOption); selected != "" {
			fmt.Fprintf(b, "Selected: %s\n", selected)
		}
		if text := strings.TrimSpace(entry.Text); text != "" {
			fmt.Fprintf(b, "Answer: %s\n", text)
		}
	case ConversationKindHumanMessage:
		writePlainConversationEntry(b, "Human Message", entry.Text)
	case ConversationKindAgentReply:
		writePlainConversationEntry(b, "Agent Reply", entry.Text)
	case ConversationKindRerunDivider:
		writePlainConversationEntry(b, "Rerun Divider", entry.Text)
	default:
		writePlainConversationEntry(b, string(entry.Kind), entry.Text)
	}
}

func writePlainConversationEntry(b *strings.Builder, title, text string) {
	fmt.Fprintf(b, "### %s\n", title)
	if trimmed := strings.TrimSpace(text); trimmed != "" {
		b.WriteString(trimmed)
	}
}

// FormatDiarySummary formats historical structured diary entries into prompt context
// for session recovery fallback when SESSION_NOT_FOUND occurs.
func FormatDiarySummary(diaries []DiaryInput) string {
	if len(diaries) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Historical Checkpoint Diary Summary\n")
	for i, d := range diaries {
		fmt.Fprintf(&b, "\n### Checkpoint %d\n", i+1)
		writeDiarySection(&b, "Completed", d.Completed)
		writeDiarySection(&b, "Decisions", d.Decisions)
		writeDiarySection(&b, "Hypotheses", d.Hypotheses)
		writeDiarySection(&b, "Test Evidence", d.TestEvidence)
		writeDiarySection(&b, "Open Questions", d.OpenQuestions)
		writeDiarySection(&b, "Next Steps", d.NextSteps)
	}
	return strings.TrimSpace(b.String())
}

func writeDiarySection(b *strings.Builder, title string, items []string) {
	if len(items) == 0 {
		return
	}
	fmt.Fprintf(b, "- %s:\n", title)
	for _, item := range items {
		fmt.Fprintf(b, "  - %s\n", strings.TrimSpace(item))
	}
}

func validateStringSlice(field string, items []string) error {
	for i, item := range items {
		if strings.TrimSpace(item) == "" {
			return fmt.Errorf("%s[%d] must not be empty", field, i)
		}
	}
	return nil
}
