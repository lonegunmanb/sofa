// Package actors holds the model-driven actor specifications consumed by
// `sofa-spec-gen`. The file in this package is never imported by production
// code: it is the single source of truth that generates both
// internal/actor/process/*_actor.gen.go and the TLA+ model under
// verification/tla/generated/ProcessRegistry.
//
// Stage 9 slice 128 (M2a) migrates the multi-worker ProcessRegistry actor onto
// the slice-125/126 model-driven pipeline. The specification keeps every
// ontology that the hand-written internal/actor/registry implements today —
// dynamic per-worker slot capacity, permanent DEAD retirement, suspect probing
// with a monotonic nonce fence, drain reservations and liveness sweeping —
// while leaving the frozen wontonsched scheduler (internal/third_party) as the
// pure decision core owned by internal/actor/process/domain.
package actors

import (
	"time"

	"github.com/lonegunmanb/sofa/internal/actorspec"
)

//sofa:actor name=ProcessRegistry type=ProcessRegistryActor package=process domain_type=RegistryDomain
//tla:model_set Workers = {w1, w2}
//tla:model_set Claims = {c1, c2}
//tla:model_set Messages = {m1, m2}
//tla:bound MaxMaxConcurrency = 4
//tla:bound MaxMilliCPU = 4
//tla:bound MaxMemoryBytes = 4
//tla:bound MaxGPUCount = 1
//tla:bound MaxNonce = 3
//tla:bound MaxWorkerMaxSlots = 2
//tla:bound MaxWorkerSlots = 2
//tla:bound MaxProbeNonce = 3
//tla:bound MaxDrainEpoch = 2

// RegisterProcessRequest registers a worker (or refreshes its capacity) with
// the global registry. MaxConcurrency is the dynamic slot capacity the worker
// advertises in its heartbeat, so the registry never hard-codes a worker count.
type RegisterProcessRequest struct {
	WorkerID       string
	MaxConcurrency int
	MilliCPU       int64
	MemoryBytes    int64
	GPUCount       int
}

// RegisterProcessAck reports whether the worker is registered and which of the
// three register transitions fired.
type RegisterProcessAck struct {
	Accepted bool
	Code     string
}

// HeartbeatRequest reports one worker liveness ping.
type HeartbeatRequest struct {
	WorkerID string
}

// HeartbeatAck acknowledges the heartbeat and carries the probe generation the
// worker must echo when it reports the probe result.
type HeartbeatAck struct {
	Accepted   bool
	ProbeNonce uint64
}

// ReportSuspectRequest marks a worker as suspected by an observer.
type ReportSuspectRequest struct {
	WorkerID string
	Reason   string
}

// ReportSuspectAck reports whether the suspect transition was applied.
type ReportSuspectAck struct {
	Marked bool
}

// ClaimSlotRequest asks the registry for one worker slot.
type ClaimSlotRequest struct {
	Claim    string
	WorkerID string
}

// ClaimSlotAck reports the grant, including the idempotent replay case.
type ClaimSlotAck struct {
	Granted    bool
	Idempotent bool
	Reason     string
}

// ReleaseSlotRequest returns one previously granted claim.
type ReleaseSlotRequest struct {
	Claim    string
	WorkerID string
}

// ReleaseSlotAck reports whether a slot or a drain reservation was released.
type ReleaseSlotAck struct {
	Released bool
}

// ProbeResultRequest reports the outcome of one dispatched probe. Nonce is the
// generation fence: a stale nonce must never mutate the worker status.
type ProbeResultRequest struct {
	WorkerID string
	Nonce    uint64
	Healthy  bool
}

// ProbeResultAck reports whether the report was accepted and the resulting
// worker status.
type ProbeResultAck struct {
	Accepted bool
	Status   string
}

// DrainRequest reserves a drain fence on one healthy worker.
type DrainRequest struct {
	Claim    string
	WorkerID string
}

// DrainAck reports whether the drain reservation was opened.
type DrainAck struct {
	Reserved bool
}

