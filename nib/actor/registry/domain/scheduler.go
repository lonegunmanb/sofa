package domain

import (
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/model"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	corespec "github.com/lonegunmanb/sofa/nib/spec"
)

const (
	// DefaultSafetyMaxLeases is the hard per-node live-lease guard.
	DefaultSafetyMaxLeases = regtypes.DefaultSafetyMaxLeases
	// DefaultFallbackCapacityUnits decouples a worker's fallback capacity from
	// the safety guard so missing hardware reports stay at ten floor-sized units.
	DefaultFallbackCapacityUnits = 10
)

// NormalizeSchedulerAlg maps an unset or unknown strategy onto the package
// default so a stale embedder config can never wedge placement.
func NormalizeSchedulerAlg(alg wontonsched.ScoringStrategy) wontonsched.ScoringStrategy {
	switch alg {
	case wontonsched.ScoringBinPack, wontonsched.ScoringSpread:
		return alg
	default:
		return DefaultSchedulerAlg
	}
}

// resolveDemand applies the wontonsched billing floor to a claim's demand.
func resolveDemand(milliCPU int64, memoryBytes uint64) (int64, uint64) {
	return wontonsched.ApplyBillingFloor(milliCPU, memoryBytes)
}

// processCapacity resolves a worker's schedulable capacity. A worker that
// reports no allocatable capacity still gets DefaultFallbackCapacityUnits
// floor-sized units so it stays schedulable without scaling by the safety guard.
func processCapacity(proc regtypes.ProcessRecord) wontonsched.ResourceTuple {
	cpu := proc.AllocatableMilliCPU
	if cpu <= 0 {
		cpu = int64(DefaultFallbackCapacityUnits) * wontonsched.DefaultFloorMilliCPU
	}
	memory := proc.AllocatableMemoryBytes
	if memory == 0 {
		memory = uint64(DefaultFallbackCapacityUnits) * uint64(wontonsched.DefaultFloorMemoryBytes)
	}
	return wontonsched.ResourceTuple{MilliCPU: cpu, MemoryBytes: toInt64Clamped(memory)}
}

func toInt64Clamped(value uint64) int64 {
	if value > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(value)
}

// effectiveMaxConcurrency resolves the slot ceiling of one worker.
func effectiveMaxConcurrency(proc regtypes.ProcessRecord) int {
	return regtypes.EffectiveMaxConcurrency(proc.MaxConcurrency)
}

// leaseUsage derives a process's live CPU, memory and device usage by summing
// its active leases: leases are the single source of truth, so derived usage
// can never drift.
func leaseUsage(state *State, processID string) (wontonsched.ResourceTuple, []string) {
	var used wontonsched.ResourceTuple
	deviceIDs := make([]string, 0)
	for _, lease := range state.Leases {
		if lease.ProcessID != processID {
			continue
		}
		leaseCPU, leaseMemory := resolveDemand(lease.MilliCPU, lease.MemoryBytes)
		used.MilliCPU += leaseCPU
		used.MemoryBytes += toInt64Clamped(leaseMemory)
		deviceIDs = append(deviceIDs, lease.DeviceIDs...)
	}
	sort.Strings(deviceIDs)
	return used, deviceIDs
}

// processAttributes exposes the label table constraints and affinities evaluate
// against.
func processAttributes(proc regtypes.ProcessRecord) map[string]string {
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

// placementOutcome is the result of evaluating every registered worker for one
// claim.
type placementOutcome struct {
	process    regtypes.ProcessRecord
	deviceIDs  []string
	rejections regtypes.PlacementRejections
	found      bool
	score      float64
}

// rankCandidates walks every registered worker in deterministic process-ID
// order and counts the FIRST failing dimension per worker. Survivors are scored
// with wontonsched's strategy, affinity bonuses and the GPU soft-avoidance
// penalty.
func rankCandidates(state *State, alg wontonsched.ScoringStrategy, req *regtypes.ClaimSlotReq, milliCPU int64, memoryBytes uint64, requiredArch string) placementOutcome {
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
		if rejectIneligibleCandidate(&outcome, proc, req, requiredArch, attrs) {
			continue
		}

		maxConc := effectiveMaxConcurrency(proc)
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

		if drainBlocks(state, proc, capacity, used, allocatedIDs, req, demand) {
			outcome.rejections.ActiveDrain++
			continue
		}

		node := wontonsched.NodeCandidate{
			ID:              proc.ProcessID,
			Allocatable:     capacity,
			Used:            used,
			HealthyGPUCount: healthyGPUCount(proc.Devices),
		}
		score, ok := wontonsched.ScoreCandidate(resourceReq, node, alg)
		if !ok {
			outcome.rejections.CPUMemory++
			continue
		}
		considerCandidate(&outcome, proc, assignments, score+affinityBonus(req.Affinities, attrs))
	}
	return outcome
}

