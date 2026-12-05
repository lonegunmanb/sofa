package registry

import (
	"context"
	"fmt"
	"time"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
)

const (
	// ActorType is the Dapr Actor type name for the worker process registry.
	ActorType = "ProcessRegistryActor"
	// GlobalActorID is the singleton actor ID for ProcessRegistryActor.
	GlobalActorID = "global"

	// DefaultWorkerMaxConcurrency is the default concurrent slot capacity for standalone sofa worker processes.
	DefaultWorkerMaxConcurrency = 10
	// DefaultDevMaxConcurrency is the default concurrent slot capacity for co-located sofa server --dev mode.
	DefaultDevMaxConcurrency = 2

	// DefaultHeartbeatInterval is the default worker heartbeat interval.
	DefaultHeartbeatInterval = 5 * time.Second
	// DefaultSuspectTimeout is the silence duration before a HEALTHY worker becomes SUSPECT.
	DefaultSuspectTimeout = 15 * time.Second
	// DefaultProbeInterval is the periodic reminder interval for probing SUSPECT workers.
	DefaultProbeInterval = 3 * time.Second
	// DefaultDeadThreshold is the number of consecutive failed pings before SUSPECT becomes DEAD.
	DefaultDeadThreshold = 3
	// DefaultReminderName is the persistent Dapr reminder name driving liveness sweeps.
	DefaultReminderName = "process-liveness-probe"

	// DefaultDrainReservationTTL bounds how long a head-of-line anti-starvation drain
	// reservation may block new admissions on a single worker.
	DefaultDrainReservationTTL = 30 * time.Second
	// DefaultPendingClaimTTL bounds how long a queued claim keeps its queue position and
	// the drain reservation it may own.
	DefaultPendingClaimTTL = 30 * time.Second
	// DefaultDrainRenewalMargin is held back from DefaultPendingClaimTTL when advertising the
	// retry latency, so a queued caller refreshes its reservation strictly INSIDE the expiry
	// window instead of exactly on the boundary (blueprint §3.2 expires after 30s without a
	// retry; a retry fired at exactly 30s races the expiry and any reminder jitter loses the
	// queue entry).
	DefaultDrainRenewalMargin = 5 * time.Second
	// DefaultClaimRetryInterval is the retry latency advertised to queued callers: the pending
	// claim TTL minus the renewal margin.
	DefaultClaimRetryInterval = DefaultPendingClaimTTL - DefaultDrainRenewalMargin
	// DeadRecordRetention is how long a DEAD process record stays queryable for late
	// heartbeats (so they observe Status DEAD + FenceRequired).
	DeadRecordRetention = 24 * time.Hour
	// MaxDeadRecords caps the number of retained DEAD process records.
	MaxDeadRecords = 32

	// ScoringBinPack and ScoringSpread re-export the wontonsched strategy names so callers
	// of this package never have to import the scheduler engine directly.
	ScoringBinPack = wontonsched.ScoringBinPack
	ScoringSpread  = wontonsched.ScoringSpread

	// DefaultSchedulerAlg is the registry-side fallback strategy. The CLI defaults to
	// binpack, but an unset Options.SchedulerAlg keeps the historical least-loaded
	// (spread) behavior for embedders and older call sites.
	DefaultSchedulerAlg = wontonsched.ScoringSpread
)

// ProcessStatus represents the three-state liveness lifecycle of a registered worker process.
type ProcessStatus string

const (
	StatusHealthy ProcessStatus = "HEALTHY"
	StatusSuspect ProcessStatus = "SUSPECT"
	StatusDead    ProcessStatus = "DEAD"
)

// ProcessRecord captures a worker process's capacity, health state, and slot usage.
type ProcessRecord struct {
	ProcessID              string                        `json:"process_id"`
	AppID                  string                        `json:"app_id"`
	MaxConcurrency         int                           `json:"max_concurrency"`
	ActiveSlots            int                           `json:"active_slots"`
	Arch                   string                        `json:"arch"`
	TotalMilliCPU          int64                         `json:"total_milli_cpu"`
	AllocatableMilliCPU    int64                         `json:"allocatable_milli_cpu"`
	TotalMemoryBytes       uint64                        `json:"total_memory_bytes"`
	AllocatableMemoryBytes uint64                        `json:"allocatable_memory_bytes"`
	Attributes             map[string]string             `json:"attributes,omitempty"`
	Devices                []wontonsched.NodeDeviceGroup `json:"devices,omitempty"`
	AllowHostSandbox       bool                          `json:"allow_host_sandbox,omitempty"`
	Status                 ProcessStatus                 `json:"status"`
	RegisteredAt           time.Time                     `json:"registered_at"`
	LastHeartbeatAt        time.Time                     `json:"last_heartbeat_at"`
	ConsecutiveFailures    int                           `json:"consecutive_failures"`
	LastProbeError         string                        `json:"last_probe_error,omitempty"`
	// ProbeNonce is the monotonic one-shot generation of the currently dispatched probe. It is
	// bumped on every dispatch and on every accepted heartbeat, so an overlapping or retried
	// probe report can never double-count a failure.
	ProbeNonce uint64 `json:"probe_nonce,omitempty"`
	// ProbeDispatchedAt marks an in-flight out-of-turn probe; zero means no probe is in flight.
	ProbeDispatchedAt time.Time `json:"probe_dispatched_at,omitempty"`
	// DeadAt records when the process transitioned to DEAD so bounded eviction can reason
	// about retention. Legacy records fall back to LastHeartbeatAt.
	DeadAt *time.Time `json:"dead_at,omitempty"`
}