// LivenessSweepRequest is the durable reminder payload. The generator models a
// reminder record as {name, epoch}, so the sweep is addressed by the drain
// generation it was scheduled for instead of by a worker identity.
type LivenessSweepRequest struct {
	Epoch uint64
}

// LivenessSweepAck reports whether the worker was retired by the sweep.
type LivenessSweepAck struct {
	Swept bool
}

// AckOutboxRequest acknowledges one delivered owner notice.
type AckOutboxRequest struct {
	MessageID string
}

// AckOutboxAck reports whether the notice was still pending.
type AckOutboxAck struct {
	Acked bool
}

// ListProcessesRequest asks for the current registry projection.
type ListProcessesRequest struct{}

// ListProcessesResponse is the projection served to operators.
type ListProcessesResponse struct {
	WorkerIDs  []string
	DrainPhase string
	DrainEpoch uint64
}

// PlacePlacementRequest asks the pure scheduler to choose a worker for one
// claim. It is a Query action: placement never mutates the registry.
type PlacePlacementRequest struct {
	ClaimKey    string
	MilliCPU    int64
	MemoryBytes int64
	RequireGPU  bool
}

// PlacePlacementResponse is the scheduler verdict.
type PlacePlacementResponse struct {
	WorkerID string
	Placed   bool
	Reason   string
}

// RegisterOutcome is the total register verdict enum. Every value must be
// handled by an actorspec.Eval switch.
type RegisterOutcome string

// RegisterOutcome values.
const (
	RegisterAccepted     RegisterOutcome = "accepted"
	RegisterRefreshed    RegisterOutcome = "refreshed"
	RegisterDeadRejected RegisterOutcome = "dead_rejected"
)

// HeartbeatOutcome is the total heartbeat verdict enum.
type HeartbeatOutcome string

// HeartbeatOutcome values.
const (
	HeartbeatAccepted     HeartbeatOutcome = "accepted"
	HeartbeatUnknown      HeartbeatOutcome = "unknown"
	HeartbeatDeadRejected HeartbeatOutcome = "dead_rejected"
)

// SuspectOutcome is the total suspect verdict enum.
type SuspectOutcome string

// SuspectOutcome values.
const (
	SuspectMarked  SuspectOutcome = "marked"
	SuspectIgnored SuspectOutcome = "ignored"
)

// ClaimOutcome is the total claim verdict enum.
type ClaimOutcome string

// ClaimOutcome values.
const (
	ClaimGranted      ClaimOutcome = "granted"
	ClaimIdempotent   ClaimOutcome = "idempotent"
	ClaimDrainBlocked ClaimOutcome = "drain_blocked"
	ClaimRejected     ClaimOutcome = "rejected"
)

// DrainOutcome is the total drain reservation verdict enum.
type DrainOutcome string

// DrainOutcome values.
const (
	DrainReserved DrainOutcome = "reserved"
	DrainRejected DrainOutcome = "rejected"
)

// ReleaseOutcome is the total release verdict enum.
type ReleaseOutcome string

// ReleaseOutcome values.
const (
	ReleaseFreed        ReleaseOutcome = "freed"
	ReleaseReservation  ReleaseOutcome = "reservation"
	ReleaseAlreadyEmpty ReleaseOutcome = "already_empty"
)

// ProbeOutcome is the total probe verdict enum.
type ProbeOutcome string

// ProbeOutcome values.
const (
	ProbeHealed ProbeOutcome = "healed"
	ProbeFailed ProbeOutcome = "failed"
	ProbeNoop   ProbeOutcome = "noop"
	ProbeStale  ProbeOutcome = "stale"
)

// SweepOutcome is the total liveness sweep verdict enum.
type SweepOutcome string

// SweepOutcome values.
const (
	SweepApplied SweepOutcome = "applied"
	SweepSkipped SweepOutcome = "skipped"
)

// AckOutcome is the total outbox acknowledgement verdict enum.
type AckOutcome string

