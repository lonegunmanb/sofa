package process

import (
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/process/domain"
)

// RegistryLogic is the hand-written decision boundary of the generated actor.
// Every mutation delegates the real bookkeeping to the pure domain package and
// then maps the domain verdict onto the generated outcome enum, which is what
// makes the TLA+ model and production share one semantics.
type RegistryLogic struct {
	now func() int64
}

var _ RegistryDomainLogic = (*RegistryLogic)(nil)

// NewRegistryLogic returns the production logic wired to the wall clock.
func NewRegistryLogic() *RegistryLogic {
	return &RegistryLogic{now: func() int64 { return time.Now().UnixNano() }}
}

// NewRegistryLogicWithClock returns logic with an injected clock, so tests are
// fully deterministic.
func NewRegistryLogicWithClock(now func() int64) *RegistryLogic {
	if now == nil {
		now = func() int64 { return time.Now().UnixNano() }
	}
	return &RegistryLogic{now: now}
}

// IsActorDomainLogic marks the type as generated-actor domain logic.
func (l *RegistryLogic) IsActorDomainLogic() {}

func (l *RegistryLogic) clock() int64 {
	if l == nil || l.now == nil {
		return 0
	}
	return l.now()
}

// ClassifyRegister registers or refreshes a worker and rejects a retired one.
func (l *RegistryLogic) ClassifyRegister(_ RegistryCtrl, dom RegistryDomain, req RegisterProcessRequest) (RegistryDomain, RegisterOutcome, RegisterProcessAck, error) {
	next, verdict := dom.Register(domain.RegisterRequest{
		ProcessID:      req.WorkerID,
		MaxConcurrency: req.MaxConcurrency,
		Allocatable: domain.Resources{
			MilliCPU:    req.MilliCPU,
			MemoryBytes: req.MemoryBytes,
			GPUCount:    req.GPUCount,
		},
	}, l.clock())
	switch verdict {
	case domain.RegisterDeadRejected:
		return next, RegisterDeadRejected, RegisterProcessAck{Accepted: false, Code: "dead"}, nil
	case domain.RegisterRefreshed:
		return next, RegisterRefreshed, RegisterProcessAck{Accepted: true, Code: "refreshed"}, nil
	default:
		return next, RegisterAccepted, RegisterProcessAck{Accepted: true, Code: "accepted"}, nil
	}
}

// ClassifyHeartbeat records liveness and rotates the probe fence.
func (l *RegistryLogic) ClassifyHeartbeat(_ RegistryCtrl, dom RegistryDomain, req HeartbeatRequest) (RegistryDomain, HeartbeatOutcome, HeartbeatAck, error) {
	next, verdict := dom.Heartbeat(req.WorkerID, l.clock())
	switch verdict {
	case domain.HeartbeatDeadRejected:
		return next, HeartbeatDeadRejected, HeartbeatAck{Accepted: false}, nil
	case domain.HeartbeatAccepted:
		return next, HeartbeatAccepted, HeartbeatAck{Accepted: true, ProbeNonce: next.Processes[req.WorkerID].ProbeNonce}, nil
	default:
		return next, HeartbeatUnknown, HeartbeatAck{Accepted: false}, nil
	}
}

// ClassifySuspect downgrades a healthy worker to SUSPECT.
func (l *RegistryLogic) ClassifySuspect(_ RegistryCtrl, dom RegistryDomain, req ReportSuspectRequest) (RegistryDomain, SuspectOutcome, ReportSuspectAck, error) {
	next, verdict := dom.Suspect(req.WorkerID, req.Reason, l.clock())
	if verdict == domain.SuspectMarked {
		return next, SuspectMarked, ReportSuspectAck{Marked: true}, nil
	}
	return next, SuspectIgnored, ReportSuspectAck{Marked: false}, nil
}

// ClassifyClaim grants one slot or reports why it cannot.
func (l *RegistryLogic) ClassifyClaim(_ RegistryCtrl, dom RegistryDomain, req ClaimSlotRequest) (RegistryDomain, ClaimOutcome, ClaimSlotAck, error) {
	next, verdict := dom.Claim(domain.ClaimRequest{
		ClaimKey:  req.Claim,
		ProcessID: req.WorkerID,
	}, l.clock())
	switch verdict {
	case domain.ClaimGranted:
		return next, ClaimGranted, ClaimSlotAck{Granted: true, Reason: "granted"}, nil
	case domain.ClaimIdempotent:
		return next, ClaimIdempotent, ClaimSlotAck{Granted: true, Idempotent: true, Reason: "idempotent"}, nil
	case domain.ClaimDrainBlocked:
		return next, ClaimDrainBlocked, ClaimSlotAck{Granted: false, Reason: "drain_reserved"}, nil
	default:
		return next, ClaimRejected, ClaimSlotAck{Granted: false, Reason: "no_capacity"}, nil
	}
}

