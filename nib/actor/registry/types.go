package registry

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/model"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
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
	// DefaultSafetyMaxLeases is the hard upper bound on live leases per worker.
	DefaultSafetyMaxLeases = 256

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
	// DefaultPendingClaimTTL bounds how long a queued claim's head-of-line drain reservation
	// may block new admissions before the caller must renew it. The queue entry and its FIFO
	// position themselves are retained until the claim is granted or explicitly released.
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

	// MaxClaimLifetime is the first-admission RPC validity window of one ClaimKey. It is fixed
	// when the claim is first issued and a retry never extends it.
	MaxClaimLifetime = 2 * time.Minute
	// MaxClockSkew is the tolerated clock difference between the caller and the registry when
	// validating a first-admission IssuedAt / ClaimDeadline.
	MaxClockSkew = 30 * time.Second
	// ClosedClaimSafetyMargin keeps the closed-claim tombstone alive well past the point where
	// every retransmission of the closed ClaimKey must have exceeded its ClaimDeadline.
	ClosedClaimSafetyMargin = time.Minute
	// ClosedClaimTTL bounds how long a ClosedClaims tombstone is retained. The invariant
	// ClosedClaimTTL > MaxClaimLifetime + 2*MaxClockSkew + ClosedClaimSafetyMargin guarantees a
	// late Claim(ClaimKey) is rejected by its deadline after the tombstone is collected.
	ClosedClaimTTL = 10 * time.Minute

	// Default-prefixed aliases keep the operator-visible knobs discoverable next to the other
	// liveness defaults while the short names mirror the design document.
	DefaultMaxClaimLifetime  = MaxClaimLifetime
	DefaultMaxClockSkew      = MaxClockSkew
	DefaultClosedClaimTTL    = ClosedClaimTTL
	DefaultClosedClaimMargin = ClosedClaimSafetyMargin
	// DeadRecordRetention is how long a DEAD process record stays queryable for late
	// heartbeats (so they observe Status DEAD + FenceRequired).
	DeadRecordRetention = 24 * time.Hour
	// MaxDeadRecords caps the number of retained DEAD process records.
	MaxDeadRecords = 32
	// MaxClaimIssuanceFences bounds the first-issuance/closure evidence cache. The cache is
	// what lets a retry that omits IssuedAt keep its original ClaimDeadline, and what keeps a
	// retired key refused after its ClosedClaims tombstone has been collected. It never evicts
	// a still-relevant entry: once the bound is reached, new first admissions are refused with
	// a retryable reason instead of forgetting evidence for an already retired acquisition.
	MaxClaimIssuanceFences = 4096
	// MaxLegacyIssuanceFences bounds zero-IssuedAt first admissions, not every legacy witness.
	// A legacy admission is permanently fingerprinted because, unlike a caller-supplied timestamp,
	// it has no evidence the registry can revalidate after collection. Release-only early closures
	// also record a permanent legacy fence (see closeClaim) and are outside this admission cap,
	// because evicting that witness would reopen a post-collection regrant. Upgraded callers that
	// send IssuedAt use the prunable cache above instead.
	MaxLegacyIssuanceFences = 4096
	// ClaimIssuanceRetention is how long a released fence outlives its ClosedClaims tombstone.
	// It covers the tombstone TTL plus the whole first-admission window, so a late retransmission
	// that lands just after collection is still refused by the durable closure witness.
	ClaimIssuanceRetention = ClosedClaimTTL + MaxClaimLifetime + 2*MaxClockSkew + ClosedClaimSafetyMargin

	// ScoringBinPack and ScoringSpread re-export the wontonsched strategy names so callers
	// of this package never have to import the scheduler engine directly.
	ScoringBinPack = wontonsched.ScoringBinPack
	ScoringSpread  = wontonsched.ScoringSpread

	// DefaultSchedulerAlg is the registry-side fallback strategy. The CLI defaults to
	// binpack, but an unset Options.SchedulerAlg keeps the historical least-loaded
	// (spread) behavior for embedders and older call sites.
	DefaultSchedulerAlg = wontonsched.ScoringSpread

	// DefaultWorkerEventsTopic is the PubSub topic worker lifecycle events are published to.
	DefaultWorkerEventsTopic = "nib.worker.events"

	// EphemeralSyncOwnerActorType marks a short synchronous control-plane lease owner that has
	// no OnWorkerDead Actor method. Its leases release their slots when a worker turns DEAD but
	// never produce a durable PendingDeadAcks notice.
	EphemeralSyncOwnerActorType = "TaskDispatcher"
)

// EffectiveMaxConcurrency resolves a requested per-worker concurrency limit to
// the safety-guarded bound. Non-positive limits mean resource-driven mode and
// resolve to DefaultSafetyMaxLeases; larger explicit limits are clamped to it.
func EffectiveMaxConcurrency(value int) int {
	if value <= 0 || value > DefaultSafetyMaxLeases {
		return DefaultSafetyMaxLeases
	}
	return value
}

// Worker lifecycle event kinds published to DefaultWorkerEventsTopic.
const (
	WorkerEventTaskStarted     = "task_started"
	WorkerEventDrained         = "drained"
	WorkerEventTaintsCleared   = "taints_cleared"
	WorkerEventLivenessChanged = "liveness_changed"
)

