package sofahooks

import runsofahooks "github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"

// Hooks is a transitional alias for the canonical NodeHooks/NodeDomain implementation in
// internal/actor/run/sofahooks. It is removed with internal/legacy/node in Slice 215c.
type Hooks = runsofahooks.Hooks

// New returns the canonical sofa node hooks/domain implementation.
func New() *Hooks { return runsofahooks.New() }
