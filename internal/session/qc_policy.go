package session

import (
	"fmt"
	"strings"

	nibsession "github.com/lonegunmanb/sofa/nib/session"
)

const DefaultMaxQCHandoffRotations = 2

const ToolSofaQCReportIssue = "sofa_qc_report_issue"

const NegotiationToolLockDenialReason = "Denied by preToolUse hook: negotiation phase active — all workspace/shell tools are locked; call sofa_qc_respond_review to accept or dispute each open blocker, or sofa_request_decision to request operator scope approval."

const (
	qcHandoffDrainingAdvisory      = "[QC HANDOFF 80%] QC context window reached 80% of auto-compaction threshold. Within 5 tool calls, call sofa_qc_handoff with audited_files, verified_findings, open_issue_ids, overlay_test_design, overlay_test_status, and remaining_checks. Do not submit a verdict unless the audit is complete. A fresh 0%-load QC session will immediately continue in the same QC round from your handoff summary and the retained QC ledger."
	qcHandoffGraceExhaustedReason  = "QC context pressure handoff grace exhausted: call sofa_qc_handoff now with audited_files, verified_findings, open_issue_ids, overlay_test_design, overlay_test_status, and remaining_checks"
	qcHandoffCheckpointReadyReason = "QC handoff recorded: finish your final response without additional tool calls; the host will open a fresh read-only QC session in the same QC round"
	qcReviewOnlyBoardGuidance      = "The messages above are scoped to this review session: factor them into the audit. The QC session cannot post to the node board or pause for a human."
	qcNoChangeExtraGuidance        = "If you are reworking QC findings, call `sofa_qc_list_issues` to re-fetch the current issue list instead of re-reading files."
)

// SofaSessionPolicy returns the domain policy injected into nib/session for sofa Work sessions.
func SofaSessionPolicy() nibsession.SessionPolicy {
	return sofaBaseSessionPolicy()
}

func sofaBaseSessionPolicy() nibsession.SessionPolicy {
	return nibsession.SessionPolicy{
		ReadOnlyRoles:         []string{"qc", "expert1", "expert2"},
		ReadBudgetExemptRoles: []string{"qc-negotiation"},
		ExemptProtocolTools:   sofaExemptProtocolTools(),
		HandoffForRole:        sofaHandoffPolicyForRole,
	}
}

func sofaExemptProtocolTools() []string {
	return []string{
		ToolSofaQCOpenIssues,
		ToolSofaQCListIssues,
		ToolSofaQCUpdateIssueHint,
		ToolSofaQCResolveIssues,
		ToolSofaQCSubmitVerdict,
		ToolSofaQCHandoff,
		ToolSofaQCRespondReview,
		ToolSofaQCResolveDisputes,
		ToolSofaQCReportIssue,
		ArbitratorOpinionToolName,
	}
}

func sofaQCHandoffPolicy() nibsession.HandoffPolicy {
	return nibsession.HandoffPolicy{
		MaxRotations:              DefaultMaxQCHandoffRotations,
		ExemptReadOnlyRoles:       false,
		ModelInitiatedOnly:        true,
		DenyReadOnlyWhileDraining: false,
		DrainingAdvisory:          qcHandoffDrainingAdvisory,
		PromptGuidance:            qcHandoffDrainingAdvisory,
		GraceExhaustedReason:      qcHandoffGraceExhaustedReason,
		CheckpointReadyReason:     qcHandoffCheckpointReadyReason,
		RetainPromptOnRetry:       true,
	}
}

func sofaHandoffPolicyForRole(role string) nibsession.HandoffPolicy {
	if isReadOnlyQCSessionRole(role) {
		return sofaQCHandoffPolicy()
	}
	return nibsession.DefaultHandoffPolicy()
}

func sofaQCSessionPolicy() nibsession.SessionPolicy {
	policy := sofaBaseSessionPolicy()
	policy.ReviewOnly = true
	policy.ReviewOnlyBoardGuidance = qcReviewOnlyBoardGuidance
	policy.SuppressDiarySummary = true
	policy.OutputTruncationGuidance = qcOutputTruncationGuidance
	return policy
}

func sofaWorkNegotiationPolicy() nibsession.SessionPolicy {
	policy := sofaBaseSessionPolicy()
	policy.LockedPhase = &nibsession.LockedPhasePolicy{
		AllowedHostTools: []string{ToolSofaQCRespondReview, ToolSofaRequestDecision},
		DenialReason:     NegotiationToolLockDenialReason,
		HostToolDenialReason: func(toolName string) string {
			return fmt.Sprintf(
				"negotiation phase active: host tool %q is locked; call %s to accept or dispute each open blocker or %s to request operator scope approval",
				toolName,
				ToolSofaQCRespondReview,
				ToolSofaRequestDecision,
			)
		},
	}
	return policy
}

// SofaWorkNegotiationPolicy returns the sofa Work negotiation locked-phase policy.
func SofaWorkNegotiationPolicy() nibsession.SessionPolicy {
	return sofaWorkNegotiationPolicy()
}

func sofaQCNegotiationPolicy() nibsession.SessionPolicy {
	return sofaBaseSessionPolicy()
}

func sofaArbitratorSessionPolicy() nibsession.SessionPolicy {
	return sofaBaseSessionPolicy()
}

func qcOutputTruncationGuidance(terminalTool string) string {
	tool := strings.TrimSpace(terminalTool)
	if tool == "" {
		tool = ToolSofaQCSubmitVerdict
	}
	return fmt.Sprintf(
		"Continue the read-only audit in smaller inspection steps, keep your output concise, record minor non-blocking observations as severity nit or suggestion, include realistic_trigger for any blocker, and finish the audit by calling %s (pass requires zero open blockers; revise requires at least one open blocker).",
		tool,
	)
}

func isReadOnlyQCSessionRole(role string) bool {
	return strings.EqualFold(strings.TrimSpace(role), "qc")
}

func isZeroSessionPolicy(policy nibsession.SessionPolicy) bool {
	return len(policy.ReadOnlyRoles) == 0 &&
		len(policy.ReadBudgetExemptRoles) == 0 &&
		len(policy.ExemptProtocolTools) == 0 &&
		policy.Handoff == nil &&
		policy.HandoffForRole == nil &&
		policy.LockedPhase == nil &&
		policy.NoChangeExtraGuidance == "" &&
		!policy.ReviewOnly &&
		policy.ReviewOnlyBoardGuidance == "" &&
		!policy.SuppressDiarySummary &&
		policy.OutputTruncationGuidance == nil
}

func withSofaPolicy(policy nibsession.SessionPolicy) nibsession.SessionPolicy {
	if isZeroSessionPolicy(policy) {
		return SofaSessionPolicy()
	}
	return policy
}