// SlotLease tracks an allocated execution slot leased to a NodeActor or MergeActor.
type SlotLease struct {
	LeaseID          string                        `json:"lease_id"`
	LeaseKey         string                        `json:"lease_key"`
	ProcessID        string                        `json:"process_id"`
	AppID            string                        `json:"app_id"`
	OwnerActorType   string                        `json:"owner_actor_type"`
	OwnerActorID     string                        `json:"owner_actor_id"`
	RunID            string                        `json:"run_id,omitempty"`
	NodeAddr         string                        `json:"node_addr,omitempty"`
	MilliCPU         int64                         `json:"milli_cpu,omitempty"`
	MemoryBytes      uint64                        `json:"memory_bytes,omitempty"`
	DeviceIDs        []string                      `json:"device_ids,omitempty"`
	AllocatedDevices []sandboxspec.AllocatedDevice `json:"allocated_devices,omitempty"`
	AcquiredAt       time.Time                     `json:"acquired_at"`
}

// WorkerDeadNotification is sent to each affected lease owner's OnWorkerDead Actor method.
type WorkerDeadNotification struct {
	LeaseID   string `json:"lease_id"`
	LeaseKey  string `json:"lease_key"`
	ProcessID string `json:"process_id"`
	AppID     string `json:"app_id"`
	Reason    string `json:"reason,omitempty"`
}

// PendingDeadNotice persists one unacknowledged OnWorkerDead delivery to an owner actor. The
// slice of these notices is the durable replacement for the legacy fire-and-forget goroutine.
type PendingDeadNotice struct {
	MessageID      string                 `json:"message_id"`
	OwnerActorType string                 `json:"owner_actor_type"`
	OwnerActorID   string                 `json:"owner_actor_id"`
	Notice         WorkerDeadNotification `json:"notice"`
	CreatedAt      time.Time              `json:"created_at"`
}

// PendingDeadMessageID derives the deterministic idempotency key for one dead notice. A lease is
// purged at most once and belongs to exactly one owner, so the tuple is stable across retries and
// restarts.
func PendingDeadMessageID(ownerType, ownerID string, notice WorkerDeadNotification) string {
	return fmt.Sprintf("dead|%s|%s|%s|%s", ownerType, ownerID, notice.ProcessID, notice.LeaseID)
}

// ProbeTargetSnapshot captures one SUSPECT worker to probe outside the actor turn.
type ProbeTargetSnapshot struct {
	ProcessID           string    `json:"process_id"`
	AppID               string    `json:"app_id"`
	ProbeNonce          uint64    `json:"probe_nonce"`
	SnapshotHeartbeated time.Time `json:"snapshot_heartbeated"`
}

// ProbeResultItem carries one out-of-turn Ping outcome back to ReportProbeResults.
type ProbeResultItem struct {
	ProcessID           string    `json:"process_id"`
	ProbeNonce          uint64    `json:"probe_nonce"`
	SnapshotHeartbeated time.Time `json:"snapshot_heartbeated"`
	Healthy             bool      `json:"healthy"`
	ErrorMessage        string    `json:"error_message,omitempty"`
}

// ReportProbeResultsReq submits out-of-turn probe outcomes for fenced application.
type ReportProbeResultsReq struct {
	Results []ProbeResultItem `json:"results"`
}

// ReportProbeResultsResp reports how many processes transitioned to DEAD in this call.
type ReportProbeResultsResp struct {
	DeadProcesses int `json:"dead_processes"`
}

// PingRequest is the Dapr Service Invocation payload sent to a worker's "ping" endpoint.
type PingRequest struct {
	ProcessID string `json:"process_id,omitempty"`
}

// PingResponse is returned by a worker's "ping" endpoint.
type PingResponse struct {
	OK          bool   `json:"ok"`
	ProcessID   string `json:"process_id"`
	AppID       string `json:"app_id,omitempty"`
	ActiveTasks int    `json:"active_tasks"`
}

