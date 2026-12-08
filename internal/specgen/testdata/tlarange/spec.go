// Package tlarange is the bounded-range fixture for the TLA+ backend. It
// exercises a map loop with several conditional writes (composed into one
// function comprehension, later writes winning) and a sequence loop whose body
// filters with an if before emitting (folded into one recursive operator).
//
// Its state space is small enough for the //go:build formal suite to model
// check, so the range translations are verified semantically and not merely by
// inspecting the generated text.
package tlarange

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=RangeActor type=RangeActor package=tlarange domain_type=RangeDomain
//tla:model_set Tickets = {l1, l2}
//tla:model_set LeaseIDs = {l1, l2}
//tla:model_set Workers = {w1, w2}
//tla:bound MaxQueue = 2
//tla:bound MaxAttempts = 1

// Lease is one claim held by a worker.
type Lease struct {
	LeaseID  string
	WorkerID string
	Attempts int
}

// SweepRequest asks the actor to evict one worker.
type SweepRequest struct {
	WorkerID string
}

// SweepResponse acknowledges the sweep.
type SweepResponse struct {
	Evicted bool
}

// RequeueRequest asks the actor to requeue every queued lease it still owns.
type RequeueRequest struct {
	WorkerID string
}

// RequeueResponse acknowledges the requeue.
type RequeueResponse struct {
	Requeued bool
}

// RangeCtrl is the orthogonal control-state snapshot.
type RangeCtrl struct {
	Leases map[string]Lease  `tla:"kind=Map, elem=TicketID, desc=Lease map" json:"leases,omitempty"`
	Queue  []string          `tla:"kind=Seq, elem=TicketID, desc=FIFO queue" json:"queue,omitempty"`
	Status map[string]string `tla:"kind=Map, elem=WorkerID, values={NONE,DEAD}, desc=Worker health" json:"status,omitempty"`
}

// RangeDomain is the pure decision core.
type RangeDomain interface {
	actorspec.Domain
	Evictable(attempts int) bool
}

// RangeEffects is the boundary call surface.
type RangeEffects interface {
	actorspec.Effects
}

//sofa:rpc method=OnSweep req=SweepRequest resp=SweepResponse
func OnSweep(s *actorspec.Ctx, ctrl *RangeCtrl, dom RangeDomain, fx RangeEffects, req SweepRequest) SweepResponse {
	for leaseID, lease := range ctrl.Leases {
		if lease.WorkerID == req.WorkerID {
			actorspec.MapSet(&ctrl.Leases, leaseID, Lease{LeaseID: leaseID, WorkerID: "none", Attempts: lease.Attempts + 1})
		}
		if lease.Attempts > 0 {
			actorspec.MapSet(&ctrl.Leases, leaseID, Lease{LeaseID: leaseID, WorkerID: "none", Attempts: 0})
		}
	}
	actorspec.MapSet(&ctrl.Status, req.WorkerID, "DEAD")
	return SweepResponse{Evicted: true}
}

//sofa:rpc method=OnRequeue req=RequeueRequest resp=RequeueResponse
func OnRequeue(s *actorspec.Ctx, ctrl *RangeCtrl, dom RangeDomain, fx RangeEffects, req RequeueRequest) RequeueResponse {
	for _, leaseID := range ctrl.Queue {
		if leaseID != req.WorkerID {
			s.Emit("requeue", "RangeActor", leaseID, "LeaseRequeued")
		}
	}
	return RequeueResponse{Requeued: true}
}

// Inv_QueueBounded asserts the requeue queue never exceeds the model bound.
func Inv_QueueBounded(ctrl *RangeCtrl) bool {
	return len(ctrl.Queue) <= 2
}
