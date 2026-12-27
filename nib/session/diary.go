package session

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
)

// DiaryInput captures the structured checkpoint diary submitted by the Agent via sofa_checkpoint.
//
// Deprecated: use nib/checkpoint.DiaryInput instead.
type DiaryInput = nibcheckpoint.DiaryInput

// CallerKind classifies who authored a board message or a decision response.
type CallerKind string

const (
	// CallerKindHuman covers the CLI, the Web UI and every historical record that predates the
	// structured source. It is also the meaning of the zero value.
	CallerKindHuman CallerKind = "human"
	// CallerKindMCP marks guidance produced by an external MCP control-plane client.
	CallerKindMCP CallerKind = "mcp"
)

// CallerSource is the structured audit provenance of one board message or decision response.
// It travels with the record into persisted state and into the sandbox prompt, where MCP-authored
// content is fenced so the worker never mistakes automated guidance for operator authority.
type CallerSource struct {
	Kind       CallerKind `json:"kind,omitempty"`
	ClientName string     `json:"client_name,omitempty"`
}

// EffectiveKind maps every value except the explicit MCP kind to human, so historical records
// without a source field keep behaving exactly as before.
func (s CallerSource) EffectiveKind() CallerKind {
	if s.Kind == CallerKindMCP {
		return CallerKindMCP
	}
	return CallerKindHuman
}

// Normalize materializes the effective kind and sanitizes the client name for MCP sources.
// Human sources never carry a client name.
func (s CallerSource) Normalize() CallerSource {
	if s.EffectiveKind() == CallerKindMCP {
		return CallerSource{
			Kind:       CallerKindMCP,
			ClientName: SanitizeClientName(s.ClientName),
		}
	}
	return CallerSource{Kind: CallerKindHuman}
}

