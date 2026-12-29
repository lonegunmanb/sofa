package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/google/uuid"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/devicehealth"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
)

const registryStateKey = "process_registry_v1"

type persistedRegistryState struct {
	Processes    map[string]ProcessRecord `json:"processes,omitempty"`
	Leases       map[string]SlotLease     `json:"leases,omitempty"`
	LeaseKeys    map[string]string        `json:"lease_keys,omitempty"`
	PendingQueue []PendingClaim           `json:"pending_queue,omitempty"`
	// ClosedClaims is the bounded closure fence shared with the generated actor's domain.
	// A replay of one of these keys is rejected without allocating a slot until ClosedClaimTTL
	// collects the tombstone.
	ClosedClaims map[string]time.Time `json:"closed_claims,omitempty"`
	// ClaimIssuances is the immutable first-admission timing fence. It survives both lease
	// release and tombstone collection, so a replay that omits IssuedAt cannot mint a fresh
	// deadline. It is bounded independently of the tombstone lifecycle.
	ClaimIssuances     map[string]ClaimIssuanceFence `json:"claim_issuances,omitempty"`
	ClaimIssuanceOrder []string                      `json:"claim_issuance_order,omitempty"`
	ActiveDrain        *DrainReservation             `json:"active_drain,omitempty"`
	// PendingDeadAcks is the durable FIFO of unacknowledged OnWorkerDead deliveries. It is written
	// in the same saveState as the DEAD transition and lease purge, so a crash can never lose it.
	PendingDeadAcks []PendingDeadNotice `json:"pending_dead_acks,omitempty"`
	// EmergencyStop mirrors the control-plane E-Stop latch for worker heartbeats.
	EmergencyStop           bool   `json:"emergency_stop,omitempty"`
	EmergencyStopReason     string `json:"emergency_stop_reason,omitempty"`
	EmergencyStopGeneration uint64 `json:"emergency_stop_generation,omitempty"`
}

func (s persistedRegistryState) clone() persistedRegistryState {
	return persistedRegistryState{
		Processes:               maps.Clone(s.Processes),
		Leases:                  maps.Clone(s.Leases),
		LeaseKeys:               maps.Clone(s.LeaseKeys),
		PendingQueue:            clonePendingQueue(s.PendingQueue),
		ClosedClaims:            maps.Clone(s.ClosedClaims),
		ClaimIssuances:          maps.Clone(s.ClaimIssuances),
		ClaimIssuanceOrder:      slices.Clone(s.ClaimIssuanceOrder),
		ActiveDrain:             cloneDrainReservation(s.ActiveDrain),
		PendingDeadAcks:         slices.Clone(s.PendingDeadAcks),
		EmergencyStop:           s.EmergencyStop,
		EmergencyStopReason:     s.EmergencyStopReason,
		EmergencyStopGeneration: s.EmergencyStopGeneration,
	}
}

func (s *persistedRegistryState) ensureMaps() {
	if s.Processes == nil {
		s.Processes = make(map[string]ProcessRecord)
	}
	if s.Leases == nil {
		s.Leases = make(map[string]SlotLease)
	}
	if s.LeaseKeys == nil {
		s.LeaseKeys = make(map[string]string)
	}
	if s.ClosedClaims == nil {
		s.ClosedClaims = make(map[string]time.Time)
	}
	if s.ClaimIssuances == nil {
		s.ClaimIssuances = make(map[string]ClaimIssuanceFence)
	}
}

// Options configures ProcessRegistryActor timeouts, clocks, and Dapr boundaries.
type Options struct {
	ClientProvider    func() daprclient.Client
	Prober            Prober
	DeadNotifier      DeadNotifier
	ReminderScheduler ReminderScheduler
	Clock             func() time.Time
	// Now overrides Clock for scheduler bookkeeping (pending queue, drain reservations, DEAD
	// retention). Tests inject it for deterministic placement.
	Now func() time.Time
	// RelayPublisher, when non-nil, routes dead notices through the durable PendingDeadAcks
	// outbox instead of the legacy fire-and-forget Dapr notifier.
	RelayPublisher relay.Publisher
	// ProbeDispatcher, when non-nil, receives SUSPECT snapshots after the actor mutex is released.
	// Implementations MUST return promptly and run their pings off-turn.
	ProbeDispatcher func([]ProbeTargetSnapshot)
	// SchedulerAlg selects the wontonsched placement strategy. Empty falls back to
	// DefaultSchedulerAlg (spread); unknown values are normalized instead of failing.
	SchedulerAlg      wontonsched.ScoringStrategy
	HeartbeatInterval time.Duration
	SuspectTimeout    time.Duration
	ProbeInterval     time.Duration
	DeadThreshold     int
	PingTimeout       time.Duration
	ReminderName      string
}

// ProcessRegistryActor tracks worker liveness across HEALTHY -> SUSPECT -> DEAD and
// allocates least-load execution slots with lease-key idempotency.
type ProcessRegistryActor struct {
	actor.ServerImplBaseCtx

	mu                sync.Mutex
	clientProvider    func() daprclient.Client
	prober            Prober
	deadNotifier      DeadNotifier
	reminderScheduler ReminderScheduler
	relayPublisher    relay.Publisher
	probeDispatcher   func([]ProbeTargetSnapshot)
	clock             func() time.Time
	nowFn             func() time.Time
	schedulerAlg      wontonsched.ScoringStrategy
	heartbeatInterval time.Duration
	suspectTimeout    time.Duration
	probeInterval     time.Duration
	deadThreshold     int
	pingTimeout       time.Duration
	reminderName      string
	reminderEnsured   bool
}

// NewProcessRegistryActor constructs a ProcessRegistryActor with defaults and optional test overrides.
func NewProcessRegistryActor(opts Options) *ProcessRegistryActor {
	hb, suspect, probe, deadThresh := resolveLivenessOptions(opts)
	pingTimeout := opts.PingTimeout
	if pingTimeout <= 0 {
		pingTimeout = 2 * time.Second
		if probe > 0 && probe < pingTimeout {
			pingTimeout = probe
		}
	}
	clock := opts.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	reminderName := strings.TrimSpace(opts.ReminderName)
	if reminderName == "" {
		reminderName = DefaultReminderName
	}

	a := &ProcessRegistryActor{
		clientProvider:    opts.ClientProvider,
		prober:            opts.Prober,
		deadNotifier:      opts.DeadNotifier,
		reminderScheduler: opts.ReminderScheduler,
		relayPublisher:    opts.RelayPublisher,
		probeDispatcher:   opts.ProbeDispatcher,
		clock:             clock,
		nowFn:             opts.Now,
		schedulerAlg:      normalizeSchedulerAlg(opts.SchedulerAlg),
		heartbeatInterval: hb,
		suspectTimeout:    suspect,
		probeInterval:     probe,
		deadThreshold:     deadThresh,
		pingTimeout:       pingTimeout,
		reminderName:      reminderName,
	}
	if a.prober == nil && opts.ClientProvider != nil {
		a.prober = &daprProber{clientProvider: opts.ClientProvider}
	}
	if a.deadNotifier == nil && opts.ClientProvider != nil {
		a.deadNotifier = &daprDeadNotifier{clientProvider: opts.ClientProvider}
	}
	if a.reminderScheduler == nil && opts.ClientProvider != nil {
		a.reminderScheduler = &daprReminderScheduler{clientProvider: opts.ClientProvider}
	}
	return a
}

// Type implements actor.ServerContext.
func (a *ProcessRegistryActor) Type() string {
	return ActorType
}

// now returns the scheduler clock, preferring the explicit Now hook for testability.
func (a *ProcessRegistryActor) now() time.Time {
	if a.nowFn != nil {
		return a.nowFn()
	}
	return a.clock()
}

// SetStateManager binds state persistence to daprhost.NewActorStateManager when clientProvider
// supplies a Dapr client, while preserving direct StateManagerContext injection in Tier 1 unit tests.
func (a *ProcessRegistryActor) SetStateManager(sm actor.StateManagerContext) {
	if a.clientProvider != nil {
		if c := a.clientProvider(); c != nil {
			if bound := daprhost.NewActorStateManager(a.Type(), a.ID(), c); bound != nil {
				a.ServerImplBaseCtx.SetStateManager(bound)
				return
			}
		}
	}
	a.ServerImplBaseCtx.SetStateManager(sm)
}

