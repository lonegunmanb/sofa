package session

// Transitional aliases onto the extracted nib session substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/session instead. This file
// only exists so that not-yet-migrated sofa callers keep compiling; it will be
// removed once the import rewrite lands.

import nibsession "github.com/lonegunmanb/sofa/nib/session"

const ToolSofaCheckpoint = nibsession.ToolSofaCheckpoint
const ToolSofaCompleteWork = nibsession.ToolSofaCompleteWork
const ToolSofaEscalate = nibsession.ToolSofaEscalate
const ToolSofaPause = nibsession.ToolSofaPause
const ToolSofaPauseForHuman = nibsession.ToolSofaPauseForHuman
const ToolSofaPostMessage = nibsession.ToolSofaPostMessage
const ToolSofaRequestDecision = nibsession.ToolSofaRequestDecision

type ArbitratorOpinionState = nibsession.ArbitratorOpinionState
type WorkProtocolOptions = nibsession.WorkProtocolOptions

var ArbitratorProtocolTools = nibsession.ArbitratorProtocolTools
var WritablePathsUnrestricted = nibsession.WritablePathsUnrestricted
var CompactWritablePaths = nibsession.CompactWritablePaths
var TrimPathLineSuffix = nibsession.TrimPathLineSuffix
var PathWithinWritablePaths = nibsession.PathWithinWritablePaths

const MaxWritablePathGrants = nibsession.MaxWritablePathGrants
const MaxWritablePathEntryBytes = nibsession.MaxWritablePathEntryBytes

var ValidateWritablePathGrant = nibsession.ValidateWritablePathGrant
var ComputeEffectiveWritablePaths = nibsession.ComputeEffectiveWritablePaths

type PathScopeRoots = nibsession.PathScopeRoots

var ResolveQCPathScope = nibsession.ResolveQCPathScope
var WorkProtocolTools = nibsession.WorkProtocolTools
var WrapCustomTerminateHandler = nibsession.WrapCustomTerminateHandler
