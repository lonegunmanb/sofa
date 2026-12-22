// Package actors holds the model-driven actor specifications consumed by
// `sofa-spec-gen`. This file is never imported by production code: it is the
// single source of truth that generates both
// nib/actor/gen/registry/process_registry_actor.gen.go and the TLA+ model
// under verification/tla/generated/ProcessRegistry.
//
// Stage 9 slice 129d converges the ProcessRegistry state machine onto the
// model-driven pipeline in production. The shared protocol DTOs live in
// nib/actor/registry (internal/actor/registry is a transitional alias), so every
// binding below names the real Dapr method and the real shared request/response
// type: consumers see zero wire changes while the state machine itself becomes
// generated.
//
// The rich half of every decision — wontonsched placement scoring, the GPU/MIG
// device ledger, affinity and constraint filtering, the anti-starvation pending
// claim queue and drain reservations — lives in
// nib/actor/registry/domain and returns a total verdict plus the
// production response DTO. The control projection below keeps only the finite
// state a TLA+ model can exhaust, and every control mutation is total: a
// projection that disagrees with the domain can never fail a production turn.
// Input validation and the DEAD re-registration sentinel are domain errors, so
// they are never modelled as an s.Require firewall.
package actors

import (
	"time"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actorspec"
)

//sofa:actor name=ProcessRegistry type=ProcessRegistryActor package=registry domain_type=RegistryDomain constructor=manual
//tla:model_set Workers = {w1, w2}
//tla:model_set ProcessIDs = {w1, w2}
//tla:model_set LeaseKeys = {c1, c2}
//tla:bound MaxMaxConcurrency = 1
//tla:bound MaxWorkerMaxSlots = 1
//tla:bound MaxWorkerSlots = 1
//tla:bound MaxProbeNonce = 1
//tla:bound MaxEpoch = 1
//tla:bound MaxDrainEpoch = 1
//tla:model_set OwnerKeys = {o1}
//tla:model_set DrainHolderKeys = {c1, c2}
//tla:model_set DrainHolderOwners = {o1}
//tla:bound MaxOwnerActiveGen = 2
//tla:bound MaxOwnerPendingGen = 2
//tla:bound MaxDrainGen = 2
//tla:bound MaxLeaseGen = 2
//tla:bound MaxDrainHolderGen = 2
//tla:bound MaxRemainingActiveGen = 2
//tla:bound MaxRemainingPendingGen = 2

// LivenessSweepRequest is the durable reminder payload. The sweep is addressed by
// the drain generation it was scheduled for, so a stale reminder can never close
// a reservation it does not own.
type LivenessSweepRequest struct {
	Epoch uint64
}

// LivenessSweepAck reports whether the sweep closed an expired reservation.
type LivenessSweepAck struct {
	Swept bool
}

// RegisterOutcome is the total register verdict enum.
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
	HeartbeatAccepted HeartbeatOutcome = "accepted"
	HeartbeatDead     HeartbeatOutcome = "dead_rejected"
)

// SuspectOutcome is the total suspect verdict enum.
type SuspectOutcome string

// SuspectOutcome values.
const (
	SuspectMarked  SuspectOutcome = "marked"
	SuspectIgnored SuspectOutcome = "ignored"
)

// ProbeOutcome is the total probe adjudication verdict enum.
type ProbeOutcome string

// ProbeOutcome values.
const (
	ProbeHealed ProbeOutcome = "healed"
	ProbeFailed ProbeOutcome = "failed"
	ProbeStale  ProbeOutcome = "stale"
)

// UpdateTaintsOutcome is the total taint mutation verdict enum.
type UpdateTaintsOutcome string

// UpdateTaintsOutcome values.
const (
	TaintsApplied   UpdateTaintsOutcome = "applied"
	TaintsCleared   UpdateTaintsOutcome = "cleared"
	TaintsUnchanged UpdateTaintsOutcome = "unchanged"
)

// SweepOutcome is the total liveness sweep verdict enum.
type SweepOutcome string

// SweepOutcome values.
const (
	SweepApplied SweepOutcome = "applied"
	SweepSkipped SweepOutcome = "skipped"
)

// RegistryCtrl is the orthogonal control-state projection. It carries only the
// finite shape the TLA+ model can exhaust; the rich process, lease and pending
// claim records stay in RegistryDomain so the model stays small enough for TLC.
type RegistryCtrl struct {
	WorkerStatus    map[string]string `tla:"kind=Map, elem=WorkerID, values={NONE,HEALTHY,SUSPECT,DEAD}, desc=Worker lifecycle status" json:"worker_status,omitempty"`
	WorkerMaxSlots  map[string]int    `tla:"kind=Map, elem=WorkerID, desc=Dynamic per-worker slot capacity" json:"worker_max_slots,omitempty"`
	WorkerSlots     map[string]int    `tla:"kind=Map, elem=WorkerID, desc=Slots currently leased per worker" json:"worker_slots,omitempty"`
	ProbeNonce      map[string]uint64 `tla:"kind=Map, elem=WorkerID, desc=Monotonic probe generation fence" json:"probe_nonce,omitempty"`
	WorkerTainted   map[string]bool   `tla:"kind=Map, elem=WorkerID, desc=Whether a worker carries at least one taint" json:"worker_tainted,omitempty"`
	ReadyWorkers    []string          `tla:"kind=Set, elem=Worker, desc=Workers selectable for a new claim" json:"ready_workers,omitempty"`
	SuspectWorkers  []string          `tla:"kind=Set, elem=Worker, desc=Workers awaiting a probe verdict" json:"suspect_workers,omitempty"`
	ClaimHeld       map[string]bool   `tla:"kind=Map, elem=LeaseKey, desc=Whether a claim key is currently leased" json:"claim_held,omitempty"`
	ClaimWorker     map[string]string `tla:"kind=Map, elem=LeaseKey, values={none,w1,w2}, desc=Owning worker per claim key" json:"claim_worker,omitempty"`
	DrainPhase      string            `tla:"kind=Scalar, values={IDLE,RESERVED}, desc=Drain reservation phase" json:"drain_phase,omitempty"`
	DrainActive     bool              `tla:"kind=Scalar, desc=Zero-safe twin of DrainPhase" json:"drain_active,omitempty"`
	DrainHolder     string            `tla:"kind=Scalar, values={none,c1,c2}, desc=Claim key holding the drain reservation" json:"drain_holder,omitempty"`
	DrainEpoch      uint64            `tla:"kind=Scalar, desc=Drain generation" json:"drain_epoch,omitempty"`
	OwnerActiveGen  map[string]uint64 `tla:"kind=Map, elem=OwnerKeys, desc=Highest active-lease generation per owner" json:"owner_active_gen,omitempty"`
	OwnerPendingGen map[string]uint64 `tla:"kind=Map, elem=OwnerKeys, desc=Highest pending-queue generation per owner" json:"owner_pending_gen,omitempty"`
	DrainOwner      string            `tla:"kind=Scalar, values={none,o1}, desc=Owner of active drain reservation" json:"drain_owner,omitempty"`
	DrainGen        uint64            `tla:"kind=Scalar, desc=Generation of active drain reservation" json:"drain_gen,omitempty"`
}

