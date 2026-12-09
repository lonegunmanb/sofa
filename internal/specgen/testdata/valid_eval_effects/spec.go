// Package valid_eval_effects is the positive [SPEC005] fixture for
// actorspec.Eval over an Effects call: the outcome is produced after the cut
// point, so binding it is not a stale ctrl snapshot read even when the boundary
// call was handed a ctrl-derived argument.
package validevaleffects

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=ProbeActor type=ProbeActor package=valid_eval_effects domain_type=ProbeDomain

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
	ctrl.Nonce = dom.NextNonce(ctrl.Nonce)
	if outcome == ProbeAlive {
		return ProbeResponse{Accepted: true}
	}
	return ProbeResponse{Accepted: false}
}
