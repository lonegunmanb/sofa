package session

// Transitional aliases onto the extracted nib session substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/session instead. This file
// only exists so that not-yet-migrated sofa callers keep compiling; it will be
// removed once the import rewrite lands.

import (
	"context"

	nibsession "github.com/lonegunmanb/sofa/nib/session"
)

type WorkResult = nibsession.WorkResult
type WorkSessionConfig = nibsession.WorkSessionConfig

// RunWorkPhase constructs a sofa-aware Work phase, defaulting to sofa's session policy when the
// caller does not inject one.
func RunWorkPhase(ctx context.Context, cfg WorkSessionConfig) (WorkResult, error) {
	cfg.Policy = withSofaPolicy(cfg.Policy)
	return nibsession.RunWorkPhase(ctx, cfg)
}