// RegistryDomain is the pure decision core owned by
// nib/actor/registry/domain. Every transition returns a total verdict
// plus the production response DTO, and never performs I/O; the rich records
// live in the domain state.
type RegistryDomain interface {
	actorspec.Domain
	RegisterProcess(req *regtypes.RegisterProcessReq) RegisterOutcome
	Heartbeat(req *regtypes.HeartbeatReq) HeartbeatOutcome
	Suspect(req *regtypes.ReportSuspectReq) regtypes.SuspectProjection
	ClaimSlot(req *regtypes.ClaimSlotReq) regtypes.ClaimProjection
	ReleaseSlot(req *regtypes.ReleaseSlotReq) regtypes.ReleaseProjection
	AdjudicateProbe(req *regtypes.ReportProbeResultsReq) regtypes.ProbeProjection
	UpdateTaints(req *regtypes.UpdateTaintsReq) regtypes.UpdateTaintsProjection
	Sweep(epoch uint64) regtypes.SweepProjection
	ProjectProcesses(req *regtypes.ListProcessesReq) *regtypes.ListProcessesResp
}

// RegisterProcess registers a worker, refreshes its dynamic capacity, or rejects
// a retired identity. DEAD is absorbing and the rejection is a domain error: a
// retired process must rotate its process_id instead of resurrecting the lease
// history the registry already evicted.
//
//sofa:rpc method=RegisterProcess req=*regtypes.RegisterProcessReq resp=*regtypes.RegisterProcessResp
func OnRegisterProcess(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req *regtypes.RegisterProcessReq) *regtypes.RegisterProcessResp {
	outcome := actorspec.Eval[RegisterOutcome](dom.RegisterProcess(req))
	switch outcome {
	case RegisterAccepted:
		actorspec.MapSet(&ctrl.WorkerStatus, req.ProcessID, "HEALTHY")
		actorspec.MapSet(&ctrl.WorkerMaxSlots, req.ProcessID, req.MaxConcurrency)
		actorspec.MapSet(&ctrl.WorkerSlots, req.ProcessID, 0)
		actorspec.MapSet(&ctrl.ProbeNonce, req.ProcessID, 0)
		// WorkerTainted is zero-safe: an absent entry reads as untainted, so a fresh identity
		// needs no projection write. The taint set itself lives in the domain, because a
		// bounded []string model dimension would explode the TLC state space.
		if 0 < req.MaxConcurrency {
			actorspec.SetAdd(&ctrl.ReadyWorkers, req.ProcessID)
		}
		// A zero-capacity (re)registration must also withdraw a previously advertised
		// capacity, otherwise a ready worker would keep a zero slot budget.
		if req.MaxConcurrency <= 0 {
			actorspec.SetDel(&ctrl.ReadyWorkers, req.ProcessID)
		}
		actorspec.SetDel(&ctrl.SuspectWorkers, req.ProcessID)
	case RegisterRefreshed:
		actorspec.MapSet(&ctrl.WorkerStatus, req.ProcessID, "HEALTHY")
		// A refresh may only advertise a positive capacity: lowering the stored
		// capacity to zero would keep an already selectable worker leased out. The
		// nesting keeps the model's conditional writes simple.
		if ctrl.WorkerSlots[req.ProcessID] <= req.MaxConcurrency {
			if 0 < req.MaxConcurrency {
				actorspec.MapSet(&ctrl.WorkerMaxSlots, req.ProcessID, req.MaxConcurrency)
			}
		}
		// A refresh preserves the stored taint set, so the projection is untouched, and
		// a worker that advertises no capacity must never enter the selectable set.
		if 0 < req.MaxConcurrency {
			actorspec.SetAdd(&ctrl.ReadyWorkers, req.ProcessID)
		}
		actorspec.SetDel(&ctrl.SuspectWorkers, req.ProcessID)
	case RegisterDeadRejected:
		actorspec.MapSet(&ctrl.WorkerStatus, req.ProcessID, "DEAD")
		actorspec.MapSet(&ctrl.WorkerSlots, req.ProcessID, 0)
		actorspec.SetDel(&ctrl.ReadyWorkers, req.ProcessID)
		actorspec.SetDel(&ctrl.SuspectWorkers, req.ProcessID)
	}
	return actorspec.DomainResp[*regtypes.RegisterProcessResp]()
}

// Heartbeat records one liveness ping and advances the probe generation fence. A
// retired worker can never come back through the heartbeat path: it observes
// Status DEAD and self-fences instead.
//
//sofa:rpc method=Heartbeat req=*regtypes.HeartbeatReq resp=*regtypes.HeartbeatResp
func OnHeartbeat(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req *regtypes.HeartbeatReq) *regtypes.HeartbeatResp {
	outcome := actorspec.Eval[HeartbeatOutcome](dom.Heartbeat(req))
	switch outcome {
	case HeartbeatAccepted:
		// A positive advertised capacity is the projection's witness that the identity is a
		// registered record: the domain only reports accepted for a record it already stores,
		// and a stored record always advertises at least one slot.
		if 0 < ctrl.WorkerMaxSlots[req.ProcessID] {
			actorspec.MapSet(&ctrl.WorkerStatus, req.ProcessID, "HEALTHY")
			actorspec.MapSet(&ctrl.ProbeNonce, req.ProcessID, ctrl.ProbeNonce[req.ProcessID]+1)
			actorspec.SetAdd(&ctrl.ReadyWorkers, req.ProcessID)
			actorspec.SetDel(&ctrl.SuspectWorkers, req.ProcessID)
		}
	case HeartbeatDead:
		actorspec.MapSet(&ctrl.WorkerStatus, req.ProcessID, "DEAD")
		actorspec.MapSet(&ctrl.WorkerSlots, req.ProcessID, 0)
		actorspec.SetDel(&ctrl.ReadyWorkers, req.ProcessID)
		actorspec.SetDel(&ctrl.SuspectWorkers, req.ProcessID)
	}
	return actorspec.DomainResp[*regtypes.HeartbeatResp]()
}