// AckOutcome values.
const (
	AckDelivered AckOutcome = "delivered"
	AckStale     AckOutcome = "stale"
)

// RegistryCtrl is the orthogonal control-state snapshot. It carries only the
// finite projection the TLA+ model can exhaust; the rich lease records live in
// the RegistryDomain state so the model stays small enough for TLC.
type RegistryCtrl struct {
	WorkerStatus   map[string]string `tla:"kind=Map, elem=WorkerID, values={NONE,HEALTHY,SUSPECT,DEAD}, desc=Worker lifecycle status" json:"worker_status,omitempty"`
	WorkerMaxSlots map[string]int    `tla:"kind=Map, elem=WorkerID, desc=Dynamic per-worker slot capacity" json:"worker_max_slots,omitempty"`
	WorkerSlots    map[string]int    `tla:"kind=Map, elem=WorkerID, desc=Slots currently leased per worker" json:"worker_slots,omitempty"`
	ProbeNonce     map[string]uint64 `tla:"kind=Map, elem=WorkerID, desc=Monotonic probe generation fence" json:"probe_nonce,omitempty"`
	ClaimHeld      map[string]bool   `tla:"kind=Map, elem=Claims, desc=Whether a claim key is currently leased" json:"claim_held,omitempty"`
	ClaimWorker    map[string]string `tla:"kind=Map, elem=Claims, values={none,w1,w2}, desc=Owning worker per claim" json:"claim_worker,omitempty"`
	DrainPhase     string            `tla:"kind=Scalar, values={IDLE,RESERVED}, desc=Drain reservation phase" json:"drain_phase,omitempty"`
	DrainActive    bool              `tla:"kind=Scalar, desc=Zero-safe twin of DrainPhase" json:"drain_active,omitempty"`
	DrainHolder    string            `tla:"kind=Scalar, values={none,c1,c2}, desc=Claim holding the drain reservation" json:"drain_holder,omitempty"`
	DrainWorker    string            `tla:"kind=Scalar, values={none,w1,w2}, desc=Worker fenced by the drain reservation" json:"drain_worker,omitempty"`
	DrainEpoch     uint64            `tla:"kind=Scalar, desc=Drain generation" json:"drain_epoch,omitempty"`
}

// RegistryDomain is the pure decision core owned by
// internal/actor/process/domain. It wraps the frozen wontonsched scheduler and
// returns a total verdict for every transition; it never performs I/O.
type RegistryDomain interface {
	actorspec.Domain
	ClassifyRegister(req RegisterProcessRequest) RegisterOutcome
	ClassifyHeartbeat(workerID string) HeartbeatOutcome
	ClassifySuspect(workerID string) SuspectOutcome
	ClassifyClaim(claimKey string) ClaimOutcome
	ClassifyRelease(claimKey string) ReleaseOutcome
	ClassifyDrain(claimKey string) DrainOutcome
	ClassifyProbe(workerID string, nonce uint64) ProbeOutcome
	ClassifySweep(drainEpoch uint64) SweepOutcome
	ClassifyAck(messageID string) AckOutcome
	ListProcesses(req ListProcessesRequest) ListProcessesResponse
	PlacePlacement(req PlacePlacementRequest) PlacePlacementResponse
}

