package registry

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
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
		req.ProcessID = strings.TrimSpace(req.ProcessID)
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
	if req != nil {
		req.ProcessID = strings.TrimSpace(req.ProcessID)
	}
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
func (l *RegistryLogic) Suspect(ctrl RegistryCtrl, dom RegistryDomain, req *regtypes.ReportSuspectReq) (RegistryDomain, regtypes.SuspectProjection, *regtypes.ReportSuspectResp, error) {
	proj, resp, err := registrydomain.SuspectWithProjection(&dom, controlSnapshot(ctrl), req, l.clock())
	if err != nil {
		return dom, regtypes.SuspectProjection{Outcome: regtypes.SuspectIgnored}, nil, err
	}
	l.stageEvents(&dom)
	return dom, proj, resp, nil
}

// controlSnapshot captures the pre-transition control projection the pure
// domain needs to derive owner generations and drain ownership.
func controlSnapshot(ctrl RegistryCtrl) regtypes.ControlSnapshot {
	return regtypes.ControlSnapshot{
		OwnerActiveGen:  maps.Clone(ctrl.OwnerActiveGen),
		OwnerPendingGen: maps.Clone(ctrl.OwnerPendingGen),
		DrainActive:     ctrl.DrainActive,
		DrainHolder:     ctrl.DrainHolder,
		DrainOwner:      ctrl.DrainOwner,
		DrainGen:        ctrl.DrainGen,
		DrainEpoch:      ctrl.DrainEpoch,
	}
}

// ClaimSlot places one slot lease, queueing the claim when it cannot be placed.
// The pure domain returns the typed control projection directly; the generated
// actor applies it to Ctrl without hidden request fields.
func (l *RegistryLogic) ClaimSlot(ctrl RegistryCtrl, dom RegistryDomain, req *regtypes.ClaimSlotReq) (RegistryDomain, regtypes.ClaimProjection, *regtypes.ClaimSlotResp, error) {
	proj, resp, err := registrydomain.ClaimSlotWithProjection(&dom, controlSnapshot(ctrl), l.Policy(), req, l.clock())
	if err != nil {
		return dom, regtypes.NewClaimRejectedProjection(), nil, err
	}
	if resp != nil && resp.Granted {
		req.LeaseKey = resp.LeaseKey
		proj.WorkerID = resp.ProcessID
	}
	l.stageEvents(&dom)
	return dom, proj, resp, nil
}

// ReleaseSlot frees a placement or gives back the drain reservation.
func (l *RegistryLogic) ReleaseSlot(ctrl RegistryCtrl, dom RegistryDomain, req *regtypes.ReleaseSlotReq) (RegistryDomain, regtypes.ReleaseProjection, *regtypes.ReleaseSlotResp, error) {
	proj, resp, err := registrydomain.ReleaseSlotWithProjection(&dom, controlSnapshot(ctrl), l.Policy(), req, l.clock())
	if err != nil {
		return dom, regtypes.ReleaseProjection{Outcome: regtypes.ReleaseAlreadyEmpty}, nil, err
	}
	l.stageEvents(&dom)
	return dom, proj, resp, nil
}

// ArchiveShutdownWorker returns a typed verdict to the generated RPC.
func (l *RegistryLogic) ArchiveShutdownWorker(ctrl RegistryCtrl, dom RegistryDomain, req *regtypes.ArchiveShutdownWorkerReq) (RegistryDomain, regtypes.ArchiveProjection, *regtypes.ArchiveShutdownWorkerResp, error) {
	proj, resp, err := registrydomain.ArchiveShutdownWorker(&dom, l.Policy(), req, l.clock())
	if err == nil {
		req.ProcessID = resp.ProcessID
		if proj.DrainCleared {
			dom.DrainEpoch = ctrl.DrainEpoch + 1
		}
	}
	return dom, proj, resp, err
}

// AdjudicateProbe applies out-of-turn probe verdicts under the nonce fence.
func (l *RegistryLogic) AdjudicateProbe(ctrl RegistryCtrl, dom RegistryDomain, req *regtypes.ReportProbeResultsReq) (RegistryDomain, regtypes.ProbeProjection, *regtypes.ReportProbeResultsResp, error) {
	proj, resp, err := registrydomain.AdjudicateProbeWithProjection(&dom, controlSnapshot(ctrl), l.Policy(), req, l.clock())
	if err != nil {
		return dom, regtypes.ProbeProjection{Outcome: regtypes.ProbeStale}, nil, err
	}
	l.stageEvents(&dom)
	return dom, proj, resp, nil
}