// ReportSuspect downgrades a worker to SUSPECT so the liveness probe, not the
// observer, owns the irreversible DEAD transition.
//
//sofa:rpc method=ReportSuspect req=*regtypes.ReportSuspectReq resp=*regtypes.ReportSuspectResp
func OnReportSuspect(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req *regtypes.ReportSuspectReq) *regtypes.ReportSuspectResp {
	proj := actorspec.Eval[regtypes.SuspectProjection](dom.Suspect(req))
	switch proj.Outcome {
	case regtypes.SuspectMarked:
		// Only a registered identity can be demoted: an unknown process_id is Ignored, so
		// suspect_workers never accepts a worker the registry cannot probe.
		if 0 < ctrl.WorkerMaxSlots[proj.WorkerID] {
			actorspec.MapSet(&ctrl.WorkerStatus, proj.WorkerID, "SUSPECT")
			actorspec.MapSet(&ctrl.ProbeNonce, proj.WorkerID, ctrl.ProbeNonce[proj.WorkerID]+1)
			actorspec.SetDel(&ctrl.ReadyWorkers, proj.WorkerID)
			actorspec.SetAdd(&ctrl.SuspectWorkers, proj.WorkerID)
		}
	case regtypes.SuspectIgnored:
		actorspec.SetDel(&ctrl.ReadyWorkers, proj.WorkerID)
	}
	if proj.DrainCleared && ctrl.DrainActive {
		ctrl.DrainPhase = "IDLE"
		ctrl.DrainActive = false
		ctrl.DrainHolder = "none"
		ctrl.DrainOwner = "none"
		ctrl.DrainGen = 0
		ctrl.DrainEpoch = ctrl.DrainEpoch + 1
	}
	return actorspec.DomainResp[*regtypes.ReportSuspectResp]()
}