// ClassifyRelease frees a slot or closes the drain reservation.
func (l *RegistryLogic) ClassifyRelease(_ RegistryCtrl, dom RegistryDomain, req ReleaseSlotRequest) (RegistryDomain, ReleaseOutcome, ReleaseSlotAck, error) {
	next, verdict := dom.Release(domain.ReleaseRequest{
		ClaimKey:  req.Claim,
		ProcessID: req.WorkerID,
	}, l.clock())
	switch verdict {
	case domain.ReleaseReservation:
		return next, ReleaseReservation, ReleaseSlotAck{Released: true}, nil
	case domain.ReleaseFreed:
		return next, ReleaseFreed, ReleaseSlotAck{Released: true}, nil
	default:
		return next, ReleaseAlreadyEmpty, ReleaseSlotAck{Released: false}, nil
	}
}

// ClassifyDrain opens a drain fence on one healthy worker.
func (l *RegistryLogic) ClassifyDrain(_ RegistryCtrl, dom RegistryDomain, req DrainRequest) (RegistryDomain, DrainOutcome, DrainAck, error) {
	next, verdict := dom.ReserveDrain(domain.DrainRequest{
		ClaimKey:  req.Claim,
		ProcessID: req.WorkerID,
	}, l.clock())
	if verdict == domain.DrainReserved {
		return next, DrainReserved, DrainAck{Reserved: true}, nil
	}
	return next, DrainRejected, DrainAck{Reserved: false}, nil
}

// ClassifyProbe applies a nonce-fenced probe verdict.
func (l *RegistryLogic) ClassifyProbe(_ RegistryCtrl, dom RegistryDomain, req ProbeResultRequest) (RegistryDomain, ProbeOutcome, ProbeResultAck, error) {
	next, verdict := dom.Probe(domain.ProbeRequest{
		ProcessID: req.WorkerID,
		Nonce:     req.Nonce,
		Healthy:   req.Healthy,
	}, l.clock())
	switch verdict {
	case domain.ProbeHealthy:
		return next, ProbeHealed, ProbeResultAck{Accepted: true, Status: "HEALTHY"}, nil
	case domain.ProbeFailed:
		return next, ProbeFailed, ProbeResultAck{Accepted: true, Status: "DEAD"}, nil
	case domain.ProbeStale:
		return next, ProbeStale, ProbeResultAck{Accepted: false, Status: statusOf(next, req.WorkerID)}, nil
	default:
		return next, ProbeNoop, ProbeResultAck{Accepted: false, Status: statusOf(next, req.WorkerID)}, nil
	}
}

// ClassifySweep closes the drain reservation named by the reminder epoch.
func (l *RegistryLogic) ClassifySweep(_ RegistryCtrl, dom RegistryDomain, req LivenessSweepRequest) (RegistryDomain, SweepOutcome, LivenessSweepAck, error) {
	next, verdict := dom.SweepDrain(req.Epoch)
	if verdict == domain.SweepApplied {
		return next, SweepApplied, LivenessSweepAck{Swept: true}, nil
	}
	return next, SweepSkipped, LivenessSweepAck{Swept: false}, nil
}

// ClassifyAck drops one delivered dead-owner notice.
func (l *RegistryLogic) ClassifyAck(_ RegistryCtrl, dom RegistryDomain, req AckOutboxRequest) (RegistryDomain, AckOutcome, AckOutboxAck, error) {
	next, verdict := dom.AckNotice(req.MessageID)
	if verdict == domain.AckDelivered {
		return next, AckDelivered, AckOutboxAck{Acked: true}, nil
	}
	return next, AckStale, AckOutboxAck{Acked: false}, nil
}

// QueryListProcesses serves the operator projection.
func (l *RegistryLogic) QueryListProcesses(_ RegistryCtrl, dom RegistryDomain, _ ListProcessesRequest) (ListProcessesResponse, error) {
	result := dom.ListProcesses()
	return ListProcessesResponse{
		WorkerIDs:  result.ProcessIDs,
		DrainPhase: result.DrainPhase,
		DrainEpoch: result.DrainEpoch,
	}, nil
}

// QueryPlacePlacement serves the read-only scheduler verdict.
func (l *RegistryLogic) QueryPlacePlacement(_ RegistryCtrl, dom RegistryDomain, req PlacePlacementRequest) (PlacePlacementResponse, error) {
	result := dom.Place(domain.PlaceRequest{
		ClaimKey:   req.ClaimKey,
		Resources:  domain.Resources{MilliCPU: req.MilliCPU, MemoryBytes: req.MemoryBytes},
		RequireGPU: req.RequireGPU,
	})
	return PlacePlacementResponse{
		WorkerID: result.ProcessID,
		Placed:   result.Placed,
		Reason:   result.Reason,
	}, nil
}

func statusOf(dom RegistryDomain, workerID string) string {
	record, ok := dom.Processes[workerID]
	if !ok {
		return string(domain.StatusNone)
	}
	return string(record.Status)
}
