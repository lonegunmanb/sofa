package session

// Transitional aliases onto the extracted nib session substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/session instead. This file
// only exists so that not-yet-migrated sofa callers keep compiling; it will be
// removed once the import rewrite lands.

import nibsession "github.com/lonegunmanb/sofa/nib/session"

type QuotaTracker = nibsession.QuotaTracker

var ErrQuotaExhausted = nibsession.ErrQuotaExhausted
var NewQuotaTracker = nibsession.NewQuotaTracker
