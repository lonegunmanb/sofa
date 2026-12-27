package session

// Transitional aliases onto the extracted nib session substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/session instead. This file
// only exists so that not-yet-migrated sofa callers keep compiling; it will be
// removed once the import rewrite lands.

import (
	"fmt"
	"strings"

	nibsession "github.com/lonegunmanb/sofa/nib/session"
)

const HostToolBoardReply = nibsession.HostToolBoardReply
const HostToolBusiness = nibsession.HostToolBusiness
const HostToolCheckpoint = nibsession.HostToolCheckpoint
const HostToolCompleteWork = nibsession.HostToolCompleteWork
const HostToolCustomTerminate = nibsession.HostToolCustomTerminate
const HostToolHandoff = nibsession.HostToolHandoff
const HostToolNegotiation = nibsession.HostToolLockedPhase
const HostToolReadOnly = nibsession.HostToolReadOnly
const OutcomeAgentEscalated = nibsession.OutcomeAgentEscalated
const OutcomePaused = nibsession.OutcomePaused
const OutcomeQCCompleted OutcomeStatus = "qc_completed"
const OutcomeSucceeded = nibsession.OutcomeSucceeded
const OutcomeWaitingHuman = nibsession.OutcomeWaitingHuman

// DefaultMaxQCHandoffRotations caps active watermark handoffs for a sofa QC session.
const DefaultMaxQCHandoffRotations = 2

// NegotiationToolLockDenialReason is the PreToolUse denial returned while a sofa Work
// negotiation locks workspace and shell tools.
const NegotiationToolLockDenialReason = "Denied by preToolUse hook: negotiation phase active — all workspace/shell tools are locked; call sofa_qc_respond_review to accept or dispute each open blocker, or sofa_request_decision to request operator scope approval."

// IsReadOnlyQCSessionRole reports whether role is a sofa read-only QC session role.
func IsReadOnlyQCSessionRole(role string) bool {
	return strings.EqualFold(strings.TrimSpace(role), "qc")
}

const (
	sofaWorkHandoffDrainingAdvisory     = "[HARNESS HANDOFF 80%] Context window reached 80% of auto-compaction threshold. Read-only exploration is now locked. Within 5 tool calls, save any pending edits and call sofa_checkpoint with exact (1) file:line:function coordinates, (2) verified/ruled-out hypotheses & latest test result, and (3) exact next edit command. A fresh 0%-load session will immediately continue from your checkpoint."
	sofaWorkHandoffReadOnlyDenyReason   = "HANDOFF_DRAINING: read-only exploration is locked at the 80% context watermark; save pending edits and call sofa_checkpoint now with exact file:line:function coordinates, verified hypotheses, and the next edit."
	sofaWorkHandoffGraceExhaustedReason = "HANDOFF_DRAINING: the non-read tool grace window is exhausted; call sofa_checkpoint now with exact file:line:function coordinates, verified hypotheses, and the next edit."
)

// SofaWorkHandoffPolicy returns the generic model-initiated handoff policy for sofa Work sessions.
func SofaWorkHandoffPolicy() nibsession.HandoffPolicy {
	policy := nibsession.DefaultHandoffPolicy()
	policy.DrainingAdvisory = sofaWorkHandoffDrainingAdvisory
	policy.TurnPromptGuidance = sofaWorkHandoffDrainingAdvisory
	policy.ReadOnlyDenyReason = sofaWorkHandoffReadOnlyDenyReason
	policy.GraceExhaustedDenyReason = sofaWorkHandoffGraceExhaustedReason
	return policy
}

// SofaQCHandoffPolicy returns the structured 80%-watermark handoff policy for sofa QC sessions.
func SofaQCHandoffPolicy() nibsession.HandoffPolicy {
	return nibsession.HandoffPolicy{
		StructuredHandoffOnly:     true,
		MaxRotations:              DefaultMaxQCHandoffRotations,
		DrainingAdvisory:          qcHandoffDrainingAdvisory,
		TurnPromptGuidance:        qcHandoffDrainingAdvisory,
		GraceExhaustedDenyReason:  qcHandoffGraceExhaustedReason,
		CheckpointReadyDenyReason: qcHandoffCheckpointReadyReason,
	}
}

// SofaQCExemptProtocolTools returns the sofa QC and arbitrator protocol tool names exempt from
// the read-only exploration budget.
func SofaQCExemptProtocolTools() []string {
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

// SofaWorkNegotiationPolicy returns the sofa Work negotiation locked-phase policy.
func SofaWorkNegotiationPolicy() *nibsession.LockedPhasePolicy {
	return &nibsession.LockedPhasePolicy{
		AllowedHostTools:     []string{ToolSofaQCRespondReview, ToolSofaRequestDecision},
		ToolLockDenialReason: NegotiationToolLockDenialReason,
		HostToolLockDenialReason: fmt.Sprintf(
			"negotiation phase active: host tool %%q is locked; call %s to accept or dispute each open blocker or %s to request operator scope approval",
			ToolSofaQCRespondReview,
			ToolSofaRequestDecision,
		),
	}
}

type GateController = nibsession.GateController
type GateControllerConfig = nibsession.GateControllerConfig
type HandoffPolicy = nibsession.HandoffPolicy
type HostToolKind = nibsession.HostToolKind
type NegotiationPolicy = nibsession.LockedPhasePolicy
type OutcomeStatus = nibsession.OutcomeStatus
type PhaseOutcome = nibsession.PhaseOutcome
type TurnAccounting = nibsession.TurnAccounting

var IsReadOnlyBuiltInTool = nibsession.IsReadOnlyBuiltInTool

// SofaProtocolToolNames returns the sofa protocol tool names for a GateController or phase.
func SofaProtocolToolNames() nibsession.ProtocolToolNames {
	return nibsession.ProtocolToolNames{
		Checkpoint:      ToolSofaCheckpoint,
		Pause:           ToolSofaPause,
		Complete:        ToolSofaCompleteWork,
		RequestDecision: ToolSofaRequestDecision,
		PauseForHuman:   ToolSofaPauseForHuman,
		Escalate:        ToolSofaEscalate,
		PostMessage:     ToolSofaPostMessage,
	}
}

// NewGateController constructs a sofa-aware GateController, defaulting to sofa's session policy.
var NewGateController = func(cfg GateControllerConfig) *GateController {
	cfg.Policy = withSofaPolicy(cfg.Policy)
	if cfg.ToolNames == (nibsession.ProtocolToolNames{}) {
		cfg.ToolNames = SofaProtocolToolNames()
	}
	return nibsession.NewGateController(cfg)
}
