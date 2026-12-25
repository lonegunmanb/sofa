package session

// Transitional aliases onto the extracted nib session substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/session instead. This file
// only exists so that not-yet-migrated sofa callers keep compiling; it will be
// removed once the import rewrite lands.

import nibsession "github.com/lonegunmanb/sofa/nib/session"

type ArbitratorResult = nibsession.ArbitratorResult
type ArbitratorSessionConfig = nibsession.ArbitratorSessionConfig
type WorkResult = nibsession.WorkResult
type WorkSessionConfig = nibsession.WorkSessionConfig

var RunArbitratorPhase = nibsession.RunArbitratorPhase
var RunWorkPhase = nibsession.RunWorkPhase
