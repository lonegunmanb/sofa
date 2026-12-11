package publication

import (
	"github.com/lonegunmanb/sofa/internal/actor/gen/publication/domain"
)

// PublicationDomain is the rich persisted decision core of the generated actor.
// It is the same value the pure internal/actor/gen/publication/domain package
// reasons about, so the generated turn never has to know about CAS generations
// or release reminders.
type PublicationDomain = domain.State

// NewPublicationDomain returns an empty publication domain.
func NewPublicationDomain() PublicationDomain { return domain.NewState() }

// PublicationLogic is the hand-written decision boundary of the generated actor.
// Every mutation delegates the real publication bookkeeping to the pure domain
// package and maps the domain verdict onto the generated outcome enum, which is
// what makes the TLA+ model and production share one semantics.
type PublicationLogic struct{}

var _ PublicationDomainLogic = (*PublicationLogic)(nil)

// NewPublicationLogic returns the production decision boundary.
func NewPublicationLogic() *PublicationLogic { return &PublicationLogic{} }

// IsActorDomainLogic marks the type as generated-actor domain logic.
func (l *PublicationLogic) IsActorDomainLogic() {}

// seeded returns the durable domain. A zero-value domain is what the generated
// actor seeds on the first turn, so it is normalized to the initial v0 remote
// projection before any decision runs.
func seeded(dom PublicationDomain) PublicationDomain {
	if dom.RemoteTip == "" {
		return domain.NewState()
	}
	return dom
}

// Admit maps one candidate admission decision.
func (l *PublicationLogic) Admit(ctrl PublicationCtrl, dom PublicationDomain, req AdmitCandidateRequest) (PublicationDomain, AdmitOutcome, *AdmitCandidateAck, error) {
	next, outcome := seeded(dom).Admit(domain.AdmitRequest{
		Node:    req.Node,
		Worker:  req.Worker,
		Lease:   req.Lease,
		Epoch:   req.Epoch,
		Version: req.Version,
	}, ctrl.Phase, ctrl.NeedReconcile)
	return next, mapAdmitOutcome(outcome), &AdmitCandidateAck{Accepted: outcome == domain.AdmitAccepted}, nil
}

// Authorize maps one publication authorization decision. The domain persists the
// full operation record before the generated actor can reach the Git boundary.
func (l *PublicationLogic) Authorize(ctrl PublicationCtrl, dom PublicationDomain, req AuthorizePublishRequest) (PublicationDomain, AuthorizeOutcome, *AuthorizePublishAck, error) {
	next, outcome := seeded(dom).Authorize(domain.AuthorizeRequest{
		OpID:               req.OpID,
		Worker:             req.Worker,
		Lease:              req.Lease,
		Epoch:              req.Epoch,
		Version:            req.Version,
		ExpectedVersion:    req.ExpectedVersion,
		ExpectedGeneration: req.ExpectedGeneration,
	}, ctrl.Phase, ctrl.NeedReconcile)
	return next, mapAuthorizeOutcome(outcome), &AuthorizePublishAck{Authorized: outcome == domain.AuthorizeGranted}, nil
}

// ApplyRemoteUpdate maps one remote ref update CAS decision.
func (l *PublicationLogic) ApplyRemoteUpdate(ctrl PublicationCtrl, dom PublicationDomain, req RemoteUpdateRequest) (PublicationDomain, RemoteUpdateOutcome, *RemoteUpdateAck, error) {
	next, outcome := seeded(dom).ApplyRemoteUpdate(domain.RemoteUpdate{
		OpID:               req.OpID,
		Worker:             req.Worker,
		Lease:              req.Lease,
		Epoch:              req.Epoch,
		Version:            req.Version,
		ExpectedVersion:    req.ExpectedVersion,
		ExpectedGeneration: req.ExpectedGeneration,
	}, ctrl.Phase, ctrl.NeedReconcile)
	return next, mapRemoteUpdateOutcome(outcome), &RemoteUpdateAck{Applied: outcome == domain.RemoteUpdateApplied}, nil
}

// ObserveRemote records one remote-state query response.
func (l *PublicationLogic) ObserveRemote(ctrl PublicationCtrl, dom PublicationDomain, req ObserveRemoteRequest) (PublicationDomain, ObserveOutcome, *ObserveRemoteAck, error) {
	next, outcome := seeded(dom).ObserveRemote(domain.ObserveRequest{
		Epoch:      req.Epoch,
		Tip:        req.Tip,
		Generation: req.Generation,
		Readable:   req.Readable,
	}, ctrl.Phase, ctrl.NeedReconcile)
	return next, mapObserveOutcome(outcome), &ObserveRemoteAck{Observed: outcome == domain.ObserveAccepted}, nil
}

// Reconcile consumes the last observation and clears or confirms the unknown
// publish outcome.
func (l *PublicationLogic) Reconcile(ctrl PublicationCtrl, dom PublicationDomain, req ReconcileRequest) (PublicationDomain, ReconcileOutcome, *ReconcileAck, error) {
	next, outcome := seeded(dom).Reconcile(domain.ReconcileRequest{Epoch: req.Epoch}, ctrl.Phase, ctrl.NeedReconcile)
	return next, mapReconcileOutcome(outcome), &ReconcileAck{Reconciled: outcome == domain.ReconcileLanded || outcome == domain.ReconcileAbsent}, nil
}