// ClaimSlot grants one idempotent execution slot. The pure domain owns the whole
// placement decision; the projection records the claim lifecycle so the model
// can prove a worker is never leased past the capacity it advertised and that a
// retirement always returns its slots.
//
//sofa:rpc method=ClaimSlot req=*regtypes.ClaimSlotReq resp=*regtypes.ClaimSlotResp
func OnClaimSlot(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req *regtypes.ClaimSlotReq) *regtypes.ClaimSlotResp {
	// ClaimSlot is an external synchronous RPC with no effects cut point and no
	// WakeSelf source, so it must never be modelled as a SingleFlight loop: the
	// generated Go coalescer would answer a concurrent second caller with
	// (nil, nil) and silently drop its LeaseKey, and the TLA+ model would leave
	// the stage permanently unreachable.
	proj := actorspec.Eval[regtypes.ClaimProjection](dom.ClaimSlot(req))
	switch proj.Outcome() {
	case regtypes.ClaimGranted:
		if actorspec.SetLen(ctrl.ReadyWorkers) > 0 {
			workerID := actorspec.SetPeek(ctrl.ReadyWorkers)
			actorspec.MapSet(&ctrl.ClaimHeld, req.LeaseKey, true)
			actorspec.MapSet(&ctrl.ClaimWorker, req.LeaseKey, workerID)
		}
		if proj.OwnerKey != "" && proj.LeaseGen > 0 && proj.LeaseGen > ctrl.OwnerActiveGen[proj.OwnerKey] {
			actorspec.MapSet(&ctrl.OwnerActiveGen, proj.OwnerKey, proj.LeaseGen)
		}
		if proj.OwnerKey != "" && proj.LeaseGen > 0 &&
			ctrl.OwnerPendingGen[proj.OwnerKey] > 0 && ctrl.OwnerPendingGen[proj.OwnerKey] <= proj.LeaseGen {
			actorspec.MapDelete(&ctrl.OwnerPendingGen, proj.OwnerKey, 0)
		}
		if ctrl.DrainActive {
			// The granted claim owned the reservation (or no drain survives in the
			// post-domain state), so the projection clears the reservation.
			ctrl.DrainPhase = "IDLE"
			ctrl.DrainActive = false
			ctrl.DrainHolder = "none"
			ctrl.DrainOwner = "none"
			ctrl.DrainGen = 0
			ctrl.DrainEpoch = ctrl.DrainEpoch + 1
		}
	case regtypes.ClaimGrantedDraining:
		// An independent grant while another claim's drain reservation is still
		// active must leave that reservation persisted exactly as the domain kept it.
		if !ctrl.ClaimHeld[req.LeaseKey] && ctrl.DrainHolder != req.LeaseKey && actorspec.SetLen(ctrl.ReadyWorkers) > 0 {
			workerID := actorspec.SetPeek(ctrl.ReadyWorkers)
			actorspec.MapSet(&ctrl.ClaimHeld, req.LeaseKey, true)
			actorspec.MapSet(&ctrl.ClaimWorker, req.LeaseKey, workerID)
		}
		// The domain may have retargeted the surviving reservation during this
		// grant (for example when the outgoing queue head was superseded), so
		// project the actual post-domain holder and arm its reminder in the same
		// transition instead of leaving the stale control state behind.
		if proj.DrainHolderKey != "" && !ctrl.ClaimHeld[proj.DrainHolderKey] {
			if proj.DrainHolderOwner != "" && proj.DrainHolderGen > 0 {
				if proj.DrainHolderGen > ctrl.OwnerActiveGen[proj.DrainHolderOwner] &&
					proj.DrainHolderGen >= ctrl.OwnerPendingGen[proj.DrainHolderOwner] {
					actorspec.MapSet(&ctrl.OwnerPendingGen, proj.DrainHolderOwner, proj.DrainHolderGen)
					if !ctrl.DrainActive || ctrl.DrainHolder != proj.DrainHolderKey || ctrl.DrainOwner != proj.DrainHolderOwner || ctrl.DrainGen != proj.DrainHolderGen {
						ctrl.DrainPhase = "RESERVED"
						ctrl.DrainActive = true
						ctrl.DrainHolder = proj.DrainHolderKey
						ctrl.DrainOwner = proj.DrainHolderOwner
						ctrl.DrainGen = proj.DrainHolderGen
						ctrl.DrainEpoch = ctrl.DrainEpoch + 1
					}
				}
			} else if !ctrl.DrainActive || ctrl.DrainHolder != proj.DrainHolderKey || ctrl.DrainOwner != "none" || ctrl.DrainGen != 0 {
				ctrl.DrainPhase = "RESERVED"
				ctrl.DrainActive = true
				ctrl.DrainHolder = proj.DrainHolderKey
				ctrl.DrainOwner = "none"
				ctrl.DrainGen = 0
				ctrl.DrainEpoch = ctrl.DrainEpoch + 1
			}
		}
		if proj.OwnerKey != "" && proj.LeaseGen > 0 && proj.LeaseGen > ctrl.OwnerActiveGen[proj.OwnerKey] &&
			(!(ctrl.DrainActive && ctrl.DrainOwner == proj.OwnerKey) || proj.LeaseGen < ctrl.DrainGen) {
			actorspec.MapSet(&ctrl.OwnerActiveGen, proj.OwnerKey, proj.LeaseGen)
		}
		if proj.OwnerKey != "" && proj.LeaseGen > 0 &&
			ctrl.OwnerPendingGen[proj.OwnerKey] > 0 && ctrl.OwnerPendingGen[proj.OwnerKey] <= proj.LeaseGen {
			actorspec.MapDelete(&ctrl.OwnerPendingGen, proj.OwnerKey, 0)
		}
		if ctrl.DrainActive && !ctrl.ClaimHeld[ctrl.DrainHolder] {
			s.ScheduleReminder("process-liveness-probe", time.Minute, ctrl.DrainEpoch)
		}
	case regtypes.ClaimIdempotent:
		if proj.OwnerKey != "" && proj.LeaseGen > 0 && proj.LeaseGen > ctrl.OwnerActiveGen[proj.OwnerKey] {
			actorspec.MapSet(&ctrl.OwnerActiveGen, proj.OwnerKey, proj.LeaseGen)
		}
		if proj.OwnerKey != "" && proj.LeaseGen > 0 &&
			ctrl.OwnerPendingGen[proj.OwnerKey] > 0 && ctrl.OwnerPendingGen[proj.OwnerKey] <= proj.LeaseGen {
			actorspec.MapDelete(&ctrl.OwnerPendingGen, proj.OwnerKey, 0)
		}
		if proj.OwnerKey != "" && proj.LeaseGen > 0 &&
			ctrl.DrainActive && ctrl.DrainOwner == proj.OwnerKey && ctrl.DrainGen <= proj.LeaseGen {
			ctrl.DrainPhase = "IDLE"
			ctrl.DrainActive = false
			ctrl.DrainHolder = "none"
			ctrl.DrainOwner = "none"
			ctrl.DrainGen = 0
			ctrl.DrainEpoch = ctrl.DrainEpoch + 1
		}
		if ctrl.ClaimHeld[req.LeaseKey] {
			if ctrl.DrainActive && ctrl.DrainHolder == req.LeaseKey {
				ctrl.DrainPhase = "IDLE"
				ctrl.DrainActive = false
				ctrl.DrainHolder = "none"
				ctrl.DrainOwner = "none"
				ctrl.DrainGen = 0
				ctrl.DrainEpoch = ctrl.DrainEpoch + 1
			}
		} else if actorspec.SetLen(ctrl.ReadyWorkers) > 0 {
			workerID := actorspec.SetPeek(ctrl.ReadyWorkers)
			actorspec.MapSet(&ctrl.ClaimHeld, req.LeaseKey, true)
			actorspec.MapSet(&ctrl.ClaimWorker, req.LeaseKey, workerID)
			if ctrl.DrainActive && ctrl.DrainHolder == req.LeaseKey {
				ctrl.DrainPhase = "IDLE"
				ctrl.DrainActive = false
				ctrl.DrainHolder = "none"
				ctrl.DrainOwner = "none"
				ctrl.DrainGen = 0
				ctrl.DrainEpoch = ctrl.DrainEpoch + 1
			}
		}
	case regtypes.ClaimQueued:
		if proj.OwnerKey != "" && proj.LeaseGen > 0 &&
			proj.LeaseGen > ctrl.OwnerActiveGen[proj.OwnerKey] &&
			proj.LeaseGen >= ctrl.OwnerPendingGen[proj.OwnerKey] &&
			!(ctrl.DrainActive && ctrl.DrainOwner == proj.OwnerKey && ctrl.DrainGen < proj.LeaseGen) {
			actorspec.MapSet(&ctrl.OwnerPendingGen, proj.OwnerKey, proj.LeaseGen)
		}
		if proj.OwnerKey != "" && proj.OwnerActiveGen > 0 && proj.OwnerActiveGen > ctrl.OwnerActiveGen[proj.OwnerKey] &&
			(ctrl.OwnerPendingGen[proj.OwnerKey] == 0 || proj.OwnerActiveGen < ctrl.OwnerPendingGen[proj.OwnerKey]) &&
			(!(ctrl.DrainActive && ctrl.DrainOwner == proj.OwnerKey) || proj.OwnerActiveGen < ctrl.DrainGen) {
			actorspec.MapSet(&ctrl.OwnerActiveGen, proj.OwnerKey, proj.OwnerActiveGen)
		}
	case regtypes.ClaimQueuedDrainRetargeted:
		if proj.DrainHolderKey != "" && !ctrl.ClaimHeld[proj.DrainHolderKey] {
			if proj.DrainHolderOwner != "" && proj.DrainHolderGen > 0 {
				if proj.DrainHolderGen > ctrl.OwnerActiveGen[proj.DrainHolderOwner] &&
					proj.DrainHolderGen >= ctrl.OwnerPendingGen[proj.DrainHolderOwner] {
					actorspec.MapSet(&ctrl.OwnerPendingGen, proj.DrainHolderOwner, proj.DrainHolderGen)
					if proj.OwnerKey != "" && proj.OwnerActiveGen > 0 && proj.OwnerActiveGen > ctrl.OwnerActiveGen[proj.OwnerKey] &&
						(ctrl.OwnerPendingGen[proj.OwnerKey] == 0 || proj.OwnerActiveGen < ctrl.OwnerPendingGen[proj.OwnerKey]) &&
						(!(ctrl.DrainActive && ctrl.DrainOwner == proj.OwnerKey) || proj.OwnerActiveGen < ctrl.DrainGen) {
						actorspec.MapSet(&ctrl.OwnerActiveGen, proj.OwnerKey, proj.OwnerActiveGen)
					}
					if !ctrl.DrainActive || ctrl.DrainHolder != proj.DrainHolderKey || ctrl.DrainOwner != proj.DrainHolderOwner || ctrl.DrainGen != proj.DrainHolderGen {
						ctrl.DrainPhase = "RESERVED"
						ctrl.DrainActive = true
						ctrl.DrainHolder = proj.DrainHolderKey
						ctrl.DrainOwner = proj.DrainHolderOwner
						ctrl.DrainGen = proj.DrainHolderGen
						ctrl.DrainEpoch = ctrl.DrainEpoch + 1
					}
				}
			} else if !ctrl.DrainActive || ctrl.DrainHolder != proj.DrainHolderKey || ctrl.DrainOwner != "none" || ctrl.DrainGen != 0 {
				ctrl.DrainPhase = "RESERVED"
				ctrl.DrainActive = true
				ctrl.DrainHolder = proj.DrainHolderKey
				ctrl.DrainOwner = "none"
				ctrl.DrainGen = 0
				ctrl.DrainEpoch = ctrl.DrainEpoch + 1
			}
		}
		if proj.OwnerKey != "" && proj.LeaseGen > 0 &&
			proj.LeaseGen > ctrl.OwnerActiveGen[proj.OwnerKey] &&
			proj.LeaseGen >= ctrl.OwnerPendingGen[proj.OwnerKey] &&
			!(ctrl.DrainActive && ctrl.DrainOwner == proj.OwnerKey && ctrl.DrainGen < proj.LeaseGen) {
			actorspec.MapSet(&ctrl.OwnerPendingGen, proj.OwnerKey, proj.LeaseGen)
		}
		if proj.OwnerKey != "" && proj.OwnerActiveGen > 0 && proj.OwnerActiveGen > ctrl.OwnerActiveGen[proj.OwnerKey] &&
			(ctrl.OwnerPendingGen[proj.OwnerKey] == 0 || proj.OwnerActiveGen < ctrl.OwnerPendingGen[proj.OwnerKey]) &&
			(!(ctrl.DrainActive && ctrl.DrainOwner == proj.OwnerKey) || proj.OwnerActiveGen < ctrl.DrainGen) {
			actorspec.MapSet(&ctrl.OwnerActiveGen, proj.OwnerKey, proj.OwnerActiveGen)
		}
		if ctrl.DrainActive && !ctrl.ClaimHeld[ctrl.DrainHolder] {
			s.ScheduleReminder("process-liveness-probe", time.Minute, ctrl.DrainEpoch)
		}
	case regtypes.ClaimQueuedReserved:
		if proj.OwnerKey != "" && proj.LeaseGen > 0 {
			if !ctrl.ClaimHeld[req.LeaseKey] && proj.LeaseGen > ctrl.OwnerActiveGen[proj.OwnerKey] && proj.LeaseGen >= ctrl.OwnerPendingGen[proj.OwnerKey] {
				actorspec.MapSet(&ctrl.OwnerPendingGen, proj.OwnerKey, proj.LeaseGen)
				if proj.OwnerKey != "" && proj.OwnerActiveGen > 0 && proj.OwnerActiveGen > ctrl.OwnerActiveGen[proj.OwnerKey] &&
					(ctrl.OwnerPendingGen[proj.OwnerKey] == 0 || proj.OwnerActiveGen < ctrl.OwnerPendingGen[proj.OwnerKey]) {
					actorspec.MapSet(&ctrl.OwnerActiveGen, proj.OwnerKey, proj.OwnerActiveGen)
				}
				if !ctrl.ClaimHeld[req.LeaseKey] && (!ctrl.DrainActive || ctrl.DrainHolder != req.LeaseKey || ctrl.DrainOwner != proj.OwnerKey || ctrl.DrainGen != proj.LeaseGen) {
					ctrl.DrainPhase = "RESERVED"
					ctrl.DrainActive = true
					ctrl.DrainHolder = req.LeaseKey
					ctrl.DrainOwner = proj.OwnerKey
					ctrl.DrainGen = proj.LeaseGen
					ctrl.DrainEpoch = ctrl.DrainEpoch + 1
				}
			}
		} else if !ctrl.ClaimHeld[req.LeaseKey] && (!ctrl.DrainActive || ctrl.DrainHolder != req.LeaseKey || ctrl.DrainOwner != "none" || ctrl.DrainGen != 0) {
			ctrl.DrainPhase = "RESERVED"
			ctrl.DrainActive = true
			ctrl.DrainHolder = req.LeaseKey
			ctrl.DrainOwner = "none"
			ctrl.DrainGen = 0
			ctrl.DrainEpoch = ctrl.DrainEpoch + 1
		}
		if proj.OwnerKey != "" && proj.OwnerActiveGen > 0 && proj.OwnerActiveGen > ctrl.OwnerActiveGen[proj.OwnerKey] &&
			(ctrl.OwnerPendingGen[proj.OwnerKey] == 0 || proj.OwnerActiveGen < ctrl.OwnerPendingGen[proj.OwnerKey]) &&
			(!(ctrl.DrainActive && ctrl.DrainOwner == proj.OwnerKey) || proj.OwnerActiveGen < ctrl.DrainGen) {
			actorspec.MapSet(&ctrl.OwnerActiveGen, proj.OwnerKey, proj.OwnerActiveGen)
		}
		if ctrl.DrainActive && !ctrl.ClaimHeld[ctrl.DrainHolder] {
			s.ScheduleReminder("process-liveness-probe", time.Minute, ctrl.DrainEpoch)
		}
	case regtypes.ClaimQueuedNoDrain:
		if ctrl.DrainActive {
			ctrl.DrainPhase = "IDLE"
			ctrl.DrainActive = false
			ctrl.DrainHolder = "none"
			ctrl.DrainOwner = "none"
			ctrl.DrainGen = 0
			ctrl.DrainEpoch = ctrl.DrainEpoch + 1
		}
		if proj.OwnerKey != "" && proj.LeaseGen > 0 &&
			proj.LeaseGen > ctrl.OwnerActiveGen[proj.OwnerKey] &&
			proj.LeaseGen >= ctrl.OwnerPendingGen[proj.OwnerKey] {
			actorspec.MapSet(&ctrl.OwnerPendingGen, proj.OwnerKey, proj.LeaseGen)
		}
		if proj.OwnerKey != "" && proj.OwnerActiveGen > 0 && proj.OwnerActiveGen > ctrl.OwnerActiveGen[proj.OwnerKey] &&
			(ctrl.OwnerPendingGen[proj.OwnerKey] == 0 || proj.OwnerActiveGen < ctrl.OwnerPendingGen[proj.OwnerKey]) &&
			(!(ctrl.DrainActive && ctrl.DrainOwner == proj.OwnerKey) || proj.OwnerActiveGen < ctrl.DrainGen) {
			actorspec.MapSet(&ctrl.OwnerActiveGen, proj.OwnerKey, proj.OwnerActiveGen)
		}
	case regtypes.ClaimRejectedDrainRetargeted:
		if proj.DrainHolderKey != "" && !ctrl.ClaimHeld[proj.DrainHolderKey] {
			if proj.DrainHolderOwner != "" && proj.DrainHolderGen > 0 {
				if proj.DrainHolderGen > ctrl.OwnerActiveGen[proj.DrainHolderOwner] &&
					proj.DrainHolderGen >= ctrl.OwnerPendingGen[proj.DrainHolderOwner] {
					actorspec.MapSet(&ctrl.OwnerPendingGen, proj.DrainHolderOwner, proj.DrainHolderGen)
					if !ctrl.DrainActive || ctrl.DrainHolder != proj.DrainHolderKey || ctrl.DrainOwner != proj.DrainHolderOwner || ctrl.DrainGen != proj.DrainHolderGen {
						ctrl.DrainPhase = "RESERVED"
						ctrl.DrainActive = true
						ctrl.DrainHolder = proj.DrainHolderKey
						ctrl.DrainOwner = proj.DrainHolderOwner
						ctrl.DrainGen = proj.DrainHolderGen
						ctrl.DrainEpoch = ctrl.DrainEpoch + 1
					}
				}
			} else if !ctrl.DrainActive || ctrl.DrainHolder != proj.DrainHolderKey || ctrl.DrainOwner != "none" || ctrl.DrainGen != 0 {
				ctrl.DrainPhase = "RESERVED"
				ctrl.DrainActive = true
				ctrl.DrainHolder = proj.DrainHolderKey
				ctrl.DrainOwner = "none"
				ctrl.DrainGen = 0
				ctrl.DrainEpoch = ctrl.DrainEpoch + 1
			}
		}
		if ctrl.DrainActive && !ctrl.ClaimHeld[ctrl.DrainHolder] {
			s.ScheduleReminder("process-liveness-probe", time.Minute, ctrl.DrainEpoch)
		}
	case regtypes.ClaimRejectedDrainCleared:
		if ctrl.DrainActive {
			ctrl.DrainPhase = "IDLE"
			ctrl.DrainActive = false
			ctrl.DrainHolder = "none"
			ctrl.DrainOwner = "none"
			ctrl.DrainGen = 0
			ctrl.DrainEpoch = ctrl.DrainEpoch + 1
		}
	case regtypes.ClaimDrainBlocked:
		if ctrl.DrainActive && ctrl.DrainHolder == req.LeaseKey {
			ctrl.DrainPhase = "IDLE"
			ctrl.DrainActive = false
			ctrl.DrainHolder = "none"
			ctrl.DrainOwner = "none"
			ctrl.DrainGen = 0
			ctrl.DrainEpoch = ctrl.DrainEpoch + 1
		}
	case regtypes.ClaimRejected:
		// A stale first admission or a replay of a tombstoned ClaimKey is a pure
		// rejection. The domain owns the closure fence and already refused the
		// claim, so this branch deliberately writes no durable control state.
	case regtypes.ClaimNoFit:
		// Deliberately empty: a NoQueue probe must not touch the projection, the
		// pending queue or the drain reservation, which is what keeps a
		// fully-tainted maintenance window free of StateStore write amplification.
	}
	return actorspec.DomainResp[*regtypes.ClaimSlotResp]()
}

