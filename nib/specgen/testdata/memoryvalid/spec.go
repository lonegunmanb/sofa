// Package memoryvalid is the pure in-memory turngate fixture for the extracted compiler.
package memoryvalid

import "github.com/lonegunmanb/sofa/nib/actorspec"

//sofa:actor name=TurnGateActor type=TurnGateActor package=memoryvalid domain_type=TurnGateDomain runtime=memory
//tla:model_set Workers = {w1, w2}
//tla:bound MaxSlotStep = 4

// AdvanceRequest asks the gate to advance one worker slot.
type AdvanceRequest struct {
	WorkerID string
}

// AdvanceResponse reports whether the slot advanced.
type AdvanceResponse struct {
	Advanced bool
}

// GateStateRequest asks for a read-only gate snapshot.
type GateStateRequest struct {
	WorkerID string
}

// GateStateResponse is the projection returned to callers.
type GateStateResponse struct {
	Step   int
	Closed bool
}

// TurnGateOutcome is the total domain verdict enum.
type TurnGateOutcome string

// TurnGateOutcome values. Every value must be handled by an actorspec.Eval switch.
const (
	TurnGatePending  TurnGateOutcome = "pending"
	TurnGateAdvanced TurnGateOutcome = "advanced"
)

// TurnGateCtrl is the orthogonal control-state snapshot.
type TurnGateCtrl struct {
	SlotStep map[string]int `tla:"kind=Map, elem=Workers, desc=Per-worker slot step" json:"slot_step,omitempty"`
	Closed   bool           `tla:"kind=Scalar, desc=Closed flag" json:"closed,omitempty"`
}

// TurnGateDomain is the pure decision core.
type TurnGateDomain interface {
	actorspec.Domain
	Classify(step int) TurnGateOutcome
	RecordAdvance(workerID string)
}

// TurnGateEffects is the boundary call surface.
type TurnGateEffects interface {
	actorspec.Effects
	//tla:rpc target=WorkerPool.Acquire
	Acquire(workerID string) bool
}

//sofa:rpc method=Advance req=AdvanceRequest resp=AdvanceResponse
func OnAdvance(s *actorspec.Ctx, ctrl *TurnGateCtrl, dom TurnGateDomain, fx TurnGateEffects, req AdvanceRequest) AdvanceResponse {
	s.SingleFlight()
	s.Require(!ctrl.Closed)
	step := ctrl.SlotStep[req.WorkerID] + 1
	actorspec.MapSet(&ctrl.SlotStep, req.WorkerID, step)
	outcome := actorspec.Eval[TurnGateOutcome](dom.Classify(step))
	switch outcome {
	case TurnGatePending:
		s.BranchRequire(ctrl.SlotStep[req.WorkerID] == step)
		return AdvanceResponse{Advanced: false}
	case TurnGateAdvanced:
		dom.RecordAdvance(req.WorkerID)
		if fx.Acquire(req.WorkerID) {
			s.WakeSelf("Advance", "acquired")
		}
		return AdvanceResponse{Advanced: true}
	}
	return AdvanceResponse{Advanced: false}
}

//sofa:rpc method=GetGateState req=GateStateRequest resp=GateStateResponse
func Query_GetGateState(s *actorspec.Ctx, ctrl *TurnGateCtrl, dom TurnGateDomain, eff TurnGateEffects, req GateStateRequest) GateStateResponse {
	return GateStateResponse{Step: ctrl.SlotStep[req.WorkerID], Closed: ctrl.Closed}
}

// Inv_StepBounded asserts every worker stays within the model bound.
func Inv_StepBounded(ctrl *TurnGateCtrl) bool {
	return ctrl.SlotStep["w1"] <= 4 && ctrl.SlotStep["w2"] <= 4
}
