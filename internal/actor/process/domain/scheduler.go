package domain

import (
	"sort"

	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
)

// Verdicts returned by the domain transitions. The actor adapter maps them onto the
// generated outcome enums; they are stable strings so they survive persistence and
// cross-process replay.
const (
	RegisterAccepted     = "accepted"
	RegisterRefreshed    = "refreshed"
	RegisterDeadRejected = "dead_rejected"

	HeartbeatAccepted     = "accepted"
	HeartbeatDeadRejected = "dead_rejected"
	HeartbeatUnknown      = "unknown"

	SuspectMarked  = "marked"
	SuspectIgnored = "ignored"
	SuspectUnknown = "unknown"

	ClaimGranted        = "granted"
	ClaimIdempotent     = "idempotent"
	ClaimRejected       = "rejected"
	ClaimDrainBlocked   = "drain_blocked"
	ClaimUnknownProcess = "unknown_process"

	ReleaseFreed       = "freed"
	ReleaseReservation = "reservation_released"
	ReleaseNotFound    = "not_found"

	DrainReserved = "reserved"
	DrainRejected = "rejected"

	ProbeHealthy = "healthy"
	ProbeFailed  = "failed"
	ProbeStale   = "stale"
	ProbeNoop    = "noop"
	ProbeUnknown = "unknown"

	SweepApplied = "applied"
	SweepSkipped = "skipped"

	AckDelivered = "delivered"
	AckStale     = "stale"

	PlacePlaced          = "placed"
	PlaceNoHealthyWorker = "no_healthy_process"
	PlaceNoCapacity      = "no_capacity"
)

// DrainPhaseIDLE / DrainPhaseReserved are the coarse drain projection surfaced to
// operators. The generated control state carries the same two values.
const (
	DrainPhaseIDLE     = "IDLE"
	DrainPhaseReserved = "RESERVED"
)

// RegisterRequest registers or refreshes a worker process.
type RegisterRequest struct {
	ProcessID      string
	MaxConcurrency int
	Allocatable    Resources
	Architecture   string
	Labels         map[string]string
}

// ClaimRequest asks for one concurrency slot, optionally on behalf of an owner actor.
type ClaimRequest struct {
	ClaimKey  string
	ProcessID string
	OwnerType string
	OwnerID   string
	Resources Resources
}

// ReleaseRequest releases a claim key, either a slot lease or a drain reservation.
type ReleaseRequest struct {
	ClaimKey  string
	ProcessID string
}

// DrainRequest reserves a drain fence on a process.
type DrainRequest struct {
	ClaimKey  string
	ProcessID string
}

// ProbeRequest reports the outcome of a liveness probe.
type ProbeRequest struct {
	ProcessID string
	Nonce     uint64
	Healthy   bool
}

// PlaceRequest asks the scheduler to choose a process for a workload.
type PlaceRequest struct {
	ClaimKey   string
	Resources  Resources
	RequireGPU bool
}

// PlaceResult is the scheduler verdict.
type PlaceResult struct {
	ProcessID string
	Placed    bool
	Reason    string
}

// ListResult is the operator projection of the registry.
type ListResult struct {
	ProcessIDs []string
	DrainPhase string
	DrainEpoch uint64
}

// Register creates or refreshes a process record. DEAD is absorbing: a dead
// process_id can never be revived, the caller must rotate the process id.
func (s State) Register(req RegisterRequest, nowUnixNano int64) (State, string) {
	if existing, ok := s.Processes[req.ProcessID]; ok {
		if existing.Status == StatusDead {
			return s, RegisterDeadRejected
		}
		next := s.Clone()
		record := existing.Clone()
		// A refresh is authoritative: the generated control state overwrites the
		// slot capacity unconditionally, so the domain must mirror that exactly.
		record.MaxConcurrency = req.MaxConcurrency
		if req.Allocatable.MilliCPU > 0 || req.Allocatable.MemoryBytes > 0 || req.Allocatable.GPUCount > 0 {
			record.Allocatable = req.Allocatable
		}
		if req.Architecture != "" {
			record.Architecture = req.Architecture
		}
		if req.Labels != nil {
			record.Labels = req.Labels
		}
		record.HeartbeatAtUnixNano = nowUnixNano
		// A refresh revives a suspected worker into HEALTHY, exactly like the
		// generated control state does on the RegisterRefreshed branch.
		record.Status = StatusHealthy
		record.SuspectSinceUnixNano = 0
		next.Processes[req.ProcessID] = record
		return next, RegisterRefreshed
	}

	next := s.Clone()
	next.Processes[req.ProcessID] = ProcessRecord{
		ProcessID:            req.ProcessID,
		Status:               StatusHealthy,
		MaxConcurrency:       req.MaxConcurrency,
		Allocatable:          req.Allocatable,
		Architecture:         req.Architecture,
		Labels:               req.Labels,
		RegisteredAtUnixNano: nowUnixNano,
		HeartbeatAtUnixNano:  nowUnixNano,
	}
	return next, RegisterAccepted
}