// UpdateTaints replaces, unions or subtracts one live worker's taint set.
func (l *RegistryLogic) UpdateTaints(ctrl RegistryCtrl, dom RegistryDomain, req *regtypes.UpdateTaintsReq) (RegistryDomain, regtypes.UpdateTaintsProjection, *regtypes.UpdateTaintsResp, error) {
	proj, resp, err := registrydomain.UpdateTaintsWithProjection(&dom, controlSnapshot(ctrl), l.Policy(), req, l.clock())
	if err != nil {
		// The not-found, DEAD and invalid-input sentinels are domain errors: they
		// surface to the operator unchanged and never advance the projection.
		return dom, regtypes.UpdateTaintsProjection{Outcome: regtypes.TaintsUnchanged}, nil, err
	}
	req.ProcessID = resp.ProcessID
	l.stageEvents(&dom)
	return dom, proj, resp, nil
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
func (l *RegistryLogic) Sweep(ctrl RegistryCtrl, dom RegistryDomain, req LivenessSweepRequest) (RegistryDomain, regtypes.SweepProjection, *LivenessSweepAck, error) {
	proj, hasTargets := registrydomain.SweepWithProjection(&dom, controlSnapshot(ctrl), l.Policy(), req.Epoch, l.clock())
	l.stageEvents(&dom)
	if proj.Outcome == regtypes.SweepSkipped {
		return dom, proj, &LivenessSweepAck{Swept: hasTargets}, nil
	}
	return dom, proj, &LivenessSweepAck{Swept: true}, nil
}

// QueryProjectProcesses renders the operator projection of the registry.
func (l *RegistryLogic) QueryProjectProcesses(_ RegistryCtrl, dom RegistryDomain, req *regtypes.ListProcessesReq) (*regtypes.ListProcessesResp, error) {
	return registrydomain.Project(&dom, l.Policy(), l.clock()), nil
}

// VerifyDomainParity confirms the generated control projection is in lockstep
// with the pure domain state that produced it. It runs after every transition
// alongside CheckInvariants so projection drift is caught at the transition
// that introduced it instead of surfacing as scheduler misbehaviour later.
func (l *RegistryLogic) VerifyDomainParity(ctrl RegistryCtrl, dom RegistryDomain) error {
	return verifyDomainParity(ctrl, dom, false)
}

// VerifyDomainParityLegacyUpgrade is the explicit one-shot migration boundary
// for persisted actor envelopes written before owner-generation and drain-epoch
// metadata existed. Normal transitions always use strict VerifyDomainParity.
func VerifyDomainParityLegacyUpgrade(ctrl RegistryCtrl, dom RegistryDomain) error {
	return verifyDomainParity(ctrl, dom, true)
}

// UpgradeLegacyRegistryControl normalizes a persisted legacy envelope once on
// load. It is a no-op for current-format state; if strict parity already passes
// it returns nil. When only legacy tolerance accepts the state, the missing
// owner-generation entries are reconstructed from the domain records so every
// subsequent save is held to strict parity.
func (l *RegistryLogic) UpgradeLegacyRegistryControl(ctrl *RegistryCtrl, dom *RegistryDomain) error {
	if ctrl == nil || dom == nil {
		return nil
	}
	repairLegacyClaimWorkers(ctrl, dom)
	if err := l.VerifyDomainParity(*ctrl, *dom); err == nil {
		return nil
	}
	if !legacyParityCompatible(*ctrl, *dom) {
		return nil
	}
	if ctrl.OwnerActiveGen == nil {
		ctrl.OwnerActiveGen = make(map[string]uint64)
	}
	if ctrl.OwnerPendingGen == nil {
		ctrl.OwnerPendingGen = make(map[string]uint64)
	}
	ensureOwnerGeneration(ctrl, *dom, true)
	ensureOwnerGeneration(ctrl, *dom, false)
	return nil
}

// Before shutdown archiving, ClaimWorker recorded the first ready worker.
// Rebuild stale ownership from the persisted leases before evaluating an
// archive, or a sibling claim could appear to belong to the departing worker.
func repairLegacyClaimWorkers(ctrl *RegistryCtrl, dom *RegistryDomain) {
	for key, worker := range ctrl.ClaimWorker {
		id, ok := dom.LeaseKeys[key]
		lease, live := dom.Leases[id]
		if !ok || !live {
			delete(ctrl.ClaimWorker, key)
			delete(ctrl.ClaimHeld, key)
		} else if worker != lease.ProcessID {
			ctrl.ClaimWorker[key] = lease.ProcessID
		}
	}
}

func legacyParityCompatible(ctrl RegistryCtrl, dom RegistryDomain) bool {
	return VerifyDomainParityLegacyUpgrade(ctrl, dom) == nil
}

func ensureOwnerGeneration(ctrl *RegistryCtrl, dom RegistryDomain, active bool) {
	expected := make(map[string]struct{})
	if active {
		for _, lease := range dom.Leases {
			owner := registrydomain.OwnerScopeKeyFor(lease.OwnerNamespace, lease.OwnerKind, lease.RunID, lease.NodeAddr)
			if owner != "" && registrydomain.IsCanonicalLeaseKey(lease.LeaseKey) {
				expected[owner] = struct{}{}
			}
		}
		for _, fence := range dom.ClaimIssuances {
			if fence.RetiredAt.IsZero() || !fence.ReleasedAt.IsZero() {
				continue
			}
			owner := registrydomain.OwnerScopeKeyFor(fence.OwnerNamespace, fence.OwnerKind, fence.RunID, fence.NodeAddr)
			if owner != "" {
				expected[owner] = struct{}{}
			}
		}
		for owner := range expected {
			if ctrl.OwnerActiveGen[owner] == 0 {
				ctrl.OwnerActiveGen[owner] = 1
			}
		}
		return
	}
	for _, claim := range dom.PendingQueue {
		owner := registrydomain.OwnerScopeKeyFor(claim.OwnerNamespace, claim.OwnerKind, claim.RunID, claim.NodeAddr)
		if owner != "" && registrydomain.IsCanonicalLeaseKey(claim.LeaseKey) {
			expected[owner] = struct{}{}
		}
	}
	for owner := range expected {
		if ctrl.OwnerPendingGen[owner] == 0 {
			ctrl.OwnerPendingGen[owner] = ctrl.OwnerActiveGen[owner] + 1
		}
	}
}

func verifyDomainParity(ctrl RegistryCtrl, dom RegistryDomain, legacy bool) error {
	if err := verifyDrainParity(ctrl, dom, legacy); err != nil {
		return err
	}
	if err := verifyOwnerActiveParity(ctrl, dom, legacy); err != nil {
		return err
	}
	return verifyOwnerPendingParity(ctrl, dom, legacy)
}

func verifyDrainParity(ctrl RegistryCtrl, dom RegistryDomain, legacy bool) error {
	drain := dom.ActiveDrain
	if drain == nil {
		if ctrl.DrainActive || ctrl.DrainPhase != "IDLE" || ctrl.DrainHolder != "none" ||
			ctrl.DrainOwner != "none" || ctrl.DrainGen != 0 {
			return fmt.Errorf("ProcessRegistryActor: domain parity: control drain %+v is stale for nil domain ActiveDrain",
				drainControlView(ctrl))
		}
		if !legacy && ctrl.DrainEpoch != dom.DrainEpoch {
			return fmt.Errorf("ProcessRegistryActor: domain parity: control DrainEpoch %d disagrees with domain DrainEpoch %d",
				ctrl.DrainEpoch, dom.DrainEpoch)
		}
		return nil
	}
	if !ctrl.DrainActive || ctrl.DrainPhase != "RESERVED" || ctrl.DrainHolder != drain.LeaseKey {
		return fmt.Errorf("ProcessRegistryActor: domain parity: control drain %+v disagrees with domain ActiveDrain lease %q",
			drainControlView(ctrl), drain.LeaseKey)
	}
	if !legacy && ctrl.DrainEpoch != dom.DrainEpoch {
		return fmt.Errorf("ProcessRegistryActor: domain parity: control DrainEpoch %d disagrees with domain DrainEpoch %d",
			ctrl.DrainEpoch, dom.DrainEpoch)
	}
	expectedOwner := registrydomain.OwnerScopeKeyFor(drain.OwnerNamespace, drain.OwnerKind, drain.RunID, drain.NodeAddr)
	if !registrydomain.IsCanonicalLeaseKey(drain.LeaseKey) || expectedOwner == "" {
		if ctrl.DrainOwner != "none" || ctrl.DrainGen != 0 {
			return fmt.Errorf("ProcessRegistryActor: domain parity: control drain owner/gen (%q,%d) must be (none,0) for noncanonical/unscoped ActiveDrain",
				ctrl.DrainOwner, ctrl.DrainGen)
		}
		return nil
	}
	if ctrl.DrainOwner != expectedOwner {
		return fmt.Errorf("ProcessRegistryActor: domain parity: control DrainOwner %q disagrees with domain ActiveDrain owner %q",
			ctrl.DrainOwner, expectedOwner)
	}
	if legacy && drain.Generation == 0 {
		if ctrl.DrainGen == 0 || ctrl.DrainGen <= ctrl.OwnerActiveGen[expectedOwner] ||
			ctrl.DrainGen < ctrl.OwnerPendingGen[expectedOwner] {
			return fmt.Errorf("ProcessRegistryActor: domain parity: DrainGen %d is not ahead of owner %q generations (active=%d pending=%d)",
				ctrl.DrainGen, expectedOwner, ctrl.OwnerActiveGen[expectedOwner], ctrl.OwnerPendingGen[expectedOwner])
		}
		return nil
	}
	if ctrl.DrainGen != drain.Generation {
		return fmt.Errorf("ProcessRegistryActor: domain parity: control DrainGen %d disagrees with domain ActiveDrain Generation %d",
			ctrl.DrainGen, drain.Generation)
	}
	return nil
}

type drainView struct {
	DrainPhase  string
	DrainActive bool
	DrainHolder string
	DrainOwner  string
	DrainGen    uint64
}

func drainControlView(ctrl RegistryCtrl) drainView {
	return drainView{
		DrainPhase:  ctrl.DrainPhase,
		DrainActive: ctrl.DrainActive,
		DrainHolder: ctrl.DrainHolder,
		DrainOwner:  ctrl.DrainOwner,
		DrainGen:    ctrl.DrainGen,
	}
}

func verifyOwnerActiveParity(ctrl RegistryCtrl, dom RegistryDomain, legacy bool) error {
	expected := make(map[string]struct{})
	for _, lease := range dom.Leases {
		owner := registrydomain.OwnerScopeKeyFor(lease.OwnerNamespace, lease.OwnerKind, lease.RunID, lease.NodeAddr)
		if owner == "" || !registrydomain.IsCanonicalLeaseKey(lease.LeaseKey) {
			continue
		}
		expected[owner] = struct{}{}
	}
	// A retired lease keeps its wakeup fence in ClaimIssuances until the owner
	// releases it, so the control projection legitimately retains OwnerActiveGen
	// for the retiring owner in the meantime.
	for _, fence := range dom.ClaimIssuances {
		if fence.RetiredAt.IsZero() || !fence.ReleasedAt.IsZero() {
			continue
		}
		owner := registrydomain.OwnerScopeKeyFor(fence.OwnerNamespace, fence.OwnerKind, fence.RunID, fence.NodeAddr)
		if owner == "" {
			continue
		}
		expected[owner] = struct{}{}
	}
	return verifyOwnerGenMap("OwnerActiveGen", ctrl.OwnerActiveGen, expected, legacy)
}

func verifyOwnerPendingParity(ctrl RegistryCtrl, dom RegistryDomain, legacy bool) error {
	expected := make(map[string]struct{})
	for _, claim := range dom.PendingQueue {
		owner := registrydomain.OwnerScopeKeyFor(claim.OwnerNamespace, claim.OwnerKind, claim.RunID, claim.NodeAddr)
		if owner == "" || !registrydomain.IsCanonicalLeaseKey(claim.LeaseKey) {
			continue
		}
		expected[owner] = struct{}{}
	}
	return verifyOwnerGenMap("OwnerPendingGen", ctrl.OwnerPendingGen, expected, legacy)
}

func verifyOwnerGenMap(name string, got map[string]uint64, expected map[string]struct{}, legacy bool) error {
	for _, owner := range slices.Sorted(maps.Keys(got)) {
		gen := got[owner]
		if owner == "" || gen == 0 {
			return fmt.Errorf("ProcessRegistryActor: domain parity: %s has invalid entry %q=%d", name, owner, gen)
		}
		if _, ok := expected[owner]; !ok {
			return fmt.Errorf("ProcessRegistryActor: domain parity: %s leaked owner %q with no matching domain record", name, owner)
		}
	}
	for _, owner := range slices.Sorted(maps.Keys(expected)) {
		gen, ok := got[owner]
		if !ok {
			if legacy {
				continue
			}
			return fmt.Errorf("ProcessRegistryActor: domain parity: %s is missing owner %q with matching domain record", name, owner)
		}
		if gen == 0 {
			return fmt.Errorf("ProcessRegistryActor: domain parity: %s has zero generation for owner %q", name, owner)
		}
	}
	return nil
}

// projectWorkerBatch completes the single-worker model projection for batch
// sweeps and probe reports, including simultaneous crashes and archives.
// Registration can also supply initial taints without an UpdateTaints turn.
func projectWorkerBatch(_ context.Context, env *actorrt.PersistedEnvelope[RegistryCtrl, RegistryDomain]) error {
	ctrl, dom := &env.Control, &env.Domain
	// Generated turns already own a clone of each control map. Update those
	// maps in place and rebuild both ordered sets once if membership changed.
	changed := false
	for pid := range ctrl.WorkerStatus {
		if _, present := dom.Processes[pid]; !present {
			delete(ctrl.WorkerStatus, pid)
			delete(ctrl.WorkerSlots, pid)
			delete(ctrl.WorkerMaxSlots, pid)
			delete(ctrl.WorkerTainted, pid)
			delete(ctrl.WorkerShuttingDown, pid)
			changed = true
		}
	}
	for pid := range ctrl.ProbeNonce {
		if _, present := dom.Processes[pid]; !present {
			delete(ctrl.ProbeNonce, pid)
		}
	}
	for pid, proc := range dom.Processes {
		projectWorkerTaints(ctrl, pid, proc)
		if ctrl.WorkerStatus[pid] != string(proc.Status) {
			if ctrl.WorkerStatus == nil {
				ctrl.WorkerStatus = make(map[string]string, len(dom.Processes))
			}
			ctrl.WorkerStatus[pid] = string(proc.Status)
			changed = true
		}
		if ctrl.WorkerSlots[pid] != proc.ActiveSlots {
			if ctrl.WorkerSlots == nil {
				ctrl.WorkerSlots = make(map[string]int)
			}
			ctrl.WorkerSlots[pid] = proc.ActiveSlots
		}
	}
	if changed {
		rebuildWorkerSets(ctrl)
	}
	for key, pid := range ctrl.ClaimWorker {
		if dom.Processes[pid].Status == regtypes.StatusDead {
			delete(ctrl.ClaimWorker, key)
			delete(ctrl.ClaimHeld, key)
		}
	}
	return nil
}

func rebuildWorkerSets(ctrl *RegistryCtrl) {
	ctrl.ReadyWorkers = ctrl.ReadyWorkers[:0]
	ctrl.SuspectWorkers = ctrl.SuspectWorkers[:0]
	for pid, status := range ctrl.WorkerStatus {
		switch regtypes.ProcessStatus(status) {
		case regtypes.StatusHealthy:
			ctrl.ReadyWorkers = append(ctrl.ReadyWorkers, pid)
		case regtypes.StatusSuspect:
			ctrl.SuspectWorkers = append(ctrl.SuspectWorkers, pid)
		}
	}
	slices.Sort(ctrl.ReadyWorkers)
	slices.Sort(ctrl.SuspectWorkers)
}

func projectWorkerTaints(ctrl *RegistryCtrl, pid string, proc regtypes.ProcessRecord) {
	if len(proc.Taints) != 0 {
		if ctrl.WorkerTainted == nil {
			ctrl.WorkerTainted = make(map[string]bool)
		}
		ctrl.WorkerTainted[pid] = true
	} else {
		delete(ctrl.WorkerTainted, pid)
	}
	if proc.Status != regtypes.StatusDead && slices.Contains(proc.Taints, regtypes.TaintShuttingDown) {
		if ctrl.WorkerShuttingDown == nil {
			ctrl.WorkerShuttingDown = make(map[string]bool)
		}
		ctrl.WorkerShuttingDown[pid] = true
	} else {
		delete(ctrl.WorkerShuttingDown, pid)
	}
}