// ReleaseSlot idempotently returns a claim, or closes the drain reservation the
// released claim was holding.
//
//sofa:rpc method=ReleaseSlot req=*regtypes.ReleaseSlotReq resp=*regtypes.ReleaseSlotResp
func OnReleaseSlot(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req *regtypes.ReleaseSlotReq) *regtypes.ReleaseSlotResp {
	proj := actorspec.Eval[regtypes.ReleaseProjection](dom.ReleaseSlot(req))
	switch proj.Outcome {
	case regtypes.ReleaseFreed:
		// A released key must not leave a permanent false/"none" row in the persisted
		// control projection: the sparse runtime map is deleted while the TLA+ total
		// function observes the same absent value.
		actorspec.MapDelete(&ctrl.ClaimHeld, req.LeaseKey, false)
		actorspec.MapDelete(&ctrl.ClaimWorker, req.LeaseKey, "none")
		if proj.OwnerKey != "" && proj.RemainingActiveGen < ctrl.OwnerActiveGen[proj.OwnerKey] {
			if proj.RemainingActiveGen == 0 {
				actorspec.MapDelete(&ctrl.OwnerActiveGen, proj.OwnerKey, 0)
			} else {
				actorspec.MapSet(&ctrl.OwnerActiveGen, proj.OwnerKey, proj.RemainingActiveGen)
			}
		}
	case regtypes.ReleaseReservation:
		if ctrl.DrainActive && ctrl.DrainHolder == req.LeaseKey {
			ctrl.DrainPhase = "IDLE"
			ctrl.DrainActive = false
			ctrl.DrainHolder = "none"
			ctrl.DrainOwner = "none"
			ctrl.DrainGen = 0
			ctrl.DrainEpoch = ctrl.DrainEpoch + 1
		}
		actorspec.MapDelete(&ctrl.ClaimHeld, req.LeaseKey, false)
		if proj.OwnerKey != "" && proj.RemainingPendingGen < ctrl.OwnerPendingGen[proj.OwnerKey] &&
			(proj.RemainingPendingGen == 0 || proj.RemainingPendingGen > ctrl.OwnerActiveGen[proj.OwnerKey]) {
			if proj.RemainingPendingGen == 0 {
				actorspec.MapDelete(&ctrl.OwnerPendingGen, proj.OwnerKey, 0)
			} else {
				actorspec.MapSet(&ctrl.OwnerPendingGen, proj.OwnerKey, proj.RemainingPendingGen)
			}
			if ctrl.DrainActive && ctrl.DrainOwner == proj.OwnerKey && ctrl.DrainGen > proj.RemainingPendingGen {
				ctrl.DrainPhase = "IDLE"
				ctrl.DrainActive = false
				ctrl.DrainHolder = "none"
				ctrl.DrainOwner = "none"
				ctrl.DrainGen = 0
				ctrl.DrainEpoch = ctrl.DrainEpoch + 1
			}
		}
	case regtypes.ReleaseReservationRetargeted:
		if proj.OwnerKey != "" && proj.RemainingPendingGen < ctrl.OwnerPendingGen[proj.OwnerKey] &&
			(proj.RemainingPendingGen == 0 || proj.RemainingPendingGen > ctrl.OwnerActiveGen[proj.OwnerKey]) {
			if proj.RemainingPendingGen == 0 {
				actorspec.MapDelete(&ctrl.OwnerPendingGen, proj.OwnerKey, 0)
			} else {
				actorspec.MapSet(&ctrl.OwnerPendingGen, proj.OwnerKey, proj.RemainingPendingGen)
			}
		}
		// The domain handed the reservation to the next eligible queued claim
		// carried in req.DrainHolderKey, so the projection follows that new holder.
		if proj.DrainHolderKey != "" && !ctrl.ClaimHeld[proj.DrainHolderKey] {
			if proj.DrainHolderOwner != "" && proj.DrainHolderGen > 0 {
				if proj.DrainHolderGen > ctrl.OwnerActiveGen[proj.DrainHolderOwner] &&
					proj.DrainHolderGen >= ctrl.OwnerPendingGen[proj.DrainHolderOwner] {
					actorspec.MapSet(&ctrl.OwnerPendingGen, proj.DrainHolderOwner, proj.DrainHolderGen)
					if !ctrl.DrainActive || ctrl.DrainHolder != proj.DrainHolderKey || ctrl.DrainOwner != proj.DrainHolderOwner || ctrl.DrainGen != proj.DrainHolderGen {
						ctrl.DrainPhase = "RESERVED"
						ctrl.DrainActive = true
						ctrl.DrainHolder = proj.DrainHolderKey
						ctrl.DrainOwner = proj.DrainHolderOwner
						ctrl.DrainGen = proj.DrainHolderGen
						ctrl.DrainEpoch = ctrl.DrainEpoch + 1
						s.ScheduleReminder("process-liveness-probe", time.Minute, ctrl.DrainEpoch)
					}
				}
			} else if !ctrl.DrainActive || ctrl.DrainHolder != proj.DrainHolderKey || ctrl.DrainOwner != "none" || ctrl.DrainGen != 0 {
				ctrl.DrainPhase = "RESERVED"
				ctrl.DrainActive = true
				ctrl.DrainHolder = proj.DrainHolderKey
				ctrl.DrainOwner = "none"
				ctrl.DrainGen = 0
				ctrl.DrainEpoch = ctrl.DrainEpoch + 1
				s.ScheduleReminder("process-liveness-probe", time.Minute, ctrl.DrainEpoch)
			}
		}
	case regtypes.ReleaseClosed:
		// Early closure of a claim that never reached Leases or PendingQueue still
		// tombstones the key, exactly like the other two paths.
		actorspec.MapDelete(&ctrl.ClaimHeld, req.LeaseKey, false)
		actorspec.MapDelete(&ctrl.ClaimWorker, req.LeaseKey, "none")
		if proj.OwnerKey != "" && proj.RemainingActiveGen < ctrl.OwnerActiveGen[proj.OwnerKey] {
			if proj.RemainingActiveGen == 0 {
				actorspec.MapDelete(&ctrl.OwnerActiveGen, proj.OwnerKey, 0)
			} else {
				actorspec.MapSet(&ctrl.OwnerActiveGen, proj.OwnerKey, proj.RemainingActiveGen)
			}
		}
	case regtypes.ReleaseAlreadyEmpty:
		// An unknown LeaseID with no LeaseKey has no canonical key to clear. Writing the
		// empty string here would create a phantom persisted entry that no release form owns.
		if req.LeaseKey != "" {
			actorspec.MapDelete(&ctrl.ClaimHeld, req.LeaseKey, false)
		}
	}
	return actorspec.DomainResp[*regtypes.ReleaseSlotResp]()
}

