// Package invalid_bound_guard exercises [SPEC007]: a model-only bound leaking
// into executable Go guard code via s.BranchRequire and an if condition.
package invalid_bound_guard

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=MergeActor type=MergeActor package=invalid_bound_guard domain_type=MergeDomain
//tla:bound MaxEpoch = 2
//tla:bound MaxQueue = 4

// MaxEpoch and MaxQueue are TLA+ symmetry bounds. They must never be
// evaluated in Go guard code.
const (
	MaxEpoch = 2
	MaxQueue = 4
)

// MergeOutcome is the total domain verdict enum.
type MergeOutcome string

// MergeOutcome values.
const (
	MergePending MergeOutcome = "pending"
	MergeClaimed MergeOutcome = "claimed"
)

// MergeCtrl is the control-state snapshot.
type MergeCtrl struct {
	Queue []string `tla:"kind=Seq, elem=TicketID"`
}

// DispatchRequest asks the actor to dispatch the queue head.
type DispatchRequest struct {
	Attempts int
}

// DispatchResponse reports the dispatch outcome.
type DispatchResponse struct {
	Dispatched bool
}

// MergeDomain is the pure decision core.
type MergeDomain interface {
	actorspec.Domain
	Classify(attempts int) MergeOutcome
}

//sofa:rpc method=TryDispatch req=DispatchRequest resp=DispatchResponse
func OnTryDispatch(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, req DispatchRequest) DispatchResponse {
	outcome := actorspec.Eval[MergeOutcome](dom.Classify(req.Attempts))
	switch outcome {
	case MergePending:
		s.BranchRequire(req.Attempts < MaxEpoch)
		return DispatchResponse{Dispatched: false}
	case MergeClaimed:
		if len(ctrl.Queue) > MaxQueue {
			return DispatchResponse{Dispatched: false}
		}
		return DispatchResponse{Dispatched: true}
	}
	return DispatchResponse{Dispatched: false}
}