// RegisterProcessReq registers or refreshes a worker process with its capacity and target platform.
type RegisterProcessReq struct {
	ProcessID      string `json:"process_id"`
	AppID          string `json:"app_id"`
	MaxConcurrency int    `json:"max_concurrency,omitempty"`
	Arch           string `json:"arch,omitempty"`

	TotalMilliCPU          int64                         `json:"total_milli_cpu"`
	AllocatableMilliCPU    int64                         `json:"allocatable_milli_cpu"`
	TotalMemoryBytes       uint64                        `json:"total_memory_bytes"`
	AllocatableMemoryBytes uint64                        `json:"allocatable_memory_bytes"`
	Attributes             map[string]string             `json:"attributes,omitempty"`
	Devices                []wontonsched.NodeDeviceGroup `json:"devices,omitempty"`
	AllowHostSandbox       bool                          `json:"allow_host_sandbox,omitempty"`
}

// RegisterProcessResp confirms process registration and health status.
type RegisterProcessResp struct {
	Registered          bool          `json:"registered"`
	Status              ProcessStatus `json:"status"`
	HeartbeatIntervalMs int64         `json:"heartbeat_interval_ms,omitempty"`
}

// HeartbeatReq reports liveness from a registered worker process together with the latest
// host device snapshot. Only per-instance health is authoritative; every other device field
// is informational and never overwrites the cached record.
type HeartbeatReq struct {
	ProcessID   string                        `json:"process_id"`
	ActiveTasks int                           `json:"active_tasks,omitempty"`
	Devices     []wontonsched.NodeDeviceGroup `json:"devices,omitempty"`
}

// HeartbeatResp returns the worker's authoritative health status and whether it must self-fence.
type HeartbeatResp struct {
	Status        ProcessStatus `json:"status"`
	FenceRequired bool          `json:"fence_required"`
}

// ReportSuspectReq marks a healthy worker as SUSPECT immediately after a dispatch failure.
type ReportSuspectReq struct {
	ProcessID string `json:"process_id"`
	Reason    string `json:"reason,omitempty"`
}

// ReportSuspectResp reports the resulting process status.
type ReportSuspectResp struct {
	Status ProcessStatus `json:"status"`
}

// ClaimSlotReq requests an idempotent least-load execution slot for LeaseKey.
type ClaimSlotReq struct {
	LeaseKey       string `json:"lease_key"`
	OwnerActorType string `json:"owner_actor_type"`
	OwnerActorID   string `json:"owner_actor_id"`
	RequiredArch   string `json:"required_arch,omitempty"`
	// RequireHostSandbox restricts the claim to workers that opted into host sandbox execution.
	// It never falls back to a container-only worker: an ineligible pool yields Granted=false so
	// the caller keeps retrying instead of silently running on the wrong worker.
	RequireHostSandbox bool `json:"require_host_sandbox,omitempty"`

	// Multi-dimensional demand (slice 066). All fields are additive and optional: a zero
	// MilliCPU/MemoryBytes resolves through the sandbox resources or the wontonsched floor.
	RunID            string                        `json:"run_id,omitempty"`
	NodeAddr         string                        `json:"node_addr,omitempty"`
	MilliCPU         int64                         `json:"milli_cpu,omitempty"`
	MemoryBytes      uint64                        `json:"memory_bytes,omitempty"`
	RequestedDevices []wontonsched.RequestedDevice `json:"requested_devices,omitempty"`
	Constraints      []wontonsched.Constraint      `json:"constraints,omitempty"`
	Affinities       []wontonsched.Affinity        `json:"affinities,omitempty"`
}

// ClaimSlotResp describes whether a slot was granted and which worker owns it. When no
// worker fits, Pending is true and the response carries the rejection funnel plus retry hint.
type ClaimSlotResp struct {
	Granted          bool                          `json:"granted"`
	LeaseID          string                        `json:"lease_id,omitempty"`
	LeaseKey         string                        `json:"lease_key,omitempty"`
	ProcessID        string                        `json:"process_id,omitempty"`
	AppID            string                        `json:"app_id,omitempty"`
	RunID            string                        `json:"run_id,omitempty"`
	NodeAddr         string                        `json:"node_addr,omitempty"`
	MilliCPU         int64                         `json:"milli_cpu,omitempty"`
	MemoryBytes      uint64                        `json:"memory_bytes,omitempty"`
	DeviceIDs        []string                      `json:"device_ids,omitempty"`
	AllocatedDevices []sandboxspec.AllocatedDevice `json:"allocated_devices,omitempty"`
	Reason           string                        `json:"reason,omitempty"`
	Pending          bool                          `json:"pending,omitempty"`
	RetryAfter       time.Duration                 `json:"retry_after,omitempty"`
	Rejections       PlacementRejections           `json:"rejections,omitempty"`
	PendingQueueLen  int                           `json:"pending_queue_len,omitempty"`
}