// UpdateTaints mutates one live worker's taint set. The rich set stays in the
// domain; the projection keeps only the one-bit flag placement and drain
// reasoning need, because a []string taint set would explode the TLC state
// space. The invalid-input and DEAD/unknown sentinels are domain errors, so they
// are never modelled as an s.Require firewall.
//
//sofa:rpc method=UpdateTaints req=*regtypes.UpdateTaintsReq resp=*regtypes.UpdateTaintsResp
func OnUpdateTaints(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req *regtypes.UpdateTaintsReq) *regtypes.UpdateTaintsResp {
	proj := actorspec.Eval[regtypes.UpdateTaintsProjection](dom.UpdateTaints(req))
	switch proj.Outcome {
	case regtypes.TaintsApplied:
		actorspec.MapSet(&ctrl.WorkerTainted, req.ProcessID, true)
	case regtypes.TaintsCleared:
		actorspec.MapSet(&ctrl.WorkerTainted, req.ProcessID, false)
	case regtypes.TaintsUnchanged:
	}
	if proj.DrainCleared && ctrl.DrainActive {
		ctrl.DrainPhase = "IDLE"
		ctrl.DrainActive = false
		ctrl.DrainHolder = "none"
		ctrl.DrainOwner = "none"
		ctrl.DrainGen = 0
		ctrl.DrainEpoch = ctrl.DrainEpoch + 1
	} else if proj.DrainHolderKey != "" && !ctrl.ClaimHeld[proj.DrainHolderKey] {
		if proj.DrainHolderOwner != "" && proj.DrainHolderGen > 0 {
			if proj.DrainHolderGen > ctrl.OwnerActiveGen[proj.DrainHolderOwner] &&
				proj.DrainHolderGen >= ctrl.OwnerPendingGen[proj.DrainHolderOwner] {
				actorspec.MapSet(&ctrl.OwnerPendingGen, proj.DrainHolderOwner, proj.DrainHolderGen)
				ctrl.DrainPhase = "RESERVED"
				ctrl.DrainActive = true
				ctrl.DrainHolder = proj.DrainHolderKey
				ctrl.DrainOwner = proj.DrainHolderOwner
				ctrl.DrainGen = proj.DrainHolderGen
				ctrl.DrainEpoch = ctrl.DrainEpoch + 1
			}
		} else {
			ctrl.DrainPhase = "RESERVED"
			ctrl.DrainActive = true
			ctrl.DrainHolder = proj.DrainHolderKey
			ctrl.DrainOwner = "none"
			ctrl.DrainGen = 0
			ctrl.DrainEpoch = ctrl.DrainEpoch + 1
		}
		if ctrl.DrainActive && !ctrl.ClaimHeld[ctrl.DrainHolder] {
			s.ScheduleReminder("process-liveness-probe", time.Minute, ctrl.DrainEpoch)
		}
	}
	return actorspec.DomainResp[*regtypes.UpdateTaintsResp]()
}

