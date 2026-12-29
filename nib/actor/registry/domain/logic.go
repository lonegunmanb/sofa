package domain

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/devicehealth"
	"github.com/lonegunmanb/sofa/nib/model"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	corespec "github.com/lonegunmanb/sofa/nib/spec"
)

// ErrProcessDead is the DEAD re-registration sentinel. It is a domain error, so
// it is never modelled as a turn firewall.
var ErrProcessDead = errors.New("is DEAD and cannot be re-registered; rotate process_id")

// ErrHostSandboxDenied is the capability reason reported to a host-sandbox
// claim that found no capability-advertising worker.
var ErrHostSandboxDenied = errors.New("no healthy worker allows host sandbox execution (requires --allow-host-sandbox)")

// Policy carries the tunable liveness and placement knobs of one registry.
type Policy struct {
	SchedulerAlg   wontonsched.ScoringStrategy
	SuspectTimeout time.Duration
	DeadThreshold  int
	PingTimeout    time.Duration
	// MaxClaimLifetime and MaxClockSkew bound the first admission of an unknown ClaimKey.
	MaxClaimLifetime time.Duration
	MaxClockSkew     time.Duration
	// ClosedClaimTTL is how long a ClosedClaims tombstone is retained. It must strictly
	// exceed MaxClaimLifetime + 2*MaxClockSkew + ClosedClaimSafetyMargin.
	ClosedClaimTTL time.Duration
}

// Normalized returns the policy with safe defaults applied.
func (p Policy) Normalized() Policy {
	if p.SuspectTimeout <= 0 {
		p.SuspectTimeout = regtypes.DefaultSuspectTimeout
	}
	if p.DeadThreshold <= 0 {
		p.DeadThreshold = regtypes.DefaultDeadThreshold
	}
	if p.PingTimeout <= 0 {
		p.PingTimeout = 2 * time.Second
	}
	if p.MaxClaimLifetime <= 0 {
		p.MaxClaimLifetime = regtypes.MaxClaimLifetime
	}
	if p.MaxClockSkew < 0 {
		p.MaxClockSkew = 0
	} else if p.MaxClockSkew == 0 {
		p.MaxClockSkew = regtypes.MaxClockSkew
	}
	if p.ClosedClaimTTL <= 0 {
		p.ClosedClaimTTL = regtypes.ClosedClaimTTL
	}
	minimum := p.MaxClaimLifetime + 2*p.MaxClockSkew + regtypes.ClosedClaimSafetyMargin
	if p.ClosedClaimTTL <= minimum {
		p.ClosedClaimTTL = minimum + time.Nanosecond
	}
	p.SchedulerAlg = NormalizeSchedulerAlg(p.SchedulerAlg)
	return p
}

// Register registers a worker, refreshes its dynamic capacity, or rejects a
// retired identity.
func Register(st *State, req *regtypes.RegisterProcessReq, now time.Time) (Verdict, *regtypes.RegisterProcessResp, error) {
	if req == nil {
		return RegisterDeadRejected, nil, errors.New("registry: register request is nil")
	}
	processID := strings.TrimSpace(req.ProcessID)
	appID := strings.TrimSpace(req.AppID)
	if processID == "" {
		return RegisterDeadRejected, nil, errors.New("registry: process_id is required")
	}
	if appID == "" {
		return RegisterDeadRejected, nil, errors.New("registry: app_id is required")
	}
	maxConc := regtypes.EffectiveMaxConcurrency(req.MaxConcurrency)
	arch := strings.TrimSpace(req.Arch)
	taints, err := normalizeTaintRequest(req.Taints)
	if err != nil {
		return RegisterDeadRejected, nil, fmt.Errorf("registry: invalid taint set: %w", err)
	}
	executors, allowedSources, err := normalizeRegisterCapabilities(req)
	if err != nil {
		return RegisterDeadRejected, nil, err
	}

	ensureMaps(st)
	pruneDeadRecords(st, now)

	verdict := RegisterAccepted
	if existing, ok := st.Processes[processID]; ok {
		if existing.Status == regtypes.StatusDead {
			return RegisterDeadRejected, nil, fmt.Errorf("registry: process_id %q %w", processID, ErrProcessDead)
		}
		prevStatus := existing.Status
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
		existing.SupportedExecutors = executors
		existing.AllowedExecutorSources = allowedSources
		existing.Status = regtypes.StatusHealthy
		existing.LastHeartbeatAt = now
		existing.ConsecutiveFailures = 0
		existing.LastProbeError = ""
		existing.ProbeDispatchedAt = time.Time{}
		existing.DeadAt = nil
		st.Processes[processID] = existing
		verdict = RegisterRefreshed
		// A refresh is also a liveness proof: a self-healing worker that recovers
		// by re-registering must be announced like any other recovery.
		emitLivenessChanged(st, prevStatus, existing, 0, now)
	} else {
		record := regtypes.ProcessRecord{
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
			SupportedExecutors:     executors,
			AllowedExecutorSources: allowedSources,
			Taints:                 taints,
			Status:                 regtypes.StatusHealthy,
			RegisteredAt:           now,
			LastHeartbeatAt:        now,
		}
		st.Processes[processID] = record
		// A worker that registers already fenced off enters the pool drained: it is
		// idle and unusable for any claim that does not tolerate its taints.
		if len(record.Taints) > 0 {
			emitDrained(st, record, regtypes.WorkerDrainReasonTaintedWhileIdle, now)
		}
	}
	return verdict, &regtypes.RegisterProcessResp{Registered: true, Status: regtypes.StatusHealthy}, nil
}

func normalizeRegisterCapabilities(req *regtypes.RegisterProcessReq) ([]string, []string, error) {
	executors := normalizeExecutors(req.SupportedExecutors)
	allowedSources, err := normalizeAllowedExecutorSources(req.AllowedExecutorSources)
	if err != nil {
		return nil, nil, fmt.Errorf("registry: invalid allowed executor sources: %w", err)
	}
	return executors, allowedSources, nil
}

// Heartbeat records one liveness ping and advances the probe generation fence.
func Heartbeat(st *State, req *regtypes.HeartbeatReq, now time.Time) (Verdict, *regtypes.HeartbeatResp, error) {
	if req == nil {
		return HeartbeatDead, nil, errors.New("registry: heartbeat request is nil")
	}
	processID := strings.TrimSpace(req.ProcessID)
	if processID == "" {
		return HeartbeatDead, nil, errors.New("registry: process_id is required")
	}
	ensureMaps(st)
	proc, exists := st.Processes[processID]
	if !exists || proc.Status == regtypes.StatusDead {
		resp := &regtypes.HeartbeatResp{
			Status:                  regtypes.StatusDead,
			FenceRequired:           true,
			EmergencyStop:           st.EmergencyStop,
			EmergencyStopReason:     st.EmergencyStopReason,
			EmergencyStopGeneration: st.EmergencyStopGeneration,
		}
		// A retained DEAD record still owns an authoritative taint set: a worker
		// that re-registers after a rotated restart must not lose the fence an
		// operator put on it. Only a completely unknown id reports TaintsKnown=false.
		if exists {
			resp.Taints = cloneStrings(proc.Taints)
			resp.TaintsKnown = true
		}
		return HeartbeatDead, resp, nil
	}
	prevStatus := proc.Status
	proc.Status = regtypes.StatusHealthy
	proc.LastHeartbeatAt = now
	proc.ConsecutiveFailures = 0
	proc.LastProbeError = ""
	// Invalidate any probe still in flight: a late result for the previous
	// generation must never demote a worker that just proved liveness.
	proc.ProbeDispatchedAt = time.Time{}
	proc.ProbeNonce++
	proc.DeadAt = nil
	proc.Devices = devicehealth.OverlayHealth(proc.Devices, req.Devices)
	st.Processes[processID] = proc
	emitLivenessChanged(st, prevStatus, proc, 0, now)
	return HeartbeatAccepted, &regtypes.HeartbeatResp{
		Status:                  regtypes.StatusHealthy,
		FenceRequired:           false,
		Taints:                  cloneStrings(proc.Taints),
		TaintsKnown:             true,
		EmergencyStop:           st.EmergencyStop,
		EmergencyStopReason:     st.EmergencyStopReason,
		EmergencyStopGeneration: st.EmergencyStopGeneration,
	}, nil
}

// Suspect downgrades a HEALTHY worker to SUSPECT without purging its leases.
func Suspect(st *State, req *regtypes.ReportSuspectReq, now time.Time) (Verdict, *regtypes.ReportSuspectResp, error) {
	var snap regtypes.ControlSnapshot
	if st != nil {
		snap.DrainEpoch = st.DrainEpoch
	}
	proj, resp, err := SuspectWithProjection(st, snap, req, now)
	if proj.Outcome == regtypes.SuspectMarked {
		return SuspectMarked, resp, err
	}
	return SuspectIgnored, resp, err
}

// SuspectWithProjection evaluates Suspect and returns the typed projection the
// generated actor uses to clear a control drain only when the reservation
// actually targeted the suspect worker.
func SuspectWithProjection(st *State, snap regtypes.ControlSnapshot, req *regtypes.ReportSuspectReq, now time.Time) (regtypes.SuspectProjection, *regtypes.ReportSuspectResp, error) {
	if req == nil {
		return regtypes.SuspectProjection{Outcome: regtypes.SuspectIgnored}, nil, errors.New("registry: report suspect request is nil")
	}
	if st == nil {
		return regtypes.SuspectProjection{Outcome: regtypes.SuspectIgnored}, nil, errors.New("registry: nil state")
	}
	processID := strings.TrimSpace(req.ProcessID)
	before := drainFingerprint(st.ActiveDrain)
	verdict, resp, err := suspectCore(st, req, now)
	st.DrainEpoch = snap.DrainEpoch
	cleared := before != "" && drainFingerprint(st.ActiveDrain) == ""
	if cleared {
		st.DrainEpoch = snap.DrainEpoch + 1
	}
	proj := regtypes.SuspectProjection{Outcome: regtypes.SuspectIgnored, WorkerID: processID, DrainCleared: cleared}
	if verdict == SuspectMarked {
		proj.Outcome = regtypes.SuspectMarked
	}
	return proj, resp, err
}

