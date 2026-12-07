// Package invalid_nonexhaustive exercises [SPEC003]: a switch that skips one
// enum outcome.
package invalid_nonexhaustive

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=MergeActor type=MergeActor package=invalid_nonexhaustive domain_type=MergeDomain

// MergeOutcome is the total domain verdict enum.
type MergeOutcome string

// MergeOutcome values.
const (
	MergePending MergeOutcome = "pending"
	MergeClaimed MergeOutcome = "claimed"
	MergeExpired MergeOutcome = "expired"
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
		return DispatchResponse{Dispatched: false}
	case MergeClaimed:
		return DispatchResponse{Dispatched: true}
	}
	return DispatchResponse{Dispatched: false}
}
