// Package worker implements the lightweight standalone nib TaskWorker that
// registers real executor capabilities, serves control endpoints, runs assigned
// tasks, persists two-phase checkpoints, and settles terminal outcomes.
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/llmproxy"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/gen/workerstate"
	domain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

var (
	// ErrNoRegistryClient reports a worker constructed without a registry boundary.
	ErrNoRegistryClient = errors.New("nib worker: registry client is required")
	// ErrNoTaskClient reports a worker constructed without a TaskActor boundary.
	ErrNoTaskClient = errors.New("nib worker: task client is required")
	// ErrStaleProcess rejects a control call addressed to a retired ProcessID.
	ErrStaleProcess = errors.New("nib worker: stale process_id")
	// ErrWorkerCapacity rejects a dispatch when the worker is at capacity.
	ErrWorkerCapacity = errors.New("nib worker: capacity exhausted")
	// ErrUnsupportedExecutor rejects a dispatch for an executor this worker does not serve.
	ErrUnsupportedExecutor = errors.New("nib worker: unsupported executor")
	// ErrCheckpointSequence rejects a non-monotonic checkpoint sequence.
	ErrCheckpointSequence = errors.New("nib worker: checkpoint sequence must advance monotonically")
	// ErrCheckpointRejected reports a TaskActor fence rejection.
	ErrCheckpointRejected = errors.New("nib worker: checkpoint rejected")
	// ErrNoBlobStore rejects a data-bearing checkpoint without a blob store.
	ErrNoBlobStore = errors.New("nib worker: blob store is required to persist checkpoint data")
	// ErrEmergencyStop rejects new work admission while the global E-Stop latch is active.
	ErrEmergencyStop = errors.New("nib worker: global emergency stop active")
	// ErrWorkerDraining rejects new work admission while the worker drains for shutdown.
	ErrWorkerDraining = errors.New("nib worker: draining for graceful shutdown")
)

// RegistryClient is the worker-side boundary over ProcessRegistryActor.
type RegistryClient interface {
	RegisterProcess(ctx context.Context, req *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error)
	Heartbeat(ctx context.Context, req *registry.HeartbeatReq) (*registry.HeartbeatResp, error)
	ReportSuspect(ctx context.Context, req *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error)
}

// TaskClient is the worker-side boundary over TaskActor.
type TaskClient interface {
	BindLease(ctx context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error)
	StartExecution(ctx context.Context, req *task.StartExecutionReq) (*task.StartExecutionResp, error)
	Checkpoint(ctx context.Context, req *task.CheckpointReq) (*task.CheckpointResp, error)
	CompleteTask(ctx context.Context, req *task.CompleteTaskReq) (*task.CompleteTaskResp, error)
	WaitForHuman(ctx context.Context, req *task.WaitForHumanReq) (*task.WaitForHumanResp, error)
	SubmitDecision(ctx context.Context, req *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error)
	GetTask(ctx context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error)
}

// TaskReadinessClient is the optional TaskActor boundary for readiness reports.
type TaskReadinessClient interface {
	ReportReadiness(ctx context.Context, req *task.ReportReadinessReq) (*task.ReportReadinessResp, error)
}

// Capacity is the host capacity advertised on worker registration.
type Capacity struct {
	MaxConcurrency         int
	Arch                   string
	TotalMilliCPU          int64
	AllocatableMilliCPU    int64
	TotalMemoryBytes       uint64
	AllocatableMemoryBytes uint64
	Attributes             map[string]string
	Devices                []sched.NodeDeviceGroup
	AllowHostSandbox       bool
}

// NamedHostMountSpec declares a configured read-only host mount.
type NamedHostMountSpec struct {
	HostPath string
	ReadOnly bool
}

// NamespaceSandboxPolicy grants sandbox capabilities to a task namespace.
type NamespaceSandboxPolicy struct {
	AllowDockerNesting     bool
	AllowedNamedHostMounts []string
	AllowedRuntimes        []string // Empty inherits the supported worker runtimes.
}

