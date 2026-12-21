package registry

import (
	"errors"
	"strings"
	"time"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	registrydomain "github.com/lonegunmanb/sofa/nib/actor/registry/domain"
	"github.com/lonegunmanb/sofa/nib/actorrt"
)

// RegistryDomain is the rich persisted decision core of the generated actor. It
// is the same value the pure nib/actor/registry/domain package reasons
// about, so the generated turn never touches leases or candidate scores itself.
type RegistryDomain = registrydomain.State

// ActorType is the Dapr actor type served by the generated state machine. It has
// to match the //sofa:actor directive in contracts/actors/registry_spec.go and
// the legacy constant, because every host keeps addressing "ProcessRegistryActor".
const ActorType = "ProcessRegistryActor"

// GlobalActorID is the single registry instance every worker talks to.
const GlobalActorID = regtypes.GlobalActorID

// LivenessReminderName is the reminder that drives the periodic liveness sweep.
// It has to match the reminder clause of the specification: a reminder named
// differently here would never resume its action.
const LivenessReminderName = "process-liveness-probe"

// RegistryDefaults mirrors the legacy operator-visible defaults.
const (
	DefaultWorkerMaxConcurrency = registrydomain.WorkerMaxConcurrency
	DefaultSchedulerAlg         = registrydomain.DefaultSchedulerAlg
)

// Config is the runtime configuration specialised to this actor's states.
type Config = actorrt.Config[RegistryCtrl, RegistryDomain]

// ErrNilRequest rejects an empty request on a facade that needs one.
var ErrNilRequest = errors.New("registry: request is nil")

// NewRegistryDomain returns an empty registry domain.
func NewRegistryDomain() RegistryDomain {
	return registrydomain.NewState()
}

// RegistryPolicy is the hand-written scheduling and liveness policy the pure
// domain needs. Zero values fall back to the legacy defaults.
type RegistryPolicy = registrydomain.Policy

// RegistryLogic is the hand-written decision boundary of the generated actor.
// Every mutation delegates the real bookkeeping to the pure domain package and
// then maps the domain verdict onto the generated outcome enum, which is what
// makes the TLA+ model and production share one semantics.
type RegistryLogic struct {
	policy            RegistryPolicy
	now               func() int64
	heartbeatInterval time.Duration
	// effects is the transient boundary of the actor instance this logic serves.
	// A specification without effects generates no `fx` field on the actor
	// struct, so the hand-written logic is where per-instance boundaries live.
	effects *registryEffects
}

var _ RegistryDomainLogic = (*RegistryLogic)(nil)

// NewRegistryLogic returns the production logic with the legacy defaults.
func NewRegistryLogic() *RegistryLogic {
	return NewRegistryLogicWithOptions(RegistryPolicy{}, nil)
}

// NewRegistryLogicWithOptions returns logic with an injected policy and clock so
// tests stay deterministic.
func NewRegistryLogicWithOptions(pol RegistryPolicy, now func() int64) *RegistryLogic {
	if now == nil {
		now = func() int64 { return time.Now().UnixNano() }
	}
	return &RegistryLogic{
		policy:            pol.Normalized(),
		now:               now,
		heartbeatInterval: regtypes.DefaultHeartbeatInterval,
	}
}

// SetHeartbeatInterval advertises the negotiated heartbeat cadence back to every
// registering worker. Non-positive values keep the legacy default.
func (l *RegistryLogic) SetHeartbeatInterval(d time.Duration) {
	if l == nil {
		return
	}
	if d > 0 {
		l.heartbeatInterval = d
		return
	}
	l.heartbeatInterval = regtypes.DefaultHeartbeatInterval
}

// Policy returns the normalised policy the domain is evaluated with.
func (l *RegistryLogic) Policy() RegistryPolicy {
	if l == nil {
		return RegistryPolicy{}.Normalized()
	}
	return l.policy.Normalized()
}

// IsActorDomainLogic marks the type as generated-actor domain logic.
func (l *RegistryLogic) IsActorDomainLogic() {}

func (l *RegistryLogic) clock() time.Time {
	if l == nil || l.now == nil {
		return time.Time{}
	}
	return time.Unix(0, l.now())
}