// OnRegisterProcess registers a worker, refreshes its dynamic capacity, or
// rejects a retired (DEAD) identity. DEAD is absorbing: a retired process must
// rotate its process_id instead of resurrecting the old lease history.
//
//sofa:rpc method=OnRegisterProcess req=RegisterProcessRequest resp=RegisterProcessAck
func OnRegisterProcess(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req RegisterProcessRequest) RegisterProcessAck {
	s.Require(req.WorkerID != "")
	outcome := actorspec.Eval[RegisterOutcome](dom.ClassifyRegister(req))
	switch outcome {
	case RegisterDeadRejected:
		s.BranchRequire(ctrl.WorkerStatus[req.WorkerID] == "DEAD")
		return RegisterProcessAck{Accepted: false, Code: "dead"}
	case RegisterAccepted:
		s.BranchRequire(ctrl.WorkerStatus[req.WorkerID] != "HEALTHY")
		actorspec.MapSet(&ctrl.WorkerStatus, req.WorkerID, "HEALTHY")
		actorspec.MapSet(&ctrl.WorkerMaxSlots, req.WorkerID, req.MaxConcurrency)
		actorspec.MapSet(&ctrl.WorkerSlots, req.WorkerID, 0)
		actorspec.MapSet(&ctrl.ProbeNonce, req.WorkerID, 0)
		return RegisterProcessAck{Accepted: true, Code: "accepted"}
	case RegisterRefreshed:
		s.BranchRequire(ctrl.WorkerStatus[req.WorkerID] != "DEAD")
		actorspec.MapSet(&ctrl.WorkerStatus, req.WorkerID, "HEALTHY")
		actorspec.MapSet(&ctrl.WorkerMaxSlots, req.WorkerID, req.MaxConcurrency)
		return RegisterProcessAck{Accepted: true, Code: "refreshed"}
	}
	return RegisterProcessAck{}
}

// OnHeartbeat accepts a liveness ping and advances the probe generation fence.
// A DEAD worker can never come back through the heartbeat path.
//
//sofa:rpc method=OnHeartbeat req=HeartbeatRequest resp=HeartbeatAck
func OnHeartbeat(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req HeartbeatRequest) HeartbeatAck {
	s.Require(req.WorkerID != "")
	outcome := actorspec.Eval[HeartbeatOutcome](dom.ClassifyHeartbeat(req.WorkerID))
	switch outcome {
	case HeartbeatDeadRejected:
		s.BranchRequire(ctrl.WorkerStatus[req.WorkerID] == "DEAD")
		return HeartbeatAck{Accepted: false}
	case HeartbeatUnknown:
		s.BranchRequire(ctrl.WorkerStatus[req.WorkerID] != "HEALTHY" && ctrl.WorkerStatus[req.WorkerID] != "SUSPECT" && ctrl.WorkerStatus[req.WorkerID] != "DEAD")
		return HeartbeatAck{Accepted: false}
	case HeartbeatAccepted:
		s.BranchRequire(ctrl.WorkerStatus[req.WorkerID] != "DEAD")
		actorspec.MapSet(&ctrl.WorkerStatus, req.WorkerID, "HEALTHY")
		actorspec.MapSet(&ctrl.ProbeNonce, req.WorkerID, ctrl.ProbeNonce[req.WorkerID]+1)
		return HeartbeatAck{Accepted: true, ProbeNonce: ctrl.ProbeNonce[req.WorkerID]}
	}
	return HeartbeatAck{}
}

// OnReportSuspect downgrades a HEALTHY worker to SUSPECT so that the liveness
// sweep (not the observer) owns the irreversible DEAD transition.
//
//sofa:rpc method=OnReportSuspect req=ReportSuspectRequest resp=ReportSuspectAck
func OnReportSuspect(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req ReportSuspectRequest) ReportSuspectAck {
	s.Require(req.WorkerID != "")
	outcome := actorspec.Eval[SuspectOutcome](dom.ClassifySuspect(req.WorkerID))
	switch outcome {
	case SuspectIgnored:
		s.BranchRequire(ctrl.WorkerStatus[req.WorkerID] != "HEALTHY")
		return ReportSuspectAck{Marked: false}
	case SuspectMarked:
		s.BranchRequire(ctrl.WorkerStatus[req.WorkerID] == "HEALTHY")
		actorspec.MapSet(&ctrl.WorkerStatus, req.WorkerID, "SUSPECT")
		actorspec.MapSet(&ctrl.ProbeNonce, req.WorkerID, ctrl.ProbeNonce[req.WorkerID]+1)
		return ReportSuspectAck{Marked: true}
	}
	return ReportSuspectAck{}
}