// ResolvedNamespacePolicy is the effective policy for a task namespace.
type ResolvedNamespacePolicy struct {
	AllowDockerNesting     bool
	AllowedNamedHostMounts []string // Sorted whitelist.
	AllowedRuntimes        []string // Sorted intersection; empty means no available runtimes.
}

// WorkerSandboxPolicy holds the worker's static sandbox configuration.
type WorkerSandboxPolicy struct {
	ScratchRoot     string
	NamedHostMounts map[string]NamedHostMountSpec
	Namespaces      map[string]NamespaceSandboxPolicy
}

// BlobPresignRequest describes a request for a short-lived blob URL.
type BlobPresignRequest struct {
	Key        string
	Method     string
	SHA256     string
	SizeBytes  int64
	TTL        time.Duration
	GrantToken string
}

// BlobPresigner resolves signed blob URLs. Implementations must wrap
// blob.ErrAccessDenied for HTTP 401/403, blob.ErrDigestMismatch for HTTP 400
// DIGEST_MISMATCH, and blob.ErrNotFound for HTTP 404. Errors must never include
// the request's GrantToken.
type BlobPresigner interface {
	PresignBlob(ctx context.Context, req BlobPresignRequest) (blob.PresignedURL, error)
}

// SchemaSyncer publishes worker-discovered executor schemas to the control plane.
type SchemaSyncer interface {
	SyncSchemas(ctx context.Context, schemas []executor.ExecutorSchema) error
}

// Options configures a TaskWorker.
type Options struct {
	ProcessID                string
	AppID                    string
	Executors                executor.ExecutorRegistry
	SchemaSyncer             SchemaSyncer
	Capacity                 Capacity
	Taints                   []string
	HeartbeatInterval        time.Duration
	Registry                 RegistryClient
	Tasks                    TaskClient
	BlobStore                blob.Store
	BlobPresigner            BlobPresigner
	BlobGrantSigner          *blob.GrantSigner
	BlobHTTPClient           *http.Client
	BlobLegacyReadPrefixes   map[string][]string
	EnforceNamespaceBlobKeys bool
	SandboxEngine            sandboxruntime.GenericSandboxEngine
	SandboxPolicy            WorkerSandboxPolicy
	// TaskBlobStoreForTask resolves an authorized per-task blob store when no
	// global BlobStore is configured. The resolver receives the active task
	// assignment (with TaskAssignmentScope attached to ctx) and must return a
	// store scoped to that exact task shard; nil leaves archival disabled.
	TaskBlobStoreForTask func(ctx context.Context, task executor.AssignedTask) (blob.Store, error)
	// TaskEventArchiverFactory builds an optional event archiver for one task
	// assignment. It returns nil when store is nil or host routing keys are
	// unavailable. The archiver is wired into newTaskRuntimeEventSink and its
	// Finalize runs after the scrubbing sink flushes stream tails.
	TaskEventArchiverFactory func(store blob.Store, clock func() time.Time, task executor.AssignedTask) TaskEventArchiver
	// CheckpointKeyFunc optionally overrides the default checkpoint blob key.
	// Returning a blank key falls back to the neutral default key.
	CheckpointKeyFunc func(task executor.AssignedTask, seq uint64) string
	// CheckpointMarkerValidator optionally validates a checkpoint marker after
	// the runtime's unconditional key and size checks pass.
	CheckpointMarkerValidator func(key string, data []byte) error
	// EventPayloadScrubber optionally handles a domain-specific event payload
	// before generic secret scrubbing runs. handled=false falls through.
	EventPayloadScrubber func(originalType string, raw json.RawMessage, scrubStrict func(string) string) (scrubbed json.RawMessage, handled bool)
	// OutcomeEventType names the successful outcome event whose finite JSON
	// payload is scrubbed in one shot. Empty defaults to "nib.worker.outcome".
	OutcomeEventType string
	// EventTypeAllowlist lists exact event types whose envelope Type is
	// protocol metadata and must reach downstream sinks unchanged. Matching is
	// exact and is never inferred from payload contents; event payloads are
	// still scrubbed.
	EventTypeAllowlist []string
	SecretResolver     secrets.SecretResolver
	HostHelpers        map[string]HostHelperRegistration
	// HostHelperResolver optionally replaces the static HostHelpers lookup.
	HostHelperResolver HostHelperResolver
	// VersionedHostHelpers optionally resolves pinned helper references under an
	// independent (helper, source) policy while unpinned names use HostHelpers.
	VersionedHostHelpers HostHelperResolver
	LLMProxy             *LLMProxyOptions
	EventSink            executor.EventSink
	TaskEventSink        TaskEventSink
	ShutdownPublisher    WorkerShutdownPublisher
	Clock                func() time.Time
	OnProcessIDChanged   func(oldID, newID string)
	// DeviceProbe re-probes the host GPUs on a background cadence. Nil disables
	// the health loop (for example on CPU-only nodes).
	DeviceProbe func(ctx context.Context) ([]sched.NodeDeviceGroup, error)
	// DeviceHealthInterval overrides the default 30s GPU re-probe cadence.
	DeviceHealthInterval time.Duration
	// Warnf receives non-fatal degradation warnings such as partial GPU probes.
	Warnf func(format string, args ...any)
	// LedgerLimit overrides the completion dedup ledger retention limit.
	// Zero falls back to the pure-domain default.
	LedgerLimit int
	// EmergencyHarnessKiller is the Priority #1 E-Stop hook that force-kills all
	// active Agent Harness process trees. Nil uses the process-wide harness registry.
	EmergencyHarnessKiller func(ctx context.Context) int
	// EmergencyWorkloadCleanup is the Priority #2 E-Stop hook that kills lingering
	// sandbox containers and helpers after harness termination. Nil uses executors.
	EmergencyWorkloadCleanup func(ctx context.Context) int
	// EmergencyWorkloadCleanupPlan captures exact generation-scoped resource handles
	// synchronously at E-Stop time and returns the Priority #2 cleanup that removes only
	// those handles. When set it replaces the legacy global cleanup sweeps so cleanup
	// from an older E-Stop can never remove containers created after Resume.
	EmergencyWorkloadCleanupPlan func() func(ctx context.Context) int

	// VersionedExecutors optionally resolves pinned executor references.
	VersionedExecutors *VersionedExecutorResolver
	// AllowedExecutorSources advertises the operator trust policy to the registry.
	AllowedExecutorSources []string
}

