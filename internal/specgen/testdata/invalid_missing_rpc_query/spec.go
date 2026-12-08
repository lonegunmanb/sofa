// Package invalidmissingrpcquery declares a Query_* action without its
// //sofa:rpc method binding directive.
package invalidmissingrpcquery

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=QueryActor type=QueryActor package=invalidmissingrpcquery domain_type=QueryDomain

// QueryRequest asks for a projection.
type QueryRequest struct {
	Deep bool
}

// QueryResponse is the projection.
type QueryResponse struct {
	Depth int
}

// QueryCtrl is the control-state snapshot.
type QueryCtrl struct {
	Queue []string `tla:"kind=Seq, elem=TicketID" json:"queue,omitempty"`
}

// QueryDomain is the pure decision core.
type QueryDomain interface {
	actorspec.Domain
	Classify(size int) bool
}

//sofa:rpc method=GetQueue req=QueryRequest resp=QueryResponse
func Query_GetQueue(s *actorspec.Ctx, ctrl *QueryCtrl, req QueryRequest) QueryResponse {
	return QueryResponse{Depth: len(ctrl.Queue)}
}

// Query_GetState is action-shaped but carries no binding directive.
func Query_GetState(s *actorspec.Ctx, ctrl *QueryCtrl, req QueryRequest) QueryResponse {
	return QueryResponse{Depth: len(ctrl.Queue)}
}
