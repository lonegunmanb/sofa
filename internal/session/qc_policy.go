package session

import (
	"fmt"
	"strings"

	nibsession "github.com/lonegunmanb/sofa/nib/session"
)

const ToolSofaQCReportIssue = "sofa_qc_report_issue"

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

func sofaHandoffPolicyForRole(role string) nibsession.HandoffPolicy {
	if IsReadOnlyQCSessionRole(role) {
		return SofaQCHandoffPolicy()
	}
	return SofaWorkHandoffPolicy()
}

func sofaQCSessionPolicy() nibsession.SessionPolicy {
	policy := sofaBaseSessionPolicy()
	policy.ReviewOnly = true
	policy.ReviewOnlyBoardGuidance = qcReviewOnlyBoardGuidance
	policy.SuppressDiarySummary = true
	return policy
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

func isZeroSessionPolicy(policy nibsession.SessionPolicy) bool {
	return len(policy.ReadOnlyRoles) == 0 &&
		len(policy.ReadBudgetExemptRoles) == 0 &&
		len(policy.ExemptProtocolTools) == 0 &&
		policy.Handoff == nil &&
		policy.HandoffForRole == nil &&
		policy.LockedPhase == nil &&
		policy.NoChangeNote() == "" &&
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