// EmergencyStopReq requests an immediate harness-first hard kill of all local workloads.
type EmergencyStopReq struct {
	Reason     string `json:"reason,omitempty"`
	Generation uint64 `json:"generation,omitempty"`
}

// EmergencyStopResp reports the local E-Stop outcome to the control plane.
type EmergencyStopResp struct {
	Accepted      bool     `json:"accepted"`
	ProcessID     string   `json:"process_id,omitempty"`
	KilledLeases  int      `json:"killed_leases"`
	KilledTaskIDs []string `json:"killed_task_ids"`
	KilledHarness int      `json:"killed_harness,omitempty"`
	Error         string   `json:"error,omitempty"`
	Generation    uint64   `json:"generation,omitempty"`
	// Stale reports that the request generation was older than the worker's observed E-Stop
	// generation (for example a late E-Stop arriving after a newer Resume) and was ignored.
	Stale bool `json:"stale,omitempty"`
}

// TaskEventSink accepts fenced work-plane task events for one assignment.
type TaskEventSink interface {
	EmitTaskEvent(ctx context.Context, event task.TaskEvent) error
}

// TaskEventArchiver embeds executor.EventSink and is wired directly into
// newTaskRuntimeEventSink. After r.events.Finalize(ctx) flushes stream tails,
// r.archive.Finalize(ctx) completes the archive upload.
type TaskEventArchiver interface {
	executor.EventSink
	Finalize(ctx context.Context) error
}

