package session

// Transitional aliases onto the extracted nib session substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/session instead. This file
// only exists so that not-yet-migrated sofa callers keep compiling; it will be
// removed once the import rewrite lands.

import (
	"fmt"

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
const InterjectionTargetBoth = nibsession.InterjectionTargetBoth
const InterjectionTargetQC = "qc"
const InterjectionTargetWorker = nibsession.InterjectionTargetWorker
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
var ErrInvalidInterjectionTarget = nibsession.ErrInvalidInterjectionTarget
var FilterConversationForRole = nibsession.FilterConversationForRole
var FormatDiarySummary = nibsession.FormatDiarySummary
var FormatInterjectionForLLM = nibsession.FormatInterjectionForLLM
var FormatInterleavedTimeline = nibsession.FormatInterleavedTimeline
var FormatSidecarQuestionForLLM = nibsession.FormatSidecarQuestionForLLM
var NormalizeDecisionTags = nibsession.NormalizeDecisionTags
var SanitizeClientName = nibsession.SanitizeClientName

// NormalizeInterjectionTarget restricts generic role targets to the sofa session roles.
func NormalizeInterjectionTarget(raw string) (string, error) {
	target, err := nibsession.NormalizeInterjectionTarget(raw)
	if err == nil {
		switch target {
		case InterjectionTargetWorker, InterjectionTargetQC, InterjectionTargetBoth:
			return target, nil
		}
	}
	return "", fmt.Errorf("%w: %q (want worker, qc, or both)", ErrInvalidInterjectionTarget, raw)
}

// InterjectionDeliveryRoles reports the sofa roles reached by target; "both" reaches worker and qc.
var InterjectionDeliveryRoles = func(target string) []string {
	normalized, err := NormalizeInterjectionTarget(target)
	if err != nil {
		normalized = InterjectionTargetWorker
	}
	return nibsession.InterjectionDeliveryRoles(normalized, InterjectionTargetQC)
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
	normalized, err := NormalizeInterjectionTarget(target)
	if err != nil {
		normalized = InterjectionTargetWorker
	}
	return nibsession.InterjectionTargetsFullyDelivered(normalized, delivered, InterjectionTargetQC)
}