// Worker drained event reasons.
const (
	WorkerDrainReasonTasksCompleted   = "tasks_completed"
	WorkerDrainReasonTaintedWhileIdle = "tainted_while_idle"
)

// TaintUpdateMode selects how UpdateTaints combines its input with the stored taint set.
type TaintUpdateMode string

const (
	// TaintUpdateModeSet replaces the whole taint set. It is the zero-value mode.
	TaintUpdateModeSet TaintUpdateMode = "set"
	// TaintUpdateModeAdd unions the Add tokens into the stored set.
	TaintUpdateModeAdd TaintUpdateMode = "add"
	// TaintUpdateModeRemove subtracts the Remove tokens from the stored set.
	TaintUpdateModeRemove TaintUpdateMode = "remove"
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
	Attributes             map[string]string             `json:"attributes,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Devices                []wontonsched.NodeDeviceGroup `json:"devices,omitempty"`    //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	AllowHostSandbox       bool                          `json:"allow_host_sandbox,omitempty"`
	// SupportedExecutors is the normalized, sorted, deduplicated set of executors this worker
	// actually completed registration or sub-process handshake for. It is a first-class placement
	// dimension: a claim naming an executor this set does not contain is rejected before resource
	// accounting.
	SupportedExecutors     []string      `json:"supported_executors,omitempty"`      //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	AllowedExecutorSources []string      `json:"allowed_executor_sources,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Status                 ProcessStatus `json:"status"`
	RegisteredAt           time.Time     `json:"registered_at"`
	LastHeartbeatAt        time.Time     `json:"last_heartbeat_at"`
	ConsecutiveFailures    int           `json:"consecutive_failures"`
	LastProbeError         string        `json:"last_probe_error,omitempty"`
	// ProbeNonce is the monotonic one-shot generation of the currently dispatched probe. It is
	// bumped on every dispatch and on every accepted heartbeat, so an overlapping or retried
	// probe report can never double-count a failure.
	ProbeNonce uint64 `json:"probe_nonce,omitempty"`
	// ProbeDispatchedAt marks an in-flight out-of-turn probe; zero means no probe is in flight.
	ProbeDispatchedAt time.Time `json:"probe_dispatched_at,omitzero"`
	// DeadAt records when the process transitioned to DEAD so bounded eviction can reason
	// about retention. Legacy records fall back to LastHeartbeatAt.
	DeadAt *time.Time `json:"dead_at,omitempty"`
	// Taints is the worker's normalized, ascending, deduplicated taint set. A claim may only be
	// placed on a worker whose taints are a subset of the claim's tolerations.
	Taints []string `json:"taints,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
}

// SlotLease tracks an allocated execution slot leased to a NodeActor or MergeActor.
type SlotLease struct {
	LeaseID        string `json:"lease_id"`
	LeaseKey       string `json:"lease_key"`
	ProcessID      string `json:"process_id"`
	AppID          string `json:"app_id"`
	OwnerActorType string `json:"owner_actor_type"`
	OwnerActorID   string `json:"owner_actor_id"`
	OwnerNamespace string `json:"owner_namespace,omitempty"`
	OwnerKind      string `json:"owner_kind,omitempty"`
	// compat: legacy sofa JSON tags
	RunID            string                  `json:"run_id,omitempty"`
	NodeAddr         string                  `json:"node_addr,omitempty"`
	GroupID          string                  `json:"group_id,omitempty"`
	SlotLabel        string                  `json:"slot_label,omitempty"`
	MilliCPU         int64                   `json:"milli_cpu,omitempty"`
	MemoryBytes      uint64                  `json:"memory_bytes,omitempty"`
	DeviceIDs        []string                `json:"device_ids,omitempty"`
	AllocatedDevices []model.AllocatedDevice `json:"allocated_devices,omitempty"`
	// ClaimIssuedAt and ClaimDeadline are the first-admission timestamps fixed when the claim was
	// created. They are persisted for forensics and never extended by a retry.
	ClaimIssuedAt time.Time `json:"claim_issued_at,omitzero"`
	ClaimDeadline time.Time `json:"claim_deadline,omitzero"`
	AcquiredAt    time.Time `json:"acquired_at"`
}

// EffectiveGroupID returns the trimmed generic group id, falling back to the
// legacy run id when the generic projection is empty.
func (l SlotLease) EffectiveGroupID() string {
	if groupID := strings.TrimSpace(l.GroupID); groupID != "" {
		return groupID
	}
	return strings.TrimSpace(l.RunID)
}

// EffectiveSlotLabel returns the trimmed generic slot label, falling back to
// the legacy node address when the generic projection is empty.
func (l SlotLease) EffectiveSlotLabel() string {
	if label := strings.TrimSpace(l.SlotLabel); label != "" {
		return label
	}
	return strings.TrimSpace(l.NodeAddr)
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
	// SupportedExecutors is only trusted when it reports executors that actually completed
	// registration or handshake in this worker process.
	SupportedExecutors     []string `json:"supported_executors,omitempty"`
	AllowedExecutorSources []string `json:"allowed_executor_sources,omitempty"`
	// Taints seeds the taint set of a NEW process record. A capacity refresh of a live
	// process_id preserves the stored taints instead.
	Taints []string `json:"taints,omitempty"`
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
	// Taints echoes the registry's authoritative taint snapshot so a restarting worker never
	// loses taints it cannot persist locally.
	Taints []string `json:"taints,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// TaintsKnown reports whether Taints is authoritative for this process_id. It is false only
	// for an unknown process_id.
	TaintsKnown bool `json:"taints_known"`
	// EmergencyStop tells every worker that answered a heartbeat that the control plane's
	// global E-Stop latch is active and residual local workloads must be self-cleaned.
	EmergencyStop       bool   `json:"emergency_stop,omitempty"`
	EmergencyStopReason string `json:"emergency_stop_reason,omitempty"`
	// EmergencyStopGeneration is the authoritative Operator epoch of the latch so a worker can
	// distinguish a fresh E-Stop from a stale/duplicate heartbeat and re-clean after a resume.
	EmergencyStopGeneration uint64 `json:"emergency_stop_generation,omitempty"`
}