// StartTaskReq is the dispatch payload sent to a worker's start_task endpoint.
type StartTaskReq struct {
	TaskID            string                  `json:"task_id"`
	Spec              model.TaskSpec          `json:"spec"`
	Generation        uint64                  `json:"generation"`
	Attempt           uint64                  `json:"attempt"`
	LeaseID           string                  `json:"lease_id"`
	LeaseKey          string                  `json:"lease_key"`
	ProcessID         string                  `json:"process_id"`
	CheckpointSeq     uint64                  `json:"checkpoint_seq,omitempty"`
	CheckpointDigest  string                  `json:"checkpoint_digest,omitempty"`
	CheckpointBlobKey string                  `json:"checkpoint_blob_key,omitempty"`
	DecisionAnswer    json.RawMessage         `json:"decision_answer,omitempty"`
	AllocatedDevices  []model.AllocatedDevice `json:"allocated_devices,omitempty"`
	LastAttemptReason string                  `json:"last_attempt_reason,omitempty"`
}

// StartTaskResp reports whether the worker accepted the dispatch.
type StartTaskResp struct {
	Accepted  bool   `json:"accepted"`
	Duplicate bool   `json:"duplicate,omitempty"`
	ProcessID string `json:"process_id"`
	Reason    string `json:"reason,omitempty"`
}

// EnqueueDecisionReq delivers one runtime decision or operator interjection to
// an active task attempt. Empty Generation/Attempt/LeaseID fields fall back to
// the unique active attempt for TaskID.
type EnqueueDecisionReq struct {
	TaskID     string            `json:"task_id"`
	Generation uint64            `json:"generation,omitempty"`
	Attempt    uint64            `json:"attempt,omitempty"`
	LeaseID    string            `json:"lease_id,omitempty"`
	ProcessID  string            `json:"process_id,omitempty"`
	Decision   executor.Decision `json:"decision"`
}