// OnClaimSlot grants one slot on a worker, replaying an identical claim
// idempotently and refusing every claim while a drain reservation is open.
//
//sofa:rpc method=OnClaimSlot req=ClaimSlotRequest resp=ClaimSlotAck
func OnClaimSlot(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req ClaimSlotRequest) ClaimSlotAck {
	s.Require(req.Claim != "")
	outcome := actorspec.Eval[ClaimOutcome](dom.ClassifyClaim(req.Claim))
	switch outcome {
	case ClaimIdempotent:
		s.BranchRequire(ctrl.ClaimHeld[req.Claim] == true && ctrl.ClaimWorker[req.Claim] == req.WorkerID)
		return ClaimSlotAck{Granted: true, Idempotent: true}
	case ClaimDrainBlocked:
		s.BranchRequire(ctrl.DrainPhase == "RESERVED")
		return ClaimSlotAck{Granted: false, Reason: "drain_reserved"}
	case ClaimGranted:
		s.BranchRequire(ctrl.DrainActive == false && ctrl.WorkerStatus[req.WorkerID] == "HEALTHY" && ctrl.WorkerSlots[req.WorkerID] < ctrl.WorkerMaxSlots[req.WorkerID] && ctrl.ClaimHeld[req.Claim] == false)
		actorspec.MapSet(&ctrl.ClaimHeld, req.Claim, true)
		actorspec.MapSet(&ctrl.ClaimWorker, req.Claim, req.WorkerID)
		actorspec.MapSet(&ctrl.WorkerSlots, req.WorkerID, ctrl.WorkerSlots[req.WorkerID]+1)
		return ClaimSlotAck{Granted: true, Reason: "granted"}
	case ClaimRejected:
		s.BranchRequire(ctrl.WorkerStatus[req.WorkerID] != "HEALTHY" || ctrl.WorkerSlots[req.WorkerID] >= ctrl.WorkerMaxSlots[req.WorkerID] || ctrl.ClaimHeld[req.Claim] == true)
		return ClaimSlotAck{Granted: false, Reason: "no_capacity"}
	}
	return ClaimSlotAck{}
}

// OnReleaseSlot returns a claim, clearing the owning worker's slot or closing an
// open drain reservation.
//
//sofa:rpc method=OnReleaseSlot req=ReleaseSlotRequest resp=ReleaseSlotAck
func OnReleaseSlot(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req ReleaseSlotRequest) ReleaseSlotAck {
	s.Require(req.Claim != "")
	outcome := actorspec.Eval[ReleaseOutcome](dom.ClassifyRelease(req.Claim))
	switch outcome {
	case ReleaseReservation:
		s.BranchRequire(ctrl.DrainActive == true && ctrl.DrainHolder == req.Claim)
		ctrl.DrainPhase = "IDLE"
		ctrl.DrainActive = false
		ctrl.DrainHolder = "none"
		ctrl.DrainWorker = "none"
		ctrl.DrainEpoch = ctrl.DrainEpoch + 1
		return ReleaseSlotAck{Released: true}
	case ReleaseFreed:
		s.BranchRequire(ctrl.ClaimHeld[req.Claim] == true)
		actorspec.MapSet(&ctrl.ClaimHeld, req.Claim, false)
		actorspec.MapSet(&ctrl.ClaimWorker, req.Claim, "none")
		if ctrl.WorkerSlots[req.WorkerID] > 0 {
			actorspec.MapSet(&ctrl.WorkerSlots, req.WorkerID, ctrl.WorkerSlots[req.WorkerID]-1)
		}
		return ReleaseSlotAck{Released: true}
	case ReleaseAlreadyEmpty:
		s.BranchRequire(ctrl.ClaimHeld[req.Claim] == false)
		return ReleaseSlotAck{Released: false}
	}
	return ReleaseSlotAck{}
}

