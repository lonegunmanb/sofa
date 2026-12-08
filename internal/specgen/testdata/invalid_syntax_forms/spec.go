// Package invalidsyntax exercises every [SPEC001] forbidden form: for, go,
// defer, closures, channel sends, select, break/continue and unbounded or
// non-container range targets.
package invalidsyntax

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=SyntaxActor type=SyntaxActor package=invalidsyntax domain_type=SyntaxDomain

// SyntaxRequest is the inbound command payload.
type SyntaxRequest struct {
	TicketID string
	Items    []string
}

// SyntaxResponse acknowledges the command.
type SyntaxResponse struct {
	Accepted bool
}

// SyntaxCtrl is the control-state snapshot.
type SyntaxCtrl struct {
	Queue    []string       `tla:"kind=Seq, elem=TicketID" json:"queue,omitempty"`
	Leases   map[string]int `tla:"kind=Map, elem=int" json:"leases,omitempty"`
	Attempts int            `tla:"kind=Scalar, desc=Attempt counter" json:"attempts,omitempty"`
	Closed   bool           `tla:"kind=Scalar, desc=Closed flag" json:"closed,omitempty"`
}

// SyntaxDomain is the pure decision core.
type SyntaxDomain interface {
	actorspec.Domain
	Classify(size int) bool
}

//sofa:rpc method=Forms req=SyntaxRequest resp=SyntaxResponse
func OnForms(s *actorspec.Ctx, ctrl *SyntaxCtrl, dom SyntaxDomain, req SyntaxRequest) SyntaxResponse {
	closure := func() int { return len(ctrl.Queue) }
	ch := make(chan int, 1)
	ch <- len(ctrl.Queue)
	select {
	case <-ch:
	default:
	}
	for i := 0; i < 3; i++ {
		_ = i
	}
	go closure()
	defer closure()
	for _, item := range req.Items {
		_ = item
	}
	for range ctrl.Attempts {
	}
	for _, id := range ctrl.Queue {
		if id == "" {
			break
		}
	}
	return SyntaxResponse{Accepted: true}
}
