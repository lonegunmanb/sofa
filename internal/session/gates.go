package session

// Transitional aliases onto the extracted nib session substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/session instead. This file
// only exists so that not-yet-migrated sofa callers keep compiling; it will be
// removed once the import rewrite lands.

import nibsession "github.com/lonegunmanb/sofa/nib/session"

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
const OutcomeQCCompleted nibsession.OutcomeStatus = "qc_completed"
const OutcomeSucceeded = nibsession.OutcomeSucceeded
const OutcomeWaitingHuman = nibsession.OutcomeWaitingHuman

type GateController = nibsession.GateController
type GateControllerConfig = nibsession.GateControllerConfig
type HostToolKind = nibsession.HostToolKind
type OutcomeStatus = nibsession.OutcomeStatus
type PhaseOutcome = nibsession.PhaseOutcome
type TurnAccounting = nibsession.TurnAccounting

var IsReadOnlyBuiltInTool = nibsession.IsReadOnlyBuiltInTool

// NewGateController constructs a sofa-aware GateController, defaulting to sofa's session policy.
var NewGateController = func(cfg GateControllerConfig) *GateController {
	cfg.Policy = withSofaPolicy(cfg.Policy)
	return nibsession.NewGateController(cfg)
}
