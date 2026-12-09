// Package domain is the pure decision core of the generated ProcessRegistryActor.
//
// It owns the rich registry state — process records, slot leases, the pending
// claim queue, the head-of-line drain reservation and the durable dead-owner
// notice FIFO — and exposes total verdict transitions that never perform I/O.
// The generated actor persists a State value as its domain payload and the
// hand-written logic in internal/actor/gen/registry maps every verdict onto the
// model-checked control projection.
package domain

import (
	"maps"
	"slices"

	regtypes "github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/devicehealth"
	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
)

const (
	// WorkerMaxConcurrency is the default concurrent slot capacity of a worker
	// that registers without advertising one.
	WorkerMaxConcurrency = 10
	// MaxPendingDeadAcks bounds the dead-owner notice FIFO so a permanently
	// unreachable owner can never grow actor state without limit.
	MaxPendingDeadAcks = 256
)

// DefaultSchedulerAlg is the registry-side fallback placement strategy.
const DefaultSchedulerAlg = wontonsched.ScoringSpread

// Verdict is the total outcome of one domain transition.
type Verdict string

// Register verdicts.
const (
	RegisterAccepted     Verdict = "accepted"
	RegisterRefreshed    Verdict = "refreshed"
	RegisterDeadRejected Verdict = "dead_rejected"
)

// Heartbeat verdicts.
const (
	HeartbeatAccepted Verdict = "accepted"
	HeartbeatDead     Verdict = "dead_rejected"
)

// Suspect verdicts.
const (
	SuspectMarked  Verdict = "marked"
	SuspectIgnored Verdict = "ignored"
)

// Claim verdicts.
const (
	ClaimGranted      Verdict = "granted"
	ClaimIdempotent   Verdict = "idempotent"
	ClaimQueued       Verdict = "queued"
	ClaimDrainBlocked Verdict = "drain_blocked"
	ClaimRejected     Verdict = "rejected"
	// ClaimNoFit is the NoQueue short-probe miss: the claim is refused without
	// queueing, reserving or writing anything.
	ClaimNoFit Verdict = "no_fit"
)

// Release verdicts.
const (
	ReleaseFreed        Verdict = "freed"
	ReleaseReservation  Verdict = "reservation"
	ReleaseAlreadyEmpty Verdict = "already_empty"
)

// Probe verdicts.
const (
	ProbeHealed Verdict = "healed"
	ProbeFailed Verdict = "failed"
	ProbeStale  Verdict = "stale"
)

// UpdateTaints verdicts.
const (
	TaintsApplied   Verdict = "applied"
	TaintsCleared   Verdict = "cleared"
	TaintsUnchanged Verdict = "unchanged"
)

// Sweep verdicts.
const (
	SweepApplied Verdict = "applied"
	SweepSkipped Verdict = "skipped"
)

// State is the persisted registry domain: every booking is derivable from it,
// so a restored actor never has to reconcile a second source of truth.
type State struct {
	Processes       map[string]regtypes.ProcessRecord `json:"processes,omitempty"`
	Leases          map[string]regtypes.SlotLease     `json:"leases,omitempty"`
	LeaseKeys       map[string]string                 `json:"lease_keys,omitempty"`
	PendingQueue    []regtypes.PendingClaim           `json:"pending_queue,omitempty"`
	ActiveDrain     *regtypes.DrainReservation        `json:"active_drain,omitempty"`
	PendingDeadAcks []regtypes.PendingDeadNotice      `json:"pending_dead_acks,omitempty"`
	// PublishedDeadAcks records the notice ids already handed to the durable
	// outbox, so the periodic liveness reminder never re-publishes a notice whose
	// outbox row is still retrying head-of-line.
	PublishedDeadAcks []string `json:"published_dead_acks,omitempty"`
	// ProbeTargets is the SUSPECT snapshot produced by the last liveness sweep.
	// The hand-written actor dispatches these probes out of turn and the next
	// sweep overwrites them, so they are pure turn bookkeeping.
	ProbeTargets []regtypes.ProbeTargetSnapshot `json:"probe_targets,omitempty"`
	// NextEventSeq is the persisted, monotonic sequence of published worker
	// lifecycle events, so a restart never reuses an EventID.
	NextEventSeq uint64 `json:"next_event_seq,omitempty"`
	// PendingEvents stages this turn's lifecycle payloads. It is never persisted:
	// the actor publishes it after the commit releases the turn lock.
	PendingEvents []regtypes.WorkerLifecycleEvent `json:"-"`
}

// NewState returns an empty registry domain.
func NewState() State {
	return State{
		Processes:       make(map[string]regtypes.ProcessRecord),
		Leases:          make(map[string]regtypes.SlotLease),
		LeaseKeys:       make(map[string]string),
		PendingDeadAcks: make([]regtypes.PendingDeadNotice, 0),
	}
}

// Clone deep-copies the state so a turn can never mutate persisted values.
func (s State) Clone() State {
	out := State{
		Processes:         make(map[string]regtypes.ProcessRecord, len(s.Processes)),
		Leases:            make(map[string]regtypes.SlotLease, len(s.Leases)),
		LeaseKeys:         maps.Clone(s.LeaseKeys),
		PendingQueue:      clonePendingQueue(s.PendingQueue),
		ActiveDrain:       cloneDrainReservation(s.ActiveDrain),
		PendingDeadAcks:   slices.Clone(s.PendingDeadAcks),
		PublishedDeadAcks: slices.Clone(s.PublishedDeadAcks),
		ProbeTargets:      slices.Clone(s.ProbeTargets),
		NextEventSeq:      s.NextEventSeq,
		PendingEvents:     slices.Clone(s.PendingEvents),
	}
	for id, proc := range s.Processes {
		proc.Attributes = cloneAttributes(proc.Attributes)
		proc.Devices = devicehealth.Clone(proc.Devices)
		proc.Taints = cloneStrings(proc.Taints)
		out.Processes[id] = proc
	}
	for id, lease := range s.Leases {
		lease.DeviceIDs = cloneStrings(lease.DeviceIDs)
		lease.AllocatedDevices = slices.Clone(lease.AllocatedDevices)
		out.Leases[id] = lease
	}
	return out
}

// ensureMaps repairs a zero or partially decoded state.
func ensureMaps(s *State) {
	if s.Processes == nil {
		s.Processes = make(map[string]regtypes.ProcessRecord)
	}
	if s.Leases == nil {
		s.Leases = make(map[string]regtypes.SlotLease)
	}
	if s.LeaseKeys == nil {
		s.LeaseKeys = make(map[string]string)
	}
}

// cloneStrings returns an independent copy of a string slice.
func cloneStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// cloneAttributes returns an independent copy so callers cannot mutate state.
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
