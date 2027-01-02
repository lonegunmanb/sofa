package server

import (
	"encoding/json"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/session"
)

// This file holds the only two domain payloads the substrate has to name: the fork and diverge
// entry points. Their shape is frozen because it is the argument of the two domain hooks a product
// installs on Config; the orchestration itself stays in the product (slice 191).

// ForkRunRequest is the payload of one fork: the variable overrides and the target tier.
type ForkRunRequest struct {
	Namespace    string                     `json:"namespace,omitempty"`
	PersistScope string                     `json:"persist_scope,omitempty"`
	Vars         map[string]json.RawMessage `json:"vars,omitempty"`
	NewCustom    []config.VarInput          `json:"new_custom,omitempty"`
}

// ForkRunInput is one fork request plus the trusted caller provenance and the lineage depth assigned
// to the derived Run. The HTTP entry point passes the zero caller source and depth 0.
type ForkRunInput struct {
	RunID string
	Body  ForkRunRequest
	// Caller records which trusted caller asked for the fork.
	Caller session.CallerSource
	// NextLineageDepth is stored on the derived Run. A human HTTP fork always resets it to 0.
	NextLineageDepth uint32
	// LockNamespace pins the derived Run to the parent namespace instead of honouring Body.Namespace.
	LockNamespace bool
	// SkipPersist forbids writing the overrides into the namespace/global tiers.
	SkipPersist bool
}

// ForkRunOutcome is the projected result of a successful fork.
type ForkRunOutcome struct {
	RunID      string        `json:"run_id"`
	Namespace  string        `json:"namespace"`
	Status     run.RunStatus `json:"status"`
	PlanSHA256 string        `json:"plan_sha256"`
}

// DivergeInput is one diverge request plus the trusted caller provenance and the lineage depth
// assigned to the clone. The HTTP entry point passes the zero caller source and depth 0.
type DivergeInput struct {
	RunID    string
	NodeAddr string
	Body     run.DivergeRunRequest
	// IdempotencyKey carries the optional Idempotency-Key HTTP header. When Body.IdempotencyKey is
	// also set, both must agree.
	IdempotencyKey   string
	Caller           session.CallerSource
	NextLineageDepth uint32
}