// ReportProbeResults applies the nonce-fenced probe verdicts computed out of
// turn. A failed probe retires the worker permanently: it stops being selectable
// and its slots return to zero.
//
//sofa:rpc method=ReportProbeResults req=*regtypes.ReportProbeResultsReq resp=*regtypes.ReportProbeResultsResp
func OnReportProbeResults(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req *regtypes.ReportProbeResultsReq) *regtypes.ReportProbeResultsResp {
	// Like ClaimSlot, this is an out-of-turn fenced inbound RPC, not a
	// WakeSelf-driven background loop: no SingleFlight gate may wrap it.
	proj := actorspec.Eval[regtypes.ProbeProjection](dom.AdjudicateProbe(req))
	switch proj.Outcome {
	case regtypes.ProbeHealed:
		// The projection names the affected worker; only that worker may leave
		// the suspect set. A worker that lost every slot must not re-enter the
		// selectable set, which is exactly what Inv_NoOversubscription forbids.
		if actorspec.SetHas(ctrl.SuspectWorkers, proj.WorkerID) && 0 < ctrl.WorkerMaxSlots[proj.WorkerID] {
			actorspec.MapSet(&ctrl.WorkerStatus, proj.WorkerID, "HEALTHY")
			actorspec.SetDel(&ctrl.SuspectWorkers, proj.WorkerID)
			actorspec.SetAdd(&ctrl.ReadyWorkers, proj.WorkerID)
		}
	case regtypes.ProbeFailed:
		if actorspec.SetHas(ctrl.SuspectWorkers, proj.WorkerID) {
			actorspec.MapSet(&ctrl.WorkerStatus, proj.WorkerID, "DEAD")
			actorspec.MapSet(&ctrl.WorkerSlots, proj.WorkerID, 0)
			actorspec.SetDel(&ctrl.SuspectWorkers, proj.WorkerID)
			actorspec.SetDel(&ctrl.ReadyWorkers, proj.WorkerID)
		}
		// Only clear the control drain when the domain actually cleared the
		// reservation targeted by the dead process; a worker dying while another
		// worker holds the reservation must preserve it.
		if proj.DrainCleared && ctrl.DrainActive {
			ctrl.DrainPhase = "IDLE"
			ctrl.DrainActive = false
			ctrl.DrainHolder = "none"
			ctrl.DrainOwner = "none"
			ctrl.DrainGen = 0
			ctrl.DrainEpoch = ctrl.DrainEpoch + 1
		}
	case regtypes.ProbeStale:
		// A stale nonce must not mutate the projection. Deleting the (possibly
		// still-probing) worker, or writing a WorkerID into the LeaseKey-keyed
		// ClaimWorker map, corrupts the function domain in TLA+ and the
		// persisted map in Go while the newer probe is still in flight.
	}
	return actorspec.DomainResp[*regtypes.ReportProbeResultsResp]()
}

