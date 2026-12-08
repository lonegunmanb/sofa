// Package qualifiedactor is the qualified-type fixture of the specgen Go
// backend (slice 125). Every generated file must resolve the qualifiers the spec
// declares, including the FR-005 qualified pointer RPC form: the request carries
// a spec-local type and the response is a pointer into an imported package.
package qualifiedactor

import (
	"time"

	"github.com/lonegunmanb/sofa/internal/actorspec"
	"github.com/lonegunmanb/sofa/internal/protocol"
)

//sofa:actor name=QualifiedActor type=QualifiedActor package=qualifiedactor domain_type=QualifiedDomain

// LeaseRequest asks the actor to lease one worker.
type LeaseRequest struct {
	Worker string
}

// QualifiedOutcome is the total lease verdict enum.
type QualifiedOutcome string

// QualifiedOutcome values.
const (
	QualifiedGranted QualifiedOutcome = "granted"
	QualifiedDenied  QualifiedOutcome = "denied"
)

// QualifiedCtrl is the orthogonal control-state snapshot. RenewedAt proves that
// a spec-declared qualifier reaches the generated control struct.
type QualifiedCtrl struct {
	RenewedAt time.Time         `tla:"kind=Scalar, desc=Last renewal" json:"renewed_at,omitempty"`
	Leases    map[string]string `tla:"kind=Map, elem={w1,w2}, desc=Live leases" json:"leases,omitempty"`
}

// PeekQuery asks the decision core for a read-only projection.
type PeekQuery struct {
	Worker string
}

// QualifiedLogic is the pure decision core. The qualified pointer projection
// proves that a spec-declared qualifier reaches the generated interface file,
// and RenewedAt proves that it reaches the generated control struct.
type QualifiedLogic interface {
	actorspec.Domain
	Verdict(depth int) QualifiedOutcome
	Project(req *PeekQuery) *protocol.OutboxEnvelope
}

// QualifiedEffects is the boundary call surface.
type QualifiedEffects interface {
	actorspec.Effects
	ClaimSlot(worker string) bool
	Cooldown(d time.Duration) error
}

//sofa:rpc method=Lease req=*LeaseRequest resp=*protocol.OutboxEnvelope
func OnLease(s *actorspec.Ctx, ctrl *QualifiedCtrl, dom QualifiedLogic, fx QualifiedEffects, req *LeaseRequest) *protocol.OutboxEnvelope {
	s.Require(req != nil)
	outcome := actorspec.Eval[QualifiedOutcome](dom.Verdict(len(ctrl.Leases)))
	switch outcome {
	case QualifiedGranted:
		actorspec.MapSet(&ctrl.Leases, req.Worker, "granted")
	case QualifiedDenied:
		s.WakeSelf("Lease", "denied")
	}
	return nil
}

//sofa:rpc method=Peek req=*PeekQuery resp=*protocol.OutboxEnvelope
func Query_Peek(s *actorspec.Ctx, ctrl *QualifiedCtrl, dom QualifiedLogic, fx QualifiedEffects, req *PeekQuery) *protocol.OutboxEnvelope {
	return dom.Project(req)
}

// Inv_LeasesBounded keeps the model honest about the lease map size.
func Inv_LeasesBounded(ctrl *QualifiedCtrl) bool {
	return len(ctrl.Leases) <= 2
}
