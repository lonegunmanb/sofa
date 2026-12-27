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
// to the human operator through the decision-request tool instead of dead-looping on the checkpoint tool.
const (
	// RemediationGraceCalls is the number of non-checkpoint tool calls granted after one remediable
	// workspace rejection while Gate 2 is pending.
	RemediationGraceCalls = 10
	// maxConsecutiveRemediableWorkspaceFailures is the number of consecutive remediable rejections
	// that still earn a grace budget.
	maxConsecutiveRemediableWorkspaceFailures = 3
)

// remediationEscalationGuidance instructs the Agent to stop retrying and ask the human operator.
func remediationEscalationGuidance(names ProtocolToolNames) string {
	names = names.WithDefaults()
	return "stop retrying " + names.Checkpoint + ": the workspace problem was rejected " +
		"more times than the remediation budget allows, or it cannot be fixed from inside the workspace " +
		"(for example a rejected git push). Call " + names.RequestDecision +
		" with the concrete blocker so the human operator can decide how to proceed."
}

// remediationGraceDenialReason is the Gate 2 denial once the grace budget is consumed: the Agent must
// either call the checkpoint tool again or escalate to the human operator.
func remediationGraceDenialReason(names ProtocolToolNames) string {
	names = names.WithDefaults()
	return "remediation grace exhausted: call " + names.Checkpoint + " again after " +
		"fixing the workspace, or call " + names.RequestDecision + " if the blocker cannot be fixed from inside the workspace"
}

// pauseEscalationGuidance instructs the Agent to stop retrying the pause tool and ask the human operator.
func pauseEscalationGuidance(names ProtocolToolNames) string {
	names = names.WithDefaults()
	return "stop retrying " + names.Pause + ": the workspace problem was rejected " +
		"more times than the remediation budget allows, or it cannot be fixed from inside the workspace " +
		"(for example a rejected git push). Call " + names.RequestDecision +
		" with the concrete blocker so the human operator can decide how to proceed."
}

// pauseRequestedDenialReason is the Gate 2b denial while the controller is waiting for the Agent to
// hand in its progress through the pause tool.
func pauseRequestedDenialReason(names ProtocolToolNames) string {
	names = names.WithDefaults()
	return "pause requested: call " + names.Pause + " with a structured diary " +
		"entry (completed, next_steps) to hand control back to the controller before continuing"
}

// pauseRemediationGraceDenialReason is the Gate 2b denial once the pause grace budget is consumed.
func pauseRemediationGraceDenialReason(names ProtocolToolNames) string {
	names = names.WithDefaults()
	return "remediation grace exhausted: call " + names.Pause + " again " +
		"after fixing the workspace, or call " + names.RequestDecision +
		" if the blocker cannot be fixed from inside the workspace"
}

// IgnoreRuleToolName is the host tool the remediation guidance tells the Agent
// to use for adding ignore rules. Domains that expose a different tool can
// override this before running sessions.
var IgnoreRuleToolName = "gitignore"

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
	// Escalate is true when the Agent must call the decision-request tool instead of retrying.
	Escalate bool
	// PauseRequested reports whether the rejection happened while the controller was waiting for a
	// pause hand-off, which changes the tool the Agent is told to retry.
	PauseRequested bool
	toolNames      ProtocolToolNames
}

// Guidance returns the host instruction appended to the rejected checkpoint/complete tool result.
func (o RemediationOutcome) Guidance() string {
	return o.GuidanceWithToolNames(o.toolNames)
}

