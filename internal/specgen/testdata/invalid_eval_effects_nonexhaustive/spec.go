// Package invalid_eval_effects_nonexhaustive exercises [SPEC003] over an
// actorspec.Eval-wrapped Effects call: an Effects outcome is still a total enum,
// so a switch that forgets one constant must be rejected exactly like a Domain
// outcome switch.
package invalidevaleffectsnonexhaustive

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=ProbeActor type=ProbeActor package=invalid_eval_effects_nonexhaustive domain_type=ProbeDomain

// ProbeCtrl is the control-state snapshot.
type ProbeCtrl struct {
	Target string `tla:"kind=Scalar, desc=worker under probe"`
	Nonce  uint64 `tla:"kind=Scalar, desc=Probe nonce"`
}

// ProbeRequest asks the actor to probe a worker.
type ProbeRequest struct {
	WorkerID string
}

// ProbeResponse reports the probe verdict.
type ProbeResponse struct {
	Accepted bool
}

// ProbeOutcome is the total boundary verdict enum.
type ProbeOutcome string

// ProbeOutcome values.
const (
	ProbeAlive ProbeOutcome = "alive"
	ProbeDead  ProbeOutcome = "dead"
)

// ProbeDomain is the pure decision core.
type ProbeDomain interface {
	actorspec.Domain
	NextNonce(current uint64) uint64
}

// ProbeEffects is the boundary call surface.
type ProbeEffects interface {
	actorspec.Effects
	//tla:rpc target=WorkerPool.Probe
	Probe(workerID string) (ProbeOutcome, error)
}

//sofa:rpc method=Probe req=ProbeRequest resp=ProbeResponse
func OnProbe(s *actorspec.Ctx, ctrl *ProbeCtrl, dom ProbeDomain, fx ProbeEffects, req ProbeRequest) ProbeResponse {
	s.SingleFlight()
	outcome := actorspec.Eval[ProbeOutcome](fx.Probe(ctrl.Target))
	switch outcome {
	case ProbeAlive:
		ctrl.Nonce = dom.NextNonce(ctrl.Nonce)
		return ProbeResponse{Accepted: true}
	}
	return ProbeResponse{Accepted: false}
}