// SetEmergencyStopReq toggles the registry's global E-Stop latch propagated via heartbeats.
// Generation fences stale writes: an older Operator transition must never overwrite a newer one.
type SetEmergencyStopReq struct {
	Enabled    bool   `json:"enabled"`
	Reason     string `json:"reason,omitempty"`
	Generation uint64 `json:"generation,omitempty"`
}

// SetEmergencyStopResp confirms the persisted E-Stop latch.
type SetEmergencyStopResp struct {
	Enabled    bool   `json:"enabled"`
	Reason     string `json:"reason,omitempty"`
	Generation uint64 `json:"generation,omitempty"`
	// Stale reports that the request generation was older than the persisted latch and was
	// ignored; Enabled/Reason/Generation reflect the retained authoritative latch.
	Stale bool `json:"stale,omitempty"`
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
	// OwnerNamespace and OwnerKind complete the stable owner identity together with
	// RunID (Owner.ID) and NodeAddr (Owner.SubID). Supersession only applies within
	// this full identity so independent namespaced or typed owners never collide.
	OwnerNamespace string `json:"owner_namespace,omitempty"`
	OwnerKind      string `json:"owner_kind,omitempty"`
	RequiredArch   string `json:"required_arch,omitempty"`
	// RequireHostSandbox restricts the claim to workers that opted into host sandbox execution.
	// It never falls back to a container-only worker: an ineligible pool yields Granted=false so
	// the caller keeps retrying instead of silently running on the wrong worker.
	RequireHostSandbox bool `json:"require_host_sandbox,omitempty"`
	// Executor names the executor the work must run on. Empty accepts any worker; a non-empty
	// value rejects every worker whose SupportedExecutors set does not contain it.
	Executor       string `json:"executor,omitempty"`
	ExecutorSource string `json:"executor_source,omitempty"`
	// IssuedAt is the caller's immutable first-issuance timestamp. Supplying it is required for
	// new production callers and gives the registry a prunable replay fence. A zero IssuedAt is
	// still accepted from the pre-Slice-202 request format: the registry stamps it once, marks the
	// fence LegacyIssuedAt, and retains that witness permanently so an unchanged replay can never
	// be re-admitted as a brand-new claim.
	IssuedAt time.Time `json:"issued_at,omitzero"`

	// Multi-dimensional demand (slice 066). All fields are additive and optional: a zero
	// MilliCPU/MemoryBytes resolves through the sandbox resources or the wontonsched floor.
	RunID            string                        `json:"run_id,omitempty"`
	NodeAddr         string                        `json:"node_addr,omitempty"`
	MilliCPU         int64                         `json:"milli_cpu,omitempty"`
	MemoryBytes      uint64                        `json:"memory_bytes,omitempty"`
	RequestedDevices []wontonsched.RequestedDevice `json:"requested_devices,omitempty"`
	Constraints      []wontonsched.Constraint      `json:"constraints,omitempty"`
	Affinities       []wontonsched.Affinity        `json:"affinities,omitempty"`
	// Tolerations is the set of taints this claim tolerates. A worker whose taints are not a
	// subset of it is rejected by the tainted funnel dimension.
	Tolerations []string `json:"tolerations,omitempty"`
	// TaskKind classifies the work being admitted. Empty defaults to "task".
	TaskKind string `json:"task_kind,omitempty"`
	// NoQueue turns the claim into a short probe: a miss never queues and never opens a drain
	// reservation, so a polling trap cannot amplify StateStore writes.
	NoQueue bool `json:"no_queue,omitempty"`
}

// ClaimOutcome is the total claim verdict enum consumed by the generated
// control-projection switch.
type ClaimOutcome string

// ClaimOutcome values.
const (
	ClaimGranted                 ClaimOutcome = "granted"
	ClaimGrantedDraining         ClaimOutcome = "granted_draining"
	ClaimIdempotent              ClaimOutcome = "idempotent"
	ClaimQueued                  ClaimOutcome = "queued"
	ClaimQueuedReserved          ClaimOutcome = "queued_reserved"
	ClaimQueuedNoDrain           ClaimOutcome = "queued_no_drain"
	ClaimQueuedDrainRetargeted   ClaimOutcome = "queued_drain_retargeted"
	ClaimDrainBlocked            ClaimOutcome = "drain_blocked"
	ClaimRejected                ClaimOutcome = "rejected"
	ClaimRejectedDrainCleared    ClaimOutcome = "rejected_drain_cleared"
	ClaimRejectedDrainRetargeted ClaimOutcome = "rejected_drain_retargeted"
	ClaimNoFit                   ClaimOutcome = "no_fit"
)