// RegisterProcess registers a healthy worker process and ensures the liveness sweep reminder is active.
func (a *ProcessRegistryActor) RegisterProcess(ctx context.Context, req *RegisterProcessReq) (*RegisterProcessResp, error) {
	processID, appID, maxConc, arch, err := validateRegisterProcess(req)
	if err != nil {
		return nil, err
	}

	a.mu.Lock()
	state, err := a.loadState(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	state.ensureMaps()
	pruneDeadRecords(&state, a.now())

	if err := a.upsertRegisteredProcess(&state, req, processID, appID, maxConc, arch); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if err := a.saveState(ctx, state); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	needReminder := !a.reminderEnsured && a.reminderScheduler != nil
	actorID := a.effectiveActorID()
	a.mu.Unlock()

	if needReminder {
		if err := a.reminderScheduler.EnsureProbeReminder(ctx, ActorType, actorID, a.reminderName, a.probeInterval, a.probeInterval); err != nil {
			return nil, fmt.Errorf("registry: register liveness reminder: %w", err)
		}
		a.mu.Lock()
		a.reminderEnsured = true
		a.mu.Unlock()
	}

	return &RegisterProcessResp{
		Registered:          true,
		Status:              StatusHealthy,
		HeartbeatIntervalMs: a.heartbeatInterval.Milliseconds(),
	}, nil
}

func validateRegisterProcess(req *RegisterProcessReq) (processID, appID string, maxConc int, arch string, err error) {
	if req == nil {
		return "", "", 0, "", errors.New("registry: register request is nil")
	}
	processID = strings.TrimSpace(req.ProcessID)
	appID = strings.TrimSpace(req.AppID)
	if processID == "" {
		return "", "", 0, "", errors.New("registry: process_id is required")
	}
	if appID == "" {
		return "", "", 0, "", errors.New("registry: app_id is required")
	}
	maxConc = EffectiveMaxConcurrency(req.MaxConcurrency)
	return processID, appID, maxConc, strings.TrimSpace(req.Arch), nil
}

func (a *ProcessRegistryActor) upsertRegisteredProcess(
	state *persistedRegistryState,
	req *RegisterProcessReq,
	processID, appID string,
	maxConc int,
	arch string,
) error {
	var allowedSources []string
	for _, token := range req.AllowedExecutorSources {
		trimmed := strings.TrimSpace(token)
		if trimmed == "" {
			continue
		}
		normalized, err := model.NormalizePluginSource(trimmed)
		if err != nil {
			return fmt.Errorf("registry: invalid allowed executor sources: %w", err)
		}
		allowedSources = append(allowedSources, normalized)
	}
	sort.Strings(allowedSources)
	allowedSources = slices.Compact(allowedSources)
	if existing, ok := state.Processes[processID]; ok {
		if existing.Status == StatusDead {
			return fmt.Errorf("registry: process_id %q is DEAD and cannot be re-registered; rotate process_id", processID)
		}
		existing.AppID = appID
		existing.MaxConcurrency = maxConc
		if arch != "" {
			existing.Arch = arch
		}
		existing.TotalMilliCPU = req.TotalMilliCPU
		existing.AllocatableMilliCPU = req.AllocatableMilliCPU
		existing.TotalMemoryBytes = req.TotalMemoryBytes
		existing.AllocatableMemoryBytes = req.AllocatableMemoryBytes
		existing.Attributes = cloneAttributes(req.Attributes)
		existing.Devices = devicehealth.Clone(req.Devices)
		existing.AllowHostSandbox = req.AllowHostSandbox
		existing.SupportedExecutors = normalizeSupportedExecutors(req.SupportedExecutors)
		existing.AllowedExecutorSources = allowedSources
		existing.Status = StatusHealthy
		existing.LastHeartbeatAt = a.clock()
		existing.ConsecutiveFailures = 0
		existing.LastProbeError = ""
		state.Processes[processID] = existing
		return nil
	}
	now := a.clock()
	state.Processes[processID] = ProcessRecord{
		ProcessID:              processID,
		AppID:                  appID,
		MaxConcurrency:         maxConc,
		Arch:                   arch,
		TotalMilliCPU:          req.TotalMilliCPU,
		AllocatableMilliCPU:    req.AllocatableMilliCPU,
		TotalMemoryBytes:       req.TotalMemoryBytes,
		AllocatableMemoryBytes: req.AllocatableMemoryBytes,
		Attributes:             cloneAttributes(req.Attributes),
		Devices:                devicehealth.Clone(req.Devices),
		AllowHostSandbox:       req.AllowHostSandbox,
		SupportedExecutors:     normalizeSupportedExecutors(req.SupportedExecutors),
		AllowedExecutorSources: allowedSources,
		Status:                 StatusHealthy,
		RegisteredAt:           now,
		LastHeartbeatAt:        now,
	}
	return nil
}

// Heartbeat refreshes a worker's liveness timestamp or forces self-fencing when unknown or DEAD.
func (a *ProcessRegistryActor) Heartbeat(ctx context.Context, req *HeartbeatReq) (*HeartbeatResp, error) {
	if req == nil {
		return nil, errors.New("registry: heartbeat request is nil")
	}
	processID := strings.TrimSpace(req.ProcessID)
	if processID == "" {
		return nil, errors.New("registry: process_id is required")
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadState(ctx)
	if err != nil {
		return nil, err
	}
	proc, exists := state.Processes[processID]
	if !exists || proc.Status == StatusDead {
		return &HeartbeatResp{
			Status:                  StatusDead,
			FenceRequired:           true,
			EmergencyStop:           state.EmergencyStop,
			EmergencyStopReason:     state.EmergencyStopReason,
			EmergencyStopGeneration: state.EmergencyStopGeneration,
		}, nil
	}

	proc.Status = StatusHealthy
	proc.LastHeartbeatAt = a.clock()
	proc.ConsecutiveFailures = 0
	proc.LastProbeError = ""
	// Invalidate any probe still in flight: a late result for the previous generation must never
	// demote a worker that has just proven liveness.
	proc.ProbeDispatchedAt = time.Time{}
	proc.ProbeNonce++
	// Device health is merged in place: absent groups/instances keep their cached health, and
	// an unhealthy card never revokes a lease or marks the process DEAD.
	proc.Devices = mergeDeviceHealth(proc.Devices, req.Devices)
	state.Processes[processID] = proc

	if err := a.saveState(ctx, state); err != nil {
		return nil, err
	}
	return &HeartbeatResp{
		Status:                  StatusHealthy,
		FenceRequired:           false,
		EmergencyStop:           state.EmergencyStop,
		EmergencyStopReason:     state.EmergencyStopReason,
		EmergencyStopGeneration: state.EmergencyStopGeneration,
	}, nil
}

// SetEmergencyStop persists the control-plane E-Stop latch for heartbeat propagation.
func (a *ProcessRegistryActor) SetEmergencyStop(ctx context.Context, req *SetEmergencyStopReq) (*SetEmergencyStopResp, error) {
	if req == nil {
		return nil, errors.New("registry: SetEmergencyStop request is nil")
	}
	state, err := a.loadState(ctx)
	if err != nil {
		return nil, err
	}
	if req.Generation < state.EmergencyStopGeneration {
		return &SetEmergencyStopResp{
			Enabled:    state.EmergencyStop,
			Reason:     state.EmergencyStopReason,
			Generation: state.EmergencyStopGeneration,
			Stale:      true,
		}, nil
	}
	state.EmergencyStop = req.Enabled
	state.EmergencyStopReason = strings.TrimSpace(req.Reason)
	if req.Generation > state.EmergencyStopGeneration {
		state.EmergencyStopGeneration = req.Generation
	}
	if err := a.saveState(ctx, state); err != nil {
		return nil, err
	}
	return &SetEmergencyStopResp{
		Enabled:    state.EmergencyStop,
		Reason:     state.EmergencyStopReason,
		Generation: state.EmergencyStopGeneration,
	}, nil
}

// ReportSuspect transitions a HEALTHY worker to SUSPECT after a dispatch failure without purging active leases.
func (a *ProcessRegistryActor) ReportSuspect(ctx context.Context, req *ReportSuspectReq) (*ReportSuspectResp, error) {
	if req == nil {
		return nil, errors.New("registry: report suspect request is nil")
	}
	processID := strings.TrimSpace(req.ProcessID)
	if processID == "" {
		return nil, errors.New("registry: process_id is required")
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadState(ctx)
	if err != nil {
		return nil, err
	}
	state.ensureMaps()
	proc, exists := state.Processes[processID]
	if !exists {
		return &ReportSuspectResp{Status: StatusDead}, nil
	}
	changed := clearDrainFor(&state, "", processID)
	if proc.Status == StatusHealthy {
		proc.Status = StatusSuspect
		if reason := strings.TrimSpace(req.Reason); reason != "" {
			proc.LastProbeError = reason
		}
		state.Processes[processID] = proc
		changed = true
	}
	if changed {
		if err := a.saveState(ctx, state); err != nil {
			return nil, err
		}
	}
	return &ReportSuspectResp{Status: proc.Status}, nil
}

// ClaimSlot idempotently returns an existing valid lease for LeaseKey or places the claim on
// the best-scoring worker across the eight-dimension funnel. When nothing fits, the claim joins
// the FIFO pending queue and the response reports the rejection funnel plus a retry hint.
func (a *ProcessRegistryActor) ClaimSlot(ctx context.Context, req *ClaimSlotReq) (*ClaimSlotResp, error) {
	leaseKey, ownerType, ownerID, requiredArch, err := validateClaimSlot(req)
	if err != nil {
		return nil, err
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadState(ctx)
	if err != nil {
		return nil, err
	}
	state.ensureMaps()
	if state.EmergencyStop {
		return &ClaimSlotResp{
			Granted:  false,
			LeaseKey: leaseKey,
			Reason:   "global emergency stop active",
		}, nil
	}

	now := a.now()
	if closedAt, closed := state.ClosedClaims[leaseKey]; closed && now.Sub(closedAt) <= ClosedClaimTTL {
		return closedClaimResponse(leaseKey, closedAt), nil
	}
	pruneClosedClaims(&state, now)

	if resp, handled, err := a.reuseExistingLeaseLocked(ctx, &state, leaseKey, req, now); handled {
		return resp, err
	}
	issuedAt, deadline, legacy, reason := firstAdmissionTiming(&state, req, leaseKey, now)
	if reason != "" {
		// A stale first admission is a pure rejection: nothing is pruned, queued or saved.
		return &ClaimSlotResp{Granted: false, LeaseKey: leaseKey, Reason: reason}, nil
	}

	pruneDeadRecords(&state, now)
	a.prunePendingClaims(&state, now)

	milliCPU, memoryBytes := resolveDemand(req.MilliCPU, req.MemoryBytes)
	outcome := a.rankCandidates(&state, req, milliCPU, memoryBytes, requiredArch)
	if outcome.found {
		if !rememberClaimIssuance(&state, leaseKey, issuedAt, deadline, legacy, now) {
			return claimEvidenceSaturatedResponse(leaseKey), nil
		}
		return a.persistGrantedLeaseLocked(ctx, &state, req, leaseKey, ownerType, ownerID, now,
			milliCPU, memoryBytes, issuedAt, deadline, outcome)
	}

	if !rememberClaimIssuance(&state, leaseKey, issuedAt, deadline, legacy, now) {
		return claimEvidenceSaturatedResponse(leaseKey), nil
	}
	_, reason = a.queuePendingClaimLocked(&state, req, leaseKey, milliCPU, memoryBytes,
		issuedAt, deadline, now, outcome)
	if err := a.saveState(ctx, state); err != nil {
		return nil, err
	}
	return &ClaimSlotResp{
		Granted:         false,
		LeaseKey:        leaseKey,
		RunID:           req.RunID,
		NodeAddr:        req.NodeAddr,
		MilliCPU:        milliCPU,
		MemoryBytes:     memoryBytes,
		Pending:         true,
		RetryAfter:      DefaultClaimRetryInterval,
		Rejections:      outcome.rejections,
		PendingQueueLen: len(state.PendingQueue),
		Reason:          reason,
	}, nil
}

// claimEvidenceSaturatedResponse refuses a new first admission while the bounded
// issuance/closure evidence cache is full of still-relevant entries. Evicting one could
// resurrect a retired acquisition after its tombstone is collected.
func claimEvidenceSaturatedResponse(leaseKey string) *ClaimSlotResp {
	return &ClaimSlotResp{
		Granted:  false,
		LeaseKey: leaseKey,
		Reason:   "registry: claim issuance evidence cache is saturated with live closures; retry after the GC sweep",
	}
}

// closedClaimResponse rejects a replay of a ClaimKey whose closure tombstone is still live.
func closedClaimResponse(leaseKey string, closedAt time.Time) *ClaimSlotResp {
	return &ClaimSlotResp{
		Granted:  false,
		LeaseKey: leaseKey,
		Reason: fmt.Sprintf("claim key closed at %s; retries are rejected until the tombstone expires",
			closedAt.UTC().Format(time.RFC3339)),
	}
}

// firstAdmissionTiming resolves the immutable first-issuance window of a claim. A queued
// claim keeps the timing it was admitted with and is never expired by the passage of time.
// A previously seen key reuses its fence even after the closure tombstone was collected, so
// a zero-IssuedAt retry cannot launder a fresh deadline. A stranger whose own deadline has
// already passed is rejected before any housekeeping or durable write.
func firstAdmissionTiming(state *persistedRegistryState, req *ClaimSlotReq, leaseKey string, now time.Time) (time.Time, time.Time, bool, string) {
	if pending := pendingClaimByKey(state, leaseKey); pending != nil && !pending.IssuedAt.IsZero() && !pending.Deadline.IsZero() {
		legacy := false
		if fence, ok := state.ClaimIssuances[leaseKey]; ok {
			legacy = fence.LegacyIssuedAt
		}
		return pending.IssuedAt, pending.Deadline, legacy, ""
	}
	fence, fenced := state.ClaimIssuances[leaseKey]
	issuedAt := req.IssuedAt
	if fenced {
		issuedAt = fence.IssuedAt
	}
	if fenced && !fence.ReleasedAt.IsZero() {
		return issuedAt, fence.Deadline, fence.LegacyIssuedAt, fmt.Sprintf("registry: claim key was closed at %s and can never be re-admitted",
			fence.ReleasedAt.UTC().Format(time.RFC3339))
	}
	legacy := false
	if issuedAt.IsZero() {
		// Keep the existing zero-IssuedAt request format working while making its replay evidence
		// permanent: unlike a caller timestamp, it cannot be revalidated after collection.
		issuedAt = now
		legacy = true
	}
	if issuedAt.After(now.Add(MaxClockSkew)) {
		return issuedAt, time.Time{}, legacy, fmt.Sprintf("registry: claim issued_at %s is beyond the %s clock skew window",
			issuedAt.UTC().Format(time.RFC3339), MaxClockSkew)
	}
	deadline := fence.Deadline
	if !fenced || deadline.IsZero() {
		deadline = issuedAt.Add(MaxClaimLifetime)
	}
	if now.After(deadline.Add(MaxClockSkew)) {
		return issuedAt, deadline, legacy, fmt.Sprintf("registry: claim deadline %s exceeded for a previously unknown claim key",
			deadline.UTC().Format(time.RFC3339))
	}
	return issuedAt, deadline, legacy, ""
}

// rememberClaimIssuance stores the immutable first-admission timing once. It never evicts a
// still-relevant entry; when the cache is full the caller refuses the new first admission and
// the sweep later collects evidence that has outlived its retention window.
func rememberClaimIssuance(state *persistedRegistryState, leaseKey string, issuedAt, deadline time.Time, legacy bool, now time.Time) bool {
	if leaseKey == "" || issuedAt.IsZero() || deadline.IsZero() {
		return true
	}
	if _, exists := state.ClaimIssuances[leaseKey]; exists {
		return true
	}
	if claimIssuanceFull(state, now, legacy) {
		return false
	}
	state.ClaimIssuances[leaseKey] = ClaimIssuanceFence{
		IssuedAt: issuedAt, Deadline: deadline, LegacyIssuedAt: legacy,
	}
	state.ClaimIssuanceOrder = append(state.ClaimIssuanceOrder, leaseKey)
	return true
}

func claimIssuanceLegacy(state *persistedRegistryState, leaseKey string) bool {
	fence, ok := state.ClaimIssuances[leaseKey]
	return ok && fence.LegacyIssuedAt
}

func claimIssuanceFull(state *persistedRegistryState, now time.Time, legacy bool) bool {
	relevant, legacyCount := 0, 0
	for _, fence := range state.ClaimIssuances {
		if fence.LegacyIssuedAt {
			if claimIssuanceRelevant(fence, now) {
				legacyCount++
			}
			continue
		}
		if claimIssuanceRelevant(fence, now) {
			relevant++
		}
	}
	if legacy {
		return legacyCount >= MaxLegacyIssuanceFences
	}
	return relevant >= MaxClaimIssuanceFences
}

func claimIssuanceRelevant(fence ClaimIssuanceFence, now time.Time) bool {
	if fence.LegacyIssuedAt {
		return true
	}
	if !fence.ReleasedAt.IsZero() {
		return now.Sub(fence.ReleasedAt) <= ClaimIssuanceRetention
	}
	if fence.Deadline.IsZero() {
		return false
	}
	return !now.After(fence.Deadline.Add(MaxClockSkew + ClosedClaimSafetyMargin))
}

func pruneClaimIssuances(state *persistedRegistryState, now time.Time) bool {
	if len(state.ClaimIssuances) == 0 {
		return false
	}
	changed := false
	for key, fence := range state.ClaimIssuances {
		if claimIssuanceRelevant(fence, now) {
			continue
		}
		delete(state.ClaimIssuances, key)
		changed = true
	}
	if !changed {
		return false
	}
	kept := state.ClaimIssuanceOrder[:0]
	for _, key := range state.ClaimIssuanceOrder {
		if _, ok := state.ClaimIssuances[key]; ok {
			kept = append(kept, key)
		}
	}
	state.ClaimIssuanceOrder = kept
	return true
}

// pruneClosedClaims collects tombstones older than ClosedClaimTTL. It reports whether the
// ledger changed so a sweep-only prune is still persisted.
func pruneClosedClaims(state *persistedRegistryState, now time.Time) bool {
	if len(state.ClosedClaims) == 0 {
		return false
	}
	changed := false
	for key, closedAt := range state.ClosedClaims {
		if now.Sub(closedAt) > ClosedClaimTTL {
			delete(state.ClosedClaims, key)
			changed = true
		}
	}
	return changed
}

// closeClaim records the monotonic closure tombstone of one ClaimKey and the durable
// release witness that outlives it, so an early-closed key cannot be re-admitted as a
// stranger once the bounded tombstone is collected. That release-only fence is permanently
// retained and is intentionally outside MaxLegacyIssuanceFences, which bounds zero-IssuedAt
// first admissions: evicting it would reopen a post-collection regrant for the same key.
func closeClaim(state *persistedRegistryState, leaseKey string, now time.Time) {
	if leaseKey == "" {
		return
	}
	state.ensureMaps()
	state.ClosedClaims[leaseKey] = now
	fence, ok := state.ClaimIssuances[leaseKey]
	if !ok {
		fence = ClaimIssuanceFence{
			IssuedAt: now, Deadline: now.Add(MaxClaimLifetime), LegacyIssuedAt: true,
		}
		state.ClaimIssuanceOrder = append(state.ClaimIssuanceOrder, leaseKey)
	}
	fence.ReleasedAt = now
	state.ClaimIssuances[leaseKey] = fence
}

func validateClaimSlot(req *ClaimSlotReq) (leaseKey, ownerType, ownerID, requiredArch string, err error) {
	if req == nil {
		return "", "", "", "", errors.New("registry: claim slot request is nil")
	}
	leaseKey = strings.TrimSpace(req.LeaseKey)
	if leaseKey == "" {
		return "", "", "", "", errors.New("registry: lease_key is required")
	}
	ownerType = strings.TrimSpace(req.OwnerActorType)
	ownerID = strings.TrimSpace(req.OwnerActorID)
	if ownerType == "" || ownerID == "" {
		return "", "", "", "", errors.New("registry: owner_actor_type and owner_actor_id are required")
	}
	return leaseKey, ownerType, ownerID, strings.TrimSpace(req.RequiredArch), nil
}

// reuseExistingLeaseLocked returns an existing live-owner lease for the same LeaseKey. The
// handled flag reports whether the caller has its answer (including the fail-closed host
// capability denial) and must not allocate a fresh slot.
func (a *ProcessRegistryActor) reuseExistingLeaseLocked(
	ctx context.Context,
	state *persistedRegistryState,
	leaseKey string,
	req *ClaimSlotReq,
	now time.Time,
) (*ClaimSlotResp, bool, error) {
	existingLeaseID, ok := state.LeaseKeys[leaseKey]
	if !ok {
		return nil, false, nil
	}
	existingLease, found := state.Leases[existingLeaseID]
	if !found {
		delete(state.LeaseKeys, leaseKey)
		return nil, false, nil
	}
	proc, procOK := state.Processes[existingLease.ProcessID]
	if !procOK || proc.Status == StatusDead {
		// Stale lease referencing a DEAD or missing worker: clean it up before fresh allocation.
		a.removeLeaseLocked(state, existingLeaseID)
		return nil, false, nil
	}
	// Reuse must satisfy the SAME capability predicate as fresh allocation, otherwise a lease
	// granted before the capability was withdrawn would silently hand a host task back to a
	// worker that no longer opted in (INV-3).
	if req.RequireHostSandbox && !proc.AllowHostSandbox {
		// Fail closed WITHOUT touching the lease: unlike a DEAD owner, this worker may still be
		// executing the task, so releasing or transferring the slot would risk double execution.
		// The caller keeps retrying and the lease frees through the normal release/outcome flow.
		return &ClaimSlotResp{
			Granted: false,
			Reason:  hostSandboxClaimDeniedReason,
		}, true, nil
	}
	if !supportsExecutorCapability(proc, strings.TrimSpace(req.Executor), strings.TrimSpace(req.ExecutorSource)) {
		// Fail closed for the same reason: a worker that withdrew the requested executor must not
		// silently keep serving a lease granted before the capability was withdrawn.
		return &ClaimSlotResp{
			Granted: false,
			Reason:  "worker no longer advertises the requested executor",
		}, true, nil
	}
	_ = rememberClaimIssuance(state, existingLease.LeaseKey, existingLease.ClaimIssuedAt, existingLease.ClaimDeadline,
		claimIssuanceLegacy(state, existingLease.LeaseKey), now)
	clearDrainFor(state, existingLease.LeaseKey, "")
	if err := a.saveState(ctx, *state); err != nil {
		return nil, true, err
	}
	return leaseResponse(existingLease, 0), true, nil
}

func (a *ProcessRegistryActor) persistGrantedLeaseLocked(
	ctx context.Context,
	state *persistedRegistryState,
	req *ClaimSlotReq,
	leaseKey, ownerType, ownerID string,
	now time.Time,
	milliCPU int64,
	memoryBytes uint64,
	issuedAt, deadline time.Time,
	outcome placementOutcome,
) (*ClaimSlotResp, error) {
	lease := SlotLease{
		LeaseID:          uuid.NewString(),
		LeaseKey:         leaseKey,
		ProcessID:        outcome.process.ProcessID,
		AppID:            outcome.process.AppID,
		OwnerActorType:   ownerType,
		OwnerActorID:     ownerID,
		RunID:            req.RunID,
		NodeAddr:         req.NodeAddr,
		MilliCPU:         milliCPU,
		MemoryBytes:      memoryBytes,
		DeviceIDs:        cloneStrings(outcome.deviceIDs),
		AllocatedDevices: allocatedDevicesForLease(outcome.process.Devices, outcome.deviceIDs),
		ClaimIssuedAt:    issuedAt,
		ClaimDeadline:    deadline,
		AcquiredAt:       now,
	}
	selected := outcome.process
	selected.ActiveSlots++
	state.Processes[selected.ProcessID] = selected
	state.Leases[lease.LeaseID] = lease
	state.LeaseKeys[lease.LeaseKey] = lease.LeaseID
	_ = rememberClaimIssuance(state, lease.LeaseKey, issuedAt, deadline, claimIssuanceLegacy(state, leaseKey), now)
	removePendingClaim(state, leaseKey)
	clearDrainFor(state, leaseKey, "")

	if err := a.saveState(ctx, *state); err != nil {
		return nil, err
	}
	return leaseResponse(lease, 0), nil
}

func (a *ProcessRegistryActor) queuePendingClaimLocked(
	state *persistedRegistryState,
	req *ClaimSlotReq,
	leaseKey string,
	milliCPU int64,
	memoryBytes uint64,
	issuedAt, deadline time.Time,
	now time.Time,
	outcome placementOutcome,
) (*PendingClaim, string) {
	claim := upsertPendingClaim(state, req, milliCPU, memoryBytes, issuedAt, deadline, now, outcome.rejections)
	a.ensureDrainReservation(state, a.drainEligibleClaim(state), now)

	reason := "queued: no fit (" + outcome.rejections.Summary() + ")"
	if req.RequireHostSandbox && outcome.rejections.HostDisabled > 0 && !hasHostCapableWorker(state.Processes) {
		// Keep the operator-facing remedy for the pure capability-miss case; the funnel summary
		// would otherwise blame capacity that is not the actual blocker.
		reason = hostSandboxClaimDeniedReason + "; " + outcome.rejections.Summary()
	} else if _, satisfiable := a.findDrainTarget(state, claim); !satisfiable {
		reason = "insufficient cluster capacity: " + reason
	}
	return claim, reason
}

// leaseResponse renders a granted claim from its persisted lease.
func leaseResponse(lease SlotLease, pendingQueueLen int) *ClaimSlotResp {
	return &ClaimSlotResp{
		Granted:          true,
		LeaseID:          lease.LeaseID,
		LeaseKey:         lease.LeaseKey,
		ProcessID:        lease.ProcessID,
		AppID:            lease.AppID,
		RunID:            lease.RunID,
		NodeAddr:         lease.NodeAddr,
		MilliCPU:         lease.MilliCPU,
		MemoryBytes:      lease.MemoryBytes,
		DeviceIDs:        cloneStrings(lease.DeviceIDs),
		AllocatedDevices: slices.Clone(lease.AllocatedDevices),
		PendingQueueLen:  pendingQueueLen,
	}
}

func allocatedDevicesForLease(groups []wontonsched.NodeDeviceGroup, deviceIDs []string) []model.AllocatedDevice {
	if len(deviceIDs) == 0 {
		return nil
	}
	byID := make(map[string]model.AllocatedDevice, len(deviceIDs))
	for _, g := range groups {
		for _, inst := range g.Instances {
			byID[inst.ID] = model.AllocatedDevice{
				Vendor: g.Vendor,
				Type:   g.Type,
				ID:     inst.ID,
			}
		}
	}
	out := make([]model.AllocatedDevice, 0, len(deviceIDs))
	for _, id := range deviceIDs {
		if dev, ok := byID[id]; ok {
			out = append(out, dev)
		} else {
			out = append(out, model.AllocatedDevice{ID: id})
		}
	}
	return out
}

func hasHostCapableWorker(processes map[string]ProcessRecord) bool {
	for _, proc := range processes {
		if proc.Status == StatusHealthy && proc.AllowHostSandbox {
			return true
		}
	}
	return false
}

func cloneStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// ReleaseSlot idempotently releases an active slot lease by LeaseID or LeaseKey. Every
// release path writes the ClosedClaims tombstone; a legitimate retry after an explicit
// StartNode rejection must use a fresh ClaimKey with a new ClaimSeq.
func (a *ProcessRegistryActor) ReleaseSlot(ctx context.Context, req *ReleaseSlotReq) (*ReleaseSlotResp, error) {
	if req == nil {
		return nil, errors.New("registry: release slot request is nil")
	}
	leaseID := strings.TrimSpace(req.LeaseID)
	leaseKey := strings.TrimSpace(req.LeaseKey)
	if leaseID == "" && leaseKey == "" {
		return nil, errors.New("registry: lease_id or lease_key is required")
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadState(ctx)
	if err != nil {
		return nil, err
	}
	state.ensureMaps()
	now := a.now()

	if leaseID == "" {
		leaseID = state.LeaseKeys[leaseKey]
	}
	if leaseID == "" {
		return a.releaseWithoutLeaseLocked(ctx, &state, leaseKey, now)
	}
	released, exists := state.Leases[leaseID]
	if !exists {
		// A stale LeaseID must not tombstone a key whose live lease it does not name.
		if leaseKey != "" {
			if _, live := state.LeaseKeys[leaseKey]; live {
				return nil, ErrLeaseIDMismatch
			}
		}
		return a.releaseWithoutLeaseLocked(ctx, &state, leaseKey, now)
	}
	if leaseKey != "" && released.LeaseKey != leaseKey {
		return nil, ErrLeaseIDMismatch
	}

	a.removeLeaseLocked(&state, leaseID)
	closeClaim(&state, released.LeaseKey, now)
	if err := a.saveState(ctx, state); err != nil {
		return nil, err
	}
	return &ReleaseSlotResp{Released: true}, nil
}

// releaseWithoutLeaseLocked handles the queued-cancellation and third closure paths. Both
// tombstone the canonical ClaimKey, which fences a late retransmission whose lease was
// already lost or whose tombstone was already collected.
func (a *ProcessRegistryActor) releaseWithoutLeaseLocked(
	ctx context.Context,
	state *persistedRegistryState,
	leaseKey string,
	now time.Time,
) (*ReleaseSlotResp, error) {
	if leaseKey == "" {
		return &ReleaseSlotResp{Released: false}, nil
	}
	if pendingClaimExists(state, leaseKey) {
		// A caller may cancel a still-queued claim before it is granted: drop its queue entry
		// and any head-of-line reservation it owns so it can never wedge the cluster.
		removePendingClaim(state, leaseKey)
		clearDrainFor(state, leaseKey, "")
		a.ensureDrainReservation(state, a.drainEligibleClaim(state), now)
		closeClaim(state, leaseKey, now)
		if err := a.saveState(ctx, *state); err != nil {
			return nil, err
		}
		return &ReleaseSlotResp{Released: true}, nil
	}
	closeClaim(state, leaseKey, now)
	if err := a.saveState(ctx, *state); err != nil {
		return nil, err
	}
	return &ReleaseSlotResp{Released: false}, nil
}

// ListProcesses returns sorted snapshots of all registered worker processes and active leases.
func (a *ProcessRegistryActor) ListProcesses(ctx context.Context, _ *ListProcessesReq) (*ListProcessesResp, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadState(ctx)
	if err != nil {
		return nil, err
	}
	state.ensureMaps()
	now := a.now()
	// Reconcile restored state: a snapshot loaded from the store may still carry expired or
	// over-cap DEAD records and stale queue entries, so the observability read must reconcile
	// them exactly like the sweep does and persist the result.
	changed := pruneDeadRecords(&state, now)
	pendingBefore, drainBefore := len(state.PendingQueue), state.ActiveDrain != nil
	a.prunePendingClaims(&state, now)
	if len(state.PendingQueue) != pendingBefore || (state.ActiveDrain != nil) != drainBefore {
		changed = true
	}
	if pruneClosedClaims(&state, now) {
		changed = true
	}
	if pruneClaimIssuances(&state, now) {
		changed = true
	}
	if changed {
		if err := a.saveState(ctx, state); err != nil {
			return nil, err
		}
	}

	procs := make([]ProcessRecord, 0, len(state.Processes))
	for _, p := range state.Processes {
		p.Attributes = cloneAttributes(p.Attributes)
		p.Devices = devicehealth.Clone(p.Devices)
		procs = append(procs, p)
	}
	sort.Slice(procs, func(i, j int) bool {
		return procs[i].ProcessID < procs[j].ProcessID
	})

	leases := make([]SlotLease, 0, len(state.Leases))
	for _, l := range state.Leases {
		leases = append(leases, l)
	}
	sort.Slice(leases, func(i, j int) bool {
		return leases[i].LeaseID < leases[j].LeaseID
	})

	pending := clonePendingQueue(state.PendingQueue)
	sort.SliceStable(pending, func(i, j int) bool {
		if !pending[i].RequestedAt.Equal(pending[j].RequestedAt) {
			return pending[i].RequestedAt.Before(pending[j].RequestedAt)
		}
		return pending[i].LeaseKey < pending[j].LeaseKey
	})

	return &ListProcessesResp{
		Processes:    procs,
		Leases:       leases,
		PendingQueue: pending,
		ActiveDrain:  cloneDrainReservation(state.ActiveDrain),
	}, nil
}

// probeTarget captures one SUSPECT process snapshot for an out-of-turn or synchronous probe.
type probeTarget struct {
	processID           string
	appID               string
	snapshotHeartbeated time.Time
}

// probeOutcome binds a synchronous probe result to its snapshot.
type probeOutcome struct {
	target probeTarget
	err    error
}

// ReminderCall executes periodic liveness sweeps:
//  1. HEALTHY workers whose heartbeat elapsed >= SuspectTimeout transition to SUSPECT.
//  2. SUSPECT workers are probed. With an injected ProbeDispatcher the probe runs out of turn and
//     results come back through ReportProbeResults; otherwise the legacy synchronous prober loop is
//     preserved verbatim.
//  3. Probe success restores HEALTHY; DeadThreshold consecutive failures transition to DEAD and
//     purge all active leases.
//  4. Every sweep is the at-least-once fallback re-publisher for unacknowledged PendingDeadAcks.
func (a *ProcessRegistryActor) ReminderCall(_ string, _ []byte, _ string, _ string) {
	ctx := context.Background()

	a.mu.Lock()
	state, err := a.loadState(ctx)
	if err != nil {
		a.mu.Unlock()
		return
	}
	state.ensureMaps()

	now := a.clock()
	// Prune BEFORE status marking so a record that becomes DEAD in this same sweep can never be
	// evicted by the retention pass it just triggered. The result seeds the dirty flag: a
	// prune-only sweep (nothing to probe, no transition) must still be persisted, otherwise the
	// eviction is silently discarded on the next load.
	changed := pruneDeadRecords(&state, now)
	targets, snapshots, sweepChanged := a.sweepSuspectsLocked(&state, now)
	if sweepChanged {
		changed = true
	}
	if a.prunePendingClaimsForSweepLocked(&state, now) {
		changed = true
	}
	if pruneClosedClaims(&state, now) {
		changed = true
	}
	if pruneClaimIssuances(&state, now) {
		changed = true
	}
	if changed {
		_ = a.saveState(ctx, state)
	}
	prober := a.prober
	notifier := a.deadNotifier
	pendingDead := len(state.PendingDeadAcks)
	asyncProbe := a.probeDispatcher != nil
	dispatcher := a.probeDispatcher
	a.mu.Unlock()

	// The periodic sweep doubles as the fallback re-publisher for durable dead notices.
	if a.relayPublisher != nil && pendingDead > 0 {
		a.publishPendingDeadAcksAsync(ctx)
	}

	if asyncProbe {
		a.dispatchAsyncProbes(snapshots, dispatcher)
		return
	}
	if len(targets) == 0 || prober == nil {
		return
	}

	outcomes := a.runSyncProbes(ctx, prober, targets)
	notices := a.applyProbeOutcomes(ctx, outcomes)

	if a.relayPublisher != nil {
		if len(notices) > 0 {
			a.publishPendingDeadAcksAsync(ctx)
		}
		return
	}
	notifyDeadTargets(ctx, notifier, notices)
}

func (a *ProcessRegistryActor) sweepSuspectsLocked(
	state *persistedRegistryState,
	now time.Time,
) (targets []probeTarget, snapshots []ProbeTargetSnapshot, changed bool) {
	asyncProbe := a.probeDispatcher != nil
	grace := a.probeInFlightGrace()
	for pid, proc := range state.Processes {
		if proc.Status == StatusHealthy && now.Sub(proc.LastHeartbeatAt) >= a.suspectTimeout {
			proc.Status = StatusSuspect
			state.Processes[pid] = proc
			// A reservation is only justified while its target is HEALTHY: clear it on every
			// transition that leaves HEALTHY so a later probe recovery cannot revive a stale drain.
			clearDrainFor(state, "", pid)
			changed = true
		}
		if proc.Status != StatusSuspect {
			continue
		}
		if asyncProbe {
			// Skip a probe that is still in flight: the previous Ping has not yet exceeded its own
			// timeout plus a grace margin, so re-dispatching would only create overlapping results.
			if !proc.ProbeDispatchedAt.IsZero() && now.Sub(proc.ProbeDispatchedAt) < grace {
				continue
			}
			proc.ProbeNonce++
			proc.ProbeDispatchedAt = now
			state.Processes[pid] = proc
			changed = true
			snapshots = append(snapshots, ProbeTargetSnapshot{
				ProcessID:           proc.ProcessID,
				AppID:               proc.AppID,
				ProbeNonce:          proc.ProbeNonce,
				SnapshotHeartbeated: proc.LastHeartbeatAt,
			})
			continue
		}
		targets = append(targets, probeTarget{
			processID:           proc.ProcessID,
			appID:               proc.AppID,
			snapshotHeartbeated: proc.LastHeartbeatAt,
		})
	}
	return targets, snapshots, changed
}

// prunePendingClaimsForSweepLocked is the authoritative expiry tick for queue entries and their
// reservation. It reports whether the queue or the drain reservation changed.
func (a *ProcessRegistryActor) prunePendingClaimsForSweepLocked(state *persistedRegistryState, now time.Time) bool {
	pendingBefore, drainBefore := len(state.PendingQueue), state.ActiveDrain != nil
	a.prunePendingClaims(state, now)
	return len(state.PendingQueue) != pendingBefore || (state.ActiveDrain != nil) != drainBefore
}

func (a *ProcessRegistryActor) dispatchAsyncProbes(snapshots []ProbeTargetSnapshot, dispatcher func([]ProbeTargetSnapshot)) {
	if len(snapshots) == 0 {
		return
	}
	// Call the dispatcher AFTER releasing the mutex so the network Ping never holds the
	// cluster-wide singleton turn lock. Implementations must return promptly.
	sort.Slice(snapshots, func(i, j int) bool {
		return snapshots[i].ProcessID < snapshots[j].ProcessID
	})
	dispatcher(snapshots)
}

func (a *ProcessRegistryActor) runSyncProbes(ctx context.Context, prober Prober, targets []probeTarget) []probeOutcome {
	sort.Slice(targets, func(i, j int) bool {
		return targets[i].processID < targets[j].processID
	})
	outcomes := make([]probeOutcome, 0, len(targets))
	for _, tgt := range targets {
		pCtx, cancel := context.WithTimeout(ctx, a.pingTimeout)
		pErr := prober.Ping(pCtx, tgt.appID, tgt.processID)
		cancel()
		outcomes = append(outcomes, probeOutcome{target: tgt, err: pErr})
	}
	return outcomes
}

func (a *ProcessRegistryActor) applyProbeOutcomes(ctx context.Context, outcomes []probeOutcome) []deadNoticeTarget {
	a.mu.Lock()
	defer a.mu.Unlock()
	state, err := a.loadState(ctx)
	if err != nil {
		return nil
	}
	state.ensureMaps()

	probeTime := a.clock()
	stateMutated := false
	var notices []deadNoticeTarget

	for _, out := range outcomes {
		mutated, _, deadNotices := a.applyProbeOutcomeLocked(
			&state,
			out.target.processID,
			out.target.snapshotHeartbeated,
			0,
			false,
			out.err == nil,
			errorText(out.err),
			probeTime,
		)
		if mutated {
			stateMutated = true
		}
		notices = append(notices, deadNotices...)
	}
	if a.relayPublisher != nil && len(notices) > 0 {
		for _, notice := range notices {
			appendPendingDeadAckLocked(&state, notice, a.clock())
		}
		stateMutated = true
	}

	if stateMutated {
		_ = a.saveState(ctx, state)
	}
	return notices
}

// deadNoticeTarget binds one OnWorkerDead payload to its owning actor.
type deadNoticeTarget struct {
	OwnerActorType string
	OwnerActorID   string
	Notice         WorkerDeadNotification
}

// errorText renders a probe error, tolerating a nil error (healthy probe).
func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// probeInFlightGrace bounds how long a dispatched probe may run before the next sweep is allowed
// to dispatch an overlapping one.
func (a *ProcessRegistryActor) probeInFlightGrace() time.Duration {
	if a.pingTimeout <= 0 {
		return 5 * time.Second
	}
	return a.pingTimeout + 2*time.Second
}

// applyProbeOutcomeLocked applies one probe outcome to a SUSPECT record. It enforces the heartbeat
// freshness fence and, when requireNonce is set, the one-shot ProbeNonce fence. It returns whether
// state changed, whether the process became DEAD, and the purged-lease notices (if any).
func (a *ProcessRegistryActor) applyProbeOutcomeLocked(
	state *persistedRegistryState,
	processID string,
	snapshotHeartbeated time.Time,
	probeNonce uint64,
	requireNonce bool,
	healthy bool,
	probeErrMsg string,
	probeTime time.Time,
) (bool, bool, []deadNoticeTarget) {
	proc, ok := state.Processes[processID]
	if !ok || proc.Status != StatusSuspect {
		return false, false, nil
	}
	// Fence 1: a fresh heartbeat arrived while the probe was in flight.
	if proc.LastHeartbeatAt.After(snapshotHeartbeated) {
		return false, false, nil
	}
	if requireNonce {
		// Fence 2: the nonce must be exactly the one currently in flight and not yet consumed.
		if probeNonce == 0 || probeNonce != proc.ProbeNonce || proc.ProbeDispatchedAt.IsZero() {
			return false, false, nil
		}
		// Consume the in-flight marker so a retransmitted report can never match again.
		proc.ProbeDispatchedAt = time.Time{}
	}

	if healthy {
		proc.Status = StatusHealthy
		proc.ConsecutiveFailures = 0
		proc.LastProbeError = ""
		if probeTime.After(proc.LastHeartbeatAt) {
			proc.LastHeartbeatAt = probeTime
		}
		state.Processes[processID] = proc
		return true, false, nil
	}

	proc.ConsecutiveFailures++
	proc.LastProbeError = probeErrMsg
	if proc.ConsecutiveFailures >= a.deadThreshold {
		proc.Status = StatusDead
		proc.ActiveSlots = 0
		deadAt := probeTime
		proc.DeadAt = &deadAt
		state.Processes[processID] = proc
		clearDrainFor(state, "", processID)

		reason := fmt.Sprintf("probe threshold exceeded (%d): %s", a.deadThreshold, probeErrMsg)
		purged := purgeProcessLeasesLocked(state, processID)
		notices := make([]deadNoticeTarget, 0, len(purged))
		for _, lease := range purged {
			notices = append(notices, deadNoticeTarget{
				OwnerActorType: lease.OwnerActorType,
				OwnerActorID:   lease.OwnerActorID,
				Notice: WorkerDeadNotification{
					LeaseID:   lease.LeaseID,
					LeaseKey:  lease.LeaseKey,
					ProcessID: lease.ProcessID,
					AppID:     lease.AppID,
					Reason:    reason,
				},
			})
		}
		return true, true, notices
	}

	proc.Status = StatusSuspect
	state.Processes[processID] = proc
	return true, false, nil
}

// ReportProbeResults applies out-of-turn probe outcomes behind the freshness and nonce fences.
func (a *ProcessRegistryActor) ReportProbeResults(ctx context.Context, req *ReportProbeResultsReq) (*ReportProbeResultsResp, error) {
	if req == nil {
		return nil, errors.New("registry: report probe results request is nil")
	}

	a.mu.Lock()
	state, err := a.loadState(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	state.ensureMaps()

	probeTime := a.clock()
	stateMutated := false
	deadProcesses := 0
	var notices []deadNoticeTarget

	for _, item := range req.Results {
		mutated, becameDead, deadNotices := a.applyProbeOutcomeLocked(
			&state,
			item.ProcessID,
			item.SnapshotHeartbeated,
			item.ProbeNonce,
			true,
			item.Healthy,
			item.ErrorMessage,
			probeTime,
		)
		if mutated {
			stateMutated = true
		}
		if becameDead {
			deadProcesses++
		}
		notices = append(notices, deadNotices...)
	}

	relayMode := a.relayPublisher != nil
	if relayMode && len(notices) > 0 {
		for _, notice := range notices {
			appendPendingDeadAckLocked(&state, notice, a.clock())
		}
		stateMutated = true
	}
	if stateMutated {
		if err := a.saveState(ctx, state); err != nil {
			a.mu.Unlock()
			return nil, err
		}
	}
	notifier := a.deadNotifier
	a.mu.Unlock()

	if relayMode {
		if len(notices) > 0 {
			a.publishPendingDeadAcksAsync(ctx)
		}
	} else {
		notifyDeadTargets(ctx, notifier, notices)
	}

	return &ReportProbeResultsResp{DeadProcesses: deadProcesses}, nil
}

// AckOutbox settles one previously published dead notice on the registry sender.
func (a *ProcessRegistryActor) AckOutbox(ctx context.Context, req *protocol.AckOutboxReq) (*protocol.AckOutboxResp, error) {
	if req == nil {
		return nil, errors.New("registry: ack outbox request is nil")
	}
	directive := protocol.LookupOutboxTransition(protocol.BoundaryRegistryToOwner, protocol.OutboxPendingAck, req.Verdict)

	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadState(ctx)
	if err != nil {
		return nil, err
	}
	cleared := false
	if directive.ClearOutboxItem {
		cleared = removePendingDeadAckLocked(&state, req.MessageID)
		if cleared {
			if err := a.saveState(ctx, state); err != nil {
				return nil, err
			}
		}
	}
	return &protocol.AckOutboxResp{
		Cleared: cleared,
		Empty:   len(state.PendingDeadAcks) == 0,
	}, nil
}

// publishPendingDeadAcksAsync publishes only the outbox head. A publish failure leaves the item for
// the next periodic ReminderCall, giving at-least-once delivery without blocking the actor turn.
func (a *ProcessRegistryActor) publishPendingDeadAcksAsync(ctx context.Context) {
	publisher := a.relayPublisher
	if publisher == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	a.mu.Lock()
	state, err := a.loadState(ctx)
	if err != nil || len(state.PendingDeadAcks) == 0 {
		a.mu.Unlock()
		return
	}
	head := state.PendingDeadAcks[0]
	senderActorID := a.effectiveActorID()
	a.mu.Unlock()

	payload, err := json.Marshal(head.Notice)
	if err != nil {
		return
	}
	envelope := protocol.OutboxEnvelope{
		MessageID:       head.MessageID,
		Boundary:        protocol.BoundaryRegistryToOwner,
		SenderActorType: ActorType,
		SenderActorID:   senderActorID,
		TargetActorType: head.OwnerActorType,
		TargetActorID:   head.OwnerActorID,
		TargetMethod:    "OnWorkerDead",
		Payload:         payload,
		CreatedAt:       head.CreatedAt,
	}

	asyncCtx := context.WithoutCancel(ctx)
	go func() {
		pubCtx, cancel := context.WithTimeout(asyncCtx, protocol.DefaultRelayPublishTimeout)
		defer cancel()
		_ = publisher.PublishOutbox(pubCtx, envelope)
	}()
}

// appendPendingDeadAckLocked appends a notice to the durable FIFO, deduplicating by MessageID.
func appendPendingDeadAckLocked(state *persistedRegistryState, target deadNoticeTarget, createdAt time.Time) {
	messageID := PendingDeadMessageID(target.OwnerActorType, target.OwnerActorID, target.Notice)
	for _, existing := range state.PendingDeadAcks {
		if existing.MessageID == messageID {
			return
		}
	}
	state.PendingDeadAcks = append(state.PendingDeadAcks, PendingDeadNotice{
		MessageID:      messageID,
		OwnerActorType: target.OwnerActorType,
		OwnerActorID:   target.OwnerActorID,
		Notice:         target.Notice,
		CreatedAt:      createdAt,
	})
}

// removePendingDeadAckLocked removes the unique outbox item, preserving FIFO order of the rest.
func removePendingDeadAckLocked(state *persistedRegistryState, messageID string) bool {
	for i, notice := range state.PendingDeadAcks {
		if notice.MessageID != messageID {
			continue
		}
		state.PendingDeadAcks = append(state.PendingDeadAcks[:i], state.PendingDeadAcks[i+1:]...)
		return true
	}
	return false
}

// notifyDeadTargets preserves the historical synchronous legacy notification path.
func notifyDeadTargets(ctx context.Context, notifier DeadNotifier, notices []deadNoticeTarget) {
	if notifier == nil {
		return
	}
	for _, n := range notices {
		nCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_ = notifier.NotifyWorkerDead(nCtx, n.OwnerActorType, n.OwnerActorID, n.Notice)
		cancel()
	}
}

// hostSandboxClaimDeniedReason is the retry reason reported when a host-sandbox claim finds no
// capability-advertising worker. It names the operator remedy instead of blaming capacity.
const hostSandboxClaimDeniedReason = "no healthy worker allows host sandbox execution (requires --allow-host-sandbox)"

func (a *ProcessRegistryActor) removeLeaseLocked(state *persistedRegistryState, leaseID string) {
	lease, ok := state.Leases[leaseID]
	if !ok {
		return
	}
	delete(state.Leases, leaseID)
	if mappedID, exists := state.LeaseKeys[lease.LeaseKey]; exists && mappedID == leaseID {
		delete(state.LeaseKeys, lease.LeaseKey)
	}
	if proc, exists := state.Processes[lease.ProcessID]; exists {
		if proc.ActiveSlots > 0 {
			proc.ActiveSlots--
		}
		state.Processes[lease.ProcessID] = proc
	}
}

func purgeProcessLeasesLocked(state *persistedRegistryState, processID string) []SlotLease {
	purged := make([]SlotLease, 0)
	for leaseID, lease := range state.Leases {
		if lease.ProcessID != processID {
			continue
		}
		purged = append(purged, lease)
		delete(state.Leases, leaseID)
		if mappedID, ok := state.LeaseKeys[lease.LeaseKey]; ok && mappedID == leaseID {
			delete(state.LeaseKeys, lease.LeaseKey)
		}
	}
	sort.Slice(purged, func(i, j int) bool {
		return purged[i].LeaseID < purged[j].LeaseID
	})
	return purged
}

func (a *ProcessRegistryActor) effectiveActorID() string {
	if id := strings.TrimSpace(a.ID()); id != "" {
		return id
	}
	return GlobalActorID
}

func (a *ProcessRegistryActor) loadState(ctx context.Context) (persistedRegistryState, error) {
	sm := a.GetStateManager()
	if sm == nil {
		return persistedRegistryState{}, errors.New("registry: actor state manager not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	exists, err := sm.Contains(ctx, registryStateKey)
	if err != nil {
		return persistedRegistryState{}, fmt.Errorf("registry: check actor state: %w", err)
	}
	if !exists {
		return persistedRegistryState{}, nil
	}
	var doc persistedRegistryState
	if err := sm.Get(ctx, registryStateKey, &doc); err != nil {
		return persistedRegistryState{}, fmt.Errorf("registry: load actor state: %w", err)
	}
	return doc.clone(), nil
}

func (a *ProcessRegistryActor) saveState(ctx context.Context, state persistedRegistryState) error {
	sm := a.GetStateManager()
	if sm == nil {
		return errors.New("registry: actor state manager not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := sm.Set(ctx, registryStateKey, state.clone()); err != nil {
		sm.Flush(ctx)
		return fmt.Errorf("registry: stage actor state: %w", err)
	}
	if err := sm.Save(ctx); err != nil {
		sm.Flush(ctx)
		return fmt.Errorf("registry: save actor state: %w", err)
	}
	return nil
}

type daprProber struct {
	clientProvider func() daprclient.Client
}

func (p *daprProber) Ping(ctx context.Context, appID, processID string) error {
	c := p.clientProvider()
	if c == nil {
		return errors.New("registry: dapr client unavailable for ping")
	}
	payload, err := json.Marshal(PingRequest{ProcessID: processID})
	if err != nil {
		return err
	}
	raw, err := c.InvokeMethodWithContent(ctx, appID, "ping", "POST", &daprclient.DataContent{
		ContentType: "application/json",
		Data:        payload,
	})
	if err != nil {
		return err
	}
	var resp PingResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("decode ping response from %s: %w", appID, err)
	}
	if !resp.OK || resp.ProcessID != processID {
		return fmt.Errorf("ping mismatch from %s: ok=%v got_process_id=%q want=%q", appID, resp.OK, resp.ProcessID, processID)
	}
	return nil
}

type daprDeadNotifier struct {
	clientProvider func() daprclient.Client
}

func (n *daprDeadNotifier) NotifyWorkerDead(ctx context.Context, ownerActorType, ownerActorID string, notice WorkerDeadNotification) error {
	c := n.clientProvider()
	if c == nil {
		return errors.New("registry: dapr client unavailable for OnWorkerDead")
	}
	if strings.TrimSpace(ownerActorType) == "" || strings.TrimSpace(ownerActorID) == "" {
		return nil
	}
	data, err := json.Marshal(notice)
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	asyncCtx := context.WithoutCancel(ctx)
	// Dispatch asynchronously so ProcessRegistryActor's Dapr turn lock is released before
	// OnWorkerDead calls back into ProcessRegistryActor.ClaimSlot (Dapr reentrancy is off).
	go func(clientProvider func() daprclient.Client, actorType, actorID string, payload []byte) {
		for attempt := 0; attempt < 5; attempt++ {
			curClient := clientProvider()
			if curClient == nil {
				return
			}
			callCtx, cancel := context.WithTimeout(asyncCtx, 15*time.Second)
			_, callErr := curClient.InvokeActor(callCtx, &daprclient.InvokeActorRequest{
				ActorType: actorType,
				ActorID:   actorID,
				Method:    "OnWorkerDead",
				Data:      payload,
			})
			cancel()
			if callErr == nil {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
	}(n.clientProvider, ownerActorType, ownerActorID, data)
	return nil
}

type daprReminderScheduler struct {
	clientProvider func() daprclient.Client
}

func (s *daprReminderScheduler) EnsureProbeReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error {
	c := s.clientProvider()
	if c == nil {
		return errors.New("registry: dapr client unavailable for reminder registration")
	}
	return c.RegisterActorReminder(ctx, &daprclient.RegisterActorReminderRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Name:      reminderName,
		DueTime:   dueTime.String(),
		Period:    period.String(),
	})
}

// ClientStub provides a type-safe Dapr Actor client wrapper over ProcessRegistryActor("global")
// populated via daprclient.Client.ImplActorClientStub.
type ClientStub struct {
	actorID               string
	RegisterProcess       func(context.Context, *RegisterProcessReq) (*RegisterProcessResp, error)
	Heartbeat             func(context.Context, *HeartbeatReq) (*HeartbeatResp, error)
	ReportSuspect         func(context.Context, *ReportSuspectReq) (*ReportSuspectResp, error)
	ClaimSlot             func(context.Context, *ClaimSlotReq) (*ClaimSlotResp, error)
	ReleaseSlot           func(context.Context, *ReleaseSlotReq) (*ReleaseSlotResp, error)
	ListProcesses         func(context.Context, *ListProcessesReq) (*ListProcessesResp, error)
	ArchiveShutdownWorker func(context.Context, *ArchiveShutdownWorkerReq) (*ArchiveShutdownWorkerResp, error)
	UpdateTaints          func(context.Context, *UpdateTaintsReq) (*UpdateTaintsResp, error)
	SetEmergencyStop      func(context.Context, *SetEmergencyStopReq) (*SetEmergencyStopResp, error)
}

// Type implements actor.Client.
func (c *ClientStub) Type() string {
	return ActorType
}

// ID implements actor.Client.
func (c *ClientStub) ID() string {
	if c.actorID == "" {
		return GlobalActorID
	}
	return c.actorID
}

// NewClientStub constructs a ClientStub bound to client via ImplActorClientStub.
func NewClientStub(client daprclient.Client) *ClientStub {
	stub := &ClientStub{actorID: GlobalActorID, ArchiveShutdownWorker: func(context.Context, *ArchiveShutdownWorkerReq) (*ArchiveShutdownWorkerResp, error) {
		return nil, ErrClientStubNotBound
	}}
	if client != nil {
		client.ImplActorClientStub(stub)
	}
	return stub
}

// mergeDeviceHealth applies the reported per-instance health onto the persisted groups. The
// clone and identity rules (full group tuple first, then same vendor plus instance ID) live in
// devicehealth so the daemon's degraded-probe overlay and this heartbeat merge can never drift
// apart; anything absent from the report keeps its cached health, so a transient probe hiccup can
// never make an allocated device disappear.
func mergeDeviceHealth(cached, reported []wontonsched.NodeDeviceGroup) []wontonsched.NodeDeviceGroup {
	return devicehealth.OverlayHealth(cached, reported)
}

// cloneAttributes returns an independent copy so callers cannot mutate persisted state.
func cloneAttributes(attributes map[string]string) map[string]string {
	if len(attributes) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(attributes))
	for key, value := range attributes {
		cloned[key] = value
	}
	return cloned
}
