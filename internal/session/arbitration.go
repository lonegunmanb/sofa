// Package session provides the agent session runtime, QC ledger, and arbitration helpers.
package session

import (
	"errors"
	"slices"
	"strings"

	nibsession "github.com/lonegunmanb/sofa/nib/session"
)

// ArbitratorOpinionToolName is the MCP tool used to submit an expert opinion.
//
// Deprecated: use nib/session.ArbitratorOpinionToolName instead.
const ArbitratorOpinionToolName = nibsession.ArbitratorOpinionToolName

const (
	// Deprecated: use nib/session.ArbitratorVerdictOverruleQC instead.
	ArbitratorVerdictOverruleQC = nibsession.ArbitratorVerdictOverruleQC
	// Deprecated: use nib/session.ArbitratorVerdictUpholdQC instead.
	ArbitratorVerdictUpholdQC = nibsession.ArbitratorVerdictUpholdQC
)

// ArbitratorEvidence is the evidence payload attached to an expert opinion.
//
// Deprecated: use nib/session.ArbitratorEvidence instead.
type ArbitratorEvidence = nibsession.ArbitratorEvidence

// ArbitratorOpinion is a validated expert opinion submitted during duo review.
//
// Deprecated: use nib/session.ArbitratorOpinion instead.
type ArbitratorOpinion = nibsession.ArbitratorOpinion

// ValidateArbitratorOpinion validates an expert opinion payload.
//
// Deprecated: use nib/session.ValidateArbitratorOpinion instead.
var ValidateArbitratorOpinion = nibsession.ValidateArbitratorOpinion

// Arbitration actions produced by the deterministic duo-review router.
const (
	ArbitrationActionProceedE3            ArbitrationAction = "proceed_e3"
	ArbitrationActionPassOverride         ArbitrationAction = "pass_override"
	ArbitrationActionConfirmOverrideHuman ArbitrationAction = "confirm_override_human"
	ArbitrationActionEscalateSplitHuman   ArbitrationAction = "escalate_split_human"
)

// Split reasons attached to an escalate_split_human outcome.
const (
	ArbitrationSplitReasonVerdictConflict  = "verdict_conflict"
	ArbitrationSplitReasonCriteriaMismatch = "criteria_mismatch"
)

// ArbitrationAction is the deterministic next step after both experts reported.
type ArbitrationAction string

// DuoReviewInput contains the two validated expert opinions plus the Gatekeeper state.
type DuoReviewInput struct {
	GatekeepersPassed             bool
	RequireHumanConfirmOnOverride bool
	Expert1                       ArbitratorOpinion
	Expert2                       ArbitratorOpinion
}

// DuoReviewOutcome is the deterministic routing decision.
type DuoReviewOutcome struct {
	Action      ArbitrationAction `json:"action"`
	Reason      string            `json:"reason"`
	SplitReason string            `json:"split_reason,omitempty"` // "verdict_conflict" | "criteria_mismatch"
}

// EvaluateDuoReview maps both expert opinions to the frozen deterministic routing table. It never
// calls an LLM and never inspects the workspace.
func EvaluateDuoReview(in DuoReviewInput) (DuoReviewOutcome, error) {
	if !in.GatekeepersPassed {
		return DuoReviewOutcome{}, errors.New("gatekeepers did not pass")
	}

	v1 := strings.TrimSpace(in.Expert1.Verdict)
	v2 := strings.TrimSpace(in.Expert2.Verdict)

	switch {
	case v1 == ArbitratorVerdictOverruleQC && v2 == ArbitratorVerdictOverruleQC:
		if in.RequireHumanConfirmOnOverride {
			return DuoReviewOutcome{
				Action: ArbitrationActionConfirmOverrideHuman,
				Reason: "both experts overruled the QC verdict and the arbitrator requires human confirmation",
			}, nil
		}
		return DuoReviewOutcome{
			Action: ArbitrationActionPassOverride,
			Reason: "both experts overruled the QC verdict",
		}, nil
	case v1 == ArbitratorVerdictUpholdQC && v2 == ArbitratorVerdictUpholdQC:
		if failedCriteriaIntersect(in.Expert1.FailedCriteria, in.Expert2.FailedCriteria) {
			return DuoReviewOutcome{
				Action: ArbitrationActionProceedE3,
				Reason: "both experts upheld the QC verdict on overlapping failed criteria",
			}, nil
		}
		return DuoReviewOutcome{
			Action:      ArbitrationActionEscalateSplitHuman,
			Reason:      "experts upheld the QC verdict but disagreed on the failed criteria",
			SplitReason: ArbitrationSplitReasonCriteriaMismatch,
		}, nil
	default:
		return DuoReviewOutcome{
			Action:      ArbitrationActionEscalateSplitHuman,
			Reason:      "experts disagreed on the QC verdict",
			SplitReason: ArbitrationSplitReasonVerdictConflict,
		}, nil
	}
}

func normalizeFailedCriteria(criteria []string) []string {
	seen := make(map[string]struct{}, len(criteria))
	out := make([]string, 0, len(criteria))
	for _, criterion := range criteria {
		criterion = strings.TrimSpace(criterion)
		if criterion == "" {
			continue
		}
		if _, ok := seen[criterion]; ok {
			continue
		}
		seen[criterion] = struct{}{}
		out = append(out, criterion)
	}
	slices.Sort(out)
	return out
}

func failedCriteriaIntersect(a, b []string) bool {
	left := normalizeFailedCriteria(a)
	right := normalizeFailedCriteria(b)
	if len(left) == 0 || len(right) == 0 {
		return false
	}
	i, j := 0, 0
	for i < len(left) && j < len(right) {
		switch {
		case left[i] == right[j]:
			return true
		case left[i] < right[j]:
			i++
		default:
			j++
		}
	}
	return false
}