// RegisterProcess admits or refreshes a worker record.
func (l *RegistryLogic) RegisterProcess(_ RegistryCtrl, dom RegistryDomain, req *regtypes.RegisterProcessReq) (RegistryDomain, RegisterOutcome, *regtypes.RegisterProcessResp, error) {
	if req != nil {
		req.MaxConcurrency = regtypes.EffectiveMaxConcurrency(req.MaxConcurrency)
	}
	verdict, resp, err := registrydomain.Register(&dom, req, l.clock())
	if err != nil {
		return dom, RegisterDeadRejected, nil, err
	}
	l.stageEvents(&dom)
	resp.HeartbeatIntervalMs = l.heartbeatInterval.Milliseconds()
	switch verdict {
	case registrydomain.RegisterAccepted:
		return dom, RegisterAccepted, resp, nil
	case registrydomain.RegisterRefreshed:
		return dom, RegisterRefreshed, resp, nil
	default:
		return dom, RegisterDeadRejected, resp, nil
	}
}

// Heartbeat refreshes the liveness of a registered worker.
func (l *RegistryLogic) Heartbeat(_ RegistryCtrl, dom RegistryDomain, req *regtypes.HeartbeatReq) (RegistryDomain, HeartbeatOutcome, *regtypes.HeartbeatResp, error) {
	verdict, resp, err := registrydomain.Heartbeat(&dom, req, l.clock())
	if err != nil {
		return dom, HeartbeatDead, nil, err
	}
	l.stageEvents(&dom)
	if verdict == registrydomain.HeartbeatAccepted {
		return dom, HeartbeatAccepted, resp, nil
	}
	return dom, HeartbeatDead, resp, nil
}

// Suspect marks a worker as awaiting a probe verdict.
func (l *RegistryLogic) Suspect(_ RegistryCtrl, dom RegistryDomain, req *regtypes.ReportSuspectReq) (RegistryDomain, SuspectOutcome, *regtypes.ReportSuspectResp, error) {
	verdict, resp, err := registrydomain.Suspect(&dom, req, l.clock())
	if err != nil {
		return dom, SuspectIgnored, nil, err
	}
	l.stageEvents(&dom)
	if verdict == registrydomain.SuspectMarked {
		return dom, SuspectMarked, resp, nil
	}
	return dom, SuspectIgnored, resp, nil
}

func resetClaimProjection(req *regtypes.ClaimSlotReq) {
	req.OwnerKey = ""
	req.LeaseGen = 0
	req.DrainHolderKey = ""
	req.DrainHolderOwner = ""
	req.DrainHolderGen = 0
}

func resetReleaseProjection(req *regtypes.ReleaseSlotReq) {
	req.OwnerKey = ""
	req.RemainingActiveGen = 0
	req.RemainingPendingGen = 0
	req.DrainHolderKey = ""
	req.DrainHolderOwner = ""
	req.DrainHolderGen = 0
}

// ClaimSlot places one slot lease, queueing the claim when it cannot be placed.
func (l *RegistryLogic) ClaimSlot(ctrl RegistryCtrl, dom RegistryDomain, req *regtypes.ClaimSlotReq) (RegistryDomain, ClaimOutcome, *regtypes.ClaimSlotResp, error) {
	var beforeHasActive, beforeHasPending bool
	var beforeMaxActive, beforeMaxPending string
	if req != nil {
		resetClaimProjection(req)
		beforeHasActive, beforeMaxActive, beforeHasPending, beforeMaxPending =
			registrydomain.OwnerGenerationSnapshotFor(&dom, req.OwnerNamespace, req.OwnerKind, req.RunID, req.NodeAddr)
	}
	verdict, resp, err := registrydomain.Claim(&dom, l.Policy(), req, l.clock())
	if err != nil {
		return dom, ClaimRejected, nil, err
	}
	l.stageEvents(&dom)
	leaseKey := strings.TrimSpace(req.LeaseKey)
	req.OwnerKey = registrydomain.OwnerScopeKeyFor(req.OwnerNamespace, req.OwnerKind, req.RunID, req.NodeAddr)
	req.LeaseGen = claimLeaseGen(&dom, ctrl, req, verdict, leaseKey,
		beforeHasActive, beforeMaxActive, beforeHasPending, beforeMaxPending)
	return dom, claimOutcomeAfter(ctrl, &dom, req, verdict, leaseKey), resp, nil
}