// ReleaseOutcome is the total release verdict enum consumed by the generated
// control-projection switch.
type ReleaseOutcome string

// ReleaseOutcome values.
const (
	ReleaseFreed                 ReleaseOutcome = "freed"
	ReleaseReservation           ReleaseOutcome = "reservation"
	ReleaseReservationRetargeted ReleaseOutcome = "reservation_retargeted"
	ReleaseClosed                ReleaseOutcome = "closed"
	ReleaseAlreadyEmpty          ReleaseOutcome = "already_empty"
)

// ControlSnapshot captures the prior control projection inputs the domain needs
// to derive the typed owner-generation and drain projection of one transition.
type ControlSnapshot struct {
	OwnerActiveGen  map[string]uint64
	OwnerPendingGen map[string]uint64
	DrainActive     bool
	DrainHolder     string
	DrainOwner      string
	DrainGen        uint64
	DrainEpoch      uint64
}

// SweepOutcome is the typed post-sweep projection verdict separating an actual
// drain change from issuance-only evidence cleanup.
type SweepOutcome string

// SweepOutcome values.
const (
	SweepArchived SweepOutcome = "archived"
	SweepApplied  SweepOutcome = "applied"
	SweepPruned   SweepOutcome = "pruned"
	SweepSkipped  SweepOutcome = "skipped"
)

// SweepProjection is the typed liveness-sweep projection the generated actor
// applies to control state. OwnerKey names the retired owner whose remaining
// fence was collected and whose OwnerActiveGen entry must be deleted.
type SweepProjection struct {
	WorkerID     string
	DrainCleared bool
	Outcome      SweepOutcome
	OwnerKey     string
}

// ProbeOutcome is the typed probe projection outcome.
type ProbeOutcome string

// ProbeOutcome values.
const (
	ProbeArchived ProbeOutcome = "archived"
	ProbeHealed   ProbeOutcome = "healed"
	ProbeFailed   ProbeOutcome = "failed"
	ProbeStale    ProbeOutcome = "stale"
)

// ProbeProjection is the typed probe-adjudication projection carrying the
// affected worker and whether this transition actually cleared the drain.
type ProbeProjection struct {
	Outcome      ProbeOutcome
	WorkerID     string
	DrainCleared bool
}

// UpdateTaintsOutcome is the typed taint-update projection outcome.
type UpdateTaintsOutcome string

// UpdateTaintsOutcome values.
const (
	TaintsApplied   UpdateTaintsOutcome = "applied"
	TaintsCleared   UpdateTaintsOutcome = "cleared"
	TaintsUnchanged UpdateTaintsOutcome = "unchanged"
)

// UpdateTaintsProjection carries the outcome plus any drain mutation the taint
// change caused so the generated actor can mirror it into control state.
type UpdateTaintsProjection struct {
	ShuttingDown     bool
	Outcome          UpdateTaintsOutcome
	DrainCleared     bool
	DrainHolderKey   string
	DrainHolderOwner string
	DrainHolderGen   uint64
}

// SuspectOutcome is the typed suspect-marking projection outcome.
type SuspectOutcome string

// SuspectOutcome values.
const (
	SuspectMarked  SuspectOutcome = "marked"
	SuspectIgnored SuspectOutcome = "ignored"
)

// SuspectProjection is the typed suspect-adjudication projection carrying the
// affected worker and whether this transition actually cleared the drain.
type SuspectProjection struct {
	Outcome      SuspectOutcome
	WorkerID     string
	DrainCleared bool
}

// ClaimProjection is the strongly typed transition projection a ClaimSlot
// domain evaluation returns to the generated actor. Outcome is intentionally
// constructor-owned so a successful claim projection cannot be assembled as a
// keyed literal that omits the required owner-generation mapping.
type ClaimProjection struct {
	WorkerID         string
	outcome          ClaimOutcome
	OwnerKey         string
	LeaseGen         uint64
	OwnerActiveGen   uint64
	DrainHolderKey   string
	DrainHolderOwner string
	DrainHolderGen   uint64
}

// Outcome returns the claim verdict carried by the projection.
func (p ClaimProjection) Outcome() ClaimOutcome { return p.outcome }

func newClaimProjection(outcome ClaimOutcome, ownerKey string, leaseGen, ownerActiveGen uint64,
	drainHolderKey, drainHolderOwner string, drainHolderGen uint64) ClaimProjection {
	return ClaimProjection{
		outcome:          outcome,
		OwnerKey:         ownerKey,
		LeaseGen:         leaseGen,
		OwnerActiveGen:   ownerActiveGen,
		DrainHolderKey:   drainHolderKey,
		DrainHolderOwner: drainHolderOwner,
		DrainHolderGen:   drainHolderGen,
	}
}

// NewClaimGrantedProjection constructs a granted claim projection with the
// required owner-generation mapping.
func NewClaimGrantedProjection(ownerKey string, leaseGen, ownerActiveGen uint64) ClaimProjection {
	return newClaimProjection(ClaimGranted, ownerKey, leaseGen, ownerActiveGen, "", "", 0)
}

// NewClaimGrantedDrainingProjection constructs a granted projection whose
// surviving drain reservation was retargeted.
func NewClaimGrantedDrainingProjection(ownerKey string, leaseGen, ownerActiveGen uint64,
	drainHolderKey, drainHolderOwner string, drainHolderGen uint64) ClaimProjection {
	return newClaimProjection(ClaimGrantedDraining, ownerKey, leaseGen, ownerActiveGen, drainHolderKey, drainHolderOwner, drainHolderGen)
}

