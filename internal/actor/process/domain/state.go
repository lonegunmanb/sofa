// Package domain is the pure, deterministic process-registry domain. It owns the
// authoritative bookkeeping for worker processes, slot leases and drain reservations,
// and it is the only place that talks to the frozen wontonsched package.
//
// The package is subject to the hookspurity gate: every method uses a value receiver,
// never reads the clock, never performs IO and never starts a goroutine.
package domain

import (
	"sort"
	"strconv"

	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
)

// Status is the process lifecycle state. DEAD is absorbing.
type Status string

const (
	StatusNone    Status = "NONE"
	StatusHealthy Status = "HEALTHY"
	StatusSuspect Status = "SUSPECT"
	StatusDead    Status = "DEAD"
)

// Resources is the capacity vector a process advertises or a lease consumes.
type Resources struct {
	MilliCPU    int64
	MemoryBytes int64
	GPUCount    int
}

// Tuple projects the CPU/memory dimensions into the scheduler vector.
func (r Resources) Tuple() wontonsched.ResourceTuple {
	return wontonsched.ResourceTuple{MilliCPU: r.MilliCPU, MemoryBytes: r.MemoryBytes}
}

// Add returns the component-wise sum of two resource vectors.
func (r Resources) Add(other Resources) Resources {
	return Resources{
		MilliCPU:    r.MilliCPU + other.MilliCPU,
		MemoryBytes: r.MemoryBytes + other.MemoryBytes,
		GPUCount:    r.GPUCount + other.GPUCount,
	}
}

// ProcessRecord is the durable record of one registered worker process.
type ProcessRecord struct {
	ProcessID            string
	Status               Status
	MaxConcurrency       int
	Allocatable          Resources
	Architecture         string
	ProbeNonce           uint64
	RegisteredAtUnixNano int64
	HeartbeatAtUnixNano  int64
	SuspectSinceUnixNano int64
	Labels               map[string]string
}

// Clone returns a deep copy so state values never share maps.
func (p ProcessRecord) Clone() ProcessRecord {
	out := p
	if p.Labels != nil {
		out.Labels = make(map[string]string, len(p.Labels))
		for k, v := range p.Labels {
			out.Labels[k] = v
		}
	}
	return out
}

// SlotLease is one granted concurrency slot on a process.
type SlotLease struct {
	LeaseID           string
	ProcessID         string
	ClaimKey          string
	OwnerType         string
	OwnerID           string
	Resources         Resources
	GrantedAtUnixNano int64
}

// PendingClaim is a queued claim that could not be granted yet.
type PendingClaim struct {
	ClaimKey           string
	ProcessID          string
	Resources          Resources
	EnqueuedAtUnixNano int64
}

// DrainReservation fences new claims while a worker drains its in-flight work.
type DrainReservation struct {
	ClaimKey           string
	ProcessID          string
	Epoch              uint64
	ReservedAtUnixNano int64
}

// DeadNotice is the owner wake-up that must be delivered after a process dies.
type DeadNotice struct {
	MessageID string
	OwnerType string
	OwnerID   string
	ProcessID string
	LeaseID   string
}

// DeadNoticeID is the deterministic, replay-stable outbox MessageID for a dead
// worker notice. Keeping it a pure function of the lease identity makes duplicate
// wake-ups idempotent at the owner boundary.
func DeadNoticeID(ownerType, ownerID, processID, leaseID string) string {
	return "dead|" + ownerType + "|" + ownerID + "|" + processID + "|" + leaseID
}

// State is the whole registry domain state. All fields are persisted by actorrt.
type State struct {
	Processes    map[string]ProcessRecord
	Leases       map[string]SlotLease
	Pending      map[string]PendingClaim
	Drain        DrainReservation
	DrainEpoch   uint64
	DeadNotices  []DeadNotice
	NextLeaseSeq uint64
}

// NewState returns an empty registry state.
func NewState() State {
	return State{
		Processes: map[string]ProcessRecord{},
		Leases:    map[string]SlotLease{},
		Pending:   map[string]PendingClaim{},
	}
}

// Clone returns a deep copy of the state.
func (s State) Clone() State {
	out := State{
		Processes:    make(map[string]ProcessRecord, len(s.Processes)),
		Leases:       make(map[string]SlotLease, len(s.Leases)),
		Pending:      make(map[string]PendingClaim, len(s.Pending)),
		Drain:        s.Drain,
		DrainEpoch:   s.DrainEpoch,
		NextLeaseSeq: s.NextLeaseSeq,
	}
	for k, v := range s.Processes {
		out.Processes[k] = v.Clone()
	}
	for k, v := range s.Leases {
		out.Leases[k] = v
	}
	for k, v := range s.Pending {
		out.Pending[k] = v
	}
	if len(s.DeadNotices) > 0 {
		out.DeadNotices = append([]DeadNotice(nil), s.DeadNotices...)
	}
	return out
}

// ProcessIDs returns every known process id in sorted order.
func (s State) ProcessIDs() []string {
	ids := make([]string, 0, len(s.Processes))
	for id := range s.Processes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// LeasesOf returns the leases held by one process, sorted by lease id.
func (s State) LeasesOf(processID string) []SlotLease {
	out := make([]SlotLease, 0, len(s.Leases))
	for _, lease := range s.Leases {
		if lease.ProcessID == processID {
			out = append(out, lease)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LeaseID < out[j].LeaseID })
	return out
}

// Used aggregates the resources currently leased from one process.
func (s State) Used(processID string) Resources {
	var used Resources
	for _, lease := range s.Leases {
		if lease.ProcessID == processID {
			used = used.Add(lease.Resources)
		}
	}
	return used
}

// SlotCount reports how many concurrency slots a process has already granted.
func (s State) SlotCount(processID string) int {
	count := 0
	for _, lease := range s.Leases {
		if lease.ProcessID == processID {
			count++
		}
	}
	return count
}

// nextLeaseID derives a monotonic, replay-stable lease identifier.
func (s State) nextLeaseID(claimKey string) (string, uint64) {
	seq := s.NextLeaseSeq + 1
	return claimKey + "#" + strconv.FormatUint(seq, 10), seq
}

// dropLeases removes every lease and queued claim of the process and appends an
// owner notice for each released lease. Value receiver: hookspurity HP005 bans
// service-shaped (pointer receiver) types with map fields.
func (s State) dropLeases(processID string) (State, []DeadNotice) {
	next := s.Clone()
	var notices []DeadNotice
	keys := make([]string, 0, len(next.Leases))
	for key, lease := range next.Leases {
		if lease.ProcessID == processID {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		lease := next.Leases[key]
		delete(next.Leases, key)
		if lease.OwnerType == "" || lease.OwnerID == "" {
			continue
		}
		notices = append(notices, DeadNotice{
			MessageID: DeadNoticeID(lease.OwnerType, lease.OwnerID, processID, lease.LeaseID),
			OwnerType: lease.OwnerType,
			OwnerID:   lease.OwnerID,
			ProcessID: processID,
			LeaseID:   lease.LeaseID,
		})
	}
	pendings := make([]string, 0, len(next.Pending))
	for key, pending := range next.Pending {
		if pending.ProcessID == processID {
			pendings = append(pendings, key)
		}
	}
	sort.Strings(pendings)
	for _, key := range pendings {
		delete(next.Pending, key)
	}
	next.DeadNotices = append(next.DeadNotices, notices...)
	return next, notices
}