// SanitizeClientName keeps only [A-Za-z0-9._-], caps the result at 64 bytes and falls back to
// "unknown" when nothing survives. Bytes outside that set are dropped wholesale, so truncation can
// never split a UTF-8 sequence.
func SanitizeClientName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := 0; i < len(trimmed) && b.Len() < 64; i++ {
		c := trimmed[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '.', c == '-', c == '_':
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

// HumanInterjection represents a live operator message injected into an active session.
type HumanInterjection struct {
	ID                  string       `json:"id"`
	Message             string       `json:"message"`
	Target              string       `json:"target,omitempty"`
	WaitForConfirmation bool         `json:"wait_for_confirmation"`
	Source              CallerSource `json:"source,omitempty"`
	// Idempotent marks a replayable message whose delivery must be deduplicated per message ID and
	// target role. Board retries set it from the worker decision's PreserveID flag.
	Idempotent bool `json:"idempotent,omitempty"`
}

// Interjection target roles select which session of a node consumes an operator message. A domain
// may name its own session roles; "both" targets the primary worker role and every configured
// secondary role.
const (
	InterjectionTargetWorker = "worker"
	InterjectionTargetBoth   = "both"
)

// ErrInvalidInterjectionTarget reports an unsupported interjection target role.
var ErrInvalidInterjectionTarget = errors.New("invalid interjection target role")

// NormalizeInterjectionTarget canonicalizes an interjection target role. An empty value means the
// primary worker role, because that is the historical behaviour for operators.
func NormalizeInterjectionTarget(raw string) (string, error) {
	target := strings.ToLower(strings.TrimSpace(raw))
	if target == "" {
		return InterjectionTargetWorker, nil
	}
	if isValidInterjectionTarget(target) {
		return target, nil
	}
	return "", fmt.Errorf("%w: %q", ErrInvalidInterjectionTarget, raw)
}

func isValidInterjectionTarget(target string) bool {
	if target == "" {
		return false
	}
	if target == InterjectionTargetWorker || target == InterjectionTargetBoth {
		return true
	}
	for _, r := range target {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

// InterjectionDeliveryRoles lists the session roles an interjection must reach before it can leave
// the pending queue. Secondary roles expand the "both" target; when none are provided, "both"
// reaches only the primary worker role.
func InterjectionDeliveryRoles(target string, secondaryRoles ...string) []string {
	normalized, err := NormalizeInterjectionTarget(target)
	if err != nil {
		normalized = InterjectionTargetWorker
	}
	if normalized == InterjectionTargetBoth {
		roles := []string{InterjectionTargetWorker}
		for _, secondary := range secondaryRoles {
			secondary = strings.ToLower(strings.TrimSpace(secondary))
			if secondary == "" || secondary == InterjectionTargetWorker || secondary == InterjectionTargetBoth {
				continue
			}
			if !slices.Contains(roles, secondary) {
				roles = append(roles, secondary)
			}
		}
		return roles
	}
	return []string{normalized}
}

// InterjectionTargetIncludesRole reports whether target delivers to role.
func InterjectionTargetIncludesRole(target, role string) bool {
	normalizedTarget, err := NormalizeInterjectionTarget(target)
	if err != nil {
		normalizedTarget = InterjectionTargetWorker
	}
	normalizedRole, err := NormalizeInterjectionTarget(role)
	if err != nil || normalizedRole == InterjectionTargetBoth {
		// "both" is not a session: the concrete Worker session is the safe default.
		normalizedRole = InterjectionTargetWorker
	}
	return normalizedTarget == InterjectionTargetBoth || normalizedTarget == normalizedRole
}

// InterjectionTargetsFullyDelivered reports whether delivered covers every role the target reaches.
func InterjectionTargetsFullyDelivered(target string, delivered []string, secondaryRoles ...string) bool {
	for _, role := range InterjectionDeliveryRoles(target, secondaryRoles...) {
		if !slices.Contains(delivered, role) {
			return false
		}
	}
	return true
}

// FilterConversationForRole drops human messages that were addressed to another session role. The
// roles consume the same timeline, so each session must only see the guidance meant for it.
func FilterConversationForRole(entries []ConversationEntry, role string) []ConversationEntry {
	if len(entries) == 0 {
		return entries
	}
	filtered := make([]ConversationEntry, 0, len(entries))
	for _, entry := range entries {
		// An entry written before target routing existed has no target, and the default target has
		// always been the Worker session, so it stays hidden from the review session.
		if entry.Kind == ConversationKindHumanMessage && !InterjectionTargetIncludesRole(entry.Target, role) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

// FormatInterjectionForLLM returns the prompt body for one interjection. MCP-authored guidance is
// wrapped in a provenance fence; human messages stay raw. Persisted records never store the fence.
func FormatInterjectionForLLM(item HumanInterjection) string {
	message := strings.TrimSpace(item.Message)
	if item.Source.EffectiveKind() == CallerKindMCP {
		return fmt.Sprintf("<mcp_agent_guidance client=%q>\n%s\n</mcp_agent_guidance>",
			SanitizeClientName(item.Source.ClientName), message)
	}
	return message
}

// sidecarClosingTag matches every case-insensitive prefix of the sidecar question fence's closing
// tag so a hostile MCP payload cannot terminate the fence early.
var sidecarClosingTag = regexp.MustCompile(`(?i)</mcp_agent_`)

// FormatSidecarQuestionForLLM returns the prompt body of one sidecar question. MCP-authored
// questions are wrapped in a provenance fence whose embedded closing-tag sequences are neutered;
// human questions stay raw. The raw text is the only form ever persisted or returned to callers.
func FormatSidecarQuestionForLLM(question string, source CallerSource) string {
	question = strings.TrimSpace(question)
	if source.EffectiveKind() != CallerKindMCP {
		return question
	}
	escaped := sidecarClosingTag.ReplaceAllStringFunc(question, func(match string) string {
		return `<\` + match[1:]
	})
	return fmt.Sprintf("<mcp_agent_question client=%q>\n%s\n</mcp_agent_question>",
		SanitizeClientName(source.ClientName), escaped)
}

// Decision protocol quotas. They are exported so the dashboard, the decision command center, and
// the node-side validators all enforce one ceiling instead of drifting apart.
const (
	MaxDecisionWidgetHTMLBytes     = 256 << 10
	MaxDecisionQuestionBytes       = 512
	MaxDecisionContextBytes        = 8 << 10
	MinDecisionContextRunes        = 8
	MaxDecisionReasonBytes         = 1 << 10
	MaxDecisionOptionHintBytes     = 512
	MaxDecisionOptionBytes         = 256
	MaxDecisionOptions             = 16
	MaxDecisionQuestions           = 10
	MaxDecisionTags                = 3
	MaxDecisionAnswerTextBytes     = 16 << 10
	MaxDecisionPerQuestionNoteByte = 4 << 10
)

// DecisionTagPattern is the only shape a decision tag may take. It is deliberately kebab-case so
// tags stay stable identifiers across machines and UI filters.
const DecisionTagPattern = `^[a-z0-9][a-z0-9-]{0,23}$`

// DecisionQuestionIDPattern constrains the per-question answer key.
const DecisionQuestionIDPattern = `^[a-zA-Z0-9_-]{1,64}$`

// DecisionCategory classifies a decision card so a dashboard can triage it without reading prose.
type DecisionCategory string

const (
	DecisionCategorySecurity     DecisionCategory = "security"
	DecisionCategoryArchitecture DecisionCategory = "architecture"
	DecisionCategorySchemaAPI    DecisionCategory = "schema-api"
	DecisionCategoryEnvCompat    DecisionCategory = "env-compat"
	DecisionCategoryProductUX    DecisionCategory = "product-ux"
	// DecisionCategoryReleaseGate is host-only: only a `trap "human"` card may declare it. An Agent
	// can never self-declare that a human is blocking a release.
	DecisionCategoryReleaseGate DecisionCategory = "release-gate"
)

// DecisionModelCategories lists every category an Agent may set, in the order the dashboard shows.
var DecisionModelCategories = []DecisionCategory{
	DecisionCategorySecurity,
	DecisionCategoryArchitecture,
	DecisionCategorySchemaAPI,
	DecisionCategoryEnvCompat,
	DecisionCategoryProductUX,
}

var (
	decisionTagPattern        = regexp.MustCompile(DecisionTagPattern)
	decisionQuestionIDPattern = regexp.MustCompile(DecisionQuestionIDPattern)
)

// DecisionQuestion is one independently answerable question inside a decision card.
type DecisionQuestion struct {
	ID          string            `json:"id"`
	Question    string            `json:"question"`
	Options     []string          `json:"options,omitempty"`
	OptionHints map[string]string `json:"option_hints,omitempty"`
	MultiSelect bool              `json:"multi_select,omitempty"`
}

// DecisionRequest captures the payload submitted via sofa_request_decision.
type DecisionRequest struct {
	Question    string   `json:"question"`
	Context     string   `json:"context,omitempty"`
	Options     []string `json:"options,omitempty"`
	Recommended string   `json:"recommended,omitempty"`
	// Category is the machine-triageable classification; blank defaults to architecture.
	Category DecisionCategory `json:"category,omitempty"`
	// Tags are normalized kebab-case labels (see NormalizeDecisionTags).
	Tags              []string          `json:"tags,omitempty"`
	RecommendedReason string            `json:"recommended_reason,omitempty"`
	OptionHints       map[string]string `json:"option_hints,omitempty"`
	// WidgetHTML is an optional self-contained preview the dashboard sandboxes. It is offloaded to
	// the BlobStore before persistence, so a card never carries the bytes in its actor state.
	WidgetHTML string             `json:"widget_html,omitempty"`
	Questions  []DecisionQuestion `json:"questions,omitempty"`
	// RequestedWritablePaths lists workspace-relative paths the node requests temporary write access
	// to (Issue #167). The host validates and grants them; the worker never self-grants.
	RequestedWritablePaths []string `json:"requested_writable_paths,omitempty"`
}

// Validate checks that DecisionRequest is a well-formed decision payload. It keeps the legacy value
// receiver so every struct-literal caller keeps compiling, and validates a copy so it never mutates
// the caller's value.
func (r DecisionRequest) Validate() error {
	return (&r).NormalizeAndValidate(false, false)
}

// NormalizeDecisionTags trims each tag, strips one leading '#', lowercases it, drops empties, and
// keeps only the first occurrence so the persisted card has one canonical tag list.
func NormalizeDecisionTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	out := make([]string, 0, len(tags))
	seen := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		trimmed := strings.TrimSpace(tag)
		trimmed = strings.TrimPrefix(trimmed, "#")
		trimmed = strings.ToLower(strings.TrimSpace(trimmed))
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// NormalizeAndValidate normalizes the request in place (the caller owns the copy) and rejects any
// payload that could break machine triage, the dashboard, or the fenced wake-up contract.
// requireContext is set by the Agent-facing tool; forTrap is set only by host `trap "human"` cards,
// which are the single place allowed to declare the release-gate category.
func (r *DecisionRequest) NormalizeAndValidate(requireContext bool, forTrap bool) error {
	if err := r.normalizeCategory(forTrap); err != nil {
		return err
	}
	if strings.TrimSpace(r.Question) == "" {
		return fmt.Errorf("decision question is required")
	}
	if err := checkDecisionTextBytes("decision question", r.Question, MaxDecisionQuestionBytes); err != nil {
		return err
	}
	if err := checkDecisionContext(r.Context, requireContext); err != nil {
		return err
	}
	if err := checkDecisionTextBytes("decision recommended", r.Recommended, MaxDecisionReasonBytes); err != nil {
		return err
	}
	if err := checkDecisionTextBytes("decision recommended_reason", r.RecommendedReason, MaxDecisionReasonBytes); err != nil {
		return err
	}
	if err := checkDecisionTextBytes("decision widget_html", r.WidgetHTML, MaxDecisionWidgetHTMLBytes); err != nil {
		return err
	}
	if err := r.normalizeTags(); err != nil {
		return err
	}
	if err := validateDecisionOptions("decision options", r.Options); err != nil {
		return err
	}
	if err := validateDecisionOptionHints("decision option_hints", r.OptionHints, r.Options); err != nil {
		return err
	}
	normalizedPaths, err := ValidateWritablePathGrant(r.RequestedWritablePaths)
	if err != nil {
		return fmt.Errorf("decision requested_writable_paths: %w", err)
	}
	r.RequestedWritablePaths = normalizedPaths
	return r.validateQuestions()
}

func (r *DecisionRequest) normalizeCategory(forTrap bool) error {
	category := DecisionCategory(strings.ToLower(strings.TrimSpace(string(r.Category))))
	if category == "" {
		r.Category = DecisionCategoryArchitecture
		return nil
	}
	if category == DecisionCategoryReleaseGate {
		if !forTrap {
			return fmt.Errorf("decision category %q is host-only: only a host trap decision may declare it", category)
		}
		r.Category = category
		return nil
	}
	for _, allowed := range DecisionModelCategories {
		if category == allowed {
			r.Category = category
			return nil
		}
	}
	return fmt.Errorf("decision category %q must be one of %s", category, joinDecisionCategories())
}

func joinDecisionCategories() string {
	names := make([]string, 0, len(DecisionModelCategories))
	for _, category := range DecisionModelCategories {
		names = append(names, string(category))
	}
	return strings.Join(names, ", ")
}

func (r *DecisionRequest) normalizeTags() error {
	r.Tags = NormalizeDecisionTags(r.Tags)
	if len(r.Tags) > MaxDecisionTags {
		return fmt.Errorf("decision accepts at most %d tags, got %d", MaxDecisionTags, len(r.Tags))
	}
	for _, tag := range r.Tags {
		if !decisionTagPattern.MatchString(tag) {
			return fmt.Errorf("decision tag %q must match %s", tag, DecisionTagPattern)
		}
	}
	return nil
}

func (r *DecisionRequest) validateQuestions() error {
	if len(r.Questions) > MaxDecisionQuestions {
		return fmt.Errorf("decision accepts at most %d questions, got %d", MaxDecisionQuestions, len(r.Questions))
	}
	seen := make(map[string]struct{}, len(r.Questions))
	for i := range r.Questions {
		question := &r.Questions[i]
		question.ID = strings.TrimSpace(question.ID)
		if question.ID == "" {
			return fmt.Errorf("decision question id is required")
		}
		if !decisionQuestionIDPattern.MatchString(question.ID) {
			return fmt.Errorf("decision question id %q must match %s", question.ID, DecisionQuestionIDPattern)
		}
		if _, ok := seen[question.ID]; ok {
			return fmt.Errorf("decision question id %q is duplicate", question.ID)
		}
		seen[question.ID] = struct{}{}
		if strings.TrimSpace(question.Question) == "" {
			return fmt.Errorf("decision question %q text is required", question.ID)
		}
		if err := checkDecisionTextBytes("decision question "+question.ID, question.Question, MaxDecisionQuestionBytes); err != nil {
			return err
		}
		if err := validateDecisionOptions("decision question "+question.ID+" options", question.Options); err != nil {
			return err
		}
		if len(question.Options) == 1 {
			return fmt.Errorf("decision question %q must declare at least 2 options when options are supplied", question.ID)
		}
		if question.MultiSelect && len(question.Options) == 0 {
			return fmt.Errorf("decision question %q must declare options when multi_select is set", question.ID)
		}
		if err := validateDecisionOptionHints("decision question "+question.ID+" option_hints", question.OptionHints, question.Options); err != nil {
			return err
		}
	}
	return nil
}

func checkDecisionContext(context string, required bool) error {
	runes := 0
	for _, r := range context {
		if unicode.IsSpace(r) {
			continue
		}
		runes++
	}
	if runes < MinDecisionContextRunes {
		if required || strings.TrimSpace(context) != "" {
			return fmt.Errorf("decision context is required: it must explain the choice in at least %d non-whitespace characters", MinDecisionContextRunes)
		}
		return nil
	}
	return checkDecisionTextBytes("decision context", context, MaxDecisionContextBytes)
}

func checkDecisionTextBytes(field, value string, limit int) error {
	if len(value) > limit {
		return fmt.Errorf("%s exceeds %d bytes", field, limit)
	}
	return nil
}

func validateDecisionOptions(field string, options []string) error {
	if len(options) > MaxDecisionOptions {
		return fmt.Errorf("%s accepts at most %d options, got %d", field, MaxDecisionOptions, len(options))
	}
	if err := validateStringSlice(field, options); err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(options))
	for i, option := range options {
		if len(option) > MaxDecisionOptionBytes {
			return fmt.Errorf("%s[%d] exceeds %d bytes", field, i, MaxDecisionOptionBytes)
		}
		if _, ok := seen[option]; ok {
			return fmt.Errorf("%s[%d] duplicates %q", field, i, option)
		}
		seen[option] = struct{}{}
	}
	return nil
}

func validateDecisionOptionHints(field string, hints map[string]string, options []string) error {
	if len(hints) == 0 {
		return nil
	}
	declared := make(map[string]struct{}, len(options))
	for _, option := range options {
		declared[option] = struct{}{}
	}
	keys := make([]string, 0, len(hints))
	for key := range hints {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := hints[key]
		if _, ok := declared[key]; !ok {
			return fmt.Errorf("%s key %q is not a declared option", field, key)
		}
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s[%q] must not be empty", field, key)
		}
		if len(value) > MaxDecisionOptionHintBytes {
			return fmt.Errorf("%s[%q] exceeds %d bytes", field, key, MaxDecisionOptionHintBytes)
		}
	}
	return nil
}

// Scrub returns a deep copy of the request with fn applied to every free-text surface. Option-hint
// keys are scrubbed as well as their values because keys are user-visible and can embed a token.
// A nil fn is identity but still yields an independent copy, so callers never share map or slice
// state with the value they passed in.
func (r DecisionRequest) Scrub(fn func(string) string) DecisionRequest {
	scrub := fn
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	out := r
	out.Question = scrub(r.Question)
	out.Context = scrub(r.Context)
	out.Recommended = scrub(r.Recommended)
	out.RecommendedReason = scrub(r.RecommendedReason)
	out.WidgetHTML = scrub(r.WidgetHTML)
	out.Tags = scrubDecisionStrings(scrub, r.Tags)
	out.Options = scrubDecisionStrings(scrub, r.Options)
	out.OptionHints = scrubDecisionHintMap(scrub, r.OptionHints)
	out.RequestedWritablePaths = scrubDecisionStrings(scrub, r.RequestedWritablePaths)
	if len(r.Questions) > 0 {
		questions := make([]DecisionQuestion, len(r.Questions))
		for i, question := range r.Questions {
			questions[i] = DecisionQuestion{
				ID:          scrub(question.ID),
				Question:    scrub(question.Question),
				Options:     scrubDecisionStrings(scrub, question.Options),
				OptionHints: scrubDecisionHintMap(scrub, question.OptionHints),
				MultiSelect: question.MultiSelect,
			}
		}
		out.Questions = questions
	}
	return out
}

func scrubDecisionStrings(fn func(string) string, items []string) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = fn(item)
	}
	return out
}

func scrubDecisionHintMap(fn func(string) string, hints map[string]string) map[string]string {
	if len(hints) == 0 {
		return nil
	}
	out := make(map[string]string, len(hints))
	keys := make([]string, 0, len(hints))
	for key := range hints {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := hints[key]
		out[fn(key)] = fn(value)
	}
	return out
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
	Target              string           `json:"target,omitempty"`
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
	Source              CallerSource     `json:"source,omitempty"`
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
		title := "Human Decision Reply"
		if entry.Source.EffectiveKind() == CallerKindMCP {
			title = fmt.Sprintf("MCP: %s Decision Reply", SanitizeClientName(entry.Source.ClientName))
		}
		fmt.Fprintf(b, "### [%s]\n", title)
		if selected := strings.TrimSpace(entry.SelectedOption); selected != "" {
			fmt.Fprintf(b, "Selected: %s\n", selected)
		}
		if text := strings.TrimSpace(entry.Text); text != "" {
			fmt.Fprintf(b, "Answer: %s\n", text)
		}
	case ConversationKindHumanMessage:
		title := "Human Message"
		if entry.Source.EffectiveKind() == CallerKindMCP {
			title = fmt.Sprintf("[MCP: %s]", SanitizeClientName(entry.Source.ClientName))
		}
		writePlainConversationEntry(b, title, entry.Text)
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