// NewClaimIdempotentProjection constructs an idempotent claim projection.
func NewClaimIdempotentProjection(ownerKey string, leaseGen, ownerActiveGen uint64) ClaimProjection {
	return newClaimProjection(ClaimIdempotent, ownerKey, leaseGen, ownerActiveGen, "", "", 0)
}

// NewClaimQueuedProjection constructs a queued claim projection.
func NewClaimQueuedProjection(ownerKey string, leaseGen, ownerActiveGen uint64) ClaimProjection {
	return newClaimProjection(ClaimQueued, ownerKey, leaseGen, ownerActiveGen, "", "", 0)
}

// NewClaimQueuedReservedProjection constructs a queued projection that owns
// the drain reservation.
func NewClaimQueuedReservedProjection(ownerKey string, leaseGen, ownerActiveGen uint64) ClaimProjection {
	return newClaimProjection(ClaimQueuedReserved, ownerKey, leaseGen, ownerActiveGen, "", "", 0)
}

// NewClaimQueuedNoDrainProjection constructs a queued projection with no drain.
func NewClaimQueuedNoDrainProjection(ownerKey string, leaseGen, ownerActiveGen uint64) ClaimProjection {
	return newClaimProjection(ClaimQueuedNoDrain, ownerKey, leaseGen, ownerActiveGen, "", "", 0)
}

// NewClaimQueuedDrainRetargetedProjection constructs a queued projection whose
// drain reservation moved to another holder.
func NewClaimQueuedDrainRetargetedProjection(ownerKey string, leaseGen, ownerActiveGen uint64,
	drainHolderKey, drainHolderOwner string, drainHolderGen uint64) ClaimProjection {
	return newClaimProjection(ClaimQueuedDrainRetargeted, ownerKey, leaseGen, ownerActiveGen, drainHolderKey, drainHolderOwner, drainHolderGen)
}

// NewClaimDrainBlockedProjection constructs a drain-blocked rejection.
func NewClaimDrainBlockedProjection() ClaimProjection {
	return newClaimProjection(ClaimDrainBlocked, "", 0, 0, "", "", 0)
}

// NewClaimRejectedProjection constructs a plain rejection projection.
func NewClaimRejectedProjection() ClaimProjection {
	return newClaimProjection(ClaimRejected, "", 0, 0, "", "", 0)
}

// NewClaimRejectedDrainClearedProjection constructs a rejection that cleared a
// stale drain reservation.
func NewClaimRejectedDrainClearedProjection() ClaimProjection {
	return newClaimProjection(ClaimRejectedDrainCleared, "", 0, 0, "", "", 0)
}

// NewClaimRejectedDrainRetargetedProjection constructs a rejection whose drain
// reservation was retargeted.
func NewClaimRejectedDrainRetargetedProjection(ownerKey string, leaseGen, ownerActiveGen uint64,
	drainHolderKey, drainHolderOwner string, drainHolderGen uint64) ClaimProjection {
	return newClaimProjection(ClaimRejectedDrainRetargeted, ownerKey, leaseGen, ownerActiveGen, drainHolderKey, drainHolderOwner, drainHolderGen)
}

// NewClaimNoFitProjection constructs a no-fit rejection projection.
func NewClaimNoFitProjection() ClaimProjection {
	return newClaimProjection(ClaimNoFit, "", 0, 0, "", "", 0)
}

// ReleaseProjection is the strongly typed transition projection a ReleaseSlot
// domain evaluation returns to the generated actor.
type ReleaseProjection struct {
	Outcome             ReleaseOutcome
	OwnerKey            string
	RemainingActiveGen  uint64
	RemainingPendingGen uint64
	DrainHolderKey      string
	DrainHolderOwner    string
	DrainHolderGen      uint64
}

// ClaimSlotResp describes whether a slot was granted and which worker owns it. When no
// worker fits, Pending is true and the response carries the rejection funnel plus retry hint.
type ClaimSlotResp struct {
	Granted          bool                    `json:"granted"`
	LeaseID          string                  `json:"lease_id,omitempty"`
	LeaseKey         string                  `json:"lease_key,omitempty"`
	ProcessID        string                  `json:"process_id,omitempty"`
	AppID            string                  `json:"app_id,omitempty"`
	OwnerNamespace   string                  `json:"owner_namespace,omitempty"`
	OwnerKind        string                  `json:"owner_kind,omitempty"`
	RunID            string                  `json:"run_id,omitempty"`
	NodeAddr         string                  `json:"node_addr,omitempty"`
	MilliCPU         int64                   `json:"milli_cpu,omitempty"`
	MemoryBytes      uint64                  `json:"memory_bytes,omitempty"`
	DeviceIDs        []string                `json:"device_ids,omitempty"`        //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	AllocatedDevices []model.AllocatedDevice `json:"allocated_devices,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Reason           string                  `json:"reason,omitempty"`
	// Superseded is the authoritative owner-level verdict that a newer claim or
	// active lease already supersedes this (RunID, NodeAddr) generation, so the
	// owning dispatcher must retire the stale tracked identity.
	Superseded      bool                `json:"superseded,omitempty"`
	Pending         bool                `json:"pending,omitempty"`
	RetryAfter      time.Duration       `json:"retry_after,omitempty"`
	Rejections      PlacementRejections `json:"rejections,omitempty"`
	PendingQueueLen int                 `json:"pending_queue_len,omitempty"`
}