func suspectCore(st *State, req *regtypes.ReportSuspectReq, now time.Time) (Verdict, *regtypes.ReportSuspectResp, error) {
	if req == nil {
		return SuspectIgnored, nil, errors.New("registry: report suspect request is nil")
	}
	processID := strings.TrimSpace(req.ProcessID)
	if processID == "" {
		return SuspectIgnored, nil, errors.New("registry: process_id is required")
	}
	ensureMaps(st)
	proc, exists := st.Processes[processID]
	if !exists {
		return SuspectIgnored, &regtypes.ReportSuspectResp{Status: regtypes.StatusDead}, nil
	}
	clearDrainFor(st, "", processID)
	verdict := SuspectIgnored
	if proc.Status == regtypes.StatusHealthy {
		proc.Status = regtypes.StatusSuspect
		if reason := strings.TrimSpace(req.Reason); reason != "" {
			proc.LastProbeError = reason
		}
		st.Processes[processID] = proc
		verdict = SuspectMarked
		emitLivenessChanged(st, regtypes.StatusHealthy, proc, 0, now)
	}
	return verdict, &regtypes.ReportSuspectResp{Status: proc.Status}, nil
}

// normalizeTaintRequest trims the requested tokens, drops blank entries and then
// applies the frozen grammar. A worker registration is a hot, partially trusted
// path: a stray blank token from a flag parse must degrade to "no taint" instead
// of failing an otherwise valid registration, while a genuinely malformed token
// is still rejected.
// normalizeExecutors trims, drops blanks, deduplicates and sorts the executor
// capability set so registration, placement and projection compare equal sets
// byte-for-byte regardless of the order the worker happened to finish handshakes.
func normalizeExecutors(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	cleaned := make([]string, 0, len(in))
	for _, token := range in {
		if trimmed := strings.TrimSpace(token); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	if len(cleaned) == 0 {
		return nil
	}
	sort.Strings(cleaned)
	cleaned = slices.Compact(cleaned)
	return cleaned
}

// supportsExecutor reports whether a worker advertised the executor a claim needs.
// A dynamic executor source is matched against the worker's normalized source allowlist;
// otherwise an empty requirement matches every worker and a non-empty one is matched
// against the static supported-executor set.
func supportsExecutor(proc regtypes.ProcessRecord, executor, executorSource string) bool {
	if executorSource = strings.TrimSpace(executorSource); executorSource != "" {
		return model.MatchAllowedSource(executorSource, proc.AllowedExecutorSources)
	}
	if executor = strings.TrimSpace(executor); executor == "" {
		return true
	}
	return slices.Contains(proc.SupportedExecutors, executor)
}

// normalizeAllowedExecutorSources canonicalizes, deduplicates and sorts the
// dynamic executor source allowlist reported by a worker.
func normalizeAllowedExecutorSources(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	cleaned := make([]string, 0, len(in))
	for _, token := range in {
		trimmed := strings.TrimSpace(token)
		if trimmed == "" {
			continue
		}
		normalized, err := model.NormalizePluginSource(trimmed)
		if err != nil {
			return nil, err
		}
		cleaned = append(cleaned, normalized)
	}
	if len(cleaned) == 0 {
		return nil, nil
	}
	sort.Strings(cleaned)
	cleaned = slices.Compact(cleaned)
	return cleaned, nil
}

// pruneClosedClaims collects tombstones older than the safety TTL. The TTL is
// strictly larger than MaxClaimLifetime + 2*MaxClockSkew, so every authorised
// retransmission of a collected ClaimKey is already past its own deadline and is
// refused by the first-admission gate. A queued claim can never be collected
// here: it lives in PendingQueue, not in ClosedClaims.
func pruneClosedClaims(st *State, now time.Time, ttl time.Duration) bool {
	if len(st.ClosedClaims) == 0 {
		return false
	}
	if ttl <= 0 {
		ttl = regtypes.ClosedClaimTTL
	}
	pruned := false
	for key, closedAt := range st.ClosedClaims {
		if now.Sub(closedAt) > ttl {
			delete(st.ClosedClaims, key)
			pruned = true
		}
	}
	return pruned
}

func normalizeTaintRequest(tokens []string) ([]string, error) {
	if len(tokens) == 0 {
		return nil, nil
	}
	// The system marker must fit even at the ordinary taint limit.
	shutdown := false
	cleaned := make([]string, 0, len(tokens))
	for _, token := range tokens {
		trimmed := strings.TrimSpace(token)
		if trimmed == regtypes.TaintShuttingDown {
			shutdown = true
		} else if trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	ordinary, err := corespec.NormalizeTaintSet(cleaned)
	if err != nil || !shutdown {
		return ordinary, err
	}
	i, _ := slices.BinarySearch(ordinary, regtypes.TaintShuttingDown)
	return slices.Insert(ordinary, i, regtypes.TaintShuttingDown), nil
}

// UpdateTaints replaces, unions or subtracts one live worker's taint set and
// re-derives the head-of-line drain reservation from the new tolerance relation.
//
// Validation happens strictly before any mutation so a rejected request can
// never leave a half-applied taint set behind.
func UpdateTaints(st *State, pol Policy, req *regtypes.UpdateTaintsReq, now time.Time) (Verdict, *regtypes.UpdateTaintsResp, error) {
	var snap regtypes.ControlSnapshot
	if st != nil {
		snap.DrainEpoch = st.DrainEpoch
	}
	proj, resp, err := UpdateTaintsWithProjection(st, snap, pol, req, now)
	switch proj.Outcome {
	case regtypes.TaintsApplied:
		return TaintsApplied, resp, err
	case regtypes.TaintsCleared:
		return TaintsCleared, resp, err
	default:
		return TaintsUnchanged, resp, err
	}
}

// UpdateTaintsWithProjection evaluates a taint update and returns the typed
// projection carrying the reconciled drain reservation so the generated actor
// keeps its control projection in lockstep.
func UpdateTaintsWithProjection(st *State, snap regtypes.ControlSnapshot, pol Policy, req *regtypes.UpdateTaintsReq, now time.Time) (regtypes.UpdateTaintsProjection, *regtypes.UpdateTaintsResp, error) {
	before := drainFingerprint(st.ActiveDrain)
	verdict, resp, err := updateTaintsCore(st, pol, req, now)
	if st != nil {
		st.DrainEpoch = snap.DrainEpoch
		if drainFingerprint(st.ActiveDrain) != before {
			st.DrainEpoch = snap.DrainEpoch + 1
		}
	}
	proj := regtypes.UpdateTaintsProjection{Outcome: regtypes.TaintsUnchanged}
	switch verdict {
	case TaintsApplied:
		proj.Outcome = regtypes.TaintsApplied
		proj.ShuttingDown = slices.Contains(resp.Taints, regtypes.TaintShuttingDown)
	case TaintsCleared:
		proj.Outcome = regtypes.TaintsCleared
	}
	if st != nil {
		if before != "" && st.ActiveDrain == nil {
			proj.DrainCleared = true
		} else if st.ActiveDrain != nil && drainFingerprint(st.ActiveDrain) != before {
			populateDrainProjection(snap, st, &proj.DrainHolderKey, &proj.DrainHolderOwner, &proj.DrainHolderGen)
			assignDrainGeneration(st, snap, &proj.DrainHolderKey, &proj.DrainHolderGen, 0, "")
		}
	}
	return proj, resp, err
}

func updateTaintsCore(st *State, pol Policy, req *regtypes.UpdateTaintsReq, now time.Time) (Verdict, *regtypes.UpdateTaintsResp, error) {
	processID, mode, err := validateTaintUpdateRequest(req)
	if err != nil {
		return TaintsUnchanged, nil, err
	}
	pol = pol.Normalized()

	ensureMaps(st)
	proc, err := loadTaintTarget(st, processID)
	if err != nil {
		return TaintsUnchanged, nil, err
	}

	set, add, remove, err := normalizeTaintUpdateSets(req)
	if err != nil {
		return TaintsUnchanged, nil, err
	}
	next, err := buildTaintSet(proc.Taints, mode, set, add, remove, req.AllowSystemTaintMutation)
	if err != nil {
		return TaintsUnchanged, nil, err
	}

	previous := cloneStrings(proc.Taints)
	verdict, proc := applyTaintUpdate(st, pol, processID, proc, previous, next, now)
	return verdict, &regtypes.UpdateTaintsResp{
		ProcessID: processID,
		Taints:    cloneStrings(proc.Taints),
		Tainted:   len(proc.Taints) > 0,
		Updated:   verdict != TaintsUnchanged,
	}, nil
}

func validateTaintUpdateRequest(req *regtypes.UpdateTaintsReq) (string, regtypes.TaintUpdateMode, error) {
	if req == nil {
		return "", "", errors.New("registry: update taints request is nil")
	}
	processID := strings.TrimSpace(req.ProcessID)
	if processID == "" {
		return "", "", errors.New("registry: process_id is required for a taint update")
	}
	mode := regtypes.TaintUpdateMode(strings.TrimSpace(string(req.Mode)))
	if mode == "" {
		mode = regtypes.TaintUpdateModeSet
	}
	switch mode {
	case regtypes.TaintUpdateModeSet, regtypes.TaintUpdateModeAdd, regtypes.TaintUpdateModeRemove:
		return processID, mode, nil
	default:
		return "", "", fmt.Errorf("registry: taint update mode %q is not one of set, add or remove", mode)
	}
}

func loadTaintTarget(st *State, processID string) (regtypes.ProcessRecord, error) {
	proc, exists := st.Processes[processID]
	if !exists {
		return regtypes.ProcessRecord{}, regtypes.ErrWorkerNotFound
	}
	if proc.Status == regtypes.StatusDead {
		return regtypes.ProcessRecord{}, regtypes.ErrWorkerDead
	}
	return proc, nil
}

func normalizeTaintUpdateSets(req *regtypes.UpdateTaintsReq) (set, add, remove []string, err error) {
	if set, err = normalizeTaintRequest(req.Taints); err != nil {
		return nil, nil, nil, fmt.Errorf("registry: invalid taint set: %w", err)
	}
	if add, err = normalizeTaintRequest(req.Add); err != nil {
		return nil, nil, nil, fmt.Errorf("registry: invalid taint set: %w", err)
	}
	if remove, err = normalizeTaintRequest(req.Remove); err != nil {
		return nil, nil, nil, fmt.Errorf("registry: invalid taint set: %w", err)
	}
	for _, token := range add {
		if slices.Contains(remove, token) {
			return nil, nil, nil, fmt.Errorf("registry: taint %q cannot be added and removed in the same update", token)
		}
	}
	return set, add, remove, nil
}

func buildTaintSet(previous []string, mode regtypes.TaintUpdateMode, set, add, remove []string, allowSystem bool) ([]string, error) {
	base := previous
	if mode == regtypes.TaintUpdateModeSet {
		base = set
	}
	next := make([]string, 0, len(base)+len(add))
	next = append(next, base...)
	for _, token := range add {
		if !slices.Contains(next, token) {
			next = append(next, token)
		}
	}
	if len(remove) > 0 {
		kept := next[:0]
		for _, token := range next {
			if !slices.Contains(remove, token) {
				kept = append(kept, token)
			}
		}
		next = kept
	}
	// Restore the protected token before enforcing the final size limit.
	if !allowSystem && slices.Contains(previous, regtypes.TaintShuttingDown) && !slices.Contains(next, regtypes.TaintShuttingDown) {
		next = append(next, regtypes.TaintShuttingDown)
	}
	next, err := normalizeTaintRequest(next)
	if err != nil {
		return nil, fmt.Errorf("registry: invalid taint set: %w", err)
	}
	return next, nil
}

func applyTaintUpdate(st *State, pol Policy, processID string, proc regtypes.ProcessRecord, previous, next []string, now time.Time) (Verdict, regtypes.ProcessRecord) {
	if slices.Equal(previous, next) {
		return TaintsUnchanged, proc
	}
	introduced := hasIntroducedNewTaint(previous, next)
	proc.Taints = next
	st.Processes[processID] = proc
	verdict := TaintsApplied
	if introduced && proc.ActiveSlots == 0 {
		emitDrained(st, proc, regtypes.WorkerDrainReasonTaintedWhileIdle, now)
	}
	if len(previous) > 0 && len(next) == 0 {
		verdict = TaintsCleared
		emitTaintsCleared(st, previous, proc, now)
	}
	// The tolerance relation changed, so the head-of-line reservation may now
	// target a different worker (or none at all).
	reconcileDrain(st, now, pol.SchedulerAlg)
	if st.ActiveDrain == nil {
		ensureDrainReservation(st, drainEligibleClaim(st, pol.SchedulerAlg), now, pol.SchedulerAlg)
	}
	return verdict, proc
}

func rejectEmergencyStopClaim(st *State, req *regtypes.ClaimSlotReq, leaseKey string) (Verdict, *regtypes.ClaimSlotResp, bool) {
	if !st.EmergencyStop {
		return "", nil, false
	}
	resp := &regtypes.ClaimSlotResp{
		Granted:  false,
		LeaseKey: leaseKey,
		Reason:   "global emergency stop active",
	}
	applyOwnerScopeToResp(resp, req)
	return ClaimRejected, resp, true
}

func rejectClosedClaim(st *State, pol Policy, req *regtypes.ClaimSlotReq, leaseKey string, incoming ownerIdentity, now time.Time) (Verdict, *regtypes.ClaimSlotResp, bool) {
	closedAt, closed := st.ClosedClaims[leaseKey]
	if !closed {
		return "", nil, false
	}
	if now.Sub(closedAt) <= pol.ClosedClaimTTL {
		resp := closedClaimResponse(leaseKey, closedAt)
		applyOwnerScopeToResp(resp, req)
		resp.Superseded = ownerSuperseded(st, incoming, leaseKey)
		return ClaimRejected, resp, true
	}
	pruneClosedClaims(st, now, pol.ClosedClaimTTL)
	return "", nil, false
}

// Claim idempotently returns an existing valid lease for LeaseKey or places the
// claim on the best-scoring worker across the eight-dimension funnel.
func Claim(st *State, pol Policy, req *regtypes.ClaimSlotReq, now time.Time) (Verdict, *regtypes.ClaimSlotResp, error) {
	if req == nil {
		return ClaimRejected, nil, errors.New("registry: claim slot request is nil")
	}
	pol = pol.Normalized()
	leaseKey, ownerType, ownerID, requiredArch, err := validateDomainClaim(req)
	if err != nil {
		return ClaimRejected, nil, err
	}
	if req.NoQueue {
		// A short out-of-turn probe must not mutate persisted state when it
		// misses. Run the whole evaluation on a speculative copy and discard it
		// on ClaimNoFit so drain reconciliation triggered by an allowlist refresh
		// never leaves control and domain drain state out of sync.
		speculative := st.Clone()
		verdict, resp, err := claimCore(&speculative, pol, req, leaseKey, ownerType, ownerID, requiredArch, now)
		if err != nil || verdict == ClaimNoFit {
			return verdict, resp, err
		}
		*st = speculative
		return verdict, resp, nil
	}
	return claimCore(st, pol, req, leaseKey, ownerType, ownerID, requiredArch, now)
}

func claimCore(st *State, pol Policy, req *regtypes.ClaimSlotReq, leaseKey, ownerType, ownerID, requiredArch string, now time.Time) (Verdict, *regtypes.ClaimSlotResp, error) {

	ensureMaps(st)
	// The durable E-Stop latch fences every new claim at the authoritative boundary, including
	// queued work, replayed claims, and claims from newly registered workers. The dispatcher still
	// owns the retry: a rejection never queues or allocates a slot.
	if verdict, resp, rejected := rejectEmergencyStopClaim(st, req, leaseKey); rejected {
		return verdict, resp, nil
	}
	incoming := ownerIdentityFromClaim(req)
	if verdict, resp, rejected := rejectClosedClaim(st, pol, req, leaseKey, incoming, now); rejected {
		return verdict, resp, nil
	}

	if verdict, resp, handled := reuseDomainLease(st, leaseKey, req, now); handled {
		return verdict, resp, nil
	}

	issuedAt, deadline, legacy, reason := firstAdmissionTiming(st, req, leaseKey, now, pol)
	if reason != "" {
		// A stale first admission is a pure rejection: nothing is pruned, queued or saved.
		resp := &regtypes.ClaimSlotResp{Granted: false, LeaseKey: leaseKey, Reason: reason}
		applyOwnerScopeToResp(resp, req)
		resp.Superseded = ownerSuperseded(st, incoming, leaseKey)
		return ClaimRejected, resp, nil
	}

	pruneDeadRecords(st, now)
	deferDrainReservation := prunePendingClaims(st, pol, now)
	pruneClosedClaims(st, now, pol.ClosedClaimTTL)
	if supersedePendingClaims(st, pol, req, leaseKey, now) {
		resp := &regtypes.ClaimSlotResp{
			Granted:    false,
			LeaseKey:   leaseKey,
			Reason:     "stale claim superseded by a newer claim for the same owner",
			Superseded: ownerSuperseded(st, incoming, leaseKey),
		}
		applyOwnerScopeToResp(resp, req)
		return ClaimRejected, resp, nil
	}

	milliCPU, memoryBytes := resolveDemand(req.MilliCPU, req.MemoryBytes)
	outcome := rankCandidates(st, pol.SchedulerAlg, req, milliCPU, memoryBytes, requiredArch)
	if outcome.found {
		if !rememberClaimIssuance(st, leaseKey, req.OwnerNamespace, req.OwnerKind, req.RunID, req.NodeAddr, issuedAt, deadline, legacy, now) {
			// The bounded evidence cache is full of still-relevant entries. Evicting one
			// could resurrect a retired acquisition after its tombstone is collected, so a
			// new first admission is refused with a retryable reason instead.
			return ClaimRejected, claimEvidenceSaturatedResponse(leaseKey), nil
		}
		verdict, lease := grantDomainClaim(st, req, leaseKey, ownerType, ownerID, now, milliCPU, memoryBytes, issuedAt, deadline, outcome)
		return verdict, leaseResponse(lease), nil
	}

	if req.NoQueue {
		// A short out-of-turn probe (poll_trap) must be able to ask "is a slot free
		// right now?" without reserving a worker, queueing a claim or writing state.
		return ClaimNoFit, domainNoQueueResponse(req, leaseKey, milliCPU, memoryBytes, outcome), nil
	}

	if !rememberClaimIssuance(st, leaseKey, req.OwnerNamespace, req.OwnerKind, req.RunID, req.NodeAddr, issuedAt, deadline, legacy, now) {
		return ClaimRejected, claimEvidenceSaturatedResponse(leaseKey), nil
	}
	_, reason = queueDomainClaim(st, pol, req, leaseKey, milliCPU, memoryBytes, issuedAt, deadline, now, outcome, deferDrainReservation)
	return ClaimQueued, &regtypes.ClaimSlotResp{
		Granted:         false,
		LeaseKey:        leaseKey,
		OwnerNamespace:  req.OwnerNamespace,
		OwnerKind:       req.OwnerKind,
		RunID:           req.RunID,
		NodeAddr:        req.NodeAddr,
		MilliCPU:        milliCPU,
		MemoryBytes:     memoryBytes,
		Pending:         true,
		RetryAfter:      regtypes.DefaultClaimRetryInterval,
		Rejections:      outcome.rejections,
		PendingQueueLen: len(st.PendingQueue),
		Reason:          reason,
	}, nil
}

// claimEvidenceSaturatedResponse refuses a new first admission while the bounded
// issuance/closure evidence cache is full of still-relevant entries. Unlike eviction it can
// never resurrect a retired acquisition, and the refusal is retryable once the sweep collects
// evidence that has outlived its retention window.
func claimEvidenceSaturatedResponse(leaseKey string) *regtypes.ClaimSlotResp {
	return &regtypes.ClaimSlotResp{
		Granted:  false,
		LeaseKey: leaseKey,
		Reason:   "registry: claim issuance evidence cache is saturated with live closures; retry after the GC sweep",
	}
}

// applyOwnerScopeToResp echoes the complete owner identity on a ClaimSlotResp so
// callers can verify an authoritative supersession verdict belongs to them.
func applyOwnerScopeToResp(resp *regtypes.ClaimSlotResp, req *regtypes.ClaimSlotReq) {
	if resp == nil || req == nil {
		return
	}
	resp.OwnerNamespace = req.OwnerNamespace
	resp.OwnerKind = req.OwnerKind
	resp.RunID = req.RunID
	resp.NodeAddr = req.NodeAddr
}

// closedClaimResponse rejects a replay of a ClaimKey that was already closed.
func closedClaimResponse(leaseKey string, closedAt time.Time) *regtypes.ClaimSlotResp {
	return &regtypes.ClaimSlotResp{
		Granted:  false,
		LeaseKey: leaseKey,
		Reason:   fmt.Sprintf("claim key closed at %s; retries are rejected until the tombstone expires", closedAt.UTC().Format(time.RFC3339)),
	}
}

// firstAdmissionTiming resolves IssuedAt and ClaimDeadline the first time a
// previously unknown ClaimKey reaches the registry. The immutable issuance fence
// outlives both lease release and ClosedClaims collection, so a replay that omits
// IssuedAt cannot mint a fresh deadline. A queued claim keeps its stored timing and
// bypasses the deadline check entirely: waiting for GPU capacity is not an RPC
// in-flight failure. A stranger whose deadline (plus clock skew) has already passed
// is rejected without allocating or persisting anything.
func firstAdmissionTiming(st *State, req *regtypes.ClaimSlotReq, leaseKey string, now time.Time, pol Policy) (time.Time, time.Time, bool, string) {
	if pending := pendingClaimByKey(st, leaseKey); pending != nil && !pending.IssuedAt.IsZero() && !pending.Deadline.IsZero() {
		// The timing was fixed at first admission. A queued retry is never subject
		// to the deadline, and a later grant keeps the original IssuedAt/Deadline
		// instead of laundering them to zero.
		legacy := false
		if fence, ok := st.ClaimIssuances[leaseKey]; ok {
			legacy = fence.LegacyIssuedAt
		}
		return pending.IssuedAt, pending.Deadline, legacy, ""
	}
	fence, fenced := st.ClaimIssuances[leaseKey]
	issuedAt := req.IssuedAt
	if fenced {
		issuedAt = fence.IssuedAt
	}
	if fenced && !fence.ReleasedAt.IsZero() {
		// The durable closure witness outlives the ClosedClaims tombstone, so a replay that
		// arrives after collection is still refused instead of being mistaken for a first
		// admission and minting a fresh deadline.
		return issuedAt, fence.Deadline, fence.LegacyIssuedAt, fmt.Sprintf("registry: claim key was closed at %s and can never be re-admitted",
			fence.ReleasedAt.UTC().Format(time.RFC3339))
	}
	legacy := false
	if issuedAt.IsZero() {
		// Explicit compatibility path for the pre-Slice-202 request format. The server stamps a
		// first-admission time, but marks the fence as legacy so it is retained after release:
		// an unchanged zero-IssuedAt retransmission must remain distinguishable from a new key.
		issuedAt = now
		legacy = true
	}
	if issuedAt.After(now.Add(pol.MaxClockSkew)) {
		return issuedAt, time.Time{}, legacy, fmt.Sprintf("registry: claim issued_at %s is beyond the %s clock skew window",
			issuedAt.UTC().Format(time.RFC3339), pol.MaxClockSkew)
	}
	deadline := fence.Deadline
	if !fenced || deadline.IsZero() {
		deadline = issuedAt.Add(pol.MaxClaimLifetime)
	}
	if now.After(deadline.Add(pol.MaxClockSkew)) {
		return issuedAt, deadline, legacy, fmt.Sprintf("registry: claim deadline %s exceeded for a previously unknown claim key",
			deadline.UTC().Format(time.RFC3339))
	}
	return issuedAt, deadline, legacy, ""
}

// rememberClaimIssuance stores the immutable timing fence once. It never evicts a
// still-relevant entry: the cache is what keeps a retired acquisition refused after its
// ClosedClaims tombstone is collected, so forgetting evidence is unsafe. When the cache is
// full the caller refuses the new first admission instead and the sweep later collects
// evidence that has outlived its retention window.
func rememberClaimIssuance(st *State, leaseKey, namespace, kind, runID, nodeAddr string, issuedAt, deadline time.Time, legacy bool, now time.Time) bool {
	if leaseKey == "" || issuedAt.IsZero() || deadline.IsZero() {
		return true
	}
	if fence, exists := st.ClaimIssuances[leaseKey]; exists {
		if (fence.OwnerNamespace == "" && namespace != "") || (fence.OwnerKind == "" && kind != "") ||
			(fence.RunID == "" && runID != "") || (fence.NodeAddr == "" && nodeAddr != "") {
			if fence.OwnerNamespace == "" {
				fence.OwnerNamespace = namespace
			}
			if fence.OwnerKind == "" {
				fence.OwnerKind = kind
			}
			if fence.RunID == "" {
				fence.RunID = runID
			}
			if fence.NodeAddr == "" {
				fence.NodeAddr = nodeAddr
			}
			st.ClaimIssuances[leaseKey] = fence
		}
		return true
	}
	if claimIssuanceFull(st, now, legacy) {
		return false
	}
	st.ClaimIssuances[leaseKey] = regtypes.ClaimIssuanceFence{
		IssuedAt: issuedAt, Deadline: deadline, LegacyIssuedAt: legacy,
		OwnerNamespace: namespace, OwnerKind: kind, RunID: runID, NodeAddr: nodeAddr,
	}
	st.ClaimIssuanceOrder = append(st.ClaimIssuanceOrder, leaseKey)
	return true
}

func claimIssuanceLegacy(st *State, leaseKey string) bool {
	fence, ok := st.ClaimIssuances[leaseKey]
	return ok && fence.LegacyIssuedAt
}

// claimIssuanceFull reports whether the bounded evidence cache holds
// MaxClaimIssuanceFences still-relevant entries. Live leases and queued claims keep their
// owner identity in their own rows, so they never extend this bounded first-admission budget.
func claimIssuanceFull(st *State, now time.Time, legacy bool) bool {
	relevant, legacyCount := 0, 0
	for _, fence := range st.ClaimIssuances {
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
		return legacyCount >= regtypes.MaxLegacyIssuanceFences
	}
	return relevant >= regtypes.MaxClaimIssuanceFences
}

// claimIssuanceRelevant reports whether a fence still carries replay evidence. A released
// fence outlives its tombstone by ClaimIssuanceRetention; an unreleased one only protects the
// first-admission window and is collectible once that window has certainly passed.
func claimIssuanceRelevant(fence regtypes.ClaimIssuanceFence, now time.Time) bool {
	if fence.LegacyIssuedAt {
		// A zero-IssuedAt replay carries no timestamp the registry can revalidate. Its witness is
		// therefore permanent until the compatibility ledger is explicitly drained at migration.
		return true
	}
	if !fence.ReleasedAt.IsZero() {
		return now.Sub(fence.ReleasedAt) <= regtypes.ClaimIssuanceRetention
	}
	if !fence.RetiredAt.IsZero() {
		return now.Sub(fence.RetiredAt) <= regtypes.ClaimIssuanceRetention
	}
	if fence.Deadline.IsZero() {
		return false
	}
	return !now.After(fence.Deadline.Add(regtypes.MaxClockSkew + regtypes.ClosedClaimSafetyMargin))
}

// pruneClaimIssuances collects evidence that has outlived its retention window. It never
// removes a still-relevant release witness, so tombstone collection can happen first.
func pruneClaimIssuances(st *State, now time.Time) bool {
	if len(st.ClaimIssuances) == 0 {
		return false
	}
	changed := false
	for key, fence := range st.ClaimIssuances {
		if claimIssuanceRelevant(fence, now) {
			continue
		}
		delete(st.ClaimIssuances, key)
		changed = true
	}
	if !changed {
		return false
	}
	kept := st.ClaimIssuanceOrder[:0]
	for _, key := range st.ClaimIssuanceOrder {
		if _, ok := st.ClaimIssuances[key]; ok {
			kept = append(kept, key)
		}
	}
	st.ClaimIssuanceOrder = kept
	return true
}

func validateDomainClaim(req *regtypes.ClaimSlotReq) (leaseKey, ownerType, ownerID, requiredArch string, err error) {
	leaseKey = strings.TrimSpace(req.LeaseKey)
	ownerType = strings.TrimSpace(req.OwnerActorType)
	ownerID = strings.TrimSpace(req.OwnerActorID)
	if leaseKey == "" {
		return "", "", "", "", errors.New("registry: lease_key is required")
	}
	if ownerType == "" || ownerID == "" {
		return "", "", "", "", errors.New("registry: owner_actor_type and owner_actor_id are required")
	}
	return leaseKey, ownerType, ownerID, strings.TrimSpace(req.RequiredArch), nil
}

// reuseDomainLease returns an existing live-owner lease for the same LeaseKey. The handled
// flag reports whether the caller has its answer (including a fail-closed host denial).
func reuseDomainLease(st *State, leaseKey string, req *regtypes.ClaimSlotReq, now time.Time) (Verdict, *regtypes.ClaimSlotResp, bool) {
	existingLeaseID, ok := st.LeaseKeys[leaseKey]
	if !ok {
		return ClaimRejected, nil, false
	}
	existingLease, found := st.Leases[existingLeaseID]
	if !found {
		delete(st.LeaseKeys, leaseKey)
		return ClaimRejected, nil, false
	}
	proc, procOK := st.Processes[existingLease.ProcessID]
	if !procOK || proc.Status == regtypes.StatusDead {
		// Stale lease referencing a DEAD or missing worker: clean it up before
		// fresh allocation.
		removeLease(st, existingLeaseID)
		return ClaimRejected, nil, false
	}
	// Reuse must satisfy the SAME capability predicate as fresh allocation, otherwise a
	// lease granted before the capability was withdrawn would silently hand a host task
	// back to a worker that no longer opted in.
	if req.RequireHostSandbox && !proc.AllowHostSandbox {
		// Fail closed WITHOUT touching the lease: this worker may still be executing the
		// task, so releasing or transferring the slot here would risk double execution.
		return ClaimRejected, &regtypes.ClaimSlotResp{Granted: false, Reason: ErrHostSandboxDenied.Error()}, true
	}
	if !supportsExecutor(proc, strings.TrimSpace(req.Executor), strings.TrimSpace(req.ExecutorSource)) {
		// Same fail-closed rule for a withdrawn executor capability: the existing lease
		// keeps running, but a replay that now demands a different executor is refused.
		return ClaimRejected, &regtypes.ClaimSlotResp{Granted: false, Reason: "worker no longer advertises the requested executor"}, true
	}
	_ = rememberClaimIssuance(st, leaseKey, existingLease.OwnerNamespace, existingLease.OwnerKind,
		existingLease.RunID, existingLease.NodeAddr,
		existingLease.ClaimIssuedAt, existingLease.ClaimDeadline,
		claimIssuanceLegacy(st, leaseKey), now)
	clearDrainFor(st, existingLease.LeaseKey, "")
	return ClaimIdempotent, leaseResponse(existingLease), true
}

// grantDomainClaim persists a new lease and returns the grant verdict and the new lease.
func grantDomainClaim(st *State, req *regtypes.ClaimSlotReq, leaseKey, ownerType, ownerID string, now time.Time, milliCPU int64, memoryBytes uint64, issuedAt, deadline time.Time, outcome placementOutcome) (Verdict, regtypes.SlotLease) {
	lease := regtypes.SlotLease{
		LeaseID:          uuid.NewString(),
		LeaseKey:         leaseKey,
		ProcessID:        outcome.process.ProcessID,
		AppID:            outcome.process.AppID,
		OwnerActorType:   ownerType,
		OwnerActorID:     ownerID,
		OwnerNamespace:   req.OwnerNamespace,
		OwnerKind:        req.OwnerKind,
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
	st.Processes[selected.ProcessID] = selected
	st.Leases[lease.LeaseID] = lease
	st.LeaseKeys[lease.LeaseKey] = lease.LeaseID
	removePendingClaim(st, leaseKey)
	clearDrainFor(st, leaseKey, "")
	// Only a NEW grant is announced: the idempotent replay above returns before
	// this point, so a repeated LeaseKey never duplicates task_started.
	emitTaskStarted(st, lease, selected, req.TaskKind, now)
	return ClaimGranted, lease
}

func domainNoQueueResponse(req *regtypes.ClaimSlotReq, leaseKey string, milliCPU int64, memoryBytes uint64, outcome placementOutcome) *regtypes.ClaimSlotResp {
	return &regtypes.ClaimSlotResp{
		Granted:         false,
		LeaseKey:        leaseKey,
		OwnerNamespace:  req.OwnerNamespace,
		OwnerKind:       req.OwnerKind,
		RunID:           req.RunID,
		NodeAddr:        req.NodeAddr,
		MilliCPU:        milliCPU,
		MemoryBytes:     memoryBytes,
		Pending:         false,
		Rejections:      outcome.rejections,
		PendingQueueLen: 0,
		Reason:          "no_queue: no fit (" + outcome.rejections.Summary() + ")",
	}
}

func queueDomainClaim(st *State, pol Policy, req *regtypes.ClaimSlotReq, leaseKey string, milliCPU int64, memoryBytes uint64, issuedAt, deadline time.Time, now time.Time, outcome placementOutcome, deferDrainReservation bool) (*regtypes.PendingClaim, string) {
	claim := upsertPendingClaim(st, req, milliCPU, memoryBytes, issuedAt, deadline, now, outcome.rejections)
	eligible := drainEligibleClaim(st, pol.SchedulerAlg)
	// Only a claim that is itself the queue head may create or renew the drain
	// reservation. A blocked newcomer must never revive an expired reservation
	// for an abandoned head or extend that head's TTL.
	if !deferDrainReservation && eligible != nil && eligible.LeaseKey == claim.LeaseKey {
		ensureDrainReservation(st, eligible, now, pol.SchedulerAlg)
		if st.ActiveDrain != nil && st.ActiveDrain.LeaseKey == claim.LeaseKey {
			st.ActiveDrain.ReservedAt = now
		}
	}

	reason := "queued: no fit (" + outcome.rejections.Summary() + ")"
	if req.RequireHostSandbox && outcome.rejections.HostDisabled > 0 && !hasHostCapableWorker(st.Processes) {
		reason = ErrHostSandboxDenied.Error() + "; " + outcome.rejections.Summary()
	} else if _, satisfiable := findDrainTarget(st, pol.SchedulerAlg, claim); !satisfiable {
		reason = "insufficient cluster capacity: " + reason
	}
	return claim, reason
}

// Release idempotently returns an active slot lease or closes the drain
// reservation the released claim was holding.
func Release(st *State, pol Policy, req *regtypes.ReleaseSlotReq, now time.Time) (Verdict, *regtypes.ReleaseSlotResp, error) {
	if req == nil {
		return ReleaseAlreadyEmpty, nil, errors.New("registry: release slot request is nil")
	}
	pol = pol.Normalized()
	leaseID := strings.TrimSpace(req.LeaseID)
	leaseKey := strings.TrimSpace(req.LeaseKey)
	if leaseID == "" && leaseKey == "" {
		return ReleaseAlreadyEmpty, nil, errors.New("registry: lease_id or lease_key is required")
	}
	ensureMaps(st)
	if leaseID == "" {
		leaseID = st.LeaseKeys[leaseKey]
	}
	if leaseID == "" {
		return releaseQueuedOrClosed(st, pol, leaseKey, now)
	}
	released, exists := st.Leases[leaseID]
	if !exists {
		// A stale LeaseID must not tombstone a key whose live lease it does not
		// name, and it must not leave a queued claim stranded. Fence the mismatch
		// before any write; only a genuinely queued key keeps the cancellation path.
		if leaseKey != "" {
			if _, live := st.LeaseKeys[leaseKey]; live {
				return ReleaseAlreadyEmpty, nil, regtypes.ErrLeaseIDMismatch
			}
		}
		return releaseQueuedOrClosed(st, pol, leaseKey, now)
	}
	if leaseKey != "" && released.LeaseKey != leaseKey {
		return ReleaseAlreadyEmpty, nil, regtypes.ErrLeaseIDMismatch
	}
	// Expose the lease record's canonical key to the generated control projection. A release
	// by LeaseID alone otherwise leaves req.LeaseKey empty, and the projection would clear an
	// empty key instead of the closed claim's key.
	req.LeaseKey = released.LeaseKey
	removeLease(st, leaseID)
	closeClaim(st, pol, released.LeaseKey, now)
	emitReleaseDrained(st, released, now)
	return ReleaseFreed, &regtypes.ReleaseSlotResp{Released: true}, nil
}

// emitReleaseDrained announces the clean idle transition after the last slot of a
// worker is released. A worker that turned DEAD never reaches this path.
func emitReleaseDrained(st *State, lease regtypes.SlotLease, now time.Time) {
	if proc, ok := st.Processes[lease.ProcessID]; ok && proc.ActiveSlots == 0 {
		emitDrained(st, proc, regtypes.WorkerDrainReasonTasksCompleted, now)
	}
}

// releaseQueuedOrClosed cancels a still-queued claim before it is granted, dropping
// both its queue entry and any head-of-line reservation it owns, or records the
// third closure path when no live lease or queued reservation matched.
func releaseQueuedOrClosed(st *State, pol Policy, leaseKey string, now time.Time) (Verdict, *regtypes.ReleaseSlotResp, error) {
	clearedDrain := leaseKey != "" && clearDrainFor(st, leaseKey, "")
	if leaseKey != "" && pendingClaimExists(st, leaseKey) {
		removePendingClaim(st, leaseKey)
		ensureDrainReservation(st, drainEligibleClaim(st, pol.SchedulerAlg), now, pol.SchedulerAlg)
		closeClaim(st, pol, leaseKey, now)
		return ReleaseReservation, &regtypes.ReleaseSlotResp{Released: true}, nil
	}
	if clearedDrain {
		ensureDrainReservation(st, drainEligibleClaim(st, pol.SchedulerAlg), now, pol.SchedulerAlg)
	}
	return releaseClosed(st, pol, leaseKey, now)
}

// releaseClosed records the third closure path: neither an active lease nor a queued
// reservation matched, so the release still tombstones the ClaimKey and confirms the
// closure. Without it a lost release would leave an un-tracked claim that could be
// granted again by a late retransmission.
func releaseClosed(st *State, pol Policy, leaseKey string, now time.Time) (Verdict, *regtypes.ReleaseSlotResp, error) {
	if leaseKey == "" {
		return ReleaseAlreadyEmpty, &regtypes.ReleaseSlotResp{Released: false}, nil
	}
	closeClaim(st, pol, leaseKey, now)
	return ReleaseClosed, &regtypes.ReleaseSlotResp{Released: false}, nil
}

// closeClaim records the monotonic closure tombstone of one ClaimKey and the durable
// release witness that outlives it. A key that was never admitted gets a fence anchored at
// the closure time, so an early-closed claim cannot be re-admitted as a stranger once the
// bounded tombstone is collected. That release-only fence is permanently retained and is
// intentionally outside MaxLegacyIssuanceFences, which bounds zero-IssuedAt first
// admissions: evicting it would reopen a post-collection regrant for the same key.
func closeClaim(st *State, pol Policy, leaseKey string, now time.Time) {
	if leaseKey == "" {
		return
	}
	ensureMaps(st)
	st.ClosedClaims[leaseKey] = now
	fence, ok := st.ClaimIssuances[leaseKey]
	if !ok {
		fence = regtypes.ClaimIssuanceFence{
			IssuedAt: now, Deadline: now.Add(pol.MaxClaimLifetime), LegacyIssuedAt: true,
		}
		st.ClaimIssuanceOrder = append(st.ClaimIssuanceOrder, leaseKey)
	}
	fence.ReleasedAt = now
	st.ClaimIssuances[leaseKey] = fence
}

// ArchiveShutdownWorker silently removes a drained shutdown identity. Rejections
// travel as response data so callers can distinguish retries from tombstones.
func ArchiveShutdownWorker(st *State, _ Policy, req *regtypes.ArchiveShutdownWorkerReq, _ time.Time) (regtypes.ArchiveProjection, *regtypes.ArchiveShutdownWorkerResp, error) {
	proj := regtypes.ArchiveProjection{Outcome: regtypes.ArchiveUnchanged}
	if req == nil || strings.TrimSpace(req.ProcessID) == "" {
		return proj, nil, errors.New("registry: process_id is required")
	}
	pid := strings.TrimSpace(req.ProcessID)
	resp := &regtypes.ArchiveShutdownWorkerResp{ProcessID: pid}
	proc, ok := st.Processes[pid]
	switch {
	case !ok:
		resp.Reason, resp.AlreadyGone = regtypes.ArchiveAlreadyGone, true
	case proc.Status == regtypes.StatusDead:
		resp.Reason = regtypes.ArchiveRejectedDead
	case !slices.Contains(proc.Taints, regtypes.TaintShuttingDown):
		resp.Reason = regtypes.ArchiveRejectedNotShuttingDown
	case proc.ActiveSlots != 0 || hasLiveLeaseForProcess(st, pid):
		resp.Reason = regtypes.ArchiveRejectedActiveSlots
	default:
		proj.Outcome = regtypes.ArchiveRemoved
		proj.DrainCleared = clearDrainFor(st, "", pid)
		if proj.DrainCleared {
			st.DrainEpoch++
		}
		delete(st.Processes, pid)
		st.ProbeTargets = slices.DeleteFunc(st.ProbeTargets, func(target regtypes.ProbeTargetSnapshot) bool {
			return target.ProcessID == pid
		})
		resp.Archived = true
	}
	return proj, resp, nil
}

func hasLiveLeaseForProcess(st *State, pid string) bool {
	for _, lease := range st.Leases {
		if lease.ProcessID == pid {
			return true
		}
	}
	return false
}

func archiveIdleShutdown(st *State, pol Policy, proc regtypes.ProcessRecord, now time.Time) bool {
	if proc.ActiveSlots != 0 || !slices.Contains(proc.Taints, regtypes.TaintShuttingDown) {
		return false
	}
	proj, _, _ := ArchiveShutdownWorker(st, pol, &regtypes.ArchiveShutdownWorkerReq{ProcessID: proc.ProcessID}, now)
	return proj.Outcome == regtypes.ArchiveRemoved
}

// AdjudicateProbe applies out-of-turn probe outcomes behind the freshness and
// nonce fences.
func AdjudicateProbe(st *State, pol Policy, req *regtypes.ReportProbeResultsReq, now time.Time) (Verdict, *regtypes.ReportProbeResultsResp, error) {
	proj, resp, err := adjudicateProbeCore(st, pol, req, now)
	switch proj.Outcome {
	case regtypes.ProbeArchived:
		return ProbeArchived, resp, err
	case regtypes.ProbeFailed:
		return ProbeFailed, resp, err
	case regtypes.ProbeHealed:
		return ProbeHealed, resp, err
	default:
		return ProbeStale, resp, err
	}
}

// AdjudicateProbeWithProjection returns the typed probe projection carrying the
// affected worker and whether the drain was actually cleared by this probe.
func AdjudicateProbeWithProjection(st *State, snap regtypes.ControlSnapshot, pol Policy, req *regtypes.ReportProbeResultsReq, now time.Time) (regtypes.ProbeProjection, *regtypes.ReportProbeResultsResp, error) {
	proj, resp, err := adjudicateProbeCore(st, pol, req, now)
	if st != nil {
		st.DrainEpoch = snap.DrainEpoch
		if proj.DrainCleared {
			st.DrainEpoch = snap.DrainEpoch + 1
		}
	}
	return proj, resp, err
}

func adjudicateProbeCore(st *State, pol Policy, req *regtypes.ReportProbeResultsReq, now time.Time) (regtypes.ProbeProjection, *regtypes.ReportProbeResultsResp, error) {
	if req == nil {
		return regtypes.ProbeProjection{Outcome: regtypes.ProbeStale}, nil, errors.New("registry: report probe results request is nil")
	}
	pol = pol.Normalized()
	ensureMaps(st)
	drainBefore := drainFingerprint(st.ActiveDrain)
	verdict := regtypes.ProbeStale
	workerID := ""
	deadProcesses := 0
	for _, item := range req.Results {
		mutated, becameDead := applyProbeOutcome(st, pol, item, true, now)
		if !mutated {
			continue
		}
		pid := strings.TrimSpace(item.ProcessID)
		_, present := st.Processes[pid]
		switch {
		case becameDead:
			deadProcesses++
			verdict, workerID = regtypes.ProbeFailed, pid
		case !present && verdict != regtypes.ProbeFailed:
			verdict, workerID = regtypes.ProbeArchived, pid
		case verdict == regtypes.ProbeStale:
			verdict, workerID = regtypes.ProbeHealed, pid
		}
	}
	proj := regtypes.ProbeProjection{Outcome: verdict, WorkerID: workerID}
	proj.DrainCleared = drainBefore != "" && drainFingerprint(st.ActiveDrain) == ""
	return proj, &regtypes.ReportProbeResultsResp{DeadProcesses: deadProcesses}, nil
}

// applyProbeOutcome applies a probe result to a live record, enforcing the
// heartbeat freshness fence and, when requireNonce is set, the one-shot
// ProbeNonce fence.
func applyProbeOutcome(st *State, pol Policy, item regtypes.ProbeResultItem, requireNonce bool, probeTime time.Time) (bool, bool) {
	processID := strings.TrimSpace(item.ProcessID)
	proc, ok := st.Processes[processID]
	if !ok || (proc.Status != regtypes.StatusSuspect && proc.Status != regtypes.StatusHealthy) {
		return false, false
	}
	// Fence 1: a fresh heartbeat arrived while the probe was in flight.
	if proc.LastHeartbeatAt.After(item.SnapshotHeartbeated) {
		return false, false
	}
	if requireNonce {
		// Fence 2: the nonce must be exactly the one currently in flight and not
		// yet consumed.
		if item.ProbeNonce == 0 || item.ProbeNonce != proc.ProbeNonce || proc.ProbeDispatchedAt.IsZero() {
			return false, false
		}
		proc.ProbeDispatchedAt = time.Time{}
	}
	if !item.Healthy && archiveIdleShutdown(st, pol, proc, probeTime) {
		return true, false
	}
	if proc.Status != regtypes.StatusSuspect {
		return false, false
	}
	if item.Healthy {
		proc.Status = regtypes.StatusHealthy
		proc.ConsecutiveFailures = 0
		proc.LastProbeError = ""
		if probeTime.After(proc.LastHeartbeatAt) {
			proc.LastHeartbeatAt = probeTime
		}
		st.Processes[processID] = proc
		emitLivenessChanged(st, regtypes.StatusSuspect, proc, 0, probeTime)
		return true, false
	}
	proc.ConsecutiveFailures++
	proc.LastProbeError = item.ErrorMessage
	if proc.ConsecutiveFailures >= pol.DeadThreshold {
		proc.Status = regtypes.StatusDead
		proc.ActiveSlots = 0
		deadAt := probeTime
		proc.DeadAt = &deadAt
		proc.ProbeDispatchedAt = time.Time{}
		st.Processes[processID] = proc
		clearDrainFor(st, "", processID)
		reason := fmt.Sprintf("probe threshold exceeded (%d): %s", pol.DeadThreshold, item.ErrorMessage)
		purged := purgeProcessLeases(st, processID, reason, probeTime)
		// A crash is a liveness transition, never a drain: the worker did not go
		// idle, it disappeared with its tasks still running.
		emitLivenessChanged(st, regtypes.StatusSuspect, proc, len(purged), probeTime)
		return true, true
	}
	st.Processes[processID] = proc
	return true, false
}

// Sweep runs the periodic liveness pass and then reconciles the drain
// reservation the reminder generation names. It records the SUSPECT snapshot the
// actor must probe out of turn and reports SweepApplied when the reservation was
// closed by this sweep.
func Sweep(st *State, pol Policy, epoch uint64, now time.Time) (Verdict, bool) {
	proj, hasTargets := sweepCore(st, pol, epoch, now)
	if proj.Outcome == regtypes.SweepArchived {
		return SweepArchived, hasTargets
	}
	if proj.Outcome == regtypes.SweepApplied || proj.Outcome == regtypes.SweepPruned {
		return SweepApplied, hasTargets
	}
	return SweepSkipped, hasTargets
}

// SweepWithProjection returns the typed post-sweep projection separating
// issuance/retired-owner cleanup from an actual drain mutation.
func SweepWithProjection(st *State, snap regtypes.ControlSnapshot, pol Policy, epoch uint64, now time.Time) (regtypes.SweepProjection, bool) {
	proj, hasTargets := sweepCore(st, pol, epoch, now)
	if st != nil {
		st.DrainEpoch = snap.DrainEpoch
		if proj.DrainCleared {
			st.DrainEpoch = snap.DrainEpoch + 1
		}
	}
	return proj, hasTargets
}

func sweepCore(st *State, pol Policy, epoch uint64, now time.Time) (regtypes.SweepProjection, bool) {
	pol = pol.Normalized()
	ensureMaps(st)
	drainBefore := drainFingerprint(st.ActiveDrain)
	// Prune BEFORE status marking so a record that becomes DEAD in this same
	// sweep can never be evicted by the retention pass it just triggered.
	pruneDeadRecords(st, now)
	targets := make([]regtypes.ProbeTargetSnapshot, 0)
	grace := pol.PingTimeout + 2*time.Second

	archived := ""
	for pid, proc := range st.Processes {
		expired := proc.Status == regtypes.StatusHealthy && now.Sub(proc.LastHeartbeatAt) >= pol.SuspectTimeout
		if (expired || proc.Status == regtypes.StatusSuspect) && archiveIdleShutdown(st, pol, proc, now) {
			if archived == "" || pid < archived {
				archived = pid
			}
			continue
		}
		if expired {
			proc.Status = regtypes.StatusSuspect
			st.Processes[pid] = proc
			// A reservation is only justified while its target is HEALTHY: clear it
			// on every transition that leaves HEALTHY so a later probe recovery
			// cannot revive a stale drain.
			clearDrainFor(st, "", pid)
			emitLivenessChanged(st, regtypes.StatusHealthy, proc, 0, now)
		}
		if proc.Status != regtypes.StatusSuspect {
			continue
		}
		// Skip a probe that is still in flight: the previous ping has not yet
		// exceeded its own timeout plus a grace margin.
		if !proc.ProbeDispatchedAt.IsZero() && now.Sub(proc.ProbeDispatchedAt) < grace {
			continue
		}
		proc.ProbeNonce++
		proc.ProbeDispatchedAt = now
		st.Processes[pid] = proc
		targets = append(targets, regtypes.ProbeTargetSnapshot{
			ProcessID:           proc.ProcessID,
			AppID:               proc.AppID,
			ProbeNonce:          proc.ProbeNonce,
			SnapshotHeartbeated: proc.LastHeartbeatAt,
		})
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].ProcessID < targets[j].ProcessID })
	st.ProbeTargets = targets

	// The sweep is the authoritative expiry tick for the drain reservation and the
	// ClosedClaims tombstones. Queued claims themselves never expire by time: a claim
	// that legally entered PendingQueue waits as long as GPU capacity takes.
	prunePendingClaims(st, pol, now)
	pruneClosedClaims(st, now, pol.ClosedClaimTTL)
	pruned, collectOwner := pruneClaimIssuancesForSweep(st, now)
	if epoch != 0 && st.ActiveDrain != nil && st.ActiveDrain.ReservedAt.IsZero() {
		// A reminder generation cannot outlive the reservation it was armed for.
		clearDrainFor(st, st.ActiveDrain.LeaseKey, "")
	}
	drainCleared := drainBefore != "" && drainFingerprint(st.ActiveDrain) == ""
	proj := regtypes.SweepProjection{Outcome: regtypes.SweepSkipped, OwnerKey: collectOwner, DrainCleared: drainCleared, WorkerID: archived}
	switch {
	case archived != "":
		proj.Outcome = regtypes.SweepArchived
	case drainCleared:
		proj.Outcome = regtypes.SweepApplied
	case pruned || collectOwner != "":
		proj.Outcome = regtypes.SweepPruned
	}
	return proj, len(targets) > 0
}

// pruneClaimIssuancesForSweep prunes expired issuance evidence and, when a
// retired fence was its owner's last evidence, reports that owner so control
// can delete the matching OwnerActiveGen entry in the same transition.
func pruneClaimIssuancesForSweep(st *State, now time.Time) (bool, string) {
	if len(st.ClaimIssuances) == 0 {
		return false, ""
	}
	expiredRetired := expiredRetiredIssuances(st, now)
	collectOwner, deferOwners := sweepOwnerCollectionTargets(st, expiredRetired, now)
	pruned := pruneExpiredIssuanceFences(st, now, deferOwners)
	if !pruned {
		return false, ""
	}
	compactClaimIssuanceOrder(st)
	return true, collectOwner
}

func expiredRetiredIssuances(st *State, now time.Time) map[string][]string {
	expiredRetired := make(map[string][]string)
	for key, fence := range st.ClaimIssuances {
		if claimIssuanceRelevant(fence, now) || fence.RetiredAt.IsZero() {
			continue
		}
		if owner := OwnerScopeKeyFor(fence.OwnerNamespace, fence.OwnerKind, fence.RunID, fence.NodeAddr); owner != "" {
			expiredRetired[owner] = append(expiredRetired[owner], key)
		}
	}
	return expiredRetired
}

func sweepOwnerCollectionTargets(st *State, expiredRetired map[string][]string, now time.Time) (string, map[string]struct{}) {
	collectOwner := ""
	owners := make([]string, 0, len(expiredRetired))
	for owner := range expiredRetired {
		if ownerHasOtherEvidence(st, owner, now) {
			continue
		}
		owners = append(owners, owner)
	}
	sort.Strings(owners)
	if len(owners) > 0 {
		collectOwner = owners[0]
	}
	deferOwners := make(map[string]struct{})
	for owner := range expiredRetired {
		if owner != collectOwner && !ownerHasOtherEvidence(st, owner, now) {
			deferOwners[owner] = struct{}{}
		}
	}
	return collectOwner, deferOwners
}

func pruneExpiredIssuanceFences(st *State, now time.Time, deferOwners map[string]struct{}) bool {
	pruned := false
	for key, fence := range st.ClaimIssuances {
		if claimIssuanceRelevant(fence, now) {
			continue
		}
		if owner := OwnerScopeKeyFor(fence.OwnerNamespace, fence.OwnerKind, fence.RunID, fence.NodeAddr); owner != "" {
			if _, deferIt := deferOwners[owner]; deferIt {
				continue
			}
		}
		delete(st.ClaimIssuances, key)
		pruned = true
	}
	return pruned
}

func compactClaimIssuanceOrder(st *State) {
	kept := st.ClaimIssuanceOrder[:0]
	for _, key := range st.ClaimIssuanceOrder {
		if _, ok := st.ClaimIssuances[key]; ok {
			kept = append(kept, key)
		}
	}
	st.ClaimIssuanceOrder = kept
}

func ownerHasOtherEvidence(st *State, owner string, now time.Time) bool {
	for _, lease := range st.Leases {
		if OwnerScopeKeyFor(lease.OwnerNamespace, lease.OwnerKind, lease.RunID, lease.NodeAddr) == owner {
			return true
		}
	}
	for _, fence := range st.ClaimIssuances {
		if fence.RetiredAt.IsZero() {
			continue
		}
		if !claimIssuanceRelevant(fence, now) {
			continue
		}
		if OwnerScopeKeyFor(fence.OwnerNamespace, fence.OwnerKind, fence.RunID, fence.NodeAddr) == owner {
			return true
		}
	}
	return false
}

// Reconcile applies the load-time repairs the legacy actor performed on every
// read: expired DEAD records and stale pending claims are evicted in place.
// The caller decides whether the repaired state is worth persisting.
func Reconcile(st *State, pol Policy, now time.Time) bool {
	pol = pol.Normalized()
	ensureMaps(st)
	dead := pruneDeadRecords(st, now)
	before := len(st.PendingQueue)
	prunePendingClaims(st, pol, now)
	closed := pruneClosedClaims(st, now, pol.ClosedClaimTTL)
	evidenced := pruneClaimIssuances(st, now)
	return dead || closed || evidenced || len(st.PendingQueue) != before
}

// Project reconciles a copy of the state and renders the operator projection.
func Project(st *State, pol Policy, now time.Time) *regtypes.ListProcessesResp {
	pol = pol.Normalized()
	working := st.Clone()
	ensureMaps(&working)
	pruneDeadRecords(&working, now)
	prunePendingClaims(&working, pol, now)
	pruneClosedClaims(&working, now, pol.ClosedClaimTTL)
	pruneClaimIssuances(&working, now)

	procs := make([]regtypes.ProcessRecord, 0, len(working.Processes))
	for _, p := range working.Processes {
		p.Attributes = cloneAttributes(p.Attributes)
		p.Devices = devicehealth.Clone(p.Devices)
		p.Taints = cloneStrings(p.Taints)
		p.SupportedExecutors = cloneStrings(p.SupportedExecutors)
		procs = append(procs, p)
	}
	sort.Slice(procs, func(i, j int) bool { return procs[i].ProcessID < procs[j].ProcessID })

	leases := make([]regtypes.SlotLease, 0, len(working.Leases))
	for _, l := range working.Leases {
		leases = append(leases, l)
	}
	sort.Slice(leases, func(i, j int) bool { return leases[i].LeaseID < leases[j].LeaseID })

	pending := clonePendingQueue(working.PendingQueue)
	sort.SliceStable(pending, func(i, j int) bool {
		if !pending[i].RequestedAt.Equal(pending[j].RequestedAt) {
			return pending[i].RequestedAt.Before(pending[j].RequestedAt)
		}
		return pending[i].LeaseKey < pending[j].LeaseKey
	})

	return &regtypes.ListProcessesResp{
		Processes:    procs,
		Leases:       leases,
		PendingQueue: pending,
		ActiveDrain:  cloneDrainReservation(working.ActiveDrain),
	}
}

// UnpublishedDeadAcks returns the notices the durable outbox still owes,
// in FIFO order.
func (s State) UnpublishedDeadAcks() []regtypes.PendingDeadNotice {
	out := make([]regtypes.PendingDeadNotice, 0, len(s.PendingDeadAcks))
	for _, notice := range s.PendingDeadAcks {
		if slices.Contains(s.PublishedDeadAcks, notice.MessageID) {
			continue
		}
		out = append(out, notice)
	}
	return out
}

// DeadNotice returns one retained dead notice by its durable message id.
func (s State) DeadNotice(messageID string) (regtypes.PendingDeadNotice, bool) {
	for _, notice := range s.PendingDeadAcks {
		if notice.MessageID == messageID {
			return notice, true
		}
	}
	return regtypes.PendingDeadNotice{}, false
}

// DeadNotices returns every retained dead notice in FIFO order, published or not.
func (s State) DeadNotices() []regtypes.PendingDeadNotice {
	return slices.Clone(s.PendingDeadAcks)
}

// DeadAckPublished reports whether a notice already has a durable outbox row.
func (s State) DeadAckPublished(messageID string) bool {
	return slices.Contains(s.PublishedDeadAcks, messageID)
}

// MarkDeadAckPublished records that a notice was handed to the durable outbox.
func MarkDeadAckPublished(s *State, messageID string) {
	if messageID == "" || slices.Contains(s.PublishedDeadAcks, messageID) {
		return
	}
	s.PublishedDeadAcks = append(s.PublishedDeadAcks, messageID)
	// Keep the ledger bounded: a consumed notice leaves the FIFO, so the ledger
	// only needs to remember notices that may still have a live outbox row.
	if len(s.PublishedDeadAcks) > MaxPendingDeadAcks {
		s.PublishedDeadAcks = s.PublishedDeadAcks[len(s.PublishedDeadAcks)-MaxPendingDeadAcks:]
	}
}

// RemoveDeadAck drops one acknowledged notice and its published marker.
func RemoveDeadAck(s *State, messageID string) bool {
	removed := false
	for i, notice := range s.PendingDeadAcks {
		if notice.MessageID != messageID {
			continue
		}
		s.PendingDeadAcks = append(s.PendingDeadAcks[:i], s.PendingDeadAcks[i+1:]...)
		removed = true
		break
	}
	if idx := slices.Index(s.PublishedDeadAcks, messageID); idx >= 0 {
		s.PublishedDeadAcks = append(s.PublishedDeadAcks[:idx], s.PublishedDeadAcks[idx+1:]...)
	}
	return removed
}

// leaseResponse renders a granted claim from its persisted lease.
func leaseResponse(lease regtypes.SlotLease) *regtypes.ClaimSlotResp {
	return &regtypes.ClaimSlotResp{
		Granted:          true,
		LeaseID:          lease.LeaseID,
		LeaseKey:         lease.LeaseKey,
		ProcessID:        lease.ProcessID,
		AppID:            lease.AppID,
		OwnerNamespace:   lease.OwnerNamespace,
		OwnerKind:        lease.OwnerKind,
		RunID:            lease.RunID,
		NodeAddr:         lease.NodeAddr,
		MilliCPU:         lease.MilliCPU,
		MemoryBytes:      lease.MemoryBytes,
		DeviceIDs:        cloneStrings(lease.DeviceIDs),
		AllocatedDevices: slices.Clone(lease.AllocatedDevices),
	}
}

func allocatedDevicesForLease(groups []wontonsched.NodeDeviceGroup, deviceIDs []string) []model.AllocatedDevice {
	if len(deviceIDs) == 0 {
		return nil
	}
	byID := make(map[string]model.AllocatedDevice, len(deviceIDs))
	for _, g := range groups {
		for _, inst := range g.Instances {
			byID[inst.ID] = model.AllocatedDevice{Vendor: g.Vendor, Type: g.Type, ID: inst.ID}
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

func hasHostCapableWorker(processes map[string]regtypes.ProcessRecord) bool {
	for _, proc := range processes {
		if proc.Status == regtypes.StatusHealthy && proc.AllowHostSandbox {
			return true
		}
	}
	return false
}

// removeLease frees one lease and decrements its owner's slot count.
func removeLease(st *State, leaseID string) {
	lease, ok := st.Leases[leaseID]
	if !ok {
		return
	}
	delete(st.Leases, leaseID)
	if mappedID, exists := st.LeaseKeys[lease.LeaseKey]; exists && mappedID == leaseID {
		delete(st.LeaseKeys, lease.LeaseKey)
	}
	if proc, exists := st.Processes[lease.ProcessID]; exists {
		if proc.ActiveSlots > 0 {
			proc.ActiveSlots--
		}
		st.Processes[lease.ProcessID] = proc
	}
}

// purgeProcessLeases drops every lease of one DEAD process and records the
// durable dead-owner notices for the affected owners.
func takeProcessLeases(st *State, processID string) []regtypes.SlotLease {
	purged := make([]regtypes.SlotLease, 0)
	for leaseID, lease := range st.Leases {
		if lease.ProcessID != processID {
			continue
		}
		purged = append(purged, lease)
		delete(st.Leases, leaseID)
		if mappedID, ok := st.LeaseKeys[lease.LeaseKey]; ok && mappedID == leaseID {
			delete(st.LeaseKeys, lease.LeaseKey)
		}
	}
	sort.Slice(purged, func(i, j int) bool { return purged[i].LeaseID < purged[j].LeaseID })
	return purged
}

func mergeLeaseFence(fence *regtypes.ClaimIssuanceFence, lease regtypes.SlotLease) {
	if fence.OwnerNamespace == "" {
		fence.OwnerNamespace = lease.OwnerNamespace
	}
	if fence.OwnerKind == "" {
		fence.OwnerKind = lease.OwnerKind
	}
	if fence.RunID == "" {
		fence.RunID = lease.RunID
	}
	if fence.NodeAddr == "" {
		fence.NodeAddr = lease.NodeAddr
	}
	// A missing or collected original fence was timestamped first admission: carry the
	// purged lease's immutable timing into the retirement witness so it cannot be
	// mistaken for a legacy zero-IssuedAt request and refreshed into a fresh deadline.
	if fence.LegacyIssuedAt {
		return
	}
	if fence.IssuedAt.IsZero() {
		fence.IssuedAt = lease.ClaimIssuedAt
	}
	if fence.Deadline.IsZero() {
		fence.Deadline = lease.ClaimDeadline
	}
}

func purgeProcessLeases(st *State, processID, reason string, now time.Time) []regtypes.SlotLease {
	purged := takeProcessLeases(st, processID)
	for _, lease := range purged {
		// Retain the owner identity on the fence for a bounded retirement window so the
		// later ReleaseClosed can still locate and clean the control projection, without
		// tombstoning the key against a fresh admission after the worker died.
		ensureMaps(st)
		fence, ok := st.ClaimIssuances[lease.LeaseKey]
		if !ok && lease.LeaseKey != "" {
			st.ClaimIssuanceOrder = append(st.ClaimIssuanceOrder, lease.LeaseKey)
		}
		mergeLeaseFence(&fence, lease)
		fence.RetiredAt = now
		if lease.LeaseKey != "" {
			st.ClaimIssuances[lease.LeaseKey] = fence
		}
		if lease.OwnerActorType == regtypes.EphemeralSyncOwnerActorType {
			// A short synchronous control-plane lease has no durable actor to
			// notify: its owner already returned or will idempotently release the
			// slot, so a dead-ack here would retry forever against a ghost.
			continue
		}
		appendDeadAck(st, lease.OwnerActorType, lease.OwnerActorID, regtypes.WorkerDeadNotification{
			LeaseID:   lease.LeaseID,
			LeaseKey:  lease.LeaseKey,
			ProcessID: lease.ProcessID,
			AppID:     lease.AppID,
			Reason:    reason,
		}, now)
	}
	return purged
}

// appendDeadAck appends one notice to the durable FIFO, deduplicating by
// MessageID and bounding the queue.
func appendDeadAck(st *State, ownerType, ownerID string, notice regtypes.WorkerDeadNotification, createdAt time.Time) {
	if strings.TrimSpace(ownerType) == "" || strings.TrimSpace(ownerID) == "" {
		return
	}
	messageID := regtypes.PendingDeadMessageID(ownerType, ownerID, notice)
	for _, existing := range st.PendingDeadAcks {
		if existing.MessageID == messageID {
			return
		}
	}
	if len(st.PendingDeadAcks) >= MaxPendingDeadAcks {
		evicted := st.PendingDeadAcks[0]
		st.PendingDeadAcks = st.PendingDeadAcks[1:]
		if idx := slices.Index(st.PublishedDeadAcks, evicted.MessageID); idx >= 0 {
			st.PublishedDeadAcks = append(st.PublishedDeadAcks[:idx], st.PublishedDeadAcks[idx+1:]...)
		}
	}
	st.PendingDeadAcks = append(st.PendingDeadAcks, regtypes.PendingDeadNotice{
		MessageID:      messageID,
		OwnerActorType: ownerType,
		OwnerActorID:   ownerID,
		Notice:         notice,
		CreatedAt:      createdAt,
	})
}