// PlacementRejections counts, per candidate worker, the FIRST failing placement dimension.
// The funnel is fixed at six dimensions and is reported verbatim to callers.
type PlacementRejections struct {
	UnhealthyOrDead int `json:"unhealthy_or_dead,omitempty"`
	HostDisabled    int `json:"host_disabled,omitempty"`
	Constraint      int `json:"constraint,omitempty"`
	CPUMemory       int `json:"cpu_memory,omitempty"`
	Device          int `json:"device,omitempty"`
	ActiveDrain     int `json:"active_drain,omitempty"`
}

// Summary renders the compact funnel summary embedded in a queued claim's Reason.
func (r PlacementRejections) Summary() string {
	return fmt.Sprintf("unhealthy_or_dead=%d host_disabled=%d constraint=%d cpu_memory=%d device=%d active_drain=%d",
		r.UnhealthyOrDead, r.HostDisabled, r.Constraint, r.CPUMemory, r.Device, r.ActiveDrain)
}

// PendingClaim is a queued multi-dimensional claim awaiting cluster capacity.
type PendingClaim struct {
	LeaseKey           string                        `json:"lease_key"`
	OwnerActorType     string                        `json:"owner_actor_type"`
	OwnerActorID       string                        `json:"owner_actor_id"`
	RunID              string                        `json:"run_id,omitempty"`
	NodeAddr           string                        `json:"node_addr,omitempty"`
	MilliCPU           int64                         `json:"milli_cpu"`
	MemoryBytes        uint64                        `json:"memory_bytes"`
	RequestedDevices   []wontonsched.RequestedDevice `json:"requested_devices,omitempty"`
	Constraints        []wontonsched.Constraint      `json:"constraints,omitempty"`
	Affinities         []wontonsched.Affinity        `json:"affinities,omitempty"`
	RequiredArch       string                        `json:"required_arch,omitempty"`
	RequireHostSandbox bool                          `json:"require_host_sandbox,omitempty"`
	RequestedAt        time.Time                     `json:"requested_at"`
	LastAttemptAt      time.Time                     `json:"last_attempt_at"`
	Attempts           int                           `json:"attempts"`
	LastRejections     PlacementRejections           `json:"last_rejections,omitempty"`
}

// DrainReservation is the single head-of-line reservation that keeps one worker from
// admitting conflicting leases until the queued head claim can be honoured.
type DrainReservation struct {
	LeaseKey         string                        `json:"lease_key"`
	RunID            string                        `json:"run_id,omitempty"`
	NodeAddr         string                        `json:"node_addr,omitempty"`
	TargetProcessID  string                        `json:"target_process_id"`
	MilliCPU         int64                         `json:"milli_cpu"`
	MemoryBytes      uint64                        `json:"memory_bytes"`
	RequestedDevices []wontonsched.RequestedDevice `json:"requested_devices,omitempty"`
	ReservedAt       time.Time                     `json:"reserved_at"`
}

// ReleaseSlotReq idempotently releases a previously claimed slot by LeaseID or LeaseKey.
type ReleaseSlotReq struct {
	LeaseID  string `json:"lease_id,omitempty"`
	LeaseKey string `json:"lease_key,omitempty"`
}

// ReleaseSlotResp reports whether a matching active lease was found and released.
type ReleaseSlotResp struct {
	Released bool `json:"released"`
}

// ListProcessesReq requests a snapshot of all registered workers and active leases.
type ListProcessesReq struct{}

// ListProcessesResp returns sorted snapshots of registered workers and active slot leases.
type ListProcessesResp struct {
	Processes    []ProcessRecord   `json:"processes"`
	Leases       []SlotLease       `json:"leases,omitempty"`
	PendingQueue []PendingClaim    `json:"pending_queue,omitempty"`
	ActiveDrain  *DrainReservation `json:"active_drain,omitempty"`
}

// Prober checks whether the worker identified by (appID, processID) is still alive.
type Prober interface {
	Ping(ctx context.Context, appID, processID string) error
}

// DeadNotifier notifies a lease owner actor that its worker process has transitioned to DEAD.
type DeadNotifier interface {
	NotifyWorkerDead(ctx context.Context, ownerActorType, ownerActorID string, notice WorkerDeadNotification) error
}

// ReminderScheduler registers the persistent liveness sweep reminder on ProcessRegistryActor.
type ReminderScheduler interface {
	EnsureProbeReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error
}