// PlacementRejections counts, per candidate worker, the FIRST failing placement dimension.
// The funnel is fixed at eight dimensions and is reported verbatim to callers.
type PlacementRejections struct {
	UnhealthyOrDead int `json:"unhealthy_or_dead,omitempty"`
	HostDisabled    int `json:"host_disabled,omitempty"`
	// UnsupportedExecutor counts workers rejected because the claim named an executor the worker
	// did not advertise, before any CPU/memory/device accounting ran.
	UnsupportedExecutor int `json:"unsupported_executor,omitempty"`
	Tainted             int `json:"tainted,omitempty"`
	Constraint          int `json:"constraint,omitempty"`
	CPUMemory           int `json:"cpu_memory,omitempty"`
	Device              int `json:"device,omitempty"`
	ActiveDrain         int `json:"active_drain,omitempty"`
}

// Summary renders the compact funnel summary embedded in a queued claim's Reason.
func (r PlacementRejections) Summary() string {
	return fmt.Sprintf("unhealthy_or_dead=%d host_disabled=%d unsupported_executor=%d tainted=%d constraint=%d cpu_memory=%d device=%d active_drain=%d",
		r.UnhealthyOrDead, r.HostDisabled, r.UnsupportedExecutor, r.Tainted, r.Constraint, r.CPUMemory, r.Device, r.ActiveDrain)
}

// PendingClaim is a queued multi-dimensional claim awaiting cluster capacity.
type PendingClaim struct {
	LeaseKey       string `json:"lease_key"`
	OwnerActorType string `json:"owner_actor_type"`
	OwnerActorID   string `json:"owner_actor_id"`
	OwnerNamespace string `json:"owner_namespace,omitempty"`
	OwnerKind      string `json:"owner_kind,omitempty"`
	// compat: legacy sofa JSON tags
	RunID              string                        `json:"run_id,omitempty"`
	NodeAddr           string                        `json:"node_addr,omitempty"`
	GroupID            string                        `json:"group_id,omitempty"`
	SlotLabel          string                        `json:"slot_label,omitempty"`
	MilliCPU           int64                         `json:"milli_cpu"`
	MemoryBytes        uint64                        `json:"memory_bytes"`
	RequestedDevices   []wontonsched.RequestedDevice `json:"requested_devices,omitempty"`
	Constraints        []wontonsched.Constraint      `json:"constraints,omitempty"`
	Affinities         []wontonsched.Affinity        `json:"affinities,omitempty"`
	RequiredArch       string                        `json:"required_arch,omitempty"`
	RequireHostSandbox bool                          `json:"require_host_sandbox,omitempty"`
	Executor           string                        `json:"executor,omitempty"`
	ExecutorSource     string                        `json:"executor_source,omitempty"`
	Tolerations        []string                      `json:"tolerations,omitempty"`
	TaskKind           string                        `json:"task_kind,omitempty"`
	// IssuedAt and Deadline are fixed at first admission. A queued claim keeps them unchanged
	// across retries, which is why a long GPU wait never expires.
	IssuedAt       time.Time           `json:"issued_at,omitzero"`
	Deadline       time.Time           `json:"deadline,omitzero"`
	RequestedAt    time.Time           `json:"requested_at"`
	LastAttemptAt  time.Time           `json:"last_attempt_at"`
	Attempts       int                 `json:"attempts"`
	LastRejections PlacementRejections `json:"last_rejections,omitempty"`
}

// EffectiveGroupID returns the trimmed generic group id, falling back to the
// legacy run id when the generic projection is empty.
func (c PendingClaim) EffectiveGroupID() string {
	if groupID := strings.TrimSpace(c.GroupID); groupID != "" {
		return groupID
	}
	return strings.TrimSpace(c.RunID)
}

// EffectiveSlotLabel returns the trimmed generic slot label, falling back to
// the legacy node address when the generic projection is empty.
func (c PendingClaim) EffectiveSlotLabel() string {
	if label := strings.TrimSpace(c.SlotLabel); label != "" {
		return label
	}
	return strings.TrimSpace(c.NodeAddr)
}

// DrainReservation is the single head-of-line reservation that keeps one worker from
// admitting conflicting leases until the queued head claim can be honoured.
type DrainReservation struct {
	LeaseKey       string `json:"lease_key"`
	OwnerNamespace string `json:"owner_namespace,omitempty"`
	OwnerKind      string `json:"owner_kind,omitempty"`
	// compat: legacy sofa JSON tags
	RunID            string                        `json:"run_id,omitempty"`
	NodeAddr         string                        `json:"node_addr,omitempty"`
	GroupID          string                        `json:"group_id,omitempty"`
	SlotLabel        string                        `json:"slot_label,omitempty"`
	TargetProcessID  string                        `json:"target_process_id"`
	MilliCPU         int64                         `json:"milli_cpu"`
	MemoryBytes      uint64                        `json:"memory_bytes"`
	RequestedDevices []wontonsched.RequestedDevice `json:"requested_devices,omitempty"`
	ReservedAt       time.Time                     `json:"reserved_at"`
	// Generation is the independently tracked drain generation the control
	// projection must expose. It is persisted with the domain so parity can
	// compare the control fence exactly instead of checking loose bounds.
	Generation uint64 `json:"generation,omitempty"`
}

