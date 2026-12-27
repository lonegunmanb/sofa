package session

// Transitional aliases onto the extracted nib session substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/session instead. This file
// only exists so that not-yet-migrated sofa callers keep compiling; it will be
// removed once the import rewrite lands.

import nibsession "github.com/lonegunmanb/sofa/nib/session"

const ToolSofaCheckpoint = "sofa_checkpoint"
const ToolSofaCompleteWork = "sofa_complete_work"
const ToolSofaEscalate = "sofa_escalate"
const ToolSofaPause = "sofa_pause"
const ToolSofaPauseForHuman = "sofa_pause_for_human"
const ToolSofaPostMessage = "sofa_post_message"
const ToolSofaRequestDecision = "sofa_request_decision"

var WritablePathsUnrestricted = nibsession.WritablePathsUnrestricted
var CompactWritablePaths = nibsession.CompactWritablePaths
var TrimPathLineSuffix = nibsession.TrimPathLineSuffix
var PathWithinWritablePaths = nibsession.PathWithinWritablePaths

const MaxWritablePathGrants = nibsession.MaxWritablePathGrants
const MaxWritablePathEntryBytes = nibsession.MaxWritablePathEntryBytes

var ComputeEffectiveWritablePaths = nibsession.ComputeEffectiveWritablePaths

var WrapCustomTerminateHandler = nibsession.WrapCustomTerminateHandler