func claimLeaseGen(dom *RegistryDomain, ctrl RegistryCtrl, req *regtypes.ClaimSlotReq,
	verdict registrydomain.Verdict, leaseKey string,
	beforeHasActive bool, beforeMaxActive string, beforeHasPending bool, beforeMaxPending string) uint64 {
	owner := req.OwnerKey
	if owner == "" || !registrydomain.IsCanonicalLeaseKey(leaseKey) {
		return 0
	}
	prevActive := ctrl.OwnerActiveGen[owner]
	prevPending := ctrl.OwnerPendingGen[owner]
	nextOrd := max(prevActive, prevPending) + 1
	switch verdict {
	case registrydomain.ClaimGranted:
		if beforeHasActive && prevActive > 0 && prevPending == 0 &&
			!registrydomain.LeaseKeySupersedes(leaseKey, beforeMaxActive) {
			return prevActive
		}
		return nextOrd
	case registrydomain.ClaimIdempotent:
		return idempotentLeaseGen(dom, req, prevActive, prevPending, nextOrd, leaseKey)
	case registrydomain.ClaimQueued:
		if beforeHasPending && leaseKey == beforeMaxPending && prevPending > prevActive {
			return prevPending
		}
		return nextOrd
	default:
		return prevActive
	}
}

func idempotentLeaseGen(dom *RegistryDomain, req *regtypes.ClaimSlotReq,
	prevActive, prevPending, nextOrd uint64, leaseKey string) uint64 {
	_, _, afterHasPending, afterMaxPending :=
		registrydomain.OwnerGenerationSnapshotFor(dom, req.OwnerNamespace, req.OwnerKind, req.RunID, req.NodeAddr)
	if afterHasPending && registrydomain.LeaseKeySupersedes(afterMaxPending, leaseKey) {
		return prevActive
	}
	if prevActive > 0 && prevPending == 0 {
		return prevActive
	}
	return nextOrd
}

func claimOutcomeAfter(ctrl RegistryCtrl, dom *RegistryDomain, req *regtypes.ClaimSlotReq,
	verdict registrydomain.Verdict, leaseKey string) ClaimOutcome {
	switch verdict {
	case registrydomain.ClaimGranted:
		return claimGrantedOutcome(ctrl, dom, req, leaseKey)
	case registrydomain.ClaimIdempotent:
		return ClaimIdempotent
	case registrydomain.ClaimQueued:
		return claimQueuedOutcome(ctrl, dom, req, leaseKey)
	case registrydomain.ClaimDrainBlocked:
		return ClaimDrainBlocked
	case registrydomain.ClaimNoFit:
		// A NoQueue short probe that fit nowhere: nothing was queued, nothing was
		// reserved and nothing was written.
		return ClaimNoFit
	default:
		return claimRejectedOutcome(ctrl, dom, req, leaseKey)
	}
}

// claimGrantedOutcome reports whether the domain kept another claim's drain
// reservation alive across this grant. When the surviving reservation no longer
// matches the control projection (a superseded head retargeted it during the
// grant), the new holder and generation are handed to the projection through the
// private DrainHolder* fields so it can be persisted and reminded in the same turn.
func claimGrantedOutcome(ctrl RegistryCtrl, dom *RegistryDomain, req *regtypes.ClaimSlotReq, leaseKey string) ClaimOutcome {
	if dom.ActiveDrain == nil || dom.ActiveDrain.LeaseKey == leaseKey {
		return ClaimGranted
	}
	key, owner, gen := "", "", uint64(0)
	populateDrainProjection(ctrl, dom, &key, &owner, &gen)
	if ctrl.DrainActive && ctrl.DrainHolder == key && ctrl.DrainOwner == owner && ctrl.DrainGen == gen {
		return ClaimGrantedDraining
	}
	req.DrainHolderKey, req.DrainHolderOwner, req.DrainHolderGen = key, owner, gen
	return ClaimGrantedDraining
}

// claimQueuedOutcome reports the actual post-transition drain ownership so the
// control projection mirrors the domain instead of guessing from the verdict.
func claimQueuedOutcome(ctrl RegistryCtrl, dom *RegistryDomain, req *regtypes.ClaimSlotReq, leaseKey string) ClaimOutcome {
	if dom.ActiveDrain == nil {
		return ClaimQueuedNoDrain
	}
	if dom.ActiveDrain.LeaseKey == leaseKey {
		return ClaimQueuedReserved
	}
	if !ctrl.DrainActive || ctrl.DrainHolder != dom.ActiveDrain.LeaseKey {
		populateDrainProjection(ctrl, dom, &req.DrainHolderKey, &req.DrainHolderOwner, &req.DrainHolderGen)
		return ClaimQueuedDrainRetargeted
	}
	return ClaimQueued
}