// EffectiveGroupID returns the trimmed generic group id, falling back to the
// legacy run id when the generic projection is empty. A nil reservation yields
// an empty string.
func (r *DrainReservation) EffectiveGroupID() string {
	if r == nil {
		return ""
	}
	if groupID := strings.TrimSpace(r.GroupID); groupID != "" {
		return groupID
	}
	return strings.TrimSpace(r.RunID)
}

// EffectiveSlotLabel returns the trimmed generic slot label, falling back to
// the legacy node address when the generic projection is empty. A nil
// reservation yields an empty string.
func (r *DrainReservation) EffectiveSlotLabel() string {
	if r == nil {
		return ""
	}
	if label := strings.TrimSpace(r.SlotLabel); label != "" {
		return label
	}
	return strings.TrimSpace(r.NodeAddr)
}

// ClaimIssuanceFence is the immutable first-admission timing of one ClaimKey plus the
// durable closure witness. It survives lease release and ClosedClaims collection so a replay
// can neither launder a fresh deadline nor resurrect a retired acquisition once the bounded
// tombstone is gone.
type ClaimIssuanceFence struct {
	IssuedAt time.Time `json:"issued_at"`
	Deadline time.Time `json:"deadline"`
	// LegacyIssuedAt marks a server-stamped admission from the pre-Slice-202 zero-IssuedAt request
	// format. Such a fence is retained after release because the request will omit the timestamp
	// again on replay; upgraded callers that send IssuedAt remain prunable.
	LegacyIssuedAt bool `json:"legacy_issued_at,omitempty"`
	// ReleasedAt is the durable closure witness. A fence carrying it is never re-admitted,
	// never evicted while it is still inside its retention window, and is only collected well
	// after the ClosedClaims tombstone it outlives.
	ReleasedAt time.Time `json:"released_at,omitzero"`
	// RetiredAt marks a fence whose lease was purged after its worker died. It keeps the
	// owner identity recoverable for a bounded window so the later ReleaseClosed can clean
	// the control projection, without tombstoning the key against a fresh admission.
	RetiredAt      time.Time `json:"retired_at,omitzero"`
	OwnerNamespace string    `json:"owner_namespace,omitempty"`
	OwnerKind      string    `json:"owner_kind,omitempty"`
	RunID          string    `json:"run_id,omitempty"`
	NodeAddr       string    `json:"node_addr,omitempty"`
}

// ReleaseSlotReq idempotently releases a previously claimed slot by LeaseID or LeaseKey.
// Every release closes the canonical ClaimKey: the task actor must retry with a fresh
// claim sequence rather than replaying the retired key.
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
	Leases       []SlotLease       `json:"leases,omitempty"`        //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	PendingQueue []PendingClaim    `json:"pending_queue,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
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

// UpdateTaintsReq mutates the taint set of one registered worker.
type UpdateTaintsReq struct {
	ProcessID string `json:"process_id"`
	// Mode selects the combination operator. Empty means TaintUpdateModeSet.
	Mode TaintUpdateMode `json:"mode,omitempty"`
	// Taints is the replacement set for TaintUpdateModeSet.
	Taints []string `json:"taints,omitempty"`
	// Add and Remove are the PATCH operands of TaintUpdateModeAdd / TaintUpdateModeRemove and
	// may also accompany a set.
	Add                      []string `json:"add,omitempty"`
	Remove                   []string `json:"remove,omitempty"`
	AllowSystemTaintMutation bool     `json:"allow_system_taint_mutation,omitempty"`
}

// UpdateTaintsResp reports the resulting authoritative taint snapshot.
type UpdateTaintsResp struct {
	ProcessID string   `json:"process_id"`
	Taints    []string `json:"taints"`
	Tainted   bool     `json:"tainted"`
	Updated   bool     `json:"updated"`
}

// UpdateTaints error sentinels.
var (
	// ErrWorkerNotFound reports an UpdateTaints targeting an unknown process_id.
	ErrWorkerNotFound = errors.New("registry: worker not found")
	// ErrWorkerDead reports an UpdateTaints targeting a retired process_id.
	ErrWorkerDead = errors.New("registry: worker is DEAD")
	// ErrLeaseIDMismatch fences a release whose LeaseID does not identify the live lease named
	// by LeaseKey. Refusing the write keeps a stale identifier from tombstoning a key whose
	// slot and resource charges are still owned by another caller.
	ErrLeaseIDMismatch = errors.New("registry: lease_id does not match the live lease for lease_key")
)

