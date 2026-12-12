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
const HostToolNegotiation = nibsession.HostToolNegotiation
const HostToolReadOnly = nibsession.HostToolReadOnly
const NegotiationToolLockDenialReason = nibsession.NegotiationToolLockDenialReason
const OutcomeAgentEscalated = nibsession.OutcomeAgentEscalated
const OutcomePaused = nibsession.OutcomePaused
const OutcomeQCCompleted = nibsession.OutcomeQCCompleted
const OutcomeSucceeded = nibsession.OutcomeSucceeded
const OutcomeWaitingHuman = nibsession.OutcomeWaitingHuman

type GateController = nibsession.GateController
type GateControllerConfig = nibsession.GateControllerConfig
type HostToolKind = nibsession.HostToolKind
type OutcomeStatus = nibsession.OutcomeStatus
type PhaseOutcome = nibsession.PhaseOutcome
type TurnAccounting = nibsession.TurnAccounting

var IsReadOnlyBuiltInTool = nibsession.IsReadOnlyBuiltInTool
var NewGateController = nibsession.NewGateController