// claimRejectedOutcome detects a rejection whose reconcile pass cleared or
// retargeted the drain reservation, handing the new holder to the projection
// through the private DrainHolder* fields without touching the caller's LeaseKey.
func claimRejectedOutcome(ctrl RegistryCtrl, dom *RegistryDomain, req *regtypes.ClaimSlotReq, leaseKey string) ClaimOutcome {
	if dom.ActiveDrain == nil {
		if ctrl.DrainActive {
			return ClaimRejectedDrainCleared
		}
		return ClaimRejected
	}
	holder := dom.ActiveDrain.LeaseKey
	if holder == "" || holder == leaseKey || (ctrl.DrainActive && ctrl.DrainHolder == holder) {
		return ClaimRejected
	}
	populateDrainProjection(ctrl, dom, &req.DrainHolderKey, &req.DrainHolderOwner, &req.DrainHolderGen)
	return ClaimRejectedDrainRetargeted
}

func populateDrainProjection(ctrl RegistryCtrl, dom *RegistryDomain, keyOut *string, ownerOut *string, genOut *uint64) {
	if dom == nil || dom.ActiveDrain == nil {
		*keyOut, *ownerOut, *genOut = "", "", 0
		return
	}
	holder := dom.ActiveDrain
	*keyOut = holder.LeaseKey
	dOwner := registrydomain.OwnerScopeKeyFor(holder.OwnerNamespace, holder.OwnerKind, holder.RunID, holder.NodeAddr)
	if dOwner == "" || !registrydomain.IsCanonicalLeaseKey(holder.LeaseKey) {
		*ownerOut = ""
		*genOut = 0
		return
	}
	*ownerOut = dOwner
	active := ctrl.OwnerActiveGen[dOwner]
	pending := ctrl.OwnerPendingGen[dOwner]
	if pending > active {
		*genOut = pending
		return
	}
	*genOut = max(active, pending) + 1
}

func locateReleaseOwner(dom *RegistryDomain, req *regtypes.ReleaseSlotReq) (string, string, string, string) {
	leaseID := strings.TrimSpace(req.LeaseID)
	leaseKey := strings.TrimSpace(req.LeaseKey)
	if leaseID != "" {
		if lease, ok := dom.Leases[leaseID]; ok {
			return lease.OwnerNamespace, lease.OwnerKind, lease.RunID, lease.NodeAddr
		}
	}
	if leaseKey != "" {
		for _, lease := range dom.Leases {
			if lease.LeaseKey == leaseKey {
				return lease.OwnerNamespace, lease.OwnerKind, lease.RunID, lease.NodeAddr
			}
		}
		for _, claim := range dom.PendingQueue {
			if claim.LeaseKey == leaseKey {
				return claim.OwnerNamespace, claim.OwnerKind, claim.RunID, claim.NodeAddr
			}
		}
		if fence, ok := dom.ClaimIssuances[leaseKey]; ok {
			return fence.OwnerNamespace, fence.OwnerKind, fence.RunID, fence.NodeAddr
		}
	}
	return "", "", "", ""
}