// WorkerLifecycleEvent is the single bus payload published to DefaultWorkerEventsTopic. It is
// deliberately flat so every consumer can project only the fields its kind defines.
type WorkerLifecycleEvent struct {
	EventID        string    `json:"event_id"`
	Seq            uint64    `json:"seq"`
	Kind           string    `json:"kind"`
	ProcessID      string    `json:"process_id"`
	AppID          string    `json:"app_id,omitempty"`
	Hostname       string    `json:"hostname,omitempty"`
	Timestamp      time.Time `json:"timestamp"`
	ActiveSlots    int       `json:"active_slots"`
	MaxConcurrency int       `json:"max_concurrency"`
	Taints         []string  `json:"taints"`
	Tainted        bool      `json:"tainted"`

	// task_started fields.
	LeaseID  string `json:"lease_id,omitempty"`
	LeaseKey string `json:"lease_key,omitempty"`
	TaskKind string `json:"task_kind,omitempty"`
	RunID    string `json:"run_id,omitempty"`
	NodeAddr string `json:"node_addr,omitempty"`

	// drained and liveness_changed fields.
	Reason         string   `json:"reason,omitempty"`
	PreviousTaints []string `json:"previous_taints,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	PrevStatus     string   `json:"prev_status,omitempty"`
	Status         string   `json:"status,omitempty"`
	PurgedLeases   int      `json:"purged_leases,omitempty"`
}

// WorkerEventPublisher publishes one worker lifecycle event. Implementations are called outside
// the actor turn lock and MUST NOT fail a committed turn.
type WorkerEventPublisher interface {
	PublishWorkerEvent(ctx context.Context, pubSubName, topic string, event WorkerLifecycleEvent) error
}

// Stage 16 worker graceful shutdown and evacuation contracts.
const (
	TaintShuttingDown              = "nib.system/shutting-down"
	TopicWorkerShutdown            = "nib.worker.shutdown"
	WorkerEventShutdownRequested   = "shutdown_requested"
	WorkerEventShutdownCompleted   = "shutdown_completed"
	WorkerShutdownEventRequested   = WorkerEventShutdownRequested
	WorkerShutdownEventCompleted   = WorkerEventShutdownCompleted
	ArchiveAlreadyGone             = "already_gone"
	ArchiveRejectedDead            = "rejected_dead"
	ArchiveRejectedNotShuttingDown = "rejected_not_shutting_down"
	ArchiveRejectedActiveSlots     = "rejected_active_slots"
)

// ShutdownTaskRef identifies an active task leased to a worker during graceful shutdown.
type ShutdownTaskRef struct {
	TaskID     string `json:"task_id"`
	Generation uint64 `json:"generation"`
	Attempt    uint64 `json:"attempt"`
	LeaseID    string `json:"lease_id"`
	LeaseKey   string `json:"lease_key"`
}

// WorkerShutdownEvent is published by a worker on the nib.worker.shutdown topic.
type WorkerShutdownEvent struct {
	EventID     string            `json:"event_id"`
	Kind        string            `json:"kind"`
	ProcessID   string            `json:"process_id"`
	AppID       string            `json:"app_id"`
	ActiveTasks []ShutdownTaskRef `json:"active_tasks,omitempty"` //nolint:tmgocheck // optional Stage 16 wire event field omitted when empty by contract
	Timestamp   time.Time         `json:"timestamp"`
}

// ArchiveShutdownWorkerReq requests removal of a cleanly drained shutting-down worker.
type ArchiveShutdownWorkerReq struct {
	ProcessID string `json:"process_id"`
}

// ArchiveShutdownWorkerResp reports the outcome of archiving a shutting-down worker.
type ArchiveShutdownWorkerResp struct {
	ProcessID   string `json:"process_id,omitempty"`
	Archived    bool   `json:"archived"`
	AlreadyGone bool   `json:"already_gone,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// SetAutoResumeBlockedReq sets the persisted auto-resume-blocked flag.
type SetAutoResumeBlockedReq struct {
	Blocked bool   `json:"blocked"`
	Reason  string `json:"reason,omitempty"`
}

// SetAutoResumeBlockedResp reports the persisted auto-resume-blocked flag.
type SetAutoResumeBlockedResp struct {
	Blocked bool   `json:"blocked"`
	Reason  string `json:"reason,omitempty"`
}

// GetAutoResumeBlockedReq reads the persisted auto-resume-blocked flag.
type GetAutoResumeBlockedReq struct{}

// GetAutoResumeBlockedResp reports both independent recovery latches: the
// persisted SystemPause auto-resume-blocked flag and the registry E-Stop latch.
// Slice 269 requires the evacuation coordinator to deny automatic recovery when
// either latch is active, so both fields are always emitted explicitly.
type GetAutoResumeBlockedResp struct {
	Blocked       bool `json:"blocked"`
	EmergencyStop bool `json:"emergency_stop"`
}

// ErrClientStubNotBound is returned when a Stage 16 ClientStub RPC has no bound Dapr transport.
var ErrClientStubNotBound = errors.New("registry: ClientStub RPC is not bound to a Dapr client")

// ArchiveProjection separates successful removal from idempotent and rejected requests.
type ArchiveProjection struct {
	Outcome      ArchiveOutcome
	DrainCleared bool
}

// ArchiveOutcome is the control consequence of an archive request.
type ArchiveOutcome string

const (
	ArchiveRemoved   ArchiveOutcome = "removed"
	ArchiveUnchanged ArchiveOutcome = "unchanged"
)

// SetAutoResumeBlocked invokes ProcessRegistryActor.SetAutoResumeBlocked.
func (c *ClientStub) SetAutoResumeBlocked(ctx context.Context, req *SetAutoResumeBlockedReq) (*SetAutoResumeBlockedResp, error) {
	return nil, ErrClientStubNotBound
}

// GetAutoResumeBlocked invokes ProcessRegistryActor.GetAutoResumeBlocked.
func (c *ClientStub) GetAutoResumeBlocked(ctx context.Context, req *GetAutoResumeBlockedReq) (*GetAutoResumeBlockedResp, error) {
	return nil, ErrClientStubNotBound
}