// Confirm maps one durable ack watchdog decision.
func (l *PublicationLogic) Confirm(ctrl PublicationCtrl, dom PublicationDomain, req ReceiveAckRequest) (PublicationDomain, AckOutcome, *ReceiveAckAck, error) {
	next, outcome := seeded(dom).Confirm(domain.AckRequest{Epoch: req.Epoch}, ctrl.Phase, ctrl.NeedReconcile)
	return next, mapAckOutcome(outcome), &ReceiveAckAck{Confirmed: outcome == domain.AckConfirmed}, nil
}

// Repoint maps one external ABA re-point.
func (l *PublicationLogic) Repoint(ctrl PublicationCtrl, dom PublicationDomain, req RemoteRepointRequest) (PublicationDomain, RepointOutcome, *RemoteRepointAck, error) {
	next, outcome := seeded(dom).Repoint(domain.RepointRequest{Version: req.Version}, ctrl.Phase)
	return next, mapRepointOutcome(outcome), &RemoteRepointAck{Repointed: outcome == domain.RepointApplied}, nil
}

// ReleaseMerge maps the Merge release gate.
func (l *PublicationLogic) ReleaseMerge(ctrl PublicationCtrl, dom PublicationDomain, req ReleaseRequest) (PublicationDomain, PublicationReleaseOutcome, *ReleaseAck, error) {
	next, outcome := seeded(dom).ReleaseMerge(domain.ReleaseRequest{Epoch: req.Epoch}, ctrl.Phase)
	return next, mapReleaseOutcome(outcome), &ReleaseAck{Released: outcome == domain.ReleaseReady}, nil
}

// ReleaseDownstream maps the downstream release gate.
func (l *PublicationLogic) ReleaseDownstream(ctrl PublicationCtrl, dom PublicationDomain, req ReleaseRequest) (PublicationDomain, PublicationReleaseOutcome, *ReleaseAck, error) {
	next, outcome := seeded(dom).ReleaseDownstream(domain.ReleaseRequest{Epoch: req.Epoch}, ctrl.Phase)
	return next, mapReleaseOutcome(outcome), &ReleaseAck{Released: outcome == domain.ReleaseReady}, nil
}

// QueryProject projects the durable domain into the operator response.
func (l *PublicationLogic) QueryProject(ctrl PublicationCtrl, dom PublicationDomain, req PublicationGetStateRequest) (*PublicationStateResponse, error) {
	p := seeded(dom).Project()
	return &PublicationStateResponse{
		Node:                   p.Node,
		Worker:                 p.Worker,
		Lease:                  p.Lease,
		Epoch:                  p.Epoch,
		CandidateVersion:       p.CandidateVersion,
		OpID:                   p.OpID,
		OpEpoch:                p.OpEpoch,
		TargetVersion:          p.TargetVersion,
		ExpectedOldVersion:     p.ExpectedOldVersion,
		ExpectedGeneration:     p.ExpectedGeneration,
		RemoteTip:              p.RemoteTip,
		RemoteGeneration:       p.RemoteGeneration,
		RemoteStable:           p.RemoteStable,
		NeedReconcile:          ctrl.NeedReconcile,
		ConfirmedVersion:       p.ConfirmedVersion,
		ConfirmedEpoch:         p.ConfirmedEpoch,
		MergeReleased:          p.MergeReleased,
		DownstreamReleased:     p.DownstreamReleased,
		ReleaseVersion:         p.ReleaseVersion,
		MergeReleaseCount:      p.MergeReleaseCount,
		DownstreamReleaseCount: p.DownstreamReleaseCount,
	}, nil
}

func mapAdmitOutcome(o domain.AdmitOutcome) AdmitOutcome {
	switch o {
	case domain.AdmitAccepted:
		return AdmitAccepted
	case domain.AdmitDuplicate:
		return AdmitDuplicate
	}
	return AdmitRejected
}

func mapAuthorizeOutcome(o domain.AuthorizeOutcome) AuthorizeOutcome {
	switch o {
	case domain.AuthorizeGranted:
		return AuthorizeGranted
	case domain.AuthorizeNeedsReconcile:
		return AuthorizeNeedsReconcile
	}
	return AuthorizeRejected
}

func mapRemoteUpdateOutcome(o domain.RemoteUpdateOutcome) RemoteUpdateOutcome {
	switch o {
	case domain.RemoteUpdateApplied:
		return RemoteUpdateApplied
	case domain.RemoteUpdateConflict:
		return RemoteUpdateConflict
	}
	return RemoteUpdateStale
}

func mapObserveOutcome(o domain.ObserveOutcome) ObserveOutcome {
	if o == domain.ObserveAccepted {
		return ObserveAccepted
	}
	return ObserveStale
}

func mapReconcileOutcome(o domain.ReconcileOutcome) ReconcileOutcome {
	switch o {
	case domain.ReconcileLanded:
		return ReconcileLanded
	case domain.ReconcileAbsent:
		return ReconcileAbsent
	}
	return ReconcileUnavailable
}

func mapAckOutcome(o domain.AckOutcome) AckOutcome {
	switch o {
	case domain.AckConfirmed:
		return AckConfirmed
	case domain.AckDuplicate:
		return AckDuplicate
	}
	return AckRejected
}

func mapRepointOutcome(o domain.RepointOutcome) RepointOutcome {
	if o == domain.RepointApplied {
		return RepointApplied
	}
	return RepointStale
}

func mapReleaseOutcome(o domain.ReleaseOutcome) PublicationReleaseOutcome {
	switch o {
	case domain.ReleaseReady:
		return ReleaseReady
	case domain.ReleaseDuplicate:
		return ReleaseDuplicate
	}
	return ReleaseBlocked
}