// GuidanceWithToolNames returns the host instruction rendered with the given protocol tool names.
func (o RemediationOutcome) GuidanceWithToolNames(names ProtocolToolNames) string {
	names = names.WithDefaults()
	if o.Escalate {
		if o.PauseRequested {
			return pauseEscalationGuidance(names)
		}
		return remediationEscalationGuidance(names)
	}
	if o.GraceCallsGranted > 0 {
		if o.PauseRequested {
			return fmt.Sprintf("Pause gate granted a remediation grace budget of %d non-pause tool calls "+
				"(remediable rejection %d of %d before escalation). Fix the workspace — delete generated output or "+
				"add ignore rules with %s — then call %s again. %s and the board tools stay available.",
				o.GraceCallsGranted, o.ConsecutiveFailures, maxConsecutiveRemediableWorkspaceFailures,
				IgnoreRuleToolName, names.Pause, names.RequestDecision)
		}
		return fmt.Sprintf("Gate 2 granted a remediation grace budget of %d non-checkpoint tool calls "+
			"(remediable rejection %d of %d before escalation). Fix the workspace — delete generated output or "+
			"add ignore rules with %s — then call %s again. %s and terminate tools stay blocked.",
			o.GraceCallsGranted, o.ConsecutiveFailures, maxConsecutiveRemediableWorkspaceFailures,
			IgnoreRuleToolName, names.Checkpoint, names.Complete)
	}
	if o.PauseRequested {
		return fmt.Sprintf("remediation needed: fix the workspace, then call %s again. %s stays blocked until the "+
			"workspace passes validation.", names.Pause, names.Complete)
	}
	return fmt.Sprintf("remediation needed: fix the workspace, then call %s again. %s stays blocked until the "+
		"workspace passes validation.", names.Checkpoint, names.Complete)
}

// RecordRemediableWorkspaceFailure accounts one rejected checkpoint/complete attempt.
// It is called for every rejection, whether or not Gate 2 is currently pending, so the consecutive
// counter reflects the Agent's real retry behavior. Grace calls are only granted while Gate 2 is
// pending, because that is the only state in which the Agent is otherwise locked out of the tools
// needed to fix the workspace.
func (g *GateController) RecordRemediableWorkspaceFailure(remediable bool) RemediationOutcome {
	g.mu.Lock()
	defer g.mu.Unlock()

	out := RemediationOutcome{Remediable: remediable, PauseRequested: g.PauseRequested(), toolNames: g.ToolNames()}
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
	// The grace budget is only meaningful while a gate is actually locking the repair tools, which is
	// the case for both the pending checkpoint (Gate 2) and the requested pause (Gate 2b).
	if g.checkpointPending || out.PauseRequested {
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

// remediationGraceContextLocked renders the grace notice appended to an allowed tool's context,
// naming the retry tool of whichever gate granted the budget.
func (g *GateController) remediationGraceContextLocked(remaining int) string {
	names := g.ToolNames()
	if g.PauseRequested() {
		return fmt.Sprintf("remediation grace: %d of %d non-pause calls remain before Pause gate re-locks; "+
			"fix the workspace and call %s", remaining, RemediationGraceCalls, names.Pause)
	}
	return fmt.Sprintf("remediation grace: %d of %d non-checkpoint calls remain before Gate 2 re-locks; "+
		"fix the workspace and call %s", remaining, RemediationGraceCalls, names.Checkpoint)
}

// checkpointGateDenialLocked renders the Gate 2 denial reason, switching to the escalation
// instruction once the remediation budget is exhausted.
func (g *GateController) checkpointGateDenialLocked() string {
	names := g.ToolNames()
	if g.remediationExhausted {
		return "checkpoint required: " + remediationEscalationGuidance(names)
	}
	if g.consecutiveRemediableFailures > 0 && g.remediationGraceRemaining == 0 {
		return remediationGraceDenialReason(names)
	}
	return checkpointRequiredDenialReason(names)
}

// pauseGateDenialLocked renders the Gate 2b denial reason, switching to the escalation instruction
// once the remediation budget is exhausted. The two gates share one budget because they lock the same
// tools for the same reason: the Agent must hand in a validated diary before it continues.
func (g *GateController) pauseGateDenialLocked() string {
	names := g.ToolNames()
	if g.remediationExhausted {
		return "pause requested: " + pauseEscalationGuidance(names)
	}
	if g.consecutiveRemediableFailures > 0 && g.remediationGraceRemaining == 0 {
		return pauseRemediationGraceDenialReason(names)
	}
	return pauseRequestedDenialReason(names)
}

// checkpointRequiredDenialReason is the original Gate 2 denial used when no remediation has failed.
func checkpointRequiredDenialReason(names ProtocolToolNames) string {
	names = names.WithDefaults()
	return "checkpoint required: call " + names.Checkpoint + " with a structured diary entry before continuing"
}

// appendRemediationGuidance appends guidance to a rejection/failure message without duplicating it.
func appendRemediationGuidance(message, guidance string) string {
	if strings.TrimSpace(guidance) == "" || strings.Contains(message, guidance) {
		return message
	}
	return message + "\n\n" + guidance
}
