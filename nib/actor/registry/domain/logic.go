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
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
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
	maxConc := req.MaxConcurrency
	if maxConc <= 0 {
		maxConc = WorkerMaxConcurrency
	}
	arch := strings.TrimSpace(req.Arch)
	taints, err := normalizeTaintRequest(req.Taints)
	if err != nil {
		return RegisterDeadRejected, nil, fmt.Errorf("registry: invalid taint set: %w", err)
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
		resp := &regtypes.HeartbeatResp{Status: regtypes.StatusDead, FenceRequired: true}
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
		Status:        regtypes.StatusHealthy,
		FenceRequired: false,
		Taints:        cloneStrings(proc.Taints),
		TaintsKnown:   true,
	}, nil
}

// Suspect downgrades a HEALTHY worker to SUSPECT without purging its leases.
func Suspect(st *State, req *regtypes.ReportSuspectReq, now time.Time) (Verdict, *regtypes.ReportSuspectResp, error) {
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
func normalizeTaintRequest(tokens []string) ([]string, error) {
	if len(tokens) == 0 {
		return nil, nil
	}
	cleaned := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if trimmed := strings.TrimSpace(token); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	return corespec.NormalizeTaintSet(cleaned)
}

// UpdateTaints replaces, unions or subtracts one live worker's taint set and
// re-derives the head-of-line drain reservation from the new tolerance relation.
//
// Validation happens strictly before any mutation so a rejected request can
// never leave a half-applied taint set behind.
func UpdateTaints(st *State, pol Policy, req *regtypes.UpdateTaintsReq, now time.Time) (Verdict, *regtypes.UpdateTaintsResp, error) {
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
	next, err := buildTaintSet(proc.Taints, mode, set, add, remove)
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

func buildTaintSet(previous []string, mode regtypes.TaintUpdateMode, set, add, remove []string) ([]string, error) {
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
	next, err := corespec.NormalizeTaintSet(next)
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

// Claim idempotently returns an existing valid lease for LeaseKey or places the
// claim on the best-scoring worker across the six-dimension funnel.
func Claim(st *State, pol Policy, req *regtypes.ClaimSlotReq, now time.Time) (Verdict, *regtypes.ClaimSlotResp, error) {
	if req == nil {
		return ClaimRejected, nil, errors.New("registry: claim slot request is nil")
	}
	pol = pol.Normalized()
	leaseKey, ownerType, ownerID, requiredArch, err := validateDomainClaim(req)
	if err != nil {
		return ClaimRejected, nil, err
	}

	ensureMaps(st)
	pruneDeadRecords(st, now)
	prunePendingClaims(st, now, pol.SchedulerAlg)

	if verdict, resp, handled := reuseDomainLease(st, leaseKey, req); handled {
		return verdict, resp, nil
	}

	milliCPU, memoryBytes := resolveDemand(req.MilliCPU, req.MemoryBytes)
	outcome := rankCandidates(st, pol.SchedulerAlg, req, milliCPU, memoryBytes, requiredArch)
	if outcome.found {
		verdict, lease := grantDomainClaim(st, req, leaseKey, ownerType, ownerID, now, milliCPU, memoryBytes, outcome)
		return verdict, leaseResponse(lease), nil
	}

	if req.NoQueue {
		// A short out-of-turn probe (poll_trap) must be able to ask "is a slot free
		// right now?" without reserving a worker, queueing a claim or writing state.
		return ClaimNoFit, domainNoQueueResponse(req, leaseKey, milliCPU, memoryBytes, outcome), nil
	}

	_, reason := queueDomainClaim(st, pol, req, leaseKey, milliCPU, memoryBytes, now, outcome)
	return ClaimQueued, &regtypes.ClaimSlotResp{
		Granted:         false,
		LeaseKey:        leaseKey,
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
func reuseDomainLease(st *State, leaseKey string, req *regtypes.ClaimSlotReq) (Verdict, *regtypes.ClaimSlotResp, bool) {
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
	clearDrainFor(st, existingLease.LeaseKey, "")
	return ClaimIdempotent, leaseResponse(existingLease), true
}

// grantDomainClaim persists a new lease and returns the grant verdict and the new lease.
func grantDomainClaim(st *State, req *regtypes.ClaimSlotReq, leaseKey, ownerType, ownerID string, now time.Time, milliCPU int64, memoryBytes uint64, outcome placementOutcome) (Verdict, regtypes.SlotLease) {
	lease := regtypes.SlotLease{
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

func queueDomainClaim(st *State, pol Policy, req *regtypes.ClaimSlotReq, leaseKey string, milliCPU int64, memoryBytes uint64, now time.Time, outcome placementOutcome) (*regtypes.PendingClaim, string) {
	claim := upsertPendingClaim(st, req, milliCPU, memoryBytes, now, outcome.rejections)
	ensureDrainReservation(st, drainEligibleClaim(st, pol.SchedulerAlg), now, pol.SchedulerAlg)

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
		// A caller may cancel a still-queued claim before it is granted: drop its
		// queue entry and any head-of-line reservation it owns so it can never
		// wedge the cluster.
		if leaseKey != "" && pendingClaimExists(st, leaseKey) {
			removePendingClaim(st, leaseKey)
			clearDrainFor(st, leaseKey, "")
			ensureDrainReservation(st, drainEligibleClaim(st, pol.SchedulerAlg), now, pol.SchedulerAlg)
			return ReleaseReservation, &regtypes.ReleaseSlotResp{Released: true}, nil
		}
		return ReleaseAlreadyEmpty, &regtypes.ReleaseSlotResp{Released: false}, nil
	}
	if _, exists := st.Leases[leaseID]; !exists {
		return ReleaseAlreadyEmpty, &regtypes.ReleaseSlotResp{Released: false}, nil
	}
	released, hasOwner := st.Leases[leaseID]
	removeLease(st, leaseID)
	if hasOwner {
		if proc, ok := st.Processes[released.ProcessID]; ok && proc.ActiveSlots == 0 {
			// A worker that just finished its last task is drained: idle and
			// awaiting operator action. A worker that turns DEAD never reaches this
			// branch, so a crash can never be mistaken for a clean drain.
			emitDrained(st, proc, regtypes.WorkerDrainReasonTasksCompleted, now)
		}
	}
	return ReleaseFreed, &regtypes.ReleaseSlotResp{Released: true}, nil
}

// AdjudicateProbe applies out-of-turn probe outcomes behind the freshness and
// nonce fences.
func AdjudicateProbe(st *State, pol Policy, req *regtypes.ReportProbeResultsReq, now time.Time) (Verdict, *regtypes.ReportProbeResultsResp, error) {
	if req == nil {
		return ProbeStale, nil, errors.New("registry: report probe results request is nil")
	}
	pol = pol.Normalized()
	ensureMaps(st)
	verdict := ProbeStale
	deadProcesses := 0
	for _, item := range req.Results {
		mutated, becameDead := applyProbeOutcome(st, pol, item, true, now)
		if becameDead {
			deadProcesses++
			verdict = ProbeFailed
			continue
		}
		if mutated && verdict != ProbeFailed {
			verdict = ProbeHealed
		}
	}
	return verdict, &regtypes.ReportProbeResultsResp{DeadProcesses: deadProcesses}, nil
}

// applyProbeOutcome applies one probe outcome to a SUSPECT record, enforcing the
// heartbeat freshness fence and, when requireNonce is set, the one-shot
// ProbeNonce fence.
func applyProbeOutcome(st *State, pol Policy, item regtypes.ProbeResultItem, requireNonce bool, probeTime time.Time) (bool, bool) {
	processID := strings.TrimSpace(item.ProcessID)
	proc, ok := st.Processes[processID]
	if !ok || proc.Status != regtypes.StatusSuspect {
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
	pol = pol.Normalized()
	ensureMaps(st)
	// Prune BEFORE status marking so a record that becomes DEAD in this same
	// sweep can never be evicted by the retention pass it just triggered.
	pruneDeadRecords(st, now)
	targets := make([]regtypes.ProbeTargetSnapshot, 0)
	grace := pol.PingTimeout + 2*time.Second

	for pid, proc := range st.Processes {
		if proc.Status == regtypes.StatusHealthy && now.Sub(proc.LastHeartbeatAt) >= pol.SuspectTimeout {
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

	// The sweep is the authoritative expiry tick for queue entries and their
	// reservation.
	drainBefore := st.ActiveDrain != nil
	prunePendingClaims(st, now, pol.SchedulerAlg)
	if epoch != 0 && st.ActiveDrain != nil && st.ActiveDrain.ReservedAt.IsZero() {
		// A reminder generation cannot outlive the reservation it was armed for.
		clearDrainFor(st, st.ActiveDrain.LeaseKey, "")
	}
	if drainBefore && st.ActiveDrain == nil {
		return SweepApplied, len(targets) > 0
	}
	return SweepSkipped, len(targets) > 0
}

// Reconcile applies the load-time repairs the legacy actor performed on every
// read: expired DEAD records and stale pending claims are evicted in place.
// The caller decides whether the repaired state is worth persisting.
func Reconcile(st *State, pol Policy, now time.Time) bool {
	pol = pol.Normalized()
	ensureMaps(st)
	dead := pruneDeadRecords(st, now)
	before := len(st.PendingQueue)
	prunePendingClaims(st, now, pol.SchedulerAlg)
	return dead || len(st.PendingQueue) != before
}

// Project reconciles a copy of the state and renders the operator projection.
func Project(st *State, pol Policy, now time.Time) *regtypes.ListProcessesResp {
	pol = pol.Normalized()
	working := st.Clone()
	ensureMaps(&working)
	pruneDeadRecords(&working, now)
	prunePendingClaims(&working, now, pol.SchedulerAlg)

	procs := make([]regtypes.ProcessRecord, 0, len(working.Processes))
	for _, p := range working.Processes {
		p.Attributes = cloneAttributes(p.Attributes)
		p.Devices = devicehealth.Clone(p.Devices)
		p.Taints = cloneStrings(p.Taints)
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
		RunID:            lease.RunID,
		NodeAddr:         lease.NodeAddr,
		MilliCPU:         lease.MilliCPU,
		MemoryBytes:      lease.MemoryBytes,
		DeviceIDs:        cloneStrings(lease.DeviceIDs),
		AllocatedDevices: slices.Clone(lease.AllocatedDevices),
	}
}

func allocatedDevicesForLease(groups []wontonsched.NodeDeviceGroup, deviceIDs []string) []sandboxspec.AllocatedDevice {
	if len(deviceIDs) == 0 {
		return nil
	}
	byID := make(map[string]sandboxspec.AllocatedDevice, len(deviceIDs))
	for _, g := range groups {
		for _, inst := range g.Instances {
			byID[inst.ID] = sandboxspec.AllocatedDevice{Vendor: g.Vendor, Type: g.Type, ID: inst.ID}
		}
	}
	out := make([]sandboxspec.AllocatedDevice, 0, len(deviceIDs))
	for _, id := range deviceIDs {
		if dev, ok := byID[id]; ok {
			out = append(out, dev)
		} else {
			out = append(out, sandboxspec.AllocatedDevice{ID: id})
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
func purgeProcessLeases(st *State, processID, reason string, now time.Time) []regtypes.SlotLease {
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
	for _, lease := range purged {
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
