// Package invalid_nested_range exercises [SPEC001]: nested bounded ranges and
// Effects calls inside a range body.
package invalid_nested_range

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=MergeActor type=MergeActor package=invalid_nested_range

// Lease is one claim held by a worker.
type Lease struct {
	TicketID string
	WorkerID string
}

// MergeCtrl is the control-state snapshot.
type MergeCtrl struct {
	Tickets map[string]Lease `tla:"kind=Map, elem={active,expired}"`
	Queue   []string         `tla:"kind=Seq, elem=TicketID"`
}

// WorkerDeadEvent reports a drained worker.
type WorkerDeadEvent struct {
	WorkerID string
}

// WorkerDeadAck acknowledges the dead-worker sweep.
type WorkerDeadAck struct {
	Requeued bool
}

// MergeEffects is the boundary call surface.
type MergeEffects interface {
	actorspec.Effects
	//tla:rpc target=WorkerPool.ClaimSlot
	ClaimSlot(workerID string) bool
}

//sofa:rpc method=OnWorkerDead req=WorkerDeadEvent resp=WorkerDeadAck
func OnWorkerDead(s *actorspec.Ctx, ctrl *MergeCtrl, fx MergeEffects, req WorkerDeadEvent) WorkerDeadAck {
	for ticketID := range ctrl.Tickets {
		for _, queued := range ctrl.Queue {
			ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, queued)
			fx.ClaimSlot(ticketID)
		}
	}
	return WorkerDeadAck{Requeued: true}
}
