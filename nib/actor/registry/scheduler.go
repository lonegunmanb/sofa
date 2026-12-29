package registry

import (
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/model"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
)

// normalizeSchedulerAlg maps an unset or unknown strategy onto the package default so an
// embedder with a stale config can never wedge placement. The CLI validates the flag itself
// and reports the valid values to operators.
func normalizeSchedulerAlg(alg wontonsched.ScoringStrategy) wontonsched.ScoringStrategy {
	switch alg {
	case wontonsched.ScoringBinPack, wontonsched.ScoringSpread:
		return alg
	default:
		return DefaultSchedulerAlg
	}
}

// defaultFallbackCapacityUnits decouples fallback capacity from the safety guard.
const defaultFallbackCapacityUnits = 10

// resolveDemand applies the wontonsched billing floor to a claim's demand.
func resolveDemand(milliCPU int64, memoryBytes uint64) (int64, uint64) {
	return wontonsched.ApplyBillingFloor(milliCPU, memoryBytes)
}

// processCapacity resolves a worker's schedulable capacity. A worker that reports no
// allocatable capacity (stub or legacy registration) gets defaultFallbackCapacityUnits
// floor-sized units so it stays schedulable without scaling by the safety guard.
func processCapacity(proc ProcessRecord) wontonsched.ResourceTuple {
	cpu := proc.AllocatableMilliCPU
	if cpu <= 0 {
		cpu = int64(defaultFallbackCapacityUnits) * wontonsched.DefaultFloorMilliCPU
	}
	memory := proc.AllocatableMemoryBytes
	if memory == 0 {
		memory = uint64(defaultFallbackCapacityUnits) * uint64(wontonsched.DefaultFloorMemoryBytes)
	}
	return wontonsched.ResourceTuple{MilliCPU: cpu, MemoryBytes: toInt64Clamped(memory)}
}

func toInt64Clamped(value uint64) int64 {
	if value > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(value)
}

// leaseUsage derives a process's live CPU, memory, and device usage by summing its active
// leases: leases are the single source of truth, so derived usage can never drift.
func leaseUsage(state *persistedRegistryState, processID string) (wontonsched.ResourceTuple, []string) {
	var used wontonsched.ResourceTuple
	deviceIDs := make([]string, 0)
	for _, lease := range state.Leases {
		if lease.ProcessID != processID {
			continue
		}
		// A lease restored from pre-066 state has no demand fields and decodes both as zero.
		// Charging it nothing would let the funnel admit work onto capacity that is physically
		// occupied, so absent dimensions resolve to the same accounting floor a fresh claim gets.
		leaseCPU, leaseMemory := resolveDemand(lease.MilliCPU, lease.MemoryBytes)
		used.MilliCPU += leaseCPU
		used.MemoryBytes += toInt64Clamped(leaseMemory)
		deviceIDs = append(deviceIDs, lease.DeviceIDs...)
	}
	sort.Strings(deviceIDs)
	return used, deviceIDs
}

// processAttributes exposes the label table constraints and affinities evaluate against.
func processAttributes(proc ProcessRecord) map[string]string {
	attrs := cloneAttributes(proc.Attributes)
	if attrs == nil {
		attrs = make(map[string]string, 2)
	}
	arch := strings.TrimSpace(proc.Arch)
	if arch != "" {
		if _, ok := attrs["arch"]; !ok {
			attrs["arch"] = arch
		}
		if _, ok := attrs["os"]; !ok {
			if idx := strings.IndexByte(arch, '/'); idx > 0 {
				attrs["os"] = arch[:idx]
			}
		}
	}
	return attrs
}

func healthyGPUCount(devices []wontonsched.NodeDeviceGroup) int {
	count := 0
	for _, group := range devices {
		for _, instance := range group.Instances {
			if instance.Healthy {
				count++
			}
		}
	}
	return count
}

// placementOutcome is the result of evaluating every registered worker for one claim.
type placementOutcome struct {
	process    ProcessRecord
	deviceIDs  []string
	rejections PlacementRejections
	found      bool
	score      float64
}

