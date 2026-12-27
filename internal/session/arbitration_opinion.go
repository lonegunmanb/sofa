package session

import (
	"errors"
	"fmt"
	"strings"

	nibsession "github.com/lonegunmanb/sofa/nib/session"
)

// ArbitratorOpinionToolName is the single protocol tool an arbitration expert may terminate with.
const ArbitratorOpinionToolName = "sofa_arbitrator_submit_opinion"

const (
	// ArbitratorVerdictOverruleQC tells the host that the original QC verdict was wrong.
	ArbitratorVerdictOverruleQC = nibsession.ArbitratorVerdictOverruleQC
	// ArbitratorVerdictUpholdQC tells the host that the original QC verdict was right.
	ArbitratorVerdictUpholdQC = nibsession.ArbitratorVerdictUpholdQC
)

// ArbitratorEvidence pins an expert claim to a concrete file:line.
type ArbitratorEvidence = nibsession.ArbitratorEvidence

// ArbitratorOpinion is the structured, read-only conclusion submitted by one expert.
type ArbitratorOpinion = nibsession.ArbitratorOpinion

// ValidateArbitratorOpinion enforces the frozen opinion contract and returns the normalized
// opinion (trimmed fields, deduplicated ascending failed criteria).
func ValidateArbitratorOpinion(op ArbitratorOpinion, criteria map[string]string) (ArbitratorOpinion, error) {
	op.ExpertRole = strings.TrimSpace(op.ExpertRole)
	op.Verdict = strings.TrimSpace(op.Verdict)
	op.Summary = strings.TrimSpace(op.Summary)
	op.RootCause = strings.TrimSpace(op.RootCause)
	op.RemediationPlan = strings.TrimSpace(op.RemediationPlan)

	if op.Verdict != ArbitratorVerdictOverruleQC && op.Verdict != ArbitratorVerdictUpholdQC {
		return ArbitratorOpinion{}, fmt.Errorf(`verdict must be %q or %q`, ArbitratorVerdictOverruleQC, ArbitratorVerdictUpholdQC)
	}
	if op.Summary == "" {
		return ArbitratorOpinion{}, errors.New("summary is required")
	}

	switch op.Verdict {
	case ArbitratorVerdictOverruleQC:
		if len(op.FailedCriteria) > 0 {
			return ArbitratorOpinion{}, errors.New("overrule_qc verdict must not include failed_criteria")
		}
		if !hasValidArbitratorEvidence(op.Evidence) {
			return ArbitratorOpinion{}, errors.New("overrule_qc verdict requires at least one file:line evidence entry")
		}
		op.FailedCriteria = nil
	case ArbitratorVerdictUpholdQC:
		if len(op.FailedCriteria) == 0 {
			return ArbitratorOpinion{}, errors.New("uphold_qc verdict requires at least one failed_criterion")
		}
		normalized := make([]string, 0, len(op.FailedCriteria))
		for _, raw := range op.FailedCriteria {
			criterion := strings.TrimSpace(raw)
			if _, ok := criteria[criterion]; !ok {
				return ArbitratorOpinion{}, fmt.Errorf("unknown criterion %q in failed_criteria", criterion)
			}
			normalized = append(normalized, criterion)
		}
		op.FailedCriteria = normalizeFailedCriteria(normalized)
		if op.RemediationPlan == "" {
			return ArbitratorOpinion{}, errors.New("uphold_qc verdict requires a non-empty remediation_plan")
		}
	}

	for i := range op.Evidence {
		op.Evidence[i].File = strings.TrimSpace(op.Evidence[i].File)
		op.Evidence[i].Quote = strings.TrimSpace(op.Evidence[i].Quote)
	}
	return op, nil
}

func hasValidArbitratorEvidence(evidence []ArbitratorEvidence) bool {
	if len(evidence) == 0 {
		return false
	}
	for _, ev := range evidence {
		if strings.TrimSpace(ev.File) == "" || ev.Line <= 0 {
			return false
		}
	}
	return true
}