// EnqueueDecisionResp reports whether a matching active attempt was found and
// queued the decision/interjection.
type EnqueueDecisionResp struct {
	Accepted  bool   `json:"accepted"`
	Found     bool   `json:"found"`
	ProcessID string `json:"process_id,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// ControlTaskReq addresses one running task for abort or pause.
type ControlTaskReq struct {
	TaskID     string `json:"task_id"`
	Generation uint64 `json:"generation"`
	Attempt    uint64 `json:"attempt"`
	LeaseID    string `json:"lease_id,omitempty"`
	ProcessID  string `json:"process_id,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// ControlTaskResp reports a control request outcome.
type ControlTaskResp struct {
	Accepted  bool   `json:"accepted"`
	Found     bool   `json:"found"`
	ProcessID string `json:"process_id"`
	Reason    string `json:"reason,omitempty"`
}

// InteractTaskReq addresses one real-time side-channel interaction on the
// worker /interact_task endpoint. Generation, Attempt, and LeaseID fence the
// request to one active execution.
type InteractTaskReq struct {
	TaskID        string          `json:"task_id"`
	Generation    uint64          `json:"generation,omitempty"`
	Attempt       uint64          `json:"attempt,omitempty"`
	LeaseID       string          `json:"lease_id,omitempty"`
	ProcessID     string          `json:"process_id,omitempty"`
	InteractionID string          `json:"interaction_id,omitempty"`
	Channel       string          `json:"channel,omitempty"`
	Method        string          `json:"method"`
	Payload       json.RawMessage `json:"payload,omitempty"`
	Stream        bool            `json:"stream,omitempty"`
}

// InteractTaskResp is the synchronous envelope returned when Stream is false.
type InteractTaskResp struct {
	InteractionID string                   `json:"interaction_id"`
	Events        []executor.InteractEvent `json:"events"`
	Terminal      *executor.InteractEvent  `json:"terminal,omitempty"`
}

type activeTask struct {
	key                string
	phase              domain.EntryPhase
	ctx                context.Context
	assign             executor.AssignedTask
	cancel             context.CancelFunc
	done               chan struct{}
	doneOnce           sync.Once
	pauseCh            chan struct{}
	pauseOnce          sync.Once
	paused             bool
	pauseEpoch         uint64
	aborted            bool
	fenced             bool
	suppressCompletion bool
	secrets            *secrets.ResolvedSecrets
	proxy              *llmproxy.Attempt
	allocatedDevices   []model.AllocatedDevice
	sandboxes          *taskSandboxManager
	exec               executor.TaskExecutor
	execRelease        func()
	execReleaseOnce    sync.Once

	interactWG  sync.WaitGroup
	interactMu  sync.Mutex
	interacts   map[uint64]*interactEntry
	interactSeq uint64

	decisionsMu sync.Mutex
	decisions   []executor.Decision
}

func normalizeDecisionTarget(raw string) string {
	if target := strings.ToLower(strings.TrimSpace(raw)); target != "" {
		return target
	}
	return "worker"
}

func (a *activeTask) enqueueDecision(decision executor.Decision) {
	if a == nil {
		return
	}
	stored := decision
	stored.Answer = append(json.RawMessage(nil), decision.Answer...)
	id := strings.TrimSpace(stored.ID)
	target := normalizeDecisionTarget(stored.Target)
	a.decisionsMu.Lock()
	defer a.decisionsMu.Unlock()
	if id != "" {
		for _, existing := range a.decisions {
			if strings.TrimSpace(existing.ID) == id && normalizeDecisionTarget(existing.Target) == target {
				return
			}
		}
	}
	a.decisions = append(a.decisions, stored)
}

func (a *activeTask) drainDecisions() []executor.Decision {
	if a == nil {
		return nil
	}
	a.decisionsMu.Lock()
	defer a.decisionsMu.Unlock()
	out := append([]executor.Decision(nil), a.decisions...)
	a.decisions = nil
	return out
}

func (a *activeTask) releaseExec() {
	if a == nil || a.execRelease == nil {
		return
	}
	a.execReleaseOnce.Do(a.execRelease)
}

func (a *activeTask) clearSecrets() {
	if a != nil && a.secrets != nil {
		a.secrets.Clear()
	}
}

func (a *activeTask) closeDone() {
	if a != nil && a.done != nil {
		a.doneOnce.Do(func() { close(a.done) })
	}
}

// handleStopSnapshot captures protected activeTask fields under w.mu so
// later I/O and cancellation run strictly outside the control lock.
type handleStopSnapshot struct {
	act            *activeTask
	proxy          *llmproxy.Attempt
	reserving      bool
	sandboxCleanup func(context.Context) int
}

// emergencyStopAckCache retains the first acknowledgement for an active E-Stop
// generation so duplicate requests are idempotent and cannot erase killed counts.
type emergencyStopAckCache struct {
	valid      bool
	generation uint64
	resp       EmergencyStopResp
}

// TaskWorker is the standalone work executor process.
type TaskWorker struct {
	mu                  sync.Mutex
	estopMu             sync.Mutex
	opts                Options
	processID           string
	appID               string
	taints              []string
	executors           executor.ExecutorRegistry
	advertisedExecutors []string
	active              map[string]*activeTask
	stateMachine        *workerstate.TaskWorkerActor
	closeSMOnce         sync.Once
	epochCtx            context.Context
	epochCancel         context.CancelFunc
	heartbeat           time.Duration
	runCtx              context.Context
	cancelRun           context.CancelFunc
	stopCh              chan struct{}
	stopping            bool
	draining            bool
	drainedCh           chan struct{}
	drainedOnce         sync.Once
	stopOnce            sync.Once
	closeExecOnce       sync.Once
	llmProxy            *llmproxy.Manager
	devices             []sched.NodeDeviceGroup
	registered          chan struct{}
	routeHooks          []workerRouteHook
	estopActive         bool
	estopGeneration     uint64
	estopAck            emergencyStopAckCache
	oneShotSeq          uint64
	oneShots            map[uint64]context.CancelFunc
	// registrationInFlight counts registry registrations admitted before drain.
	// registrationIdle is closed once the count returns to zero so graceful
	// shutdown can coordinate an already-admitted registration before it
	// publishes drain events. Both are guarded by mu.
	registrationInFlight int
	registrationIdle     chan struct{}
	schemaSyncMu         sync.Mutex
	schemaSyncPending    context.Context
	schemaSyncRunning    bool
}

// WorkerShutdownPublisher publishes graceful-shutdown lifecycle events to the
// nib.worker.shutdown PubSub topic. It is optional; nil disables publishing.
type WorkerShutdownPublisher interface {
	PublishShutdownEvent(ctx context.Context, event registry.WorkerShutdownEvent) error
}