// OnLivenessSweep is the durable reminder that closes a drain reservation whose
// holder never released it, which is what makes Live_DrainEventuallyClears
// provable.
//
//sofa:rpc method=LivenessSweep req=LivenessSweepRequest resp=*LivenessSweepAck reminder=process-liveness-probe
func OnLivenessSweep(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req LivenessSweepRequest) *LivenessSweepAck {
	proj := actorspec.Eval[regtypes.SweepProjection](dom.Sweep(req.Epoch))
	switch proj.Outcome {
	case regtypes.SweepApplied:
		ctrl.DrainPhase = "IDLE"
		ctrl.DrainActive = false
		ctrl.DrainHolder = "none"
		ctrl.DrainOwner = "none"
		ctrl.DrainGen = 0
		ctrl.DrainEpoch = ctrl.DrainEpoch + 1
		if proj.OwnerKey != "" {
			actorspec.MapDelete(&ctrl.OwnerActiveGen, proj.OwnerKey, 0)
		}
	case regtypes.SweepPruned:
		// Issuance-only cleanup must not mutate the live drain reservation; only
		// the retired owner whose last fence was collected leaves OwnerActiveGen.
		if proj.OwnerKey != "" {
			actorspec.MapDelete(&ctrl.OwnerActiveGen, proj.OwnerKey, 0)
		}
	case regtypes.SweepSkipped:
		// An unexpired sweep owns nothing. Resetting DrainPhase here would create
		// DrainActive && DrainPhase == "IDLE", violating Inv_ConsistentDrainState
		// and wiping the in-flight reservation state in production.
	}
	return &LivenessSweepAck{Swept: proj.Outcome == regtypes.SweepApplied || proj.Outcome == regtypes.SweepPruned}
}

// Query_ListProcesses projects the registry through the pure domain. A nil
// request is legal: ListProcesses(ctx, nil) must behave like an empty request.
//
//sofa:rpc method=ListProcesses req=*regtypes.ListProcessesReq resp=*regtypes.ListProcessesResp
func Query_ListProcesses(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, req *regtypes.ListProcessesReq) *regtypes.ListProcessesResp {
	return dom.ProjectProcesses(req)
}

// Inv_NoOversubscription asserts the registry never advertises a worker that
// cannot take a lease: a worker whose last registration advertised zero
// max_concurrency must stay out of the selectable set, so placement can never
// hand it a slot it has no capacity for.
func Inv_NoOversubscription(ctrl *RegistryCtrl) bool {
	// Quantify over the selectable set so a ready worker whose capacity entry was
	// never written (zero default) can never slip past the check. The TLA model
	// totalises WorkerMaxSlots over every WorkerID with the same zero default.
	return actorspec.SetForAll(ctrl.ReadyWorkers, func(worker string) bool {
		return ctrl.WorkerMaxSlots[worker] > 0
	})
}

// Inv_DeadWorkerZeroLoad asserts a retired worker keeps no slot and is never
// selectable for a new claim.
func Inv_DeadWorkerZeroLoad(ctrl *RegistryCtrl) bool {
	return actorspec.MapForAll(ctrl.WorkerStatus, func(worker string, status string) bool {
		return actorspec.Implies(status == "DEAD", ctrl.WorkerSlots[worker] == 0 && !actorspec.SetHas(ctrl.ReadyWorkers, worker))
	})
}

// Inv_ConsistentDrainState asserts the drain reservation phase and its zero-safe
// boolean twin never diverge.
func Inv_ConsistentDrainState(ctrl *RegistryCtrl) bool {
	return actorspec.Implies(ctrl.DrainPhase == "RESERVED", ctrl.DrainActive) && actorspec.Implies(ctrl.DrainActive, ctrl.DrainPhase == "RESERVED")
}

// Inv_DrainHolderNotLeased asserts ActiveDrain ownership is disjoint from live
// leases: a drain reservation held for a queued pending claim can never remain
// attached to a claim that has already been granted a slot, and a claim key
// can never hold both a lease and a drain reservation at the same time.
func Inv_DrainHolderNotLeased(ctrl *RegistryCtrl) bool {
	return actorspec.Implies(ctrl.DrainHolder != "none", !ctrl.ClaimHeld[ctrl.DrainHolder])
}

// Inv_NoSupersededPendingOrDrain asserts that neither PendingQueue nor ActiveDrain
// can ever retain a generation superseded by a higher active lease or queued claim
// of the same (RunID, NodeAddr) owner, and that DrainOwner/DrainGen stay consistent.
func Inv_NoSupersededPendingOrDrain(ctrl *RegistryCtrl) bool {
	return actorspec.MapForAll(ctrl.OwnerPendingGen, func(owner string, pending uint64) bool {
		return actorspec.Implies(pending > 0 && ctrl.OwnerActiveGen[owner] > 0, pending > ctrl.OwnerActiveGen[owner])
	}) && actorspec.Implies(
		ctrl.DrainActive && ctrl.DrainOwner != "none" && ctrl.OwnerActiveGen[ctrl.DrainOwner] > 0,
		ctrl.DrainGen > ctrl.OwnerActiveGen[ctrl.DrainOwner],
	) && actorspec.Implies(
		ctrl.DrainActive && ctrl.DrainOwner != "none" && ctrl.OwnerPendingGen[ctrl.DrainOwner] > 0,
		ctrl.DrainGen >= ctrl.OwnerPendingGen[ctrl.DrainOwner],
	) && actorspec.Implies(
		!ctrl.DrainActive,
		ctrl.DrainOwner == "none" && ctrl.DrainGen == 0,
	) && actorspec.Implies(
		ctrl.DrainOwner == "none",
		ctrl.DrainGen == 0,
	) && actorspec.Implies(
		ctrl.DrainGen == 0,
		ctrl.DrainOwner == "none",
	)
}

// Live_DrainEventuallyClears asserts an open drain reservation is always
// eventually closed, either by the claim that owns it or by the liveness sweep.
func Live_DrainEventuallyClears(ctrl *RegistryCtrl) bool {
	return actorspec.LeadsTo(ctrl.DrainPhase == "RESERVED", ctrl.DrainPhase == "IDLE")
}
