package session

import (
	"fmt"
	"strings"
)

// Gate 2 remediation budget. A remediable workspace rejection (oversized/excessive files or an
// unauthorized `writable_paths` change) is fixable by the Agent, so Gate 2 grants a bounded number of
// non-checkpoint tool calls to repair the workspace before re-locking. After
// maxConsecutiveRemediableWorkspaceFailures consecutive rejections — or on any non-remediable
// failure such as a rejected `git push` — the budget stays at zero and the Agent is told to escalate
// to the human operator through sofa_request_decision instead of dead-looping on sofa_checkpoint.
const (
	// RemediationGraceCalls is the number of non-checkpoint tool calls granted after one remediable
	// workspace rejection while Gate 2 is pending.
	RemediationGraceCalls = 10
	// maxConsecutiveRemediableWorkspaceFailures is the number of consecutive remediable rejections
	// that still earn a grace budget.
	maxConsecutiveRemediableWorkspaceFailures = 3
)

// remediationEscalationGuidance instructs the Agent to stop retrying and ask the human operator.
const remediationEscalationGuidance = "stop retrying sofa_checkpoint: the workspace problem was rejected " +
	"more times than the remediation budget allows, or it cannot be fixed from inside the workspace " +
	"(for example a rejected git push). Call " + ToolSofaRequestDecision +
	" with the concrete blocker so the human operator can decide how to proceed."

// remediationGraceDenialReason is the Gate 2 denial once the grace budget is consumed: the Agent must
// either call sofa_checkpoint again or escalate to the human operator.
const remediationGraceDenialReason = "remediation grace exhausted: call sofa_checkpoint again after " +
	"fixing the workspace, or call " + ToolSofaRequestDecision + " if the blocker cannot be fixed from inside the workspace"

// RemediationOutcome reports how Gate 2 accounted one workspace rejection.
type RemediationOutcome struct {
	// Remediable is false when the failure cannot be fixed from inside the workspace.
	Remediable bool
	// ConsecutiveFailures counts consecutive remediable rejections.
	ConsecutiveFailures int
	// GraceCallsGranted is the size of the freshly granted grace budget (0 when none was granted).
	GraceCallsGranted int
	// GraceCallsRemaining is the remaining grace budget after this rejection.
	GraceCallsRemaining int
	// Escalate is true when the Agent must call sofa_request_decision instead of retrying.
	Escalate bool
}

// Guidance returns the host instruction appended to the rejected checkpoint/complete tool result.
func (o RemediationOutcome) Guidance() string {
	if o.Escalate {
		return remediationEscalationGuidance
	}
	if o.GraceCallsGranted > 0 {
		return fmt.Sprintf("Gate 2 granted a remediation grace budget of %d non-checkpoint tool calls "+
			"(remediable rejection %d of %d before escalation). Fix the workspace — delete generated output or "+
			"add ignore rules with %s — then call %s again. %s and terminate tools stay blocked.",
			o.GraceCallsGranted, o.ConsecutiveFailures, maxConsecutiveRemediableWorkspaceFailures,
			ToolSofaGitignore, ToolSofaCheckpoint, ToolSofaCompleteWork)
	}
	return fmt.Sprintf("remediation needed: fix the workspace, then call %s again. %s stays blocked until the "+
		"workspace passes validation.", ToolSofaCheckpoint, ToolSofaCompleteWork)
}

// RecordRemediableWorkspaceFailure accounts one rejected sofa_checkpoint/sofa_complete_work attempt.
// It is called for every rejection, whether or not Gate 2 is currently pending, so the consecutive
// counter reflects the Agent's real retry behavior. Grace calls are only granted while Gate 2 is
// pending, because that is the only state in which the Agent is otherwise locked out of the tools
// needed to fix the workspace.
func (g *GateController) RecordRemediableWorkspaceFailure(remediable bool) RemediationOutcome {
	g.mu.Lock()
	defer g.mu.Unlock()

	out := RemediationOutcome{Remediable: remediable}
	if !remediable {
		g.remediationGraceRemaining = 0
		g.remediationExhausted = true
		out.ConsecutiveFailures = g.consecutiveRemediableFailures
		out.Escalate = true
		return out
	}

	g.consecutiveRemediableFailures++
	out.ConsecutiveFailures = g.consecutiveRemediableFailures
	if g.consecutiveRemediableFailures > maxConsecutiveRemediableWorkspaceFailures {
		g.remediationGraceRemaining = 0
		g.remediationExhausted = true
		out.Escalate = true
		return out
	}
	if g.checkpointPending {
		g.remediationGraceRemaining = RemediationGraceCalls
		out.GraceCallsGranted = RemediationGraceCalls
	}
	out.GraceCallsRemaining = g.remediationGraceRemaining
	return out
}

// consumeRemediationGraceLocked reports whether one non-checkpoint tool call may run under the
// remediation budget. Each granted call is consumed, so the budget is bounded by real tool usage.
func (g *GateController) consumeRemediationGraceLocked() (bool, int) {
	if g.remediationGraceRemaining <= 0 {
		return false, 0
	}
	g.remediationGraceRemaining--
	return true, g.remediationGraceRemaining
}

// remediationGraceContextLocked renders the grace notice appended to an allowed tool's context.
func remediationGraceContextLocked(remaining int) string {
	return fmt.Sprintf("remediation grace: %d of %d non-checkpoint calls remain before Gate 2 re-locks; "+
		"fix the workspace and call %s", remaining, RemediationGraceCalls, ToolSofaCheckpoint)
}

// checkpointGateDenialLocked renders the Gate 2 denial reason, switching to the escalation
// instruction once the remediation budget is exhausted.
func (g *GateController) checkpointGateDenialLocked() string {
	if g.remediationExhausted {
		return "checkpoint required: " + remediationEscalationGuidance
	}
	if g.consecutiveRemediableFailures > 0 && g.remediationGraceRemaining == 0 {
		return remediationGraceDenialReason
	}
	return checkpointRequiredDenialReason
}

// checkpointRequiredDenialReason is the original Gate 2 denial used when no remediation has failed.
const checkpointRequiredDenialReason = "checkpoint required: call sofa_checkpoint with a structured diary entry before continuing"

// appendRemediationGuidance appends guidance to a rejection/failure message without duplicating it.
func appendRemediationGuidance(message, guidance string) string {
	if strings.TrimSpace(guidance) == "" || strings.Contains(message, guidance) {
		return message
	}
	return message + "\n\n" + guidance
}