// rejectIneligibleCandidate applies the capability firewall and the static constraint
// dimensions. It reports the FIRST failing dimension for this worker.
func rejectIneligibleCandidate(outcome *placementOutcome, proc regtypes.ProcessRecord, req *regtypes.ClaimSlotReq, requiredArch string, attrs map[string]string) bool {
	switch {
	case proc.Status != regtypes.StatusHealthy:
		outcome.rejections.UnhealthyOrDead++
		return true
	case req.RequireHostSandbox && !proc.AllowHostSandbox:
		outcome.rejections.HostDisabled++
		return true
	case !supportsExecutor(proc, req.Executor, req.ExecutorSource):
		// The executor capability is a hard filter that runs before any resource
		// accounting: a worker that cannot run the named executor must never look
		// like a capacity shortage.
		outcome.rejections.UnsupportedExecutor++
		return true
	case !acceptsNewWork(proc.Taints, req.Tolerations):
		// The taint funnel sits between the capability firewall and every
		// resource dimension, so an operator can fence a worker off the pool
		// without inventing a fake shortage.
		outcome.rejections.Tainted++
		return true
	}
	if candidateConstraintsFailed(proc, req, requiredArch, attrs) {
		outcome.rejections.Constraint++
		return true
	}
	return false
}

// Shutdown fences new grants and drain reservations even when a claim
// explicitly tolerates the marker. Existing leases bypass placement on replay.
func acceptsNewWork(taints, tolerations []string) bool {
	return !slices.Contains(taints, regtypes.TaintShuttingDown) && corespec.ToleratesAll(tolerations, taints)
}

