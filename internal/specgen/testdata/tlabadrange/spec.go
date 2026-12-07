// Package tlabadrange is the fail-closed fixture for the bounded-range backend.
// Its map loop writes a *different* map than the one it ranges over, which the
// function-comprehension template cannot express: the loop key is a key of
// Leases, not of Status, so the write has no single well-defined position in
// the generated comprehension. Generation must fail with an explicit reason
// instead of silently dropping or misdirecting the write.
package tlabadrange

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=BadRangeActor type=BadRangeActor package=tlabadrange domain_type=BadRangeDomain
//tla:model_set Tickets = {l1, l2}
//tla:model_set LeaseIDs = {l1, l2}
//tla:model_set Workers = {w1}

// Lease is one claim held by a worker.
type Lease struct {
	LeaseID  string
	WorkerID string
}

// SweepRequest asks the actor to evict one worker.
type SweepRequest struct {
	WorkerID string
}

// SweepResponse acknowledges the sweep.
type SweepResponse struct {
	Evicted bool
}

// BadRangeCtrl is the orthogonal control-state snapshot.
type BadRangeCtrl struct {
	Leases map[string]Lease  `tla:"kind=Map, elem=TicketID, desc=Lease map" json:"leases,omitempty"`
	Status map[string]string `tla:"kind=Map, elem=WorkerID, values={NONE,DEAD}, desc=Worker health" json:"status,omitempty"`
}

// BadRangeDomain is the pure decision core.
type BadRangeDomain interface {
	actorspec.Domain
}

// BadRangeEffects is the boundary call surface.
type BadRangeEffects interface {
	actorspec.Effects
}

//sofa:rpc method=OnSweep req=SweepRequest resp=SweepResponse
func OnSweep(s *actorspec.Ctx, ctrl *BadRangeCtrl, dom BadRangeDomain, fx BadRangeEffects, req SweepRequest) SweepResponse {
	for leaseID, lease := range ctrl.Leases {
		if lease.WorkerID == req.WorkerID {
			actorspec.MapSet(&ctrl.Status, lease.WorkerID, "DEAD")
		}
		_ = leaseID
	}
	return SweepResponse{Evicted: true}
}
