package session

// Transitional aliases onto the extracted nib session substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/session instead. This file
// only exists so that not-yet-migrated sofa callers keep compiling; it will be
// removed once the import rewrite lands.

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	nibsession "github.com/lonegunmanb/sofa/nib/session"
)

const CallerKindHuman = nibsession.CallerKindHuman
const CallerKindMCP = nibsession.CallerKindMCP
const ConversationKindAgentReply = nibsession.ConversationKindAgentReply
const ConversationKindDecisionRequest = nibsession.ConversationKindDecisionRequest
const ConversationKindDecisionResponse = nibsession.ConversationKindDecisionResponse
const ConversationKindHumanMessage = nibsession.ConversationKindHumanMessage
const ConversationKindRerunDivider = nibsession.ConversationKindRerunDivider
const DecisionCategoryArchitecture = nibsession.DecisionCategoryArchitecture
const DecisionCategoryEnvCompat = nibsession.DecisionCategoryEnvCompat
const DecisionCategoryProductUX = nibsession.DecisionCategoryProductUX
const DecisionCategoryReleaseGate = nibsession.DecisionCategoryReleaseGate
const DecisionCategorySchemaAPI = nibsession.DecisionCategorySchemaAPI
const DecisionCategorySecurity = nibsession.DecisionCategorySecurity
const DecisionQuestionIDPattern = nibsession.DecisionQuestionIDPattern
const DecisionTagPattern = nibsession.DecisionTagPattern

// Interjection target roles select which session of a node consumes an operator message.
const (
	InterjectionTargetWorker = "worker"
	InterjectionTargetQC     = "qc"
	InterjectionTargetBoth   = "both"
)
const MaxDecisionAnswerTextBytes = nibsession.MaxDecisionAnswerTextBytes
const MaxDecisionContextBytes = nibsession.MaxDecisionContextBytes
const MaxDecisionOptionBytes = nibsession.MaxDecisionOptionBytes
const MaxDecisionOptionHintBytes = nibsession.MaxDecisionOptionHintBytes
const MaxDecisionOptions = nibsession.MaxDecisionOptions
const MaxDecisionPerQuestionNoteByte = nibsession.MaxDecisionPerQuestionNoteByte
const MaxDecisionQuestionBytes = nibsession.MaxDecisionQuestionBytes
const MaxDecisionQuestions = nibsession.MaxDecisionQuestions
const MaxDecisionReasonBytes = nibsession.MaxDecisionReasonBytes
const MaxDecisionTags = nibsession.MaxDecisionTags
const MaxDecisionWidgetHTMLBytes = nibsession.MaxDecisionWidgetHTMLBytes
const MinDecisionContextRunes = nibsession.MinDecisionContextRunes

type BoardMessageHooks = nibsession.BoardMessageHooks
type CallerKind = nibsession.CallerKind
type CallerSource = nibsession.CallerSource
type ControlHooks = nibsession.ControlHooks
type ConversationEntry = nibsession.ConversationEntry
type ConversationKind = nibsession.ConversationKind
type DecisionCategory = nibsession.DecisionCategory
type DecisionQuestion = nibsession.DecisionQuestion
type DecisionRequest = nibsession.DecisionRequest
type DiaryInput = nibsession.DiaryInput
type EscalationRequest = nibsession.EscalationRequest
type HumanInterjection = nibsession.HumanInterjection
type NoopControlHooks = nibsession.NoopControlHooks
type TimelineCheckpoint = nibsession.TimelineCheckpoint

var DecisionModelCategories = nibsession.DecisionModelCategories

// ErrInvalidInterjectionTarget reports an unsupported interjection target role.
var ErrInvalidInterjectionTarget = errors.New("invalid interjection target role")
var FormatDiarySummary = nibsession.FormatDiarySummary
var FormatInterjectionForLLM = nibsession.FormatInterjectionForLLM
var FormatInterleavedTimeline = nibsession.FormatInterleavedTimeline
var FormatSidecarQuestionForLLM = nibsession.FormatSidecarQuestionForLLM
var NormalizeDecisionTags = nibsession.NormalizeDecisionTags
var SanitizeClientName = nibsession.SanitizeClientName

// NormalizeInterjectionTarget canonicalizes an interjection target role. An empty value means the
// primary worker role, because that is the historical behaviour for operators.
func NormalizeInterjectionTarget(raw string) (string, error) {
	target := strings.ToLower(strings.TrimSpace(raw))
	if target == "" {
		return InterjectionTargetWorker, nil
	}
	switch target {
	case InterjectionTargetWorker, InterjectionTargetQC, InterjectionTargetBoth:
		return target, nil
	}
	return "", fmt.Errorf("%w: %q (want worker, qc, or both)", ErrInvalidInterjectionTarget, raw)
}

// InterjectionDeliveryRoles reports the sofa roles reached by target; "both" reaches worker and qc.
func InterjectionDeliveryRoles(target string) []string {
	normalized, err := NormalizeInterjectionTarget(target)
	if err != nil {
		normalized = InterjectionTargetWorker
	}
	if normalized == InterjectionTargetBoth {
		return []string{InterjectionTargetWorker, InterjectionTargetQC}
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
		normalizedRole = InterjectionTargetWorker
	}
	return normalizedTarget == InterjectionTargetBoth || normalizedTarget == normalizedRole
}

// InterjectionTargetsFullyDelivered reports whether delivered covers every role the target reaches.
func InterjectionTargetsFullyDelivered(target string, delivered []string) bool {
	for _, role := range InterjectionDeliveryRoles(target) {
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