// ReleaseSlot frees a placement or gives back the drain reservation.
func (l *RegistryLogic) ReleaseSlot(ctrl RegistryCtrl, dom RegistryDomain, req *regtypes.ReleaseSlotReq) (RegistryDomain, ReleaseOutcome, *regtypes.ReleaseSlotResp, error) {
	var relNamespace, relKind, relRunID, relNodeAddr string
	if req != nil {
		resetReleaseProjection(req)
		relNamespace, relKind, relRunID, relNodeAddr = locateReleaseOwner(&dom, req)
	}
	verdict, resp, err := registrydomain.Release(&dom, l.Policy(), req, l.clock())
	if err != nil {
		return dom, ReleaseAlreadyEmpty, nil, err
	}
	l.stageEvents(&dom)
	owner := registrydomain.OwnerScopeKeyFor(relNamespace, relKind, relRunID, relNodeAddr)
	req.OwnerKey = owner
	hasActive, _, hasPending, _ := registrydomain.OwnerGenerationSnapshotFor(&dom, relNamespace, relKind, relRunID, relNodeAddr)
	if hasActive {
		req.RemainingActiveGen = ctrl.OwnerActiveGen[owner]
	}
	if hasPending {
		req.RemainingPendingGen = ctrl.OwnerPendingGen[owner]
	}
	switch verdict {
	case registrydomain.ReleaseFreed:
		return dom, ReleaseFreed, resp, nil
	case registrydomain.ReleaseReservation:
		if dom.ActiveDrain != nil && dom.ActiveDrain.LeaseKey != strings.TrimSpace(req.LeaseKey) {
			populateDrainProjection(ctrl, &dom, &req.DrainHolderKey, &req.DrainHolderOwner, &req.DrainHolderGen)
			return dom, ReleaseReservationRetargeted, resp, nil
		}
		return dom, ReleaseReservation, resp, nil
	case registrydomain.ReleaseClosed:
		return dom, ReleaseClosed, resp, nil
	default:
		return dom, ReleaseAlreadyEmpty, resp, nil
	}
}

// AdjudicateProbe applies out-of-turn probe verdicts under the nonce fence.
func (l *RegistryLogic) AdjudicateProbe(_ RegistryCtrl, dom RegistryDomain, req *regtypes.ReportProbeResultsReq) (RegistryDomain, ProbeOutcome, *regtypes.ReportProbeResultsResp, error) {
	verdict, resp, err := registrydomain.AdjudicateProbe(&dom, l.Policy(), req, l.clock())
	if err != nil {
		return dom, ProbeStale, nil, err
	}
	l.stageEvents(&dom)
	switch verdict {
	case registrydomain.ProbeHealed:
		return dom, ProbeHealed, resp, nil
	case registrydomain.ProbeFailed:
		return dom, ProbeFailed, resp, nil
	default:
		return dom, ProbeStale, resp, nil
	}
}

// UpdateTaints replaces, unions or subtracts one live worker's taint set.
func (l *RegistryLogic) UpdateTaints(_ RegistryCtrl, dom RegistryDomain, req *regtypes.UpdateTaintsReq) (RegistryDomain, UpdateTaintsOutcome, *regtypes.UpdateTaintsResp, error) {
	verdict, resp, err := registrydomain.UpdateTaints(&dom, l.Policy(), req, l.clock())
	if err != nil {
		// The not-found, DEAD and invalid-input sentinels are domain errors: they
		// surface to the operator unchanged and never advance the projection.
		return dom, TaintsUnchanged, nil, err
	}
	l.stageEvents(&dom)
	switch verdict {
	case registrydomain.TaintsApplied:
		return dom, TaintsApplied, resp, nil
	case registrydomain.TaintsCleared:
		return dom, TaintsCleared, resp, nil
	default:
		return dom, TaintsUnchanged, resp, nil
	}
}

// stageEvents hands the lifecycle events the domain staged during this turn to
// the transient boundary. They are published only after the turn commits, so a
// rejected or failed turn never announces anything.
func (l *RegistryLogic) stageEvents(dom *RegistryDomain) {
	if l == nil || l.effects == nil || dom == nil {
		return
	}
	l.effects.stageWorkerEvents(registrydomain.DrainPendingEvents(dom))
}

// Sweep is the periodic liveness tick: it ages healthy workers into suspicion,
// collects the probe targets the actor dispatches out of turn and expires the
// queue and drain bookkeeping.
func (l *RegistryLogic) Sweep(_ RegistryCtrl, dom RegistryDomain, req LivenessSweepRequest) (RegistryDomain, SweepOutcome, *LivenessSweepAck, error) {
	verdict, hasTargets := registrydomain.Sweep(&dom, l.Policy(), req.Epoch, l.clock())
	l.stageEvents(&dom)
	if verdict == registrydomain.SweepApplied {
		return dom, SweepApplied, &LivenessSweepAck{Swept: true}, nil
	}
	return dom, SweepSkipped, &LivenessSweepAck{Swept: hasTargets}, nil
}

// QueryProjectProcesses renders the operator projection of the registry.
func (l *RegistryLogic) QueryProjectProcesses(_ RegistryCtrl, dom RegistryDomain, req *regtypes.ListProcessesReq) (*regtypes.ListProcessesResp, error) {
	return registrydomain.Project(&dom, l.Policy(), l.clock()), nil
}