// Heartbeat records liveness and rotates the probe generation fence, so the
// heartbeat acknowledgement can hand the worker the nonce it must echo. A dead
// process cannot be revived by a heartbeat.
func (s State) Heartbeat(processID string, nowUnixNano int64) (State, string) {
	record, ok := s.Processes[processID]
	if !ok {
		return s, HeartbeatUnknown
	}
	if record.Status == StatusDead {
		return s, HeartbeatDeadRejected
	}
	next := s.Clone()
	record.HeartbeatAtUnixNano = nowUnixNano
	record.ProbeNonce++
	next.Processes[processID] = record
	return next, HeartbeatAccepted
}

// Suspect marks a process as suspect and rotates its probe nonce, which fences
// every in-flight probe issued before this suspicion.
func (s State) Suspect(processID, reason string, nowUnixNano int64) (State, string) {
	record, ok := s.Processes[processID]
	if !ok {
		return s, SuspectUnknown
	}
	switch record.Status {
	case StatusDead, StatusSuspect:
		return s, SuspectIgnored
	}
	next := s.Clone()
	record.Status = StatusSuspect
	record.SuspectSinceUnixNano = nowUnixNano
	record.ProbeNonce++
	next.Processes[processID] = record
	return next, SuspectMarked
}

// Claim grants one concurrency slot. Capacity is the dynamic MaxConcurrency carried
// by the process record, never a hard-coded global. Resource fit is enforced by Place,
// so the actor-level guard remains satisfiable from the persisted control state.
func (s State) Claim(req ClaimRequest, nowUnixNano int64) (State, string) {
	record, ok := s.Processes[req.ProcessID]
	if !ok {
		return s, ClaimUnknownProcess
	}
	if lease, held := s.Leases[req.ClaimKey]; held {
		if lease.ProcessID == req.ProcessID {
			return s, ClaimIdempotent
		}
		return s, ClaimRejected
	}
	if record.Status == StatusDead {
		return s, ClaimRejected
	}
	// A drain reservation is a single global fence: while it is open no worker may
	// take new work, which is what makes the reservation race-free.
	if s.Drain.ClaimKey != "" {
		return s, ClaimDrainBlocked
	}
	if record.Status != StatusHealthy {
		return s, ClaimRejected
	}
	if s.SlotCount(req.ProcessID) >= record.MaxConcurrency {
		return s, ClaimRejected
	}

	next := s.Clone()
	leaseID, seq := next.nextLeaseID(req.ClaimKey)
	next.NextLeaseSeq = seq
	next.Leases[req.ClaimKey] = SlotLease{
		LeaseID:           leaseID,
		ProcessID:         req.ProcessID,
		ClaimKey:          req.ClaimKey,
		OwnerType:         req.OwnerType,
		OwnerID:           req.OwnerID,
		Resources:         req.Resources,
		GrantedAtUnixNano: nowUnixNano,
	}
	delete(next.Pending, req.ClaimKey)
	return next, ClaimGranted
}

// Release frees a slot lease or closes the drain reservation that owns the claim key.
func (s State) Release(req ReleaseRequest, nowUnixNano int64) (State, string) {
	if s.Drain.ClaimKey != "" && s.Drain.ClaimKey == req.ClaimKey {
		if s.Drain.ProcessID != req.ProcessID {
			return s, ReleaseNotFound
		}
		next := s.Clone()
		next.Drain = DrainReservation{}
		next.DrainEpoch++
		return next, ReleaseReservation
	}
	lease, ok := s.Leases[req.ClaimKey]
	if !ok {
		return s, ReleaseNotFound
	}
	if lease.ProcessID != req.ProcessID {
		return s, ReleaseNotFound
	}
	next := s.Clone()
	delete(next.Leases, req.ClaimKey)
	return next, ReleaseFreed
}

// ReserveDrain opens a drain fence. While the fence is open the process accepts no
// new claims; the reservation is closed either by the trailing Release of the claim
// key or by the liveness-sweep reminder that carries the reservation epoch.
func (s State) ReserveDrain(req DrainRequest, nowUnixNano int64) (State, string) {
	record, ok := s.Processes[req.ProcessID]
	if !ok || record.Status != StatusHealthy {
		return s, DrainRejected
	}
	if s.Drain.ClaimKey != "" {
		return s, DrainRejected
	}
	if _, leased := s.Leases[req.ClaimKey]; leased {
		return s, DrainRejected
	}
	next := s.Clone()
	next.DrainEpoch++
	next.Drain = DrainReservation{
		ClaimKey:           req.ClaimKey,
		ProcessID:          req.ProcessID,
		Epoch:              next.DrainEpoch,
		ReservedAtUnixNano: nowUnixNano,
	}
	return next, DrainReserved
}