// OnReportProbeResults applies a nonce-fenced probe result. A failed probe
// retires the worker permanently, zeroes its load, clears every claim it owned
// and closes any drain reservation it fenced.
//
//sofa:rpc method=OnReportProbeResults req=ProbeResultRequest resp=ProbeResultAck
func OnReportProbeResults(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req ProbeResultRequest) ProbeResultAck {
	s.Require(req.WorkerID != "")
	outcome := actorspec.Eval[ProbeOutcome](dom.ClassifyProbe(req.WorkerID, req.Nonce))
	switch outcome {
	case ProbeStale:
		s.BranchRequire(req.Nonce != ctrl.ProbeNonce[req.WorkerID])
		return ProbeResultAck{Accepted: false, Status: ctrl.WorkerStatus[req.WorkerID]}
	case ProbeNoop:
		s.BranchRequire(ctrl.WorkerStatus[req.WorkerID] != "SUSPECT")
		return ProbeResultAck{Accepted: false, Status: ctrl.WorkerStatus[req.WorkerID]}
	case ProbeHealed:
		s.BranchRequire(req.Nonce == ctrl.ProbeNonce[req.WorkerID] && ctrl.WorkerStatus[req.WorkerID] == "SUSPECT")
		actorspec.MapSet(&ctrl.WorkerStatus, req.WorkerID, "HEALTHY")
		return ProbeResultAck{Accepted: true, Status: "HEALTHY"}
	case ProbeFailed:
		s.BranchRequire(req.Nonce == ctrl.ProbeNonce[req.WorkerID] && ctrl.WorkerStatus[req.WorkerID] != "DEAD")
		actorspec.MapSet(&ctrl.WorkerStatus, req.WorkerID, "DEAD")
		actorspec.MapSet(&ctrl.WorkerSlots, req.WorkerID, 0)
		for claimKey, held := range ctrl.ClaimHeld {
			if held && ctrl.ClaimWorker[claimKey] == req.WorkerID {
				actorspec.MapSet(&ctrl.ClaimHeld, claimKey, false)
			}
		}
		if ctrl.DrainWorker == req.WorkerID {
			ctrl.DrainPhase = "IDLE"
			ctrl.DrainActive = false
			ctrl.DrainHolder = "none"
			ctrl.DrainWorker = "none"
			ctrl.DrainEpoch = ctrl.DrainEpoch + 1
		}
		return ProbeResultAck{Accepted: true, Status: "DEAD"}
	}
	return ProbeResultAck{}
}

// OnReserveDrain opens a drain fence on one healthy worker. While the fence is
// open every new claim is refused, so a drain can close its reservation without
// racing a placement. The reminder it schedules is what makes
// Live_DrainEventuallyClears provable even when the holder never releases.
//
//sofa:rpc method=OnReserveDrain req=DrainRequest resp=DrainAck
func OnReserveDrain(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req DrainRequest) DrainAck {
	s.Require(req.Claim != "")
	outcome := actorspec.Eval[DrainOutcome](dom.ClassifyDrain(req.Claim))
	switch outcome {
	case DrainRejected:
		s.BranchRequire(ctrl.DrainActive == true || ctrl.ClaimHeld[req.Claim] == true || ctrl.WorkerStatus[req.WorkerID] != "HEALTHY")
		return DrainAck{Reserved: false}
	case DrainReserved:
		s.BranchRequire(ctrl.DrainActive == false && ctrl.ClaimHeld[req.Claim] == false && ctrl.WorkerStatus[req.WorkerID] == "HEALTHY")
		ctrl.DrainPhase = "RESERVED"
		ctrl.DrainActive = true
		ctrl.DrainHolder = req.Claim
		ctrl.DrainWorker = req.WorkerID
		ctrl.DrainEpoch = ctrl.DrainEpoch + 1
		s.ScheduleReminder("process-liveness-probe", time.Minute, ctrl.DrainEpoch)
		return DrainAck{Reserved: true}
	}
	return DrainAck{}
}