func candidateConstraintsFailed(proc regtypes.ProcessRecord, req *regtypes.ClaimSlotReq, requiredArch string, attrs map[string]string) bool {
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

// considerCandidate records a survivable candidate when it beats the current best score, breaking ties
// by ascending process ID.
func considerCandidate(o *placementOutcome, proc regtypes.ProcessRecord, assignments []wontonsched.DeviceAssignment, score float64) {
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

// staticAffinityScore sums an affinity set's static score for one worker. It is
// the PRIMARY drain-target key, so it stays unnormalised.
func staticAffinityScore(affinities []wontonsched.Affinity, attrs map[string]string) float64 {
	var score float64
	for _, affinity := range affinities {
		score += affinity.Score(attrs)
	}
	return score
}

// drainBlocks simulates admitting the incoming claim and then honouring the
// head-of-line reservation. A reservation only blocks admissions that would
// make the head impossible.
func drainBlocks(state *State, proc regtypes.ProcessRecord, capacity, used wontonsched.ResourceTuple, allocatedIDs []string, req *regtypes.ClaimSlotReq, demand wontonsched.ResourceTuple) bool {
	reservation := state.ActiveDrain
	if reservation == nil || reservation.TargetProcessID != proc.ProcessID {
		return false
	}
	if reservation.LeaseKey == strings.TrimSpace(req.LeaseKey) {
		return false
	}
	maxConc := effectiveMaxConcurrency(proc)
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

// satisfiableOnEmpty reports whether one worker could ever satisfy the claim
// with no leases active.
func satisfiableOnEmpty(proc regtypes.ProcessRecord, milliCPU int64, memoryBytes uint64, devices []wontonsched.RequestedDevice) bool {
	capacity := processCapacity(proc)
	demand := wontonsched.ResourceTuple{MilliCPU: milliCPU, MemoryBytes: toInt64Clamped(memoryBytes)}
	if !wontonsched.AllocsFit(capacity, wontonsched.ResourceTuple{}, demand) {
		return false
	}
	_, ok := wontonsched.NewDeviceAccounter(proc.Devices, nil).Assign(devices)
	return ok
}

// hostsClaimOnEmpty reports whether proc could host the queued claim on an
// otherwise empty node.
func hostsClaimOnEmpty(proc regtypes.ProcessRecord, claim *regtypes.PendingClaim) bool {
	if proc.Status != regtypes.StatusHealthy {
		return false
	}
	if claim.RequireHostSandbox && !proc.AllowHostSandbox {
		return false
	}
	if !supportsExecutor(proc, claim.Executor, claim.ExecutorSource) {
		return false
	}
	// A reservation only makes sense on a worker the queued claim could actually
	// run on, so the tolerance relation is re-checked here as well.
	if !acceptsNewWork(proc.Taints, claim.Tolerations) {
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

// findDrainTarget picks the single worker that should be held for the queued
// head, ranked by highest static affinity first, then wontonsched score, then
// process ID.
func findDrainTarget(state *State, alg wontonsched.ScoringStrategy, claim *regtypes.PendingClaim) (regtypes.ProcessRecord, bool) {
	ids := make([]string, 0, len(state.Processes))
	for id := range state.Processes {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	var (
		best         regtypes.ProcessRecord
		bestAffinity float64
		bestScore    float64
		found        bool
	)
	demand := wontonsched.ResourceTuple{MilliCPU: claim.MilliCPU, MemoryBytes: toInt64Clamped(claim.MemoryBytes)}
	resourceReq := wontonsched.ResourceRequest{ResourceTuple: demand, RequestsGPU: len(claim.RequestedDevices) > 0}

	for _, id := range ids {
		proc := state.Processes[id]
		if !hostsClaimOnEmpty(proc, claim) {
			continue
		}
		node := wontonsched.NodeCandidate{
			ID:              proc.ProcessID,
			Allocatable:     processCapacity(proc),
			Used:            wontonsched.ResourceTuple{},
			HealthyGPUCount: healthyGPUCount(proc.Devices),
		}
		score, ok := wontonsched.ScoreCandidate(resourceReq, node, alg)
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

// upsertPendingClaim queues or refreshes a claim in place, preserving its
// original arrival time so FIFO ordering stays stable across retries.
func upsertPendingClaim(state *State, req *regtypes.ClaimSlotReq, milliCPU int64, memoryBytes uint64, issuedAt, deadline time.Time, now time.Time, rejections regtypes.PlacementRejections) *regtypes.PendingClaim {
	key := strings.TrimSpace(req.LeaseKey)
	var claim *regtypes.PendingClaim
	for i := range state.PendingQueue {
		if state.PendingQueue[i].LeaseKey == key {
			claim = &state.PendingQueue[i]
			break
		}
	}
	if claim == nil {
		state.PendingQueue = append(state.PendingQueue, regtypes.PendingClaim{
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
	claim.OwnerNamespace = req.OwnerNamespace
	claim.OwnerKind = req.OwnerKind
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
	claim.Tolerations = cloneStrings(req.Tolerations)
	claim.TaskKind = normalizeTaskKind(req.TaskKind)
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

// pendingClaimsOldestFirst returns the queue pointers in FIFO order.
func pendingClaimsOldestFirst(state *State) []*regtypes.PendingClaim {
	ordered := make([]*regtypes.PendingClaim, 0, len(state.PendingQueue))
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

// drainEligibleClaim returns the head of the SATISFIABLE subset: the oldest
// pending claim that some single healthy worker could host on empty capacity.
func drainEligibleClaim(state *State, alg wontonsched.ScoringStrategy) *regtypes.PendingClaim {
	for _, claim := range pendingClaimsOldestFirst(state) {
		if _, ok := findDrainTarget(state, alg, claim); ok {
			return claim
		}
	}
	return nil
}

type leaseKeyOrder struct {
	generation uint64
	attempt    uint64
	claimSeq   uint64
}

// parseLeaseKeyOrder decodes the canonical "<task>|g<gen>|a<attempt>|c<seq>"
// lease key emitted by the dispatcher. Non-canonical legacy keys are left
// untouched by superseding.
func parseLeaseKeyOrder(key string) (leaseKeyOrder, bool) {
	parts := strings.Split(strings.TrimSpace(key), "|")
	if len(parts) != 4 || parts[0] == "" ||
		!strings.HasPrefix(parts[1], "g") ||
		!strings.HasPrefix(parts[2], "a") ||
		!strings.HasPrefix(parts[3], "c") {
		return leaseKeyOrder{}, false
	}
	gen, err := strconv.ParseUint(parts[1][1:], 10, 64)
	if err != nil {
		return leaseKeyOrder{}, false
	}
	attempt, err := strconv.ParseUint(parts[2][1:], 10, 64)
	if err != nil {
		return leaseKeyOrder{}, false
	}
	claimSeq, err := strconv.ParseUint(parts[3][1:], 10, 64)
	if err != nil {
		return leaseKeyOrder{}, false
	}
	return leaseKeyOrder{generation: gen, attempt: attempt, claimSeq: claimSeq}, true
}

// leaseKeySupersedes reports whether incoming is a strictly newer generation
// (or attempt/claim retry) than existing for the same run/node ownership.
func leaseKeySupersedes(incoming, existing string) bool {
	incoming, existing = strings.TrimSpace(incoming), strings.TrimSpace(existing)
	if incoming == "" || existing == "" || incoming == existing {
		return false
	}
	in, ok := parseLeaseKeyOrder(incoming)
	if !ok {
		return false
	}
	ex, ok := parseLeaseKeyOrder(existing)
	if !ok {
		return false
	}
	if in.generation != ex.generation {
		return in.generation > ex.generation
	}
	if in.attempt != ex.attempt {
		return in.attempt > ex.attempt
	}
	return in.claimSeq > ex.claimSeq
}

// leaseKeyGenerationSupersedes reports whether incoming names a strictly newer
// task generation than existing for the same run/node ownership. Attempt and
// claim-sequence retries of the same generation never retire an owner's task.
func leaseKeyGenerationSupersedes(incoming, existing string) bool {
	incoming, existing = strings.TrimSpace(incoming), strings.TrimSpace(existing)
	if incoming == "" || existing == "" || incoming == existing {
		return false
	}
	in, ok := parseLeaseKeyOrder(incoming)
	if !ok {
		return false
	}
	ex, ok := parseLeaseKeyOrder(existing)
	if !ok {
		return false
	}
	return in.generation > ex.generation
}

// ownerScope is the complete nib owner identity used for supersession and
// owner-keyed control projections: Namespace, Kind, ID (RunID) and SubID (NodeAddr).
// Values are preserved exactly as submitted because model.TaskID derives its
// deterministic identity from the untrimmed fields.
type ownerScope struct {
	namespace string
	kind      string
	runID     string
	nodeAddr  string
}

// typed reports a complete typed OwnerRef identity. SubID (nodeAddr) is
// optional and may be empty for supported standalone owners.
func (s ownerScope) typed() bool {
	return strings.TrimSpace(s.namespace) != "" &&
		strings.TrimSpace(s.kind) != "" &&
		strings.TrimSpace(s.runID) != ""
}

// legacy reports the pre-typed (Namespace/Kind empty) RunID+NodeAddr scope.
func (s ownerScope) legacy() bool {
	return s.namespace == "" && s.kind == "" &&
		strings.TrimSpace(s.runID) != "" && strings.TrimSpace(s.nodeAddr) != ""
}

// legacyShape reports a pre-typed persisted record shape. Unlike legacy() it
// also recognizes the empty optional SubID, which is valid for typed owners.
func (s ownerScope) legacyShape() bool {
	return s.namespace == "" && s.kind == "" && strings.TrimSpace(s.runID) != ""
}

func (s ownerScope) valid() bool { return s.typed() || s.legacy() }

// ownerIdentity carries an owner scope together with the authoritative task
// identity evidence persisted on leases, queued claims, and issuance fences.
type ownerIdentity struct {
	scope        ownerScope
	ownerActorID string
	leaseKey     string
}

func ownerIdentityFromScope(scope ownerScope) ownerIdentity {
	return ownerIdentity{scope: scope}
}

func ownerIdentityFromClaim(req *regtypes.ClaimSlotReq) ownerIdentity {
	if req == nil {
		return ownerIdentity{}
	}
	return ownerIdentity{
		scope: ownerScope{
			namespace: req.OwnerNamespace,
			kind:      req.OwnerKind,
			runID:     req.RunID,
			nodeAddr:  req.NodeAddr,
		},
		ownerActorID: strings.TrimSpace(req.OwnerActorID),
		leaseKey:     strings.TrimSpace(req.LeaseKey),
	}
}

func ownerIdentityFromLease(lease regtypes.SlotLease) ownerIdentity {
	return ownerIdentity{
		scope: ownerScope{
			namespace: lease.OwnerNamespace,
			kind:      lease.OwnerKind,
			runID:     lease.RunID,
			nodeAddr:  lease.NodeAddr,
		},
		ownerActorID: strings.TrimSpace(lease.OwnerActorID),
		leaseKey:     strings.TrimSpace(lease.LeaseKey),
	}
}

func ownerIdentityFromPending(claim regtypes.PendingClaim) ownerIdentity {
	return ownerIdentity{
		scope: ownerScope{
			namespace: claim.OwnerNamespace,
			kind:      claim.OwnerKind,
			runID:     claim.RunID,
			nodeAddr:  claim.NodeAddr,
		},
		ownerActorID: strings.TrimSpace(claim.OwnerActorID),
		leaseKey:     strings.TrimSpace(claim.LeaseKey),
	}
}

func ownerIdentityFromFence(key string, fence regtypes.ClaimIssuanceFence) ownerIdentity {
	return ownerIdentity{
		scope: ownerScope{
			namespace: fence.OwnerNamespace,
			kind:      fence.OwnerKind,
			runID:     fence.RunID,
			nodeAddr:  fence.NodeAddr,
		},
		leaseKey: strings.TrimSpace(key),
	}
}

// identitiesShareOwner decides whether two owner records describe the same
// submitted OwnerRef. Typed identities compare the exact four submitted fields;
// legacy identities compare the exact legacy RunID+NodeAddr pair; and a legacy
// record persisted before OwnerNamespace/OwnerKind existed is bound to a typed
// owner only when recomputing model.TaskID from the typed owner and the legacy
// record's own generation reproduces its authoritative task identity. That
// recovery never falls back to unsafe RunID/NodeAddr-only matching.
func identitiesShareOwner(a, b ownerIdentity) bool {
	switch {
	case a.scope.typed() && b.scope.typed():
		return a.scope == b.scope
	case a.scope.legacy() && b.scope.legacy():
		return a.scope == b.scope
	case a.scope.typed() && b.scope.legacyShape():
		return legacyRecordMatchesTypedScope(a.scope, b)
	case b.scope.typed() && a.scope.legacyShape():
		return legacyRecordMatchesTypedScope(b.scope, a)
	default:
		return false
	}
}

func legacyRecordMatchesTypedScope(scope ownerScope, legacy ownerIdentity) bool {
	if !scope.typed() || !legacy.scope.legacyShape() {
		return false
	}
	if legacy.scope.runID != scope.runID || legacy.scope.nodeAddr != scope.nodeAddr {
		return false
	}
	order, ok := parseLeaseKeyOrder(legacy.leaseKey)
	if !ok {
		return false
	}
	parts := strings.Split(strings.TrimSpace(legacy.leaseKey), "|")
	if len(parts) != 4 || parts[0] == "" {
		return false
	}
	expected := model.TaskID(model.OwnerRef{
		Namespace: scope.namespace,
		Kind:      scope.kind,
		ID:        scope.runID,
		SubID:     scope.nodeAddr,
	}, order.generation)
	if parts[0] != expected {
		return false
	}
	return legacy.ownerActorID == "" || legacy.ownerActorID == expected
}

// hasNewerActiveLease reports whether any non-DEAD active lease in state.Leases
// for the same owner strictly supersedes key.
func hasNewerActiveLease(state *State, incoming ownerIdentity, key string) bool {
	if state == nil || !incoming.scope.valid() || strings.TrimSpace(key) == "" {
		return false
	}
	for _, lease := range state.Leases {
		if !identitiesShareOwner(incoming, ownerIdentityFromLease(lease)) {
			continue
		}
		if proc, ok := state.Processes[lease.ProcessID]; ok && proc.Status == regtypes.StatusDead {
			continue
		}
		if leaseKeySupersedes(lease.LeaseKey, key) {
			return true
		}
	}
	return false
}

// OwnerScopeKey returns a collision-free, length-prefixed identity for a
// legacy (RunID, NodeAddr) ownership scope. Any empty component yields "" so
// legacy claims without ownership never pollute owner maps.
func OwnerScopeKey(runID, nodeAddr string) string {
	return OwnerScopeKeyFor("", "", runID, nodeAddr)
}

// OwnerScopeKeyFor returns a collision-free, length-prefixed identity for the
// complete (Namespace, Kind, RunID, NodeAddr) owner identity. Namespace, Kind,
// RunID and optional SubID are preserved exactly as submitted. Empty Namespace
// and Kind preserve the legacy (RunID, NodeAddr) key format.
func OwnerScopeKeyFor(namespace, kind, runID, nodeAddr string) string {
	scope := ownerScope{namespace: namespace, kind: kind, runID: runID, nodeAddr: nodeAddr}
	switch {
	case scope.typed():
		return strconv.Itoa(len(namespace)) + ":" + namespace + ":" +
			strconv.Itoa(len(kind)) + ":" + kind + ":" +
			strconv.Itoa(len(runID)) + ":" + runID + ":" +
			strconv.Itoa(len(nodeAddr)) + ":" + nodeAddr
	case scope.legacy():
		return strconv.Itoa(len(runID)) + ":" + runID + ":" + nodeAddr
	default:
		return ""
	}
}

// IsCanonicalLeaseKey reports whether key follows the dispatcher's
// "<task>|g<gen>|a<attempt>|c<seq>" format.
func IsCanonicalLeaseKey(key string) bool {
	_, ok := parseLeaseKeyOrder(key)
	return ok
}

// LeaseKeySupersedes reports whether incoming strictly supersedes existing
// within the same (RunID, NodeAddr) ownership scope.
func LeaseKeySupersedes(incoming, existing string) bool {
	return leaseKeySupersedes(incoming, existing)
}

// OwnerGenerationSnapshot returns the highest canonical active-lease and
// pending-queue keys for one legacy (RunID, NodeAddr) owner, skipping DEAD workers.
func OwnerGenerationSnapshot(st *State, runID, nodeAddr string) (hasActive bool, maxActiveKey string, hasPending bool, maxPendingKey string) {
	return OwnerGenerationSnapshotFor(st, "", "", runID, nodeAddr)
}

// OwnerGenerationSnapshotFor returns the highest canonical active-lease and
// pending-queue keys for one complete owner identity, skipping DEAD workers.
func OwnerGenerationSnapshotFor(st *State, namespace, kind, runID, nodeAddr string) (hasActive bool, maxActiveKey string, hasPending bool, maxPendingKey string) {
	scope := ownerIdentityFromScope(ownerScope{
		namespace: namespace,
		kind:      kind,
		runID:     runID,
		nodeAddr:  nodeAddr,
	})
	if st == nil || !scope.scope.valid() {
		return false, "", false, ""
	}
	for _, lease := range st.Leases {
		if !identitiesShareOwner(scope, ownerIdentityFromLease(lease)) ||
			!IsCanonicalLeaseKey(lease.LeaseKey) {
			continue
		}
		if proc, ok := st.Processes[lease.ProcessID]; ok && proc.Status == regtypes.StatusDead {
			continue
		}
		if !hasActive || leaseKeySupersedes(lease.LeaseKey, maxActiveKey) {
			hasActive, maxActiveKey = true, lease.LeaseKey
		}
	}
	for i := range st.PendingQueue {
		claim := st.PendingQueue[i]
		if !identitiesShareOwner(scope, ownerIdentityFromPending(claim)) ||
			!IsCanonicalLeaseKey(claim.LeaseKey) {
			continue
		}
		if !hasPending || leaseKeySupersedes(claim.LeaseKey, maxPendingKey) {
			hasPending, maxPendingKey = true, claim.LeaseKey
		}
	}
	return hasActive, maxActiveKey, hasPending, maxPendingKey
}

// ownerSuperseded reports whether state already holds a strictly newer task
// generation as an active lease, pending claim, or issuance fence for the same
// complete owner identity (Namespace, Kind, ID, SubID). Attempt/claim retries
// within the same generation do not qualify. It is the authoritative owner-level
// signal that lets a dispatcher retire a stale generation even when the newer
// generation's lease has already been released.
func ownerSuperseded(state *State, incoming ownerIdentity, incomingKey string) bool {
	if state == nil || !incoming.scope.valid() || strings.TrimSpace(incomingKey) == "" {
		return false
	}
	for _, lease := range state.Leases {
		if !identitiesShareOwner(incoming, ownerIdentityFromLease(lease)) {
			continue
		}
		if proc, ok := state.Processes[lease.ProcessID]; ok && proc.Status == regtypes.StatusDead {
			continue
		}
		if leaseKeyGenerationSupersedes(lease.LeaseKey, incomingKey) {
			return true
		}
	}
	for i := range state.PendingQueue {
		claim := state.PendingQueue[i]
		if identitiesShareOwner(incoming, ownerIdentityFromPending(claim)) &&
			leaseKeyGenerationSupersedes(claim.LeaseKey, incomingKey) {
			return true
		}
	}
	for key, fence := range state.ClaimIssuances {
		if identitiesShareOwner(incoming, ownerIdentityFromFence(key, fence)) &&
			leaseKeyGenerationSupersedes(key, incomingKey) {
			return true
		}
	}
	return false
}

// supersedePendingClaims removes older queued claims for the same non-empty
// (RunID, NodeAddr) pair, clears any drain reservation they owned and tombstones
// them so a replay cannot resurrect the orphan. It returns true when the
// incoming key is itself stale relative to an already-queued newer claim, an
// active lease, or a retained newer-generation issuance fence for the same
// (RunID, NodeAddr).
func supersedePendingClaims(state *State, pol Policy, req *regtypes.ClaimSlotReq, incomingKey string, now time.Time) bool {
	incoming := ownerIdentityFromClaim(req)
	if !incoming.scope.valid() {
		return false
	}
	stale := hasNewerActiveLease(state, incoming, incomingKey)
	if !stale {
		for i := range state.PendingQueue {
			claim := state.PendingQueue[i]
			if identitiesShareOwner(incoming, ownerIdentityFromPending(claim)) &&
				leaseKeySupersedes(claim.LeaseKey, incomingKey) {
				stale = true
				break
			}
		}
	}
	if !stale {
		stale = ownerSuperseded(state, incoming, incomingKey)
	}
	if stale {
		// A newer claim or active lease already owns this owner identity. Evict any
		// stale queue entry or drain reservation for incomingKey, tombstone it so
		// future replays are rejected immediately, and refuse admission.
		removePendingClaim(state, incomingKey)
		if clearDrainFor(state, incomingKey, "") {
			ensureDrainReservation(state, drainEligibleClaim(state, pol.SchedulerAlg), now, pol.SchedulerAlg)
		}
		closeClaim(state, pol, incomingKey, now)
		return true
	}
	removedDrain := false
	kept := state.PendingQueue[:0]
	for i := range state.PendingQueue {
		claim := state.PendingQueue[i]
		if !identitiesShareOwner(incoming, ownerIdentityFromPending(claim)) ||
			!leaseKeySupersedes(incomingKey, claim.LeaseKey) {
			kept = append(kept, claim)
			continue
		}
		if clearDrainFor(state, claim.LeaseKey, "") {
			removedDrain = true
		}
		closeClaim(state, pol, claim.LeaseKey, now)
	}
	state.PendingQueue = kept
	if removedDrain {
		ensureDrainReservation(state, drainEligibleClaim(state, pol.SchedulerAlg), now, pol.SchedulerAlg)
	}
	return false
}

// pendingClaimByKey returns the queued claim for leaseKey, if any.
func pendingClaimByKey(state *State, leaseKey string) *regtypes.PendingClaim {
	for i := range state.PendingQueue {
		if state.PendingQueue[i].LeaseKey == leaseKey {
			return &state.PendingQueue[i]
		}
	}
	return nil
}

// pendingClaimExists reports whether leaseKey currently has a queued claim.
func pendingClaimExists(state *State, leaseKey string) bool {
	return pendingClaimByKey(state, leaseKey) != nil
}

// removePendingClaim deletes a queued claim by lease key.
func removePendingClaim(state *State, leaseKey string) {
	for i := range state.PendingQueue {
		if state.PendingQueue[i].LeaseKey == leaseKey {
			state.PendingQueue = append(state.PendingQueue[:i], state.PendingQueue[i+1:]...)
			return
		}
	}
}

// prunePendingClaims evicts any queued claim already superseded by a newer
// active lease for the same (RunID, NodeAddr) and revalidates the head-of-line
// reservation without dropping live queued claims by age. Once a claim legally
// entered PendingQueue, waiting for GPU capacity is not an RPC-in-flight
// failure: only an explicit Release(ClaimKey), supersession by a newer
// generation, or a successful grant removes it. The 30s retry cadence still
// renews the reservation, but a slow caller no longer forfeits its FIFO position.
func prunePendingClaims(state *State, pol Policy, now time.Time) bool {
	if len(state.PendingQueue) > 0 && len(state.Leases) > 0 {
		removedDrain := false
		kept := state.PendingQueue[:0]
		for i := range state.PendingQueue {
			claim := state.PendingQueue[i]
			if hasNewerActiveLease(state, ownerIdentityFromPending(claim), claim.LeaseKey) {
				if clearDrainFor(state, claim.LeaseKey, "") {
					removedDrain = true
				}
				closeClaim(state, pol, claim.LeaseKey, now)
				continue
			}
			kept = append(kept, claim)
		}
		state.PendingQueue = kept
		if removedDrain {
			ensureDrainReservation(state, drainEligibleClaim(state, pol.SchedulerAlg), now, pol.SchedulerAlg)
		}
	}
	return reconcileDrain(state, now, pol.SchedulerAlg)
}

// reconcileDrain keeps a reservation valid or clears it when its target no
// longer hosts the head claim. A lost target is cleared in this turn so the
// control projection can commit the drain-cleared outcome with the waiter
// intact, and the eligible alternate is reserved on the next retry. It reports
// whether a reservation was cleared for an ineligible target.
func reconcileDrain(state *State, now time.Time, _ wontonsched.ScoringStrategy) bool {
	reservation := state.ActiveDrain
	if reservation == nil {
		return false
	}
	claim := pendingClaimByKey(state, reservation.LeaseKey)
	if claim == nil {
		state.ActiveDrain = nil
		return false
	}
	if proc, ok := state.Processes[reservation.TargetProcessID]; ok && hostsClaimOnEmpty(proc, claim) {
		if now.Sub(reservation.ReservedAt) >= regtypes.DefaultDrainReservationTTL {
			state.ActiveDrain = nil
		}
		return false
	}
	state.ActiveDrain = nil
	return true
}

// claimAttemptIsRecent reports whether the claim itself has issued a retry or
// admission attempt inside the retry interval. Unrelated queue traffic must not
// revive a reservation for a claim that stopped retrying.
func claimAttemptIsRecent(claim *regtypes.PendingClaim, now time.Time) bool {
	if claim == nil {
		return false
	}
	last := claim.LastAttemptAt
	if last.IsZero() {
		last = claim.RequestedAt
	}
	if last.IsZero() {
		return false
	}
	return now.Sub(last) < regtypes.DefaultClaimRetryInterval
}

// ensureDrainReservation rebuilds the single head-of-line reservation from the
// eligible claim's CURRENT demand. A reservation may only be created, retargeted
// or renewed for a claim whose own attempt is recent; another key's queue
// traffic must never resurrect an expired head or steal an active reservation.
func ensureDrainReservation(state *State, claim *regtypes.PendingClaim, now time.Time, alg wontonsched.ScoringStrategy) {
	if claim == nil {
		state.ActiveDrain = nil
		return
	}
	if !claimAttemptIsRecent(claim, now) {
		if current := state.ActiveDrain; current != nil && current.LeaseKey == claim.LeaseKey {
			state.ActiveDrain = nil
		}
		return
	}
	current := state.ActiveDrain
	target, ok := regtypes.ProcessRecord{}, false
	if current != nil && current.LeaseKey == claim.LeaseKey {
		if proc, exists := state.Processes[current.TargetProcessID]; exists && hostsClaimOnEmpty(proc, claim) {
			target, ok = proc, true
		} else {
			// The reserved target lost eligibility. Clear the reservation for
			// this turn instead of switching targets in place: the control
			// projection only tracks the holder/owner/generation, so a
			// same-holder target switch would advance the domain DrainEpoch
			// without a matching control transition. The next retry reserves
			// the eligible alternate.
			state.ActiveDrain = nil
			return
		}
	}
	if !ok {
		target, ok = findDrainTarget(state, alg, claim)
	}
	if !ok {
		state.ActiveDrain = nil
		return
	}
	fresh := current == nil || current.LeaseKey != claim.LeaseKey || current.TargetProcessID != target.ProcessID
	if fresh {
		current = &regtypes.DrainReservation{LeaseKey: claim.LeaseKey}
		state.ActiveDrain = current
	}
	current.OwnerNamespace = claim.OwnerNamespace
	current.OwnerKind = claim.OwnerKind
	current.RunID = claim.RunID
	current.NodeAddr = claim.NodeAddr
	current.TargetProcessID = target.ProcessID
	current.MilliCPU = claim.MilliCPU
	current.MemoryBytes = claim.MemoryBytes
	current.RequestedDevices = cloneRequestedDevices(claim.RequestedDevices)
	// Only a fresh reservation starts/changes the TTL clock. Unrelated claims
	// and reconciliation must never let a zombie queued claim renew forever.
	if fresh || current.ReservedAt.IsZero() {
		current.ReservedAt = now
	}
}

// clearDrainFor clears the reservation when it belongs to leaseKey or targets
// processID.
func clearDrainFor(state *State, leaseKey, processID string) bool {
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

// deadSince resolves when a DEAD record died, falling back to its last
// heartbeat for legacy state that predates the DeadAt field.
func deadSince(proc regtypes.ProcessRecord) time.Time {
	if proc.DeadAt != nil {
		return *proc.DeadAt
	}
	return proc.LastHeartbeatAt
}

// pruneDeadRecords enforces the bounded DEAD retention window and reports
// whether any record was removed.
func pruneDeadRecords(state *State, now time.Time) bool {
	type deadRecord struct {
		id     string
		deadAt time.Time
	}
	dead := make([]deadRecord, 0)
	pruned := false
	for id, proc := range state.Processes {
		if proc.Status != regtypes.StatusDead {
			continue
		}
		since := deadSince(proc)
		if now.Sub(since) > regtypes.DeadRecordRetention {
			delete(state.Processes, id)
			pruned = true
			continue
		}
		dead = append(dead, deadRecord{id: id, deadAt: since})
	}
	if len(dead) <= regtypes.MaxDeadRecords {
		return pruned
	}
	sort.Slice(dead, func(i, j int) bool {
		if !dead[i].deadAt.Equal(dead[j].deadAt) {
			return dead[i].deadAt.After(dead[j].deadAt)
		}
		return dead[i].id > dead[j].id
	})
	for _, record := range dead[regtypes.MaxDeadRecords:] {
		delete(state.Processes, record.id)
		pruned = true
	}
	return pruned
}

// clonePendingQueue deep-copies the queue so snapshots never alias state.
func clonePendingQueue(in []regtypes.PendingClaim) []regtypes.PendingClaim {
	if in == nil {
		return nil
	}
	out := make([]regtypes.PendingClaim, len(in))
	for i, claim := range in {
		out[i] = claim
		out[i].RequestedDevices = cloneRequestedDevices(claim.RequestedDevices)
		out[i].Constraints = cloneConstraints(claim.Constraints)
		out[i].Affinities = cloneAffinities(claim.Affinities)
		out[i].Tolerations = cloneStrings(claim.Tolerations)
	}
	return out
}

func cloneDrainReservation(in *regtypes.DrainReservation) *regtypes.DrainReservation {
	if in == nil {
		return nil
	}
	copied := *in
	copied.RequestedDevices = cloneRequestedDevices(in.RequestedDevices)
	return &copied
}