// rankCandidates walks every registered worker in deterministic process-ID order and counts
// the FIRST failing dimension per worker. Survivors are scored with wontonsched's strategy,
// affinity bonuses, and the GPU soft-avoidance penalty.
func (a *ProcessRegistryActor) rankCandidates(state *persistedRegistryState, req *ClaimSlotReq, milliCPU int64, memoryBytes uint64, requiredArch string) placementOutcome {
	outcome := placementOutcome{}
	ids := make([]string, 0, len(state.Processes))
	for id := range state.Processes {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	requestedGPU := len(req.RequestedDevices) > 0
	demand := wontonsched.ResourceTuple{MilliCPU: milliCPU, MemoryBytes: toInt64Clamped(memoryBytes)}
	resourceReq := wontonsched.ResourceRequest{ResourceTuple: demand, RequestsGPU: requestedGPU}

	for _, id := range ids {
		proc := state.Processes[id]
		attrs := processAttributes(proc)
		if rejectRankedCandidate(&outcome, proc, req, requiredArch, attrs) {
			continue
		}

		maxConc := EffectiveMaxConcurrency(proc.MaxConcurrency)
		capacity := processCapacity(proc)
		used, allocatedIDs := leaseUsage(state, proc.ProcessID)
		if proc.ActiveSlots >= maxConc || !wontonsched.AllocsFit(capacity, used, demand) {
			outcome.rejections.CPUMemory++
			continue
		}

		assignments, deviceOK := wontonsched.NewDeviceAccounter(proc.Devices, allocatedIDs).Assign(req.RequestedDevices)
		if !deviceOK {
			outcome.rejections.Device++
			continue
		}

		if a.drainBlocks(state, proc, capacity, used, allocatedIDs, req, demand) {
			outcome.rejections.ActiveDrain++
			continue
		}

		node := wontonsched.NodeCandidate{
			ID:              proc.ProcessID,
			Allocatable:     capacity,
			Used:            used,
			HealthyGPUCount: healthyGPUCount(proc.Devices),
		}
		score, ok := wontonsched.ScoreCandidate(resourceReq, node, a.schedulerAlg)
		if !ok {
			outcome.rejections.CPUMemory++
			continue
		}
		outcome.consider(proc, assignments, score+affinityBonus(req.Affinities, attrs))
	}
	return outcome
}

// rejectRankedCandidate applies the capability firewall and the static constraint
// dimensions. It reports the FIRST failing dimension for this worker.
func rejectRankedCandidate(outcome *placementOutcome, proc ProcessRecord, req *ClaimSlotReq, requiredArch string, attrs map[string]string) bool {
	switch {
	case proc.Status != StatusHealthy:
		outcome.rejections.UnhealthyOrDead++
		return true
	case req.RequireHostSandbox && !proc.AllowHostSandbox:
		outcome.rejections.HostDisabled++
		return true
	case !supportsExecutorCapability(proc, req.Executor, req.ExecutorSource):
		outcome.rejections.UnsupportedExecutor++
		return true
	}
	if rankConstraintsFailed(proc, req, requiredArch, attrs) {
		outcome.rejections.Constraint++
		return true
	}
	return false
}

func rankConstraintsFailed(proc ProcessRecord, req *ClaimSlotReq, requiredArch string, attrs map[string]string) bool {
	if requiredArch != "" && !strings.EqualFold(strings.TrimSpace(proc.Arch), requiredArch) {
		return true
	}
	for _, c := range req.Constraints {
		if !c.Evaluate(attrs) {
			return true
		}
	}
	return false
}

// consider records a survivable candidate when it beats the current best score, breaking ties
// by ascending process ID.
func (o *placementOutcome) consider(proc ProcessRecord, assignments []wontonsched.DeviceAssignment, score float64) {
	if o.found && score < o.score {
		return
	}
	if o.found && score == o.score && proc.ProcessID >= o.process.ProcessID {
		return
	}
	o.process = proc
	o.deviceIDs = flattenAssignments(assignments)
	o.score = score
	o.found = true
}

func flattenAssignments(assignments []wontonsched.DeviceAssignment) []string {
	ids := make([]string, 0)
	for _, assignment := range assignments {
		ids = append(ids, assignment.DeviceIDs...)
	}
	sort.Strings(ids)
	return ids
}

func affinityBonus(affinities []wontonsched.Affinity, attrs map[string]string) float64 {
	return staticAffinityScore(affinities, attrs) * 0.01
}

// staticAffinityScore sums an affinity set's static score for one worker. Blueprint §3.2 makes
// this the PRIMARY drain-target key, so it stays unnormalised: only the ordering matters.
func staticAffinityScore(affinities []wontonsched.Affinity, attrs map[string]string) float64 {
	var score float64
	for _, affinity := range affinities {
		score += affinity.Score(attrs)
	}
	return score
}

// drainBlocks simulates admitting the incoming claim and then honouring the head-of-line
// reservation. A reservation only blocks admissions that would make the head impossible.
func (a *ProcessRegistryActor) drainBlocks(state *persistedRegistryState, proc ProcessRecord, capacity, used wontonsched.ResourceTuple, allocatedIDs []string, req *ClaimSlotReq, demand wontonsched.ResourceTuple) bool {
	reservation := state.ActiveDrain
	if reservation == nil || reservation.TargetProcessID != proc.ProcessID {
		return false
	}
	if reservation.LeaseKey == strings.TrimSpace(req.LeaseKey) {
		return false
	}
	maxConc := EffectiveMaxConcurrency(proc.MaxConcurrency)
	if proc.ActiveSlots+1 >= maxConc {
		return true
	}
	postUsed := wontonsched.ResourceTuple{
		MilliCPU:    used.MilliCPU + demand.MilliCPU,
		MemoryBytes: used.MemoryBytes + demand.MemoryBytes,
	}
	reserved := wontonsched.ResourceTuple{
		MilliCPU:    reservation.MilliCPU,
		MemoryBytes: toInt64Clamped(reservation.MemoryBytes),
	}
	if !wontonsched.AllocsFit(capacity, postUsed, reserved) {
		return true
	}
	postIDs := append(append([]string{}, allocatedIDs...), flattenAssignments(mustAssign(proc.Devices, allocatedIDs, req.RequestedDevices))...)
	_, ok := wontonsched.NewDeviceAccounter(proc.Devices, postIDs).Assign(reservation.RequestedDevices)
	return !ok
}

func mustAssign(groups []wontonsched.NodeDeviceGroup, allocatedIDs []string, requests []wontonsched.RequestedDevice) []wontonsched.DeviceAssignment {
	assignments, ok := wontonsched.NewDeviceAccounter(groups, allocatedIDs).Assign(requests)
	if !ok {
		return nil
	}
	return assignments
}

// satisfiableOnEmpty reports whether one worker could ever satisfy the claim with no leases
// active. A request no single worker can ever hold must never create a drain reservation.
func satisfiableOnEmpty(proc ProcessRecord, milliCPU int64, memoryBytes uint64, devices []wontonsched.RequestedDevice) bool {
	capacity := processCapacity(proc)
	demand := wontonsched.ResourceTuple{MilliCPU: milliCPU, MemoryBytes: toInt64Clamped(memoryBytes)}
	if !wontonsched.AllocsFit(capacity, wontonsched.ResourceTuple{}, demand) {
		return false
	}
	_, ok := wontonsched.NewDeviceAccounter(proc.Devices, nil).Assign(devices)
	return ok
}

// hostsClaimOnEmpty reports whether proc could host the queued claim on an otherwise empty node:
// HEALTHY, host-sandbox and architecture compatible, matching every constraint, and holding the
// full CPU/memory/device demand with no leases active. It is the per-worker feasibility rule used
// by both drain-target selection and reservation revalidation, so the two can never disagree.
func (a *ProcessRegistryActor) hostsClaimOnEmpty(proc ProcessRecord, claim *PendingClaim) bool {
	if proc.Status != StatusHealthy {
		return false
	}
	if claim.RequireHostSandbox && !proc.AllowHostSandbox {
		return false
	}
	if !supportsExecutorCapability(proc, claim.Executor, claim.ExecutorSource) {
		return false
	}
	if claim.RequiredArch != "" && !strings.EqualFold(strings.TrimSpace(proc.Arch), claim.RequiredArch) {
		return false
	}
	attrs := processAttributes(proc)
	for _, c := range claim.Constraints {
		if !c.Evaluate(attrs) {
			return false
		}
	}
	return satisfiableOnEmpty(proc, claim.MilliCPU, claim.MemoryBytes, claim.RequestedDevices)
}

// findDrainTarget picks the single worker that should be held for the queued head. Only workers
// that could satisfy the head on an otherwise empty node are eligible, and blueprint §3.2 ranks
// them by highest static affinity FIRST: affinity is the primary key, not an additive bonus,
// because ScoreCandidate's GPU soft-avoidance penalty (0.5) is orders of magnitude larger than any
// scaled affinity term and would otherwise let a lower-affinity target win. ScoreCandidate and then
// the process ID break ties deterministically.
func (a *ProcessRegistryActor) findDrainTarget(state *persistedRegistryState, claim *PendingClaim) (ProcessRecord, bool) {
	ids := make([]string, 0, len(state.Processes))
	for id := range state.Processes {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	var (
		best         ProcessRecord
		bestAffinity float64
		bestScore    float64
		found        bool
	)
	demand := wontonsched.ResourceTuple{MilliCPU: claim.MilliCPU, MemoryBytes: toInt64Clamped(claim.MemoryBytes)}
	resourceReq := wontonsched.ResourceRequest{ResourceTuple: demand, RequestsGPU: len(claim.RequestedDevices) > 0}

	for _, id := range ids {
		proc := state.Processes[id]
		if !a.hostsClaimOnEmpty(proc, claim) {
			continue
		}
		node := wontonsched.NodeCandidate{
			ID:              proc.ProcessID,
			Allocatable:     processCapacity(proc),
			Used:            wontonsched.ResourceTuple{},
			HealthyGPUCount: healthyGPUCount(proc.Devices),
		}
		score, ok := wontonsched.ScoreCandidate(resourceReq, node, a.schedulerAlg)
		if !ok {
			continue
		}
		affinity := staticAffinityScore(claim.Affinities, processAttributes(proc))
		if !found || affinity > bestAffinity ||
			(affinity == bestAffinity && score > bestScore) ||
			(affinity == bestAffinity && score == bestScore && proc.ProcessID < best.ProcessID) {
			best = proc
			bestAffinity = affinity
			bestScore = score
			found = true
		}
	}
	return best, found
}

// upsertPendingClaim queues or refreshes a claim in place, preserving its original arrival
// time so FIFO ordering stays stable across retries.
func upsertPendingClaim(state *persistedRegistryState, req *ClaimSlotReq, milliCPU int64, memoryBytes uint64, issuedAt, deadline time.Time, now time.Time, rejections PlacementRejections) *PendingClaim {
	key := strings.TrimSpace(req.LeaseKey)
	var claim *PendingClaim
	for i := range state.PendingQueue {
		if state.PendingQueue[i].LeaseKey == key {
			claim = &state.PendingQueue[i]
			break
		}
	}
	if claim == nil {
		state.PendingQueue = append(state.PendingQueue, PendingClaim{
			LeaseKey:    key,
			RequestedAt: now,
		})
		claim = &state.PendingQueue[len(state.PendingQueue)-1]
	}
	if claim.IssuedAt.IsZero() {
		claim.IssuedAt = issuedAt
	}
	if claim.Deadline.IsZero() {
		claim.Deadline = deadline
	}
	claim.OwnerActorType = strings.TrimSpace(req.OwnerActorType)
	claim.OwnerActorID = strings.TrimSpace(req.OwnerActorID)
	claim.RunID = req.RunID
	claim.NodeAddr = req.NodeAddr
	claim.MilliCPU = milliCPU
	claim.MemoryBytes = memoryBytes
	claim.RequestedDevices = cloneRequestedDevices(req.RequestedDevices)
	claim.Constraints = cloneConstraints(req.Constraints)
	claim.Affinities = cloneAffinities(req.Affinities)
	claim.RequiredArch = strings.TrimSpace(req.RequiredArch)
	claim.RequireHostSandbox = req.RequireHostSandbox
	claim.Executor = strings.TrimSpace(req.Executor)
	claim.ExecutorSource = strings.TrimSpace(req.ExecutorSource)
	claim.LastAttemptAt = now
	claim.Attempts++
	claim.LastRejections = rejections
	return claim
}

func cloneRequestedDevices(in []wontonsched.RequestedDevice) []wontonsched.RequestedDevice {
	if in == nil {
		return nil
	}
	out := make([]wontonsched.RequestedDevice, len(in))
	copy(out, in)
	return out
}

func cloneConstraints(in []wontonsched.Constraint) []wontonsched.Constraint {
	if in == nil {
		return nil
	}
	out := make([]wontonsched.Constraint, len(in))
	copy(out, in)
	return out
}

func cloneAffinities(in []wontonsched.Affinity) []wontonsched.Affinity {
	if in == nil {
		return nil
	}
	out := make([]wontonsched.Affinity, len(in))
	copy(out, in)
	return out
}

// pendingClaimsOldestFirst returns the queue pointers in FIFO order: earliest first attempt,
// then lease key.
func pendingClaimsOldestFirst(state *persistedRegistryState) []*PendingClaim {
	ordered := make([]*PendingClaim, 0, len(state.PendingQueue))
	for i := range state.PendingQueue {
		ordered = append(ordered, &state.PendingQueue[i])
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		if !ordered[i].RequestedAt.Equal(ordered[j].RequestedAt) {
			return ordered[i].RequestedAt.Before(ordered[j].RequestedAt)
		}
		return ordered[i].LeaseKey < ordered[j].LeaseKey
	})
	return ordered
}

// drainEligibleClaim returns the head of the SATISFIABLE subset: the oldest pending claim that
// some single healthy worker could host on empty capacity. A permanently impossible claim (for
// example an 8-GPU request on a 4-GPU cluster) therefore never monopolizes drain eligibility and
// never starves a later large-but-satisfiable claim.
func (a *ProcessRegistryActor) drainEligibleClaim(state *persistedRegistryState) *PendingClaim {
	for _, claim := range pendingClaimsOldestFirst(state) {
		if _, ok := a.findDrainTarget(state, claim); ok {
			return claim
		}
	}
	return nil
}

// pendingClaimByKey returns the queued claim for leaseKey, if any.
func pendingClaimByKey(state *persistedRegistryState, leaseKey string) *PendingClaim {
	for i := range state.PendingQueue {
		if state.PendingQueue[i].LeaseKey == leaseKey {
			return &state.PendingQueue[i]
		}
	}
	return nil
}

// pendingClaimExists reports whether leaseKey currently has a queued claim.
func pendingClaimExists(state *persistedRegistryState, leaseKey string) bool {
	for i := range state.PendingQueue {
		if state.PendingQueue[i].LeaseKey == leaseKey {
			return true
		}
	}
	return false
}

// removePendingClaim deletes a queued claim by lease key.
func removePendingClaim(state *persistedRegistryState, leaseKey string) {
	for i := range state.PendingQueue {
		if state.PendingQueue[i].LeaseKey == leaseKey {
			state.PendingQueue = append(state.PendingQueue[:i], state.PendingQueue[i+1:]...)
			return
		}
	}
}

// prunePendingClaims revalidates the head-of-line reservation without dropping queued claims
// by age. A claim that legally entered PendingQueue waits until it is granted or explicitly
// released; the 30s retry cadence only renews the reservation.
func (a *ProcessRegistryActor) prunePendingClaims(state *persistedRegistryState, now time.Time) {
	a.reconcileDrain(state, now)
}

// reconcileDrain keeps a reservation valid or retargets it atomically. A reservation is dropped
// only when it expired, its claim left the queue, or its target is genuinely ineligible. A worker
// that merely becomes *more* preferred never drops live protection: the recorded target stays
// reserved (it is still healthy and can still host the head), and if it stops being eligible the
// reservation moves to a replacement inside this same call — before ClaimSlot ranks any newcomer.
// So a newly registered worker can never open an unprotected window on the capacity the head needs.
func (a *ProcessRegistryActor) reconcileDrain(state *persistedRegistryState, now time.Time) {
	reservation := state.ActiveDrain
	if reservation == nil {
		return
	}
	if now.Sub(reservation.ReservedAt) >= DefaultDrainReservationTTL {
		state.ActiveDrain = nil
		return
	}
	claim := pendingClaimByKey(state, reservation.LeaseKey)
	if claim == nil {
		state.ActiveDrain = nil
		return
	}
	if proc, ok := state.Processes[reservation.TargetProcessID]; ok && a.hostsClaimOnEmpty(proc, claim) {
		return
	}
	a.ensureDrainReservation(state, claim, now)
}

// ensureDrainReservation rebuilds the single head-of-line reservation from the eligible claim's
// CURRENT demand. An existing target that can still host the claim is kept as-is (only its demand
// and timestamp are refreshed) so a better-scoring newcomer cannot displace protection that is
// already in place; only a genuinely ineligible target is replaced. Rebuilding the demand keeps
// the reserved CPU, memory, and devices in lockstep with retries that revise the claim, and the
// reservation is cleared outright when no worker can host it any more.
func (a *ProcessRegistryActor) ensureDrainReservation(state *persistedRegistryState, claim *PendingClaim, now time.Time) {
	if claim == nil {
		state.ActiveDrain = nil
		return
	}
	current := state.ActiveDrain
	target, ok := ProcessRecord{}, false
	if current != nil && current.LeaseKey == claim.LeaseKey {
		if proc, exists := state.Processes[current.TargetProcessID]; exists && a.hostsClaimOnEmpty(proc, claim) {
			target, ok = proc, true
		}
	}
	if !ok {
		target, ok = a.findDrainTarget(state, claim)
	}
	if !ok {
		state.ActiveDrain = nil
		return
	}
	if current == nil || current.LeaseKey != claim.LeaseKey || current.TargetProcessID != target.ProcessID {
		current = &DrainReservation{LeaseKey: claim.LeaseKey}
		state.ActiveDrain = current
	}
	current.RunID = claim.RunID
	current.NodeAddr = claim.NodeAddr
	current.TargetProcessID = target.ProcessID
	current.MilliCPU = claim.MilliCPU
	current.MemoryBytes = claim.MemoryBytes
	current.RequestedDevices = cloneRequestedDevices(claim.RequestedDevices)
	current.ReservedAt = now
}

// clearDrainFor clears the reservation when it belongs to leaseKey or targets processID.
func clearDrainFor(state *persistedRegistryState, leaseKey, processID string) bool {
	reservation := state.ActiveDrain
	if reservation == nil {
		return false
	}
	if (leaseKey != "" && reservation.LeaseKey == leaseKey) ||
		(processID != "" && reservation.TargetProcessID == processID) {
		state.ActiveDrain = nil
		return true
	}
	return false
}

// deadSince resolves when a DEAD record died, falling back to its last heartbeat for legacy
// state that predates the DeadAt field.
func deadSince(proc ProcessRecord) time.Time {
	if proc.DeadAt != nil {
		return *proc.DeadAt
	}
	return proc.LastHeartbeatAt
}

// pruneDeadRecords enforces the bounded DEAD retention window: records older than
// DeadRecordRetention are dropped, and at most MaxDeadRecords newest DEAD records survive.
// A record that just became DEAD (deadSince == now) is never evicted by the marking sweep.
// The result reports whether any record was removed so a sweep can persist a prune-only pass.
func pruneDeadRecords(state *persistedRegistryState, now time.Time) bool {
	type deadRecord struct {
		id     string
		deadAt time.Time
	}
	dead := make([]deadRecord, 0)
	pruned := false
	for id, proc := range state.Processes {
		if proc.Status != StatusDead {
			continue
		}
		since := deadSince(proc)
		if now.Sub(since) > DeadRecordRetention {
			delete(state.Processes, id)
			pruned = true
			continue
		}
		dead = append(dead, deadRecord{id: id, deadAt: since})
	}
	if len(dead) <= MaxDeadRecords {
		return pruned
	}
	// Newest first; ties break by process ID descending so eviction is deterministic.
	sort.Slice(dead, func(i, j int) bool {
		if !dead[i].deadAt.Equal(dead[j].deadAt) {
			return dead[i].deadAt.After(dead[j].deadAt)
		}
		return dead[i].id > dead[j].id
	})
	for _, record := range dead[MaxDeadRecords:] {
		delete(state.Processes, record.id)
		pruned = true
	}
	return pruned
}

// clonePendingQueue deep-copies the queue so actor state snapshots never alias persisted state.
func clonePendingQueue(in []PendingClaim) []PendingClaim {
	if in == nil {
		return nil
	}
	out := make([]PendingClaim, len(in))
	for i, claim := range in {
		out[i] = claim
		out[i].RequestedDevices = cloneRequestedDevices(claim.RequestedDevices)
		out[i].Constraints = cloneConstraints(claim.Constraints)
		out[i].Affinities = cloneAffinities(claim.Affinities)
	}
	return out
}

func cloneDrainReservation(in *DrainReservation) *DrainReservation {
	if in == nil {
		return nil
	}
	copied := *in
	copied.RequestedDevices = cloneRequestedDevices(in.RequestedDevices)
	return &copied
}

// supportsExecutorCapability is the legacy-actor twin of the domain capability
// helper: a dynamic executor source is matched against the worker's normalized
// source allowlist; otherwise an empty requirement matches every worker and a
// non-empty one is matched against the static supported-executor set.
func supportsExecutorCapability(proc ProcessRecord, executor, executorSource string) bool {
	if strings.TrimSpace(executorSource) != "" {
		return model.MatchAllowedSource(strings.TrimSpace(executorSource), proc.AllowedExecutorSources)
	}
	executor = strings.TrimSpace(executor)
	if executor == "" {
		return true
	}
	return slices.Contains(proc.SupportedExecutors, executor)
}

// normalizeSupportedExecutors trims, drops blanks, deduplicates and sorts the
// executor capability set reported by a worker.
func normalizeSupportedExecutors(in []string) []string {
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
	return slices.Compact(cleaned)
}