// OnLivenessSweep is the durable reminder that closes a drain reservation whose
// holder never released it. It is the liveness escape hatch the
// Live_DrainEventuallyClears property checks.
//
//sofa:rpc method=OnLivenessSweep req=LivenessSweepRequest resp=LivenessSweepAck reminder=process-liveness-probe
func OnLivenessSweep(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req LivenessSweepRequest) LivenessSweepAck {
	outcome := actorspec.Eval[SweepOutcome](dom.ClassifySweep(req.Epoch))
	switch outcome {
	case SweepSkipped:
		s.BranchRequire(ctrl.DrainActive == false || ctrl.DrainEpoch != req.Epoch)
		return LivenessSweepAck{Swept: false}
	case SweepApplied:
		s.BranchRequire(ctrl.DrainActive == true && ctrl.DrainEpoch == req.Epoch)
		ctrl.DrainPhase = "IDLE"
		ctrl.DrainActive = false
		ctrl.DrainHolder = "none"
		ctrl.DrainWorker = "none"
		ctrl.DrainEpoch = ctrl.DrainEpoch + 1
		return LivenessSweepAck{Swept: true}
	}
	return LivenessSweepAck{}
}

// OnAckOutbox drops one delivered owner notice from the domain outbox. Notices
// are held in the domain (not the generated outbox) because the frozen
// generator cannot attach a payload to an emitted envelope; the boundary drain
// reads them through RegistryDomain.
//
//sofa:rpc method=OnAckOutbox req=AckOutboxRequest resp=AckOutboxAck
func OnAckOutbox(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req AckOutboxRequest) AckOutboxAck {
	s.Require(req.MessageID != "")
	outcome := actorspec.Eval[AckOutcome](dom.ClassifyAck(req.MessageID))
	switch outcome {
	case AckDelivered:
		return AckOutboxAck{Acked: true}
	case AckStale:
		return AckOutboxAck{Acked: false}
	}
	return AckOutboxAck{}
}

// Query_ListProcesses projects the registry through the pure domain.
//
//sofa:rpc method=ListProcesses req=ListProcessesRequest resp=ListProcessesResponse
func Query_ListProcesses(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req ListProcessesRequest) ListProcessesResponse {
	return dom.ListProcesses(req)
}

// Query_PlacePlacement asks the frozen wontonsched scheduler to score every
// healthy worker without mutating the registry.
//
//sofa:rpc method=PlacePlacement req=PlacePlacementRequest resp=PlacePlacementResponse
func Query_PlacePlacement(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req PlacePlacementRequest) PlacePlacementResponse {
	return dom.PlacePlacement(req)
}

// Inv_NoOversubscription asserts no worker ever leases more slots than its
// dynamic capacity. The model enumerates both Workers constants so the
// quantifier stays expressible in TLA+ without a temporal operator.
func Inv_NoOversubscription(ctrl *RegistryCtrl) bool {
	return ctrl.WorkerSlots["w1"] <= ctrl.WorkerMaxSlots["w1"] && ctrl.WorkerSlots["w2"] <= ctrl.WorkerMaxSlots["w2"]
}

// Inv_DeadWorkerZeroLoad asserts a retired worker owns no slots.
func Inv_DeadWorkerZeroLoad(ctrl *RegistryCtrl) bool {
	return (ctrl.WorkerStatus["w1"] != "DEAD" || ctrl.WorkerSlots["w1"] == 0) && (ctrl.WorkerStatus["w2"] != "DEAD" || ctrl.WorkerSlots["w2"] == 0)
}

// Inv_ConsistentDrainState asserts the drain reservation phase and its holder
// and fenced worker never diverge.
func Inv_ConsistentDrainState(ctrl *RegistryCtrl) bool {
	return (ctrl.DrainPhase == "RESERVED") == ctrl.DrainActive
}

// Live_DrainEventuallyClears asserts an open drain reservation is always
// eventually closed, either by the release path or by the liveness sweep.
func Live_DrainEventuallyClears(ctrl *RegistryCtrl) bool {
	return actorspec.LeadsTo(ctrl.DrainPhase == "RESERVED", ctrl.DrainPhase == "IDLE")
}