// Probe applies a fenced liveness verdict. A stale nonce never mutates the record,
// so out-of-order probe deliveries cannot resurrect or kill a worker.
func (s State) Probe(req ProbeRequest, nowUnixNano int64) (State, string) {
	record, ok := s.Processes[req.ProcessID]
	if !ok {
		return s, ProbeUnknown
	}
	if record.Status == StatusDead {
		return s, ProbeNoop
	}
	if record.Status != StatusSuspect {
		return s, ProbeNoop
	}
	if req.Nonce != record.ProbeNonce {
		return s, ProbeStale
	}
	if req.Healthy {
		next := s.Clone()
		record.Status = StatusHealthy
		record.SuspectSinceUnixNano = 0
		record.HeartbeatAtUnixNano = nowUnixNano
		next.Processes[req.ProcessID] = record
		return next, ProbeHealthy
	}

	next, _ := s.dropLeases(req.ProcessID)
	record.Status = StatusDead
	next.Processes[req.ProcessID] = record
	if next.Drain.ClaimKey != "" && next.Drain.ProcessID == req.ProcessID {
		next.Drain = DrainReservation{}
		next.DrainEpoch++
	}
	return next, ProbeFailed
}

// SweepDrain closes the drain reservation identified by the reminder epoch. A reminder
// from an older reservation generation is a no-op, which keeps the reminder idempotent.
func (s State) SweepDrain(epoch uint64) (State, string) {
	if s.Drain.ClaimKey == "" || epoch != s.Drain.Epoch {
		return s, SweepSkipped
	}
	next := s.Clone()
	next.Drain = DrainReservation{}
	next.DrainEpoch++
	return next, SweepApplied
}

// AckNotice removes a delivered dead notice from the side channel.
func (s State) AckNotice(messageID string) (State, string) {
	for i, notice := range s.DeadNotices {
		if notice.MessageID != messageID {
			continue
		}
		next := s.Clone()
		next.DeadNotices = append(next.DeadNotices[:i], next.DeadNotices[i+1:]...)
		return next, AckDelivered
	}
	return s, AckStale
}

// PendingNotices returns the undelivered dead notices in deterministic order.
func (s State) PendingNotices() []DeadNotice {
	return append([]DeadNotice(nil), s.DeadNotices...)
}

// ListProcesses is the operator read projection.
func (s State) ListProcesses() ListResult {
	result := ListResult{
		ProcessIDs: s.ProcessIDs(),
		DrainPhase: DrainPhaseIDLE,
		DrainEpoch: s.DrainEpoch,
	}
	if s.Drain.ClaimKey != "" {
		result.DrainPhase = DrainPhaseReserved
	}
	return result
}

// Place delegates placement to the frozen wontonsched engine: only HEALTHY processes
// are candidates, and the bin-pack strategy keeps workers densely packed.
func (s State) Place(req PlaceRequest) PlaceResult {
	candidates := make([]wontonsched.NodeCandidate, 0, len(s.Processes))
	for _, processID := range s.ProcessIDs() {
		record := s.Processes[processID]
		if record.Status != StatusHealthy {
			continue
		}
		used := s.Used(processID)
		healthyGPUs := record.Allocatable.GPUCount - used.GPUCount
		if healthyGPUs < 0 {
			healthyGPUs = 0
		}
		candidates = append(candidates, wontonsched.NodeCandidate{
			ID:              processID,
			Allocatable:     record.Allocatable.Tuple(),
			Used:            used.Tuple(),
			HealthyGPUCount: healthyGPUs,
		})
	}
	if len(candidates) == 0 {
		return PlaceResult{Reason: PlaceNoHealthyWorker}
	}
	request := wontonsched.ResourceRequest{
		ResourceTuple: req.Resources.Tuple(),
		RequestsGPU:   req.RequireGPU || req.Resources.GPUCount > 0,
	}
	chosen, ok := wontonsched.SelectCandidate(request, candidates, wontonsched.ScoringBinPack)
	if !ok {
		return PlaceResult{Reason: PlaceNoCapacity}
	}
	return PlaceResult{ProcessID: chosen.ID, Placed: true, Reason: PlacePlaced}
}

// SortedLeaseIDs is a small helper used by adapters that must publish leases in a
// deterministic order.
func (s State) SortedLeaseIDs() []string {
	ids := make([]string, 0, len(s.Leases))
	for claimKey := range s.Leases {
		ids = append(ids, claimKey)
	}
	sort.Strings(ids)
	return ids
}
