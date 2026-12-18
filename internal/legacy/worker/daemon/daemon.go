package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	"github.com/google/uuid"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/blob/presigned"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/devicehealth"
	"github.com/lonegunmanb/sofa/nib/harness"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/lonegunmanb/sofa/nib/redact"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/zclconf/go-cty/cty"
	"golang.org/x/sync/singleflight"
)

const (
	// PubSubComponentName is the Dapr PubSub component used for real-time worker event streaming.
	PubSubComponentName = daprhost.PubSubComponentName
	// EventsTopic is the Dapr PubSub topic carrying structured worker node log events.
	EventsTopic = "sofa-events"
	// DefaultMaxLogBufferBytes bounds the per-task local JSONL spool file before capping writes.
	DefaultMaxLogBufferBytes int64 = 16 * 1024 * 1024
	// DefaultLogMetadataBytes is the bounded allowance layered above the primary cap. Once the
	// delta stream fills MaxLogBufferBytes, structural events (token usage, phase/round
	// transitions, gatekeeper results, final summaries) still reach the archive within this
	// budget, so the Node Inspector never freezes runtime metadata at the cap.
	DefaultLogMetadataBytes int64 = 1 * 1024 * 1024
	// DefaultLogFlushInterval bounds how long streamed events may sit in the local spool before
	// an incremental archive upload. QC rounds archive progress without waiting for a checkpoint.
	DefaultLogFlushInterval = 20 * time.Second
	// logTruncationMarkerKind labels the explicit archive marker written when the primary cap
	// suppresses streaming text, so truncation is observable instead of a silent whole-stream drop.
	logTruncationMarkerKind = "log_truncated"
	// DefaultDeviceHealthInterval is the GPU health re-probe period. It is intentionally much
	// slower than the heartbeat: nvidia-smi is comparatively expensive and a dying GPU shows up
	// within one heartbeat once a probe has run.
	DefaultDeviceHealthInterval = 30 * time.Second
	deviceProbeTimeout          = 10 * time.Second
	bundleMarkerFile            = ".bundle-ready.json"
	cleanupAbortGraceTimeout    = 1500 * time.Millisecond
	defaultOutcomeRetryInitial  = protocol.DefaultOutboxRetryPeriod / 10
	defaultOutcomeRetryMax      = protocol.DefaultOutboxRetryPeriod

	// Frozen action and polling-trap type labels. The daemon only needs the wire
	// values, so it does not import the sofa-specific action/trap schema packages.
	actionTypeTool   = "tool"
	trapTypeProbe    = "probe"
	trapTypeGitHubPR = "github_pr"
)

// RegistryClient abstracts ProcessRegistryActor calls made by WorkerDaemon.
type RegistryClient interface {
	RegisterProcess(ctx context.Context, req *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error)
	Heartbeat(ctx context.Context, req *registry.HeartbeatReq) (*registry.HeartbeatResp, error)
	ReleaseSlot(ctx context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error)
}

// PubSubPublisher abstracts Dapr PubSub event publishing.
type PubSubPublisher interface {
	PublishEvent(ctx context.Context, pubsubName, topicName string, data any) error
}

// NodeOutcomeReport delivers completed or failed node execution outcomes back to NodeActor.
type NodeOutcomeReport struct {
	RunID      string      `json:"run_id"`
	NodeAddr   string      `json:"node_addr"`
	Epoch      uint64      `json:"epoch"`
	LeaseID    string      `json:"lease_id"`
	LeaseKey   string      `json:"lease_key,omitempty"`
	ProcessID  string      `json:"process_id"`
	Aborted    bool        `json:"aborted,omitempty"`
	Outcome    NodeOutcome `json:"outcome"`
	ErrMessage string      `json:"err_message,omitempty"`
}

// NodeResultReporter reports node completion back to the control plane.
type NodeResultReporter interface {
	ReportNodeOutcome(ctx context.Context, report NodeOutcomeReport) error
}

// MergeOutcomeReport delivers completed or failed merge candidate outcomes back to MergeActor.
type MergeOutcomeReport struct {
	MergeActorID    string               `json:"merge_actor_id,omitempty"`
	RequestID       string               `json:"request_id"`
	RunID           string               `json:"run_id"`
	MergeNodeAddr   string               `json:"merge_node_addr"`
	Epoch           uint64               `json:"epoch"`
	CandidateBranch string               `json:"candidate_branch"`
	LeaseID         string               `json:"lease_id"`
	LeaseKey        string               `json:"lease_key,omitempty"`
	ProcessID       string               `json:"process_id"`
	Aborted         bool                 `json:"aborted,omitempty"`
	Result          MergeCandidateResult `json:"result"`
	ErrMessage      string               `json:"err_message,omitempty"`
}

// MergeResultReporter reports merge candidate completion back to the control plane.
type MergeResultReporter interface {
	ReportCandidateResult(ctx context.Context, report MergeOutcomeReport) error
}

// PingRequest aliases registry.PingRequest for Dapr Service Invocation "ping".
type PingRequest = registry.PingRequest

// PingResponse aliases registry.PingResponse for Dapr Service Invocation "ping".
type PingResponse = registry.PingResponse

// StartNodeResponse acknowledges asynchronous acceptance of a node task.
type StartNodeResponse struct {
	Accepted       bool   `json:"accepted"`
	AlreadyRunning bool   `json:"already_running,omitempty"`
	ProcessID      string `json:"process_id"`
}

// AbortNodeRequest cancels an in-flight node execution identified by (RunID, NodeAddr, Epoch).
type AbortNodeRequest struct {
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr"`
	Epoch    uint64 `json:"epoch"`
}

// AbortNodeResponse reports whether an active task was found and cancelled.
type AbortNodeResponse struct {
	Aborted bool `json:"aborted"`
}

// PauseNodeRequest asks a running node task to hand in its work cooperatively.
type PauseNodeRequest struct {
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr"`
	Epoch    uint64 `json:"epoch"`
}

// PauseNodeResponse reports whether a live task for the exact epoch was found.
type PauseNodeResponse struct {
	Accepted bool `json:"accepted"`
}

// AbortMergeRequest cancels an in-flight merge candidate execution identified by RequestID.
type AbortMergeRequest struct {
	RequestID string `json:"request_id"`
}

// AbortMergeResponse reports whether an active merge task was found and cancelled.
type AbortMergeResponse struct {
	Aborted bool `json:"aborted"`
}

// RunMergeCandidateRequest is the control-plane dispatch payload for worker "run_merge_candidate".
type RunMergeCandidateRequest struct {
	ProcessID     string `json:"process_id,omitempty"`
	MergeActorID  string `json:"merge_actor_id,omitempty"`
	RequestID     string `json:"request_id"`
	LeaseID       string `json:"lease_id"`
	LeaseKey      string `json:"lease_key,omitempty"`
	RunID         string `json:"run_id"`
	MergeNodeAddr string `json:"merge_node_addr"`
	Epoch         uint64 `json:"epoch"`
	RepoURL       string `json:"repo_url"`
	// BasedSource carries the resolved upstream ref (ResolvedUpstream.Ref); the legacy HCL attribute was removed in 045.
	BasedSource     string `json:"based_source,omitempty"`
	BaseSHA         string `json:"base_sha,omitempty"`
	CandidateBranch string `json:"candidate_branch"`
	// CandidateCommitSHA is the exact published commit Merge must integrate.
	CandidateCommitSHA string `json:"candidate_commit_sha,omitempty"`
	// Strategy selects the integration strategy (rebase, merge, squash); empty normalizes to rebase.
	Strategy    string            `json:"strategy,omitempty"`
	Auth        AuthConfig        `json:"auth,omitempty"`
	ResolvedEnv map[string]string `json:"resolved_env,omitempty"`
	// SecretKeys marks which ResolvedEnv entries are credentials (slice 068 redaction).
	SecretKeys  []string                  `json:"secret_keys,omitempty"`
	Sandbox     sandboxspec.SandboxConfig `json:"sandbox"`
	Gatekeepers []GatekeeperConfig        `json:"gatekeepers,omitempty"`
	// AllocatedDevices carries the accelerator devices leased for this merge execution so merge
	// gatekeeper containers emit the same per-device CDI flags as the node container (slice 065).
	AllocatedDevices []sandboxspec.AllocatedDevice `json:"allocated_devices,omitempty"`
	PlanBlobKey      string                        `json:"plan_blob_key,omitempty"`
	PlanSHA256       string                        `json:"plan_sha256,omitempty"`
	BundlePath       string                        `json:"bundle_path,omitempty"`
	ImportsDir       string                        `json:"imports_dir,omitempty"`
	// PresignedGetURLs maps blob keys to short-lived read URLs minted by the merge actor
	// when its blob store supports presigning; workers consume them in slice 070.
	PresignedGetURLs map[string]string `json:"presigned_get_urls,omitempty"`
}

// RunMergeCandidateResponse acknowledges asynchronous acceptance of a merge candidate execution.
type RunMergeCandidateResponse struct {
	Accepted       bool   `json:"accepted"`
	AlreadyRunning bool   `json:"already_running,omitempty"`
	ProcessID      string `json:"process_id"`
}

// CleanupRunRequest requests removal of a run's worker-local extracted bundle directory.
type CleanupRunRequest struct {
	RunID string `json:"run_id"`
}

// CleanupRunResponse reports whether the run's extracted bundle directory was removed or busy.
type CleanupRunResponse struct {
	Removed bool `json:"removed"`
	Busy    bool `json:"busy,omitempty"`
}

// LogEvent is the structured JSONL schema published to Dapr PubSub and archived to BlobStore.
type LogEvent struct {
	Timestamp  time.Time                  `json:"timestamp"`
	RunID      string                     `json:"run_id"`
	NodeAddr   string                     `json:"node_addr"`
	Epoch      uint64                     `json:"epoch"`
	ProcessID  string                     `json:"process_id"`
	EventID    string                     `json:"event_id,omitempty"`
	Kind       string                     `json:"kind"`
	ToolCallID string                     `json:"tool_call_id,omitempty"`
	ToolName   string                     `json:"tool_name,omitempty"`
	Text       string                     `json:"text,omitempty"`
	Error      string                     `json:"error,omitempty"`
	Usage      *harnessruntime.TokenUsage `json:"usage,omitempty"`
	// Host-only session attribution copied into both the sofa-events payload and the JSONL archive.
	SessionRole string `json:"session_role,omitempty"`
	Round       int    `json:"round,omitempty"`
	SessionID   string `json:"session_id,omitempty"`
	Model       string `json:"model,omitempty"`
}

// Options configures a WorkerDaemon instance.
type Options struct {
	ProcessID   string
	AppID       string
	AppIDPrefix string
	FixedAppID  string
	DevMode     bool
	// AllowHostSandbox opts this worker into `sandbox { runtime = "host" }` execution even
	// outside dev mode. It is the worker half of the dual safety gate: the control plane must
	// also accept host sandboxes, and the registry only schedules host claims onto workers that
	// advertise this capability.
	AllowHostSandbox bool
	MaxConcurrency   int
	Arch             string
	// InitialTaints is the startup taint set declared by `sofa worker --taint` /
	// SOFA_WORKER_TAINTS. It is a NEW process's literal initial value: the daemon never persists
	// taints to disk, so a genuine restart without the flag is untainted by construction. A live
	// process refreshes it from HeartbeatResp.Taints instead.
	InitialTaints []string
	// Host capacity and labels forwarded verbatim into every RegisterProcessReq.
	TotalMilliCPU          int64
	AllocatableMilliCPU    int64
	TotalMemoryBytes       uint64
	AllocatableMemoryBytes uint64
	Attributes             map[string]string
	// Devices carries the host GPU device groups probed at startup. Slice 063 registers them;
	// slice 064 refreshes their health from DeviceProbe on DeviceHealthInterval and ships the
	// latest snapshot on every heartbeat.
	Devices []wontonsched.NodeDeviceGroup
	// DeviceProbe re-probes the host GPUs for the periodic health refresh. Nil disables the
	// refresh loop entirely (CPU-only nodes and --disable-gpu), leaving Devices untouched.
	DeviceProbe func(ctx context.Context) ([]wontonsched.NodeDeviceGroup, error)
	// Warnf surfaces non-fatal runtime degradations (for example a partial GPU probe whose
	// usable groups were still applied). Nil drops the warning.
	Warnf func(format string, args ...any)
	// DeviceHealthInterval overrides DefaultDeviceHealthInterval; <= 0 means the default.
	DeviceHealthInterval time.Duration
	Registry             RegistryClient
	PubSub               PubSubPublisher
	// BlobStore is the optional process-wide store. When it is nil the daemon runs in
	// zero-credential mode and builds one presigned store per task from the URLs carried
	// by the task request; a non-nil store always wins (single-node and explicit
	// --blob-dir/--s3-bucket keep the previous behaviour).
	BlobStore blob.Store
	// TaskBlobURLMinter mints per-task presigned URLs through the run's node actor. The
	// daemon cannot import internal/actor/node, so the CLI injects this factory. When it
	// is nil a zero-credential task can only read the presigned_get_urls handed to it and
	// every upload fails closed.
	TaskBlobURLMinter func(ctx context.Context, runID, nodeAddr string, epoch uint64) (presigned.URLMinter, error)
	// NewPresignedStore overrides the per-task store factory. Defaults to presigned.New.
	NewPresignedStore func(presigned.Options) (blob.Store, error)
	GitAdapter        GitAdapter
	SandboxEngine     sandboxruntime.Engine
	NodeExecutor      NodeExecutor
	MergeExecutor     MergeExecutor
	ActionExecutor    ActionExecutor
	TrapPoller        TrapPoller
	NodeReporter      NodeResultReporter
	MergeReporter     MergeResultReporter
	HeartbeatInterval time.Duration
	// OutcomeReportTimeout overrides the independent deadline for one outcome report.
	OutcomeReportTimeout time.Duration
	// OutcomeRetryInitialBackoff overrides the first acknowledgement retry delay.
	OutcomeRetryInitialBackoff time.Duration
	// OutcomeRetryMaxBackoff caps acknowledgement retry delays.
	OutcomeRetryMaxBackoff time.Duration
	MaxLogBufferBytes      int64
	// LogMetadataBytes is the bounded allowance above MaxLogBufferBytes reserved for structural
	// events. Zero uses DefaultLogMetadataBytes.
	LogMetadataBytes int64
	// LogFlushInterval forces an incremental archive upload while the spool is dirty. Zero uses
	// DefaultLogFlushInterval; a negative value disables periodic flushing.
	LogFlushInterval time.Duration
	TempDir          string
	PluginDir        string
	PubSubName       string
	EventsTopic      string
	OnFence          func(ctx context.Context, deadProcessID string)

	// SidecarManager owns the per-node read-only sidecar sessions. Nil builds a default manager
	// from PubSub/PubSubName so sidecar asks work without extra CLI wiring.
	SidecarManager *SidecarManager
	// SidecarOpener opens the read-only sidecar sessions a SidecarManager serves. The host
	// injects its adapter; the daemon never constructs a concrete session engine itself.
	SidecarOpener SidecarOpener

	// ActionHostEngine isolates `action "tool"` host execution. It must stay a concrete
	// *sandboxruntime.HostEngine so the tool handler can sanitize BaseEnv; SandboxEngine is
	// never used for actions.
	ActionHostEngine *sandboxruntime.HostEngine
	// ActionContainerRunner runs one ephemeral container per tool attempt.
	ActionContainerRunner ContainerRunner
	// ActionContainerRunnerFactory overrides how the per-action one-shot runner is created,
	// receiving the accelerator devices leased for the action's node (slice 065).
	ActionContainerRunnerFactory func(devices []sandboxspec.AllocatedDevice) ContainerRunner
	// ActionLookupEnv resolves env refs and tool credentials locally.
	ActionLookupEnv func(string) (string, bool)
	// ActionGitHubAPIBase overrides the GitHub REST base URL (tests/enterprise).
	ActionGitHubAPIBase string
	// ActionHTTPClient overrides the GitHub REST client.
	ActionHTTPClient *http.Client
	// ActionRegisterProtected marks a pushed branch protected before a PR is opened.
	ActionRegisterProtected func(ctx context.Context, remoteURL, branch string) error
}

type activeTask struct {
	runID      string
	cancel     context.CancelFunc
	generation uint64
	aborted    *atomic.Bool
	// pauseRequested is the cooperative-pause flag observed through
	// runner.NodeExecutionRequest.PauseRequested. It is only allocated for node tasks.
	pauseRequested *atomic.Bool
}

type liveRunTask struct {
	runID      string
	generation uint64
	aborted    *atomic.Bool
}

// WorkerDaemon hosts worker Dapr Service Invocation handlers, dual-pipeline JSONL logging,
// and the heartbeat/self-fencing lifecycle loop.
type WorkerDaemon struct {
	opts              Options
	pubsubName        string
	eventsTopic       string
	maxLogBufferBytes int64
	logMetadataBytes  int64
	logFlushInterval  time.Duration
	heartbeatInterval time.Duration

	// deviceHealthInterval drives the GPU health re-probe; deviceProbeTimeout bounds one probe
	// so a wedged nvidia-smi can never pin the loop goroutine.
	deviceHealthInterval time.Duration

	mu           sync.Mutex
	processID    string
	appID        string
	generation   uint64
	generationCh chan struct{}
	// devices is the latest GPU snapshot; guarded by mu and never mutated in place.
	devices []wontonsched.NodeDeviceGroup
	// currentTaints is the authoritative taint snapshot for this live process, guarded by mu.
	// It starts from Options.InitialTaints and is refreshed from every heartbeat whose
	// TaintsKnown bit is set, so a selfFenceAndRotate inside the same OS process loses nothing.
	currentTaints []string
	nodeTasks     map[string]activeTask
	mergeTasks    map[string]activeTask
	nextTaskSeq   uint64
	liveTasks     map[uint64]liveRunTask
	liveTaskCh    chan struct{}
	stopCtx       context.Context
	stopCancel    context.CancelFunc

	bundleSF     singleflight.Group
	bundleLockMu sync.Mutex
	bundleLocks  map[string]*sync.Mutex

	loopCancel context.CancelFunc
	loopDone   chan struct{}
	wg         sync.WaitGroup
}

// New validates opts and constructs a WorkerDaemon.
func New(opts Options) (*WorkerDaemon, error) {
	opts, defaults := normalizeWorkerOptions(opts)
	if opts.SidecarManager == nil {
		opts.SidecarManager = NewSidecarManager(SidecarManagerOptions{
			PubSub:     opts.PubSub,
			PubSubName: defaults.pubsubName,
			Opener:     opts.SidecarOpener,
		})
	}

	stopCtx, stopCancel := context.WithCancel(context.Background())
	return &WorkerDaemon{
		opts:                 opts,
		pubsubName:           defaults.pubsubName,
		eventsTopic:          defaults.topic,
		maxLogBufferBytes:    defaults.maxLogBufferBytes,
		logMetadataBytes:     defaults.logMetadataBytes,
		logFlushInterval:     defaults.logFlushInterval,
		heartbeatInterval:    defaults.heartbeatInterval,
		deviceHealthInterval: defaults.deviceHealthInterval,
		devices:              devicehealth.Clone(opts.Devices),
		currentTaints:        slices.Clone(opts.InitialTaints),
		processID:            defaults.processID,
		appID:                defaults.appID,
		generation:           1,
		generationCh:         make(chan struct{}),
		nodeTasks:            make(map[string]activeTask),
		mergeTasks:           make(map[string]activeTask),
		liveTasks:            make(map[uint64]liveRunTask),
		liveTaskCh:           make(chan struct{}),
		stopCtx:              stopCtx,
		stopCancel:           stopCancel,
		bundleLocks:          make(map[string]*sync.Mutex),
	}, nil
}

type workerOptionDefaults struct {
	processID            string
	appID                string
	heartbeatInterval    time.Duration
	deviceHealthInterval time.Duration
	maxLogBufferBytes    int64
	logMetadataBytes     int64
	logFlushInterval     time.Duration
	pubsubName           string
	topic                string
}

func normalizeWorkerOptions(opts Options) (Options, workerOptionDefaults) {
	pid, appID, prefix := normalizeWorkerIdentity(opts)
	maxConc := opts.MaxConcurrency
	if maxConc <= 0 {
		if opts.DevMode {
			maxConc = registry.DefaultDevMaxConcurrency
		} else {
			maxConc = registry.DefaultWorkerMaxConcurrency
		}
	}
	opts.MaxConcurrency = maxConc
	opts.AppIDPrefix = prefix

	arch := strings.TrimSpace(opts.Arch)
	if arch == "" {
		arch = "linux/" + runtime.GOARCH
	}
	opts.Arch = arch

	hb := opts.HeartbeatInterval
	if hb <= 0 {
		hb = registry.DefaultHeartbeatInterval
	}
	deviceHealth := opts.DeviceHealthInterval
	if deviceHealth <= 0 {
		deviceHealth = DefaultDeviceHealthInterval
	}
	opts.DeviceHealthInterval = deviceHealth
	if opts.OutcomeReportTimeout <= 0 {
		opts.OutcomeReportTimeout = protocol.DefaultStepRPCTimeout
	}
	if opts.OutcomeRetryInitialBackoff <= 0 {
		opts.OutcomeRetryInitialBackoff = defaultOutcomeRetryInitial
	}
	if opts.OutcomeRetryMaxBackoff <= 0 {
		opts.OutcomeRetryMaxBackoff = defaultOutcomeRetryMax
	}
	maxBuf := opts.MaxLogBufferBytes
	if maxBuf <= 0 {
		maxBuf = DefaultMaxLogBufferBytes
	}
	metadataBuf := opts.LogMetadataBytes
	if metadataBuf <= 0 {
		metadataBuf = DefaultLogMetadataBytes
	}
	flushInterval := opts.LogFlushInterval
	if flushInterval == 0 {
		flushInterval = DefaultLogFlushInterval
	}
	pubsubName := strings.TrimSpace(opts.PubSubName)
	if pubsubName == "" {
		pubsubName = PubSubComponentName
	}
	topic := strings.TrimSpace(opts.EventsTopic)
	if topic == "" {
		topic = EventsTopic
	}
	return opts, workerOptionDefaults{
		processID:            pid,
		appID:                appID,
		heartbeatInterval:    hb,
		deviceHealthInterval: deviceHealth,
		maxLogBufferBytes:    maxBuf,
		logMetadataBytes:     metadataBuf,
		logFlushInterval:     flushInterval,
		pubsubName:           pubsubName,
		topic:                topic,
	}
}

func normalizeWorkerIdentity(opts Options) (string, string, string) {
	pid := strings.TrimSpace(opts.ProcessID)
	if pid == "" {
		pid = uuid.NewString()
	}

	prefix := opts.AppIDPrefix
	if prefix == "" {
		prefix = "sofa-worker-"
	}

	appID := strings.TrimSpace(opts.AppID)
	if appID == "" {
		if strings.TrimSpace(opts.FixedAppID) != "" {
			appID = strings.TrimSpace(opts.FixedAppID)
		} else {
			appID = prefix + pid
		}
	}
	return pid, appID, prefix
}

// Devices returns a copy of the latest GPU snapshot reported to the registry.
func (d *WorkerDaemon) Devices() []wontonsched.NodeDeviceGroup {
	return d.snapshotDevices()
}

// snapshotDevices is the single read accessor used by Devices, the heartbeat and both
// registration paths. The clone covers the nested state (attribute maps and instance slices)
// so a consumer can never mutate the cache or race its serialisation.
func (d *WorkerDaemon) snapshotDevices() []wontonsched.NodeDeviceGroup {
	d.mu.Lock()
	defer d.mu.Unlock()
	return devicehealth.Clone(d.devices)
}

// setDevices replaces the cached snapshot with an independent deep copy.
func (d *WorkerDaemon) setDevices(devices []wontonsched.NodeDeviceGroup) {
	d.mu.Lock()
	d.devices = devicehealth.Clone(devices)
	d.mu.Unlock()
}

// ProcessID returns the daemon's current active process ID.
func (d *WorkerDaemon) ProcessID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.processID
}

// AppID returns the daemon's current Dapr App ID.
func (d *WorkerDaemon) AppID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.appID
}

// ActiveTaskCount returns the number of currently running node and merge tasks.
func (d *WorkerDaemon) ActiveTaskCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.nodeTasks) + len(d.mergeTasks)
}

// RegisterHandlers mounts ping, start_node, abort_node, pause_node, run_merge_candidate,
// abort_merge, cleanup_run, execute_action, poll_trap and the three read-only sidecar routes onto svc.
func (d *WorkerDaemon) RegisterHandlers(svc common.Service) error {
	if svc == nil {
		return errors.New("daemon: Dapr service is required")
	}
	routes := map[string]common.ServiceInvocationHandler{
		"ping":                d.handlePingInvocation,
		"start_node":          d.handleStartNodeInvocation,
		"abort_node":          d.handleAbortNodeInvocation,
		"pause_node":          d.handlePauseNodeInvocation,
		"run_merge_candidate": d.handleRunMergeInvocation,
		"abort_merge":         d.handleAbortMergeInvocation,
		"cleanup_run":         d.handleCleanupRunInvocation,
		"execute_action":      d.handleExecuteActionInvocation,
		"poll_trap":           d.handlePollTrapInvocation,
		SidecarAskMethod:      d.handleSidecarAskInvocation,
		SidecarGetMethod:      d.handleSidecarGetInvocation,
		SidecarResetMethod:    d.handleSidecarResetInvocation,
	}
	for route, handler := range routes {
		if err := svc.AddServiceInvocationHandler(route, handler); err != nil {
			return fmt.Errorf("daemon: register handler %q: %w", route, err)
		}
	}
	return nil
}

// Start registers the worker with ProcessRegistryActor and begins the heartbeat/self-fencing loop.
func (d *WorkerDaemon) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if d.opts.Registry == nil {
		return errors.New("daemon: RegistryClient is required for Start")
	}

	d.mu.Lock()
	if d.loopCancel != nil {
		d.mu.Unlock()
		return errors.New("daemon: already started")
	}
	if d.stopCtx == nil || d.stopCtx.Err() != nil {
		d.stopCtx, d.stopCancel = context.WithCancel(context.Background())
	}
	pid := d.processID
	appID := d.appID
	initialTaints := slices.Clone(d.currentTaints)
	d.mu.Unlock()

	if _, err := d.opts.Registry.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:              pid,
		AppID:                  appID,
		MaxConcurrency:         d.opts.MaxConcurrency,
		Arch:                   d.opts.Arch,
		TotalMilliCPU:          d.opts.TotalMilliCPU,
		AllocatableMilliCPU:    d.opts.AllocatableMilliCPU,
		TotalMemoryBytes:       d.opts.TotalMemoryBytes,
		AllocatableMemoryBytes: d.opts.AllocatableMemoryBytes,
		Devices:                d.snapshotDevices(),
		Attributes:             d.opts.Attributes,
		AllowHostSandbox:       d.opts.AllowHostSandbox,
		Taints:                 initialTaints,
	}); err != nil {
		return fmt.Errorf("daemon: initial register process: %w", err)
	}

	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	d.mu.Lock()
	d.loopCancel = cancel
	d.loopDone = done
	d.mu.Unlock()

	go d.heartbeatLoop(loopCtx, done)
	if d.opts.DeviceProbe != nil {
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			d.deviceHealthLoop(loopCtx)
		}()
	}
	return nil
}

// Stop stops the heartbeat loop, cancels all in-flight tasks, and waits for goroutines to exit.
func (d *WorkerDaemon) Stop(_ context.Context) error {
	d.mu.Lock()
	cancel := d.loopCancel
	done := d.loopDone
	stopCancel := d.stopCancel
	d.loopCancel = nil
	d.loopDone = nil
	d.stopCancel = nil
	d.advanceGenerationLocked()
	cancels := d.drainTaskCancelsLocked()
	d.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if stopCancel != nil {
		stopCancel()
	}
	for _, fn := range cancels {
		fn()
	}
	if done != nil {
		<-done
	}
	d.wg.Wait()
	// No sidecar may survive the daemon that owns it.
	if d.opts.SidecarManager != nil {
		d.opts.SidecarManager.CleanupAll()
	}
	return nil
}

func (d *WorkerDaemon) heartbeatLoop(ctx context.Context, done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(d.heartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.mu.Lock()
			pid := d.processID
			active := len(d.nodeTasks) + len(d.mergeTasks)
			d.mu.Unlock()

			hbCtx, hbCancel := context.WithTimeout(ctx, 3*time.Second)
			resp, err := d.opts.Registry.Heartbeat(hbCtx, &registry.HeartbeatReq{
				ProcessID:   pid,
				ActiveTasks: active,
				Devices:     d.snapshotDevices(),
			})
			hbCancel()
			if err != nil {
				continue
			}
			// Sync before fencing: the DEAD/FenceRequired response is exactly the heartbeat that
			// carries the operator's latest taints, so rotating first would drop them.
			if resp != nil && resp.TaintsKnown {
				d.mu.Lock()
				d.currentTaints = slices.Clone(resp.Taints)
				d.mu.Unlock()
			}
			if resp != nil && (resp.FenceRequired || resp.Status == registry.StatusDead) {
				d.selfFenceAndRotate(ctx, pid)
			}
		}
	}
}

// deviceHealthLoop re-probes the host GPUs on its own goroutine so a slow or wedged probe can
// never delay the 5s heartbeat. A failing probe keeps the previous snapshot: a transient
// nvidia-smi hiccup must not make the node look GPU-less (and must not free its devices).
func (d *WorkerDaemon) deviceHealthLoop(ctx context.Context) {
	ticker := time.NewTicker(d.deviceHealthInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.refreshDeviceHealth(ctx)
		}
	}
}

// refreshDeviceHealth runs one probe under a bounded context and publishes the result.
//
// The slice-063 probe returns its parsed groups *together with* a degradation error when it
// could only partially query the driver. Treating any error as "keep the previous snapshot"
// would hide a card the driver just reported unhealthy, so a non-empty payload is overlaid onto
// the cached inventory and the degradation is surfaced as a warning. Only a total failure (no
// groups at all) keeps the previous snapshot, so a transient hiccup never makes the node look
// GPU-less and never frees its devices.
func (d *WorkerDaemon) refreshDeviceHealth(ctx context.Context) {
	probe := d.opts.DeviceProbe
	if probe == nil {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, deviceProbeTimeout)
	defer cancel()
	devices, err := probe(probeCtx)
	if err != nil {
		if len(devices) == 0 {
			return
		}
		d.setDevices(overlayDeviceHealth(d.snapshotDevices(), devices))
		if d.opts.Warnf != nil {
			d.opts.Warnf("GPU health probe degraded, applying the devices it could report: %v", err)
		}
		return
	}
	d.setDevices(devices)
}

// overlayDeviceHealth applies a degraded probe's usable observations to the cached snapshot.
// Seeding an empty cache from the report is daemon-specific policy (a worker that has no baseline
// yet still reports what the probe could see); the identity rule itself lives in devicehealth so
// the daemon and the registry cannot drift apart.
func overlayDeviceHealth(cached, reported []wontonsched.NodeDeviceGroup) []wontonsched.NodeDeviceGroup {
	if len(cached) == 0 {
		return devicehealth.Clone(reported)
	}
	return devicehealth.OverlayHealth(cached, reported)
}

func (d *WorkerDaemon) selfFenceAndRotate(ctx context.Context, deadPID string) {
	d.mu.Lock()
	// Ignore if another path already rotated away from deadPID.
	if d.processID != deadPID {
		d.mu.Unlock()
		return
	}
	d.advanceGenerationLocked()
	cancels := d.drainTaskCancelsLocked()
	newPID := uuid.NewString()
	d.processID = newPID
	if !d.opts.DevMode && strings.TrimSpace(d.opts.FixedAppID) == "" {
		d.appID = d.opts.AppIDPrefix + newPID
	}
	newAppID := d.appID
	inheritedTaints := slices.Clone(d.currentTaints)
	d.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	// Self-fencing abandons this process generation, so every sidecar session it owns must go too.
	if d.opts.SidecarManager != nil {
		d.opts.SidecarManager.CleanupAll()
	}
	if d.opts.OnFence != nil {
		fenceCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		d.opts.OnFence(fenceCtx, deadPID)
		cancel()
	}

	regCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	_, _ = d.opts.Registry.RegisterProcess(regCtx, &registry.RegisterProcessReq{
		ProcessID:              newPID,
		AppID:                  newAppID,
		MaxConcurrency:         d.opts.MaxConcurrency,
		Arch:                   d.opts.Arch,
		TotalMilliCPU:          d.opts.TotalMilliCPU,
		AllocatableMilliCPU:    d.opts.AllocatableMilliCPU,
		TotalMemoryBytes:       d.opts.TotalMemoryBytes,
		AllocatableMemoryBytes: d.opts.AllocatableMemoryBytes,
		Devices:                d.snapshotDevices(),
		Attributes:             d.opts.Attributes,
		AllowHostSandbox:       d.opts.AllowHostSandbox,
		Taints:                 inheritedTaints,
	})
	cancel()
}

func (d *WorkerDaemon) drainTaskCancelsLocked() []context.CancelFunc {
	cancels := make([]context.CancelFunc, 0, len(d.nodeTasks)+len(d.mergeTasks))
	for k, t := range d.nodeTasks {
		cancels = append(cancels, t.cancel)
		delete(d.nodeTasks, k)
	}
	for k, t := range d.mergeTasks {
		cancels = append(cancels, t.cancel)
		delete(d.mergeTasks, k)
	}
	return cancels
}

func (d *WorkerDaemon) handlePingInvocation(_ context.Context, in *common.InvocationEvent) (*common.Content, error) {
	var req PingRequest
	if in != nil && len(in.Data) > 0 {
		if err := json.Unmarshal(in.Data, &req); err != nil {
			return nil, fmt.Errorf("daemon: decode ping request: %w", err)
		}
	}

	d.mu.Lock()
	pid := d.processID
	appID := d.appID
	active := len(d.nodeTasks) + len(d.mergeTasks)
	d.mu.Unlock()

	if expected := strings.TrimSpace(req.ProcessID); expected != "" && expected != pid {
		return nil, fmt.Errorf("daemon: process_id mismatch: expected %q, active %q", expected, pid)
	}

	return marshalInvocationContent(PingResponse{
		OK:          true,
		ProcessID:   pid,
		AppID:       appID,
		ActiveTasks: active,
	})
}

// hostSandboxAllowed reports whether this worker may execute host sandboxes, either because it
// runs in single-node dev mode or because the operator passed --allow-host-sandbox.
func (d *WorkerDaemon) hostSandboxAllowed() bool {
	return d.opts.DevMode || d.opts.AllowHostSandbox
}

// rejectHostSandboxes enforces that `sandbox { runtime = "host" }` is only dispatched to workers
// that opted in via --dev or --allow-host-sandbox.
func (d *WorkerDaemon) rejectHostSandboxes(sandboxes map[string]sandboxspec.SandboxConfig) error {
	if d.hostSandboxAllowed() {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(sandboxes)) {
		if strings.TrimSpace(sandboxes[name].Runtime) != sandboxspec.HostRuntime {
			continue
		}
		return fmt.Errorf("daemon: sandbox %q uses runtime %q, which requires \"sofa worker --allow-host-sandbox\" (or single-node \"sofa server --dev\" mode)", name, sandboxspec.HostRuntime)
	}
	return nil
}

func (d *WorkerDaemon) handleStartNodeInvocation(_ context.Context, in *common.InvocationEvent) (*common.Content, error) {
	if in == nil || len(in.Data) == 0 {
		return nil, errors.New("daemon: start_node payload is required")
	}
	var req StartNodeRequest
	if err := json.Unmarshal(in.Data, &req); err != nil {
		return nil, fmt.Errorf("daemon: decode start_node request: %w", err)
	}
	if strings.TrimSpace(req.RunID) == "" || strings.TrimSpace(req.NodeAddr) == "" || req.Epoch == 0 {
		return nil, errors.New("daemon: run_id, node_addr, and epoch > 0 are required")
	}
	if strings.TrimSpace(req.RepoURL) == "" {
		return nil, errors.New("daemon: repo_url is required")
	}
	if d.opts.NodeExecutor == nil {
		return nil, errors.New("daemon: node executor is not configured")
	}
	if err := d.rejectHostSandboxes(req.Sandboxes); err != nil {
		return nil, err
	}

	key := nodeTaskKey(req.RunID, req.NodeAddr, req.Epoch)

	d.mu.Lock()
	pid := d.processID
	gen := d.generation
	if expected := strings.TrimSpace(req.ProcessID); expected != "" && expected != pid {
		d.mu.Unlock()
		return nil, fmt.Errorf("daemon: start_node process_id mismatch: expected %q, active %q", expected, pid)
	}
	if _, exists := d.nodeTasks[key]; exists {
		d.mu.Unlock()
		return marshalInvocationContent(StartNodeResponse{
			Accepted:       true,
			AlreadyRunning: true,
			ProcessID:      pid,
		})
	}
	taskCtx, cancel := context.WithCancel(context.Background())
	abortedFlag := &atomic.Bool{}
	pauseFlag := &atomic.Bool{}
	d.nodeTasks[key] = activeTask{runID: req.RunID, cancel: cancel, generation: gen, aborted: abortedFlag, pauseRequested: pauseFlag}
	seq := d.registerLiveTaskLocked(req.RunID, gen, abortedFlag)
	d.wg.Add(1)
	d.mu.Unlock()

	go d.runNodeTask(taskCtx, cancel, key, seq, pid, gen, abortedFlag, pauseFlag, req)

	return marshalInvocationContent(StartNodeResponse{
		Accepted:  true,
		ProcessID: pid,
	})
}

func (d *WorkerDaemon) runNodeTask(
	ctx context.Context,
	cancel context.CancelFunc,
	taskKey string,
	taskSeq uint64,
	processID string,
	generation uint64,
	abortedFlag *atomic.Bool,
	pauseFlag *atomic.Bool,
	req StartNodeRequest,
) {
	defer d.wg.Done()
	defer d.removeLiveTask(taskSeq)
	defer cancel()
	defer d.removeNodeTask(taskKey, generation)

	logKey := NodeLogBlobKey(req.RunID, req.NodeAddr, req.Epoch)
	// Known secrets must never reach the stream, the JSONL archive, or the outcome report.
	redactor := buildRequestRedactor(req.SecretKeys, req.ResolvedEnv, req.Auth, req.ModelProviders, req.SecretValues)
	// The live session registry exposes the forkable Work/QC sessions of this node execution to
	// read-only sidecar asks, and the sidecar slot is torn down with the task on every exit path.
	liveSessions := NewLiveSessionRegistry()
	if d.opts.SidecarManager != nil {
		d.opts.SidecarManager.RegisterNode(SidecarNodeRegistration{
			RunID:    req.RunID,
			NodeAddr: req.NodeAddr,
			Epoch:    int64(req.Epoch),
			Context:  ctx,
			Sessions: liveSessions,
			Redactor: redactor,
		})
		defer d.opts.SidecarManager.CleanupNode(req.RunID, req.NodeAddr, int64(req.Epoch))
	}
	// Zero-credential mode resolves the store per task from the presigned URLs and the
	// node-minted URL minter; the global store (when configured) wins unchanged.
	taskStore, taskStoreErr := d.taskBlobStore(ctx, req.RunID, req.NodeAddr, req.Epoch, req.PresignedGetURLs)
	pipeline := newNodeLogPipeline(logPipelineConfig{
		RunID:         req.RunID,
		NodeAddr:      req.NodeAddr,
		Epoch:         req.Epoch,
		ProcessID:     processID,
		BlobKey:       logKey,
		MaxBytes:      d.maxLogBufferBytes,
		MetadataBytes: d.logMetadataBytes,
		FlushInterval: d.logFlushInterval,
		TempDir:       d.opts.TempDir,
		PubSub:        d.opts.PubSub,
		PubSubName:    d.pubsubName,
		Topic:         d.eventsTopic,
		BlobStore:     taskStore,
		Redactor:      redactor,
	})
	defer pipeline.FlushAndClose()

	outcome, execErr := d.executeNodeTask(ctx, req, taskStore, taskStoreErr, redactor, liveSessions, pauseFlag, pipeline)
	outcome, execErr = finalizeNodeTaskOutcome(pipeline, logKey, outcome, execErr)
	scrubNodeTaskOutcome(redactor, &outcome)

	if !d.isGenerationCurrent(generation) {
		// Daemon was self-fenced as DEAD; do not report stale outcomes or touch leases.
		return
	}

	d.reportNodeTaskOutcome(generation, req, processID, abortedFlag, outcome, execErr, redactor)
}

func (d *WorkerDaemon) executeNodeTask(
	ctx context.Context,
	req StartNodeRequest,
	taskStore blob.Store,
	taskStoreErr error,
	redactor *redact.Redactor,
	liveSessions *LiveSessionRegistry,
	pauseFlag *atomic.Bool,
	pipeline *nodeLogPipeline,
) (NodeOutcome, error) {
	bundleInfo, bundleErr := d.loadTaskBundle(ctx, taskStore, taskStoreErr, req.RunID, req.PlanBlobKey, req.PlanSHA256, req.BundlePath)
	if bundleErr != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: bundleErr.Error()}, bundleErr
	}
	execEnv := d.buildNodeExecutionEnv(req, bundleInfo, taskStore, redactor, liveSessions, pauseFlag, pipeline)
	execCtx := WithSecretRedactor(WithTaskBlobStore(ctx, taskStore), redactor)
	return d.opts.NodeExecutor.ExecuteNode(execCtx, req, execEnv)
}

func (d *WorkerDaemon) buildNodeExecutionEnv(
	req StartNodeRequest,
	bundleInfo extractedBundle,
	taskStore blob.Store,
	redactor *redact.Redactor,
	liveSessions *LiveSessionRegistry,
	pauseFlag *atomic.Bool,
	pipeline *nodeLogPipeline,
) ExecutionEnv {
	lockFile := req.PluginResolve.LockFile
	if strings.TrimSpace(req.PlanBlobKey) != "" {
		lockFile = bundleInfo.PluginLock
	}
	return ExecutionEnv{
		RunID:             req.RunID,
		NodeAddr:          req.NodeAddr,
		Epoch:             req.Epoch,
		BlobStore:         taskStore,
		Redactor:          redactor,
		GitAdapter:        d.opts.GitAdapter,
		SandboxEngine:     d.opts.SandboxEngine,
		HostEngineFor:     d.actionHostEngine,
		ContainerFor:      d.actionContainerRunner,
		LookupEnv:         makeIsolatedLookupEnv(req.ResolvedEnv),
		BundleDir:         bundleInfo.ExtractDir,
		TempRoot:          strings.TrimSpace(d.opts.TempDir),
		HostOS:            runtime.GOOS,
		PluginDir:         strings.TrimSpace(d.opts.PluginDir),
		PluginLockFile:    lockFile,
		AllowHost:         d.hostSandboxAllowed(),
		GitHubAPIBase:     d.opts.ActionGitHubAPIBase,
		HTTPClient:        d.opts.ActionHTTPClient,
		RegisterProtected: d.opts.ActionRegisterProtected,
		OnEvent: func(ev harnessruntime.Event) {
			pipeline.Emit(ev)
		},
		LiveSessions:   liveSessions,
		PauseRequested: pauseFlag.Load,
	}
}

func (d *WorkerDaemon) loadTaskBundle(
	ctx context.Context,
	taskStore blob.Store,
	initialErr error,
	runID, planBlobKey, planSHA256, bundlePath string,
) (extractedBundle, error) {
	bundleInfo := extractedBundle{}
	bundleErr := initialErr
	if bundleErr == nil {
		bundleInfo, bundleErr = d.ensureRunBundleExtracted(ctx, taskStore, runID, planBlobKey, planSHA256)
	}
	if bundleErr == nil {
		bundleErr = validateBundlePath(bundlePath)
	}
	return bundleInfo, bundleErr
}

func finalizeNodeTaskOutcome(pipeline *nodeLogPipeline, logKey string, outcome NodeOutcome, execErr error) (NodeOutcome, error) {
	pipeline.FlushAndClose()
	if uploadErr := pipeline.UploadError(); uploadErr != nil {
		// Losing the log archive must be observable; it never falls back to the global store.
		if execErr == nil {
			outcome.Status = StatusFailed
			outcome.FailureReason = fmt.Sprintf("daemon: archive node log %q: %v", logKey, uploadErr)
		}
		execErr = errors.Join(execErr, fmt.Errorf("daemon: archive node log %q: %w", logKey, uploadErr))
	}
	return outcome, execErr
}

func scrubNodeTaskOutcome(redactor *redact.Redactor, outcome *NodeOutcome) {
	outcome.FailureReason = redactor.Scrub(outcome.FailureReason)
	outcome.FallbackReason = redactor.Scrub(outcome.FallbackReason)
	outcome.PauseReason = redactor.Scrub(outcome.PauseReason)
	outcome.ResultJSON = scrubResultJSON(redactor, outcome.ResultJSON)
	// A decision question is persisted into a DecisionCard and the node conversation, so it must be
	// scrubbed before the report leaves the daemon.
	outcome.DecisionRequest = scrubDecisionRequest(redactor, outcome.DecisionRequest)
}

func (d *WorkerDaemon) reportNodeTaskOutcome(
	generation uint64,
	req StartNodeRequest,
	processID string,
	abortedFlag *atomic.Bool,
	outcome NodeOutcome,
	execErr error,
	redactor *redact.Redactor,
) {
	if d.opts.NodeReporter == nil {
		d.releaseSlotBestEffort(req.LeaseID, req.LeaseKey)
		return
	}
	report := NodeOutcomeReport{
		RunID:     req.RunID,
		NodeAddr:  req.NodeAddr,
		Epoch:     req.Epoch,
		LeaseID:   req.LeaseID,
		LeaseKey:  req.LeaseKey,
		ProcessID: processID,
		Aborted:   abortedFlag != nil && abortedFlag.Load(),
		Outcome:   outcome,
	}
	if execErr != nil {
		report.ErrMessage = redactor.Scrub(execErr.Error())
	}
	if d.deliverWithAckRetry(generation, func(stepCtx context.Context) error {
		return d.opts.NodeReporter.ReportNodeOutcome(stepCtx, report)
	}) && d.isGenerationCurrent(generation) {
		d.releaseSlotBestEffort(req.LeaseID, req.LeaseKey)
	}
}

func (d *WorkerDaemon) handleAbortNodeInvocation(_ context.Context, in *common.InvocationEvent) (*common.Content, error) {
	if in == nil || len(in.Data) == 0 {
		return nil, errors.New("daemon: abort_node payload is required")
	}
	var req AbortNodeRequest
	if err := json.Unmarshal(in.Data, &req); err != nil {
		return nil, fmt.Errorf("daemon: decode abort_node request: %w", err)
	}
	if strings.TrimSpace(req.RunID) == "" || strings.TrimSpace(req.NodeAddr) == "" || req.Epoch == 0 {
		return nil, errors.New("daemon: run_id, node_addr, and epoch > 0 are required")
	}

	key := nodeTaskKey(req.RunID, req.NodeAddr, req.Epoch)
	d.mu.Lock()
	t, exists := d.nodeTasks[key]
	if exists {
		if t.aborted != nil {
			t.aborted.Store(true)
		}
		delete(d.nodeTasks, key)
	}
	d.mu.Unlock()

	if exists {
		t.cancel()
		// A sidecar must never outlive the node execution that owns it, so abort tears it down
		// synchronously instead of waiting for the node goroutine's deferred cleanup.
		if d.opts.SidecarManager != nil {
			d.opts.SidecarManager.CleanupNode(req.RunID, req.NodeAddr, int64(req.Epoch))
		}
	}
	return marshalInvocationContent(AbortNodeResponse{Aborted: exists})
}

func (d *WorkerDaemon) handlePauseNodeInvocation(_ context.Context, in *common.InvocationEvent) (*common.Content, error) {
	if in == nil || len(in.Data) == 0 {
		return nil, errors.New("daemon: pause_node payload is required")
	}
	var req PauseNodeRequest
	if err := json.Unmarshal(in.Data, &req); err != nil {
		return nil, fmt.Errorf("daemon: decode pause_node request: %w", err)
	}
	if strings.TrimSpace(req.RunID) == "" || strings.TrimSpace(req.NodeAddr) == "" || req.Epoch == 0 {
		return nil, errors.New("daemon: run_id, node_addr, and epoch > 0 are required")
	}

	key := nodeTaskKey(req.RunID, req.NodeAddr, req.Epoch)
	d.mu.Lock()
	t, exists := d.nodeTasks[key]
	if exists && t.pauseRequested != nil {
		t.pauseRequested.Store(true)
	}
	d.mu.Unlock()

	// A cooperative pause never cancels the task, never marks it aborted, and never removes it from
	// nodeTasks: the session hands in its work and reports the paused outcome itself.
	return marshalInvocationContent(PauseNodeResponse{Accepted: exists})
}

// handleSidecarAskInvocation accepts one operator question for a running node. Business rejections
// travel inside the response envelope so Dapr never wraps them into an opaque internal error.
func (d *WorkerDaemon) handleSidecarAskInvocation(ctx context.Context, in *common.InvocationEvent) (*common.Content, error) {
	if in == nil || len(in.Data) == 0 {
		return nil, errors.New("daemon: sidecar_ask payload is required")
	}
	var req SidecarAskRequest
	if err := json.Unmarshal(in.Data, &req); err != nil {
		return nil, fmt.Errorf("daemon: decode sidecar_ask request: %w", err)
	}
	if err := validateSidecarIdentity(req.RunID, req.NodeAddr); err != nil {
		return marshalInvocationContent(sidecarAskEnvelope(err))
	}
	if strings.TrimSpace(req.Question) == "" && strings.TrimSpace(req.LLMQuestion) == "" {
		return marshalInvocationContent(sidecarAskEnvelope(newSidecarError(
			SidecarErrorInvalidArgument, ErrSidecarInvalidArgument, "question is required")))
	}

	resp, err := d.opts.SidecarManager.Ask(ctx, SidecarAskRequest{
		RunID:       strings.TrimSpace(req.RunID),
		NodeAddr:    strings.TrimSpace(req.NodeAddr),
		Epoch:       req.Epoch,
		Question:    req.Question,
		LLMQuestion: req.LLMQuestion,
		SessionRole: req.SessionRole,
		Reset:       req.Reset,
	})
	if err != nil {
		return marshalInvocationContent(sidecarAskEnvelope(err))
	}
	return marshalInvocationContent(resp)
}

// handleSidecarGetInvocation projects the sidecar state of one node execution.
func (d *WorkerDaemon) handleSidecarGetInvocation(ctx context.Context, in *common.InvocationEvent) (*common.Content, error) {
	if in == nil || len(in.Data) == 0 {
		return nil, errors.New("daemon: sidecar_get payload is required")
	}
	var req SidecarGetRequest
	if err := json.Unmarshal(in.Data, &req); err != nil {
		return nil, fmt.Errorf("daemon: decode sidecar_get request: %w", err)
	}
	if err := validateSidecarIdentity(req.RunID, req.NodeAddr); err != nil {
		return marshalInvocationContent(sidecarGetEnvelope(err))
	}
	resp, err := d.opts.SidecarManager.Get(ctx, SidecarGetRequest{
		RunID:    strings.TrimSpace(req.RunID),
		NodeAddr: strings.TrimSpace(req.NodeAddr),
		Epoch:    req.Epoch,
	})
	if err != nil {
		return marshalInvocationContent(sidecarGetEnvelope(err))
	}
	return marshalInvocationContent(resp)
}

// handleSidecarResetInvocation tears the node's live sidecar session down.
func (d *WorkerDaemon) handleSidecarResetInvocation(ctx context.Context, in *common.InvocationEvent) (*common.Content, error) {
	if in == nil || len(in.Data) == 0 {
		return nil, errors.New("daemon: sidecar_reset payload is required")
	}
	var req SidecarResetRequest
	if err := json.Unmarshal(in.Data, &req); err != nil {
		return nil, fmt.Errorf("daemon: decode sidecar_reset request: %w", err)
	}
	if err := validateSidecarIdentity(req.RunID, req.NodeAddr); err != nil {
		return marshalInvocationContent(sidecarResetEnvelope(err))
	}
	resp, err := d.opts.SidecarManager.Reset(ctx, SidecarResetRequest{
		RunID:    strings.TrimSpace(req.RunID),
		NodeAddr: strings.TrimSpace(req.NodeAddr),
		Epoch:    req.Epoch,
	})
	if err != nil {
		return marshalInvocationContent(sidecarResetEnvelope(err))
	}
	return marshalInvocationContent(resp)
}

// validateSidecarIdentity rejects a request that cannot name a node execution.
func validateSidecarIdentity(runID, nodeAddr string) error {
	if strings.TrimSpace(runID) == "" || strings.TrimSpace(nodeAddr) == "" {
		return newSidecarError(SidecarErrorInvalidArgument, ErrSidecarInvalidArgument,
			"run_id and node_addr are required")
	}
	return nil
}

// sidecarAskEnvelope renders a business rejection through the ask response envelope.
func sidecarAskEnvelope(err error) SidecarAskResponse {
	code, message := sidecarEnvelope(err)
	return SidecarAskResponse{ErrorCode: code, Error: message}
}

// sidecarGetEnvelope renders a business rejection through the get response envelope. Roles stays a
// non-nil empty slice so the client never has to nil-check it.
func sidecarGetEnvelope(err error) SidecarGetResponse {
	code, message := sidecarEnvelope(err)
	return SidecarGetResponse{Roles: []SidecarSessionStatus{}, ErrorCode: code, Error: message}
}

// sidecarResetEnvelope renders a business rejection through the reset response envelope.
func sidecarResetEnvelope(err error) SidecarResetResponse {
	code, message := sidecarEnvelope(err)
	return SidecarResetResponse{ErrorCode: code, Error: message}
}

// sidecarEnvelope maps an error onto its (code, message) envelope pair. An unclassified error still
// gets a code so the control plane never has to interpret a bare 500.
func sidecarEnvelope(err error) (string, string) {
	if err == nil {
		return "", ""
	}
	code, ok := SidecarErrorCode(err)
	if !ok {
		code = SidecarErrorInternal
	}
	return code, err.Error()
}

func (d *WorkerDaemon) handleAbortMergeInvocation(_ context.Context, in *common.InvocationEvent) (*common.Content, error) {
	if in == nil || len(in.Data) == 0 {
		return nil, errors.New("daemon: abort_merge payload is required")
	}
	var req AbortMergeRequest
	if err := json.Unmarshal(in.Data, &req); err != nil {
		return nil, fmt.Errorf("daemon: decode abort_merge request: %w", err)
	}
	requestID := strings.TrimSpace(req.RequestID)
	if requestID == "" {
		return nil, errors.New("daemon: request_id is required")
	}

	d.mu.Lock()
	t, exists := d.mergeTasks[requestID]
	if exists {
		if t.aborted != nil {
			t.aborted.Store(true)
		}
		delete(d.mergeTasks, requestID)
	}
	d.mu.Unlock()

	if exists {
		t.cancel()
	}
	return marshalInvocationContent(AbortMergeResponse{Aborted: exists})
}

func (d *WorkerDaemon) handleRunMergeInvocation(_ context.Context, in *common.InvocationEvent) (*common.Content, error) {
	if in == nil || len(in.Data) == 0 {
		return nil, errors.New("daemon: run_merge_candidate payload is required")
	}
	var req RunMergeCandidateRequest
	if err := json.Unmarshal(in.Data, &req); err != nil {
		return nil, fmt.Errorf("daemon: decode run_merge_candidate request: %w", err)
	}
	if strings.TrimSpace(req.RequestID) == "" || strings.TrimSpace(req.RunID) == "" || strings.TrimSpace(req.MergeNodeAddr) == "" || req.Epoch == 0 {
		return nil, errors.New("daemon: request_id, run_id, merge_node_addr, and epoch > 0 are required")
	}
	if strings.TrimSpace(req.RepoURL) == "" || strings.TrimSpace(req.CandidateBranch) == "" {
		return nil, errors.New("daemon: repo_url and candidate_branch are required")
	}
	if err := d.rejectHostSandboxes(map[string]sandboxspec.SandboxConfig{
		req.MergeNodeAddr: req.Sandbox,
	}); err != nil {
		return nil, err
	}

	d.mu.Lock()
	pid := d.processID
	gen := d.generation
	if expected := strings.TrimSpace(req.ProcessID); expected != "" && expected != pid {
		d.mu.Unlock()
		return nil, fmt.Errorf("daemon: run_merge_candidate process_id mismatch: expected %q, active %q", expected, pid)
	}
	if _, exists := d.mergeTasks[req.RequestID]; exists {
		d.mu.Unlock()
		return marshalInvocationContent(RunMergeCandidateResponse{
			Accepted:       true,
			AlreadyRunning: true,
			ProcessID:      pid,
		})
	}
	taskCtx, cancel := context.WithCancel(context.Background())
	abortedFlag := &atomic.Bool{}
	d.mergeTasks[req.RequestID] = activeTask{runID: req.RunID, cancel: cancel, generation: gen, aborted: abortedFlag}
	seq := d.registerLiveTaskLocked(req.RunID, gen, abortedFlag)
	d.wg.Add(1)
	d.mu.Unlock()

	go d.runMergeTask(taskCtx, cancel, req.RequestID, seq, pid, gen, abortedFlag, req)

	return marshalInvocationContent(RunMergeCandidateResponse{
		Accepted:  true,
		ProcessID: pid,
	})
}

func (d *WorkerDaemon) runMergeTask(
	ctx context.Context,
	cancel context.CancelFunc,
	requestID string,
	taskSeq uint64,
	processID string,
	generation uint64,
	abortedFlag *atomic.Bool,
	req RunMergeCandidateRequest,
) {
	defer d.wg.Done()
	defer d.removeLiveTask(taskSeq)
	defer cancel()
	defer d.removeMergeTask(requestID, generation)

	redactor := buildRequestRedactor(req.SecretKeys, req.ResolvedEnv, req.Auth, nil, nil)

	// Zero-credential mode: merge tasks only need read access, seeded by presigned_get_urls.
	taskStore, taskStoreErr := d.taskBlobStore(ctx, req.RunID, req.MergeNodeAddr, req.Epoch, req.PresignedGetURLs)
	res, execErr := d.executeMergeTask(ctx, req, taskStore, taskStoreErr)
	res = scrubMergeResult(redactor, res)
	if !d.isGenerationCurrent(generation) {
		return
	}
	d.reportMergeTaskOutcome(generation, req, processID, abortedFlag, res, execErr, redactor)
}

func (d *WorkerDaemon) executeMergeTask(
	ctx context.Context,
	req RunMergeCandidateRequest,
	taskStore blob.Store,
	taskStoreErr error,
) (MergeCandidateResult, error) {
	bundleInfo, bundleErr := d.loadTaskBundle(ctx, taskStore, taskStoreErr, req.RunID, req.PlanBlobKey, req.PlanSHA256, req.BundlePath)
	if bundleErr != nil {
		return MergeCandidateResult{}, bundleErr
	}
	mergeReq := MergeCandidateRequest{
		RunID:              req.RunID,
		MergeNodeAddr:      req.MergeNodeAddr,
		Epoch:              req.Epoch,
		RepoURL:            req.RepoURL,
		BasedSource:        req.BasedSource,
		BaseSHA:            req.BaseSHA,
		CandidateBranch:    req.CandidateBranch,
		CandidateCommitSHA: req.CandidateCommitSHA,
		Strategy:           string(NormalizeMergeStrategy(req.Strategy)),
		Auth:               req.Auth,
		Sandbox:            req.Sandbox,
		Gatekeepers:        req.Gatekeepers,
		GitAdapter:         d.opts.GitAdapter,
		SandboxEngine:      d.opts.SandboxEngine,
		BundleDir:          bundleInfo.ExtractDir,
		ImportsDir:         req.ImportsDir,
		HostOS:             runtime.GOOS,
		TempRoot:           strings.TrimSpace(d.opts.TempDir),
		AllocatedDevices:   cloneAllocatedDevices(req.AllocatedDevices),
		LookupEnv:          makeIsolatedLookupEnv(req.ResolvedEnv),
	}
	return d.opts.MergeExecutor.ExecuteMergeCandidate(ctx, mergeReq)
}

func (d *WorkerDaemon) reportMergeTaskOutcome(
	generation uint64,
	req RunMergeCandidateRequest,
	processID string,
	abortedFlag *atomic.Bool,
	result MergeCandidateResult,
	execErr error,
	redactor *redact.Redactor,
) {
	if d.opts.MergeReporter == nil {
		d.releaseSlotBestEffort(req.LeaseID, req.LeaseKey)
		return
	}
	report := MergeOutcomeReport{
		MergeActorID:    req.MergeActorID,
		RequestID:       req.RequestID,
		RunID:           req.RunID,
		MergeNodeAddr:   req.MergeNodeAddr,
		Epoch:           req.Epoch,
		CandidateBranch: req.CandidateBranch,
		LeaseID:         req.LeaseID,
		LeaseKey:        req.LeaseKey,
		ProcessID:       processID,
		Aborted:         abortedFlag != nil && abortedFlag.Load(),
		Result:          result,
	}
	if execErr != nil {
		report.ErrMessage = redactor.Scrub(execErr.Error())
	}
	if d.deliverWithAckRetry(generation, func(stepCtx context.Context) error {
		return d.opts.MergeReporter.ReportCandidateResult(stepCtx, report)
	}) && d.isGenerationCurrent(generation) {
		d.releaseSlotBestEffort(req.LeaseID, req.LeaseKey)
	}
}

func (d *WorkerDaemon) deliverWithAckRetry(generation uint64, deliverFn func(stepCtx context.Context) error) bool {
	for attempt := 0; ; attempt++ {
		if !d.canContinueOutcomeDelivery(generation) {
			return false
		}

		stepCtx, cancel := protocol.NewStepContext(d.stopCtxOrBackground(), d.opts.OutcomeReportTimeout)
		err := deliverFn(stepCtx)
		cancel()

		verdict := protocol.AckAccepted
		if err != nil {
			verdict = protocol.AckRetryableError
		}
		directive := protocol.LookupOutboxTransition(
			protocol.BoundaryWorkerToActor,
			protocol.OutboxPendingAck,
			verdict,
		)
		if directive.ClearOutboxItem && directive.ReleaseWorkerLease {
			return true
		}
		if !directive.EnsureRetryTimer {
			return false
		}

		delay := protocol.NextBackoff(
			attempt,
			d.opts.OutcomeRetryInitialBackoff,
			d.opts.OutcomeRetryMaxBackoff,
		)
		if !d.waitForOutcomeRetry(generation, delay) {
			return false
		}
	}
}

func (d *WorkerDaemon) canContinueOutcomeDelivery(generation uint64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.generation != generation {
		return false
	}
	return d.stopCtx == nil || d.stopCtx.Err() == nil
}

func (d *WorkerDaemon) waitForOutcomeRetry(generation uint64, delay time.Duration) bool {
	d.mu.Lock()
	if d.generation != generation {
		d.mu.Unlock()
		return false
	}
	generationCh := d.generationCh
	stopCtx := d.stopCtx
	d.mu.Unlock()

	timer := time.NewTimer(delay)
	defer timer.Stop()

	if stopCtx == nil {
		stopCtx = context.Background()
	}
	var stopDone <-chan struct{}
	if stopCtx.Done() != nil {
		stopDone = stopCtx.Done()
	}

	select {
	case <-timer.C:
		return d.canContinueOutcomeDelivery(generation)
	case <-generationCh:
		return false
	case <-stopDone:
		return false
	}
}

func (d *WorkerDaemon) stopCtxOrBackground() context.Context {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopCtx != nil {
		return d.stopCtx
	}
	return context.Background()
}

func (d *WorkerDaemon) advanceGenerationLocked() {
	d.generation++
	if d.generationCh != nil {
		close(d.generationCh)
	}
	d.generationCh = make(chan struct{})
}

func (d *WorkerDaemon) releaseSlotBestEffort(leaseID, leaseKey string) {
	if d.opts.Registry == nil {
		return
	}
	if strings.TrimSpace(leaseID) == "" && strings.TrimSpace(leaseKey) == "" {
		return
	}
	relCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = d.opts.Registry.ReleaseSlot(relCtx, &registry.ReleaseSlotReq{
		LeaseID:  leaseID,
		LeaseKey: leaseKey,
	})
}

func (d *WorkerDaemon) removeNodeTask(key string, generation uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if t, ok := d.nodeTasks[key]; ok && t.generation == generation {
		delete(d.nodeTasks, key)
	}
}

func (d *WorkerDaemon) removeMergeTask(requestID string, generation uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if t, ok := d.mergeTasks[requestID]; ok && t.generation == generation {
		delete(d.mergeTasks, requestID)
	}
}

func (d *WorkerDaemon) isGenerationCurrent(gen uint64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.generation == gen
}

func nodeTaskKey(runID, nodeAddr string, epoch uint64) string {
	return runID + "\x00" + nodeAddr + "\x00" + strconv.FormatUint(epoch, 10)
}

// makeIsolatedLookupEnv enforces that WorkerRunner reads exclusively from the control-plane-resolved
// environment map and never falls back to host os.LookupEnv.
func makeIsolatedLookupEnv(resolved map[string]string) func(string) (string, bool) {
	copied := maps.Clone(resolved)
	if copied == nil {
		copied = map[string]string{}
	}
	return func(key string) (string, bool) {
		val, ok := copied[key]
		return val, ok
	}
}

func marshalInvocationContent(v any) (*common.Content, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return &common.Content{
		Data:        data,
		ContentType: "application/json",
	}, nil
}

// NodeLogBlobKey builds a BlobStore-safe object key: runs/<run_id>/logs/<node_key>/e<epoch>.jsonl.
func NodeLogBlobKey(runID, nodeAddr string, epoch uint64) string {
	return fmt.Sprintf("runs/%s/logs/%s/e%d.jsonl",
		sanitizeSegment(runID, "run"),
		sanitizeNodeKey(nodeAddr),
		epoch,
	)
}

func sanitizeSegment(raw, fallback string) string {
	var b strings.Builder
	prevSep := false
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
			prevSep = false
			continue
		}
		if !prevSep && b.Len() > 0 {
			b.WriteByte('-')
			prevSep = true
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return fallback
	}
	return out
}

func sanitizeNodeKey(nodeAddr string) string {
	sum := sha256.Sum256([]byte(nodeAddr))
	shortHash := hex.EncodeToString(sum[:4])

	var b strings.Builder
	prevUnderscore := false
	for _, r := range nodeAddr {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
			prevUnderscore = false
			continue
		}
		if !prevUnderscore && b.Len() > 0 {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	prefix := strings.Trim(b.String(), "_-")
	if prefix == "" {
		prefix = "node"
	}
	if len(prefix) > 64 {
		prefix = strings.TrimRight(prefix[:64], "_-")
		if prefix == "" {
			prefix = "node"
		}
	}
	return prefix + "_" + shortHash
}

type logPipelineConfig struct {
	RunID     string
	NodeAddr  string
	Epoch     uint64
	ProcessID string
	BlobKey   string
	MaxBytes  int64
	// MetadataBytes is the bounded allowance above MaxBytes reserved for structural events.
	MetadataBytes int64
	// FlushInterval is the periodic dirty-spool upload interval; <= 0 disables the ticker.
	FlushInterval time.Duration
	TempDir       string
	PubSub        PubSubPublisher
	PubSubName    string
	Topic         string
	BlobStore     blob.Store
	// Redactor scrubs known secrets before they leave the process (slice 068).
	Redactor *redact.Redactor
}

type nodeLogPipeline struct {
	cfg logPipelineConfig
	// reasoningGate coalesces high-volume reasoning deltas and caps them to an independent
	// sub-quota so tool calls, shell output, and assistant messages keep the majority of the
	// primary log buffer.
	reasoningGate *session.ReasoningLogGate

	mu            sync.Mutex
	file          *os.File
	filePath      string
	primaryBytes  int64
	metadataBytes int64
	writtenBytes  int64
	closed        bool
	// uploadErr records the first archive failure so callers can fail closed instead of
	// losing the log silently.
	uploadErr error

	// lastUploadedBytes fingerprints the last successful upload so periodic ticks and
	// phase/round transitions only upload when the spool actually grew.
	lastUploadedBytes int64

	// droppedEvents counts suppressed streaming lines. The first suppression appends one explicit
	// marker and FlushAndClose appends a summary, so truncation is never a silent stream drop.
	droppedEvents    int64
	truncationMarked bool

	// lastRole/lastRound track session attribution so worker/QC phase and round transitions can
	// force an incremental upload.
	lastRole  string
	lastRound int

	stopCh     chan struct{}
	stopOnce   sync.Once
	tickerDone chan struct{}
}

func newNodeLogPipeline(cfg logPipelineConfig) *nodeLogPipeline {
	p := &nodeLogPipeline{cfg: cfg}
	p.reasoningGate = session.NewReasoningLogGate(session.ReasoningLogGateConfig{
		PrimaryMax:   cfg.MaxBytes,
		EncodedSize:  p.encodedEventBytes,
		EmitMetadata: p.emitMetadata,
	})
	if cfg.BlobStore != nil {
		if strings.TrimSpace(cfg.TempDir) != "" {
			_ = os.MkdirAll(cfg.TempDir, 0o755)
		}
		f, err := os.CreateTemp(cfg.TempDir, "sofa-node-log-*.jsonl")
		if err == nil {
			if rerr := restrictLogFile(f.Name(), f); rerr != nil {
				_ = f.Close()
				_ = os.Remove(f.Name())
				return p
			}
			p.file = f
			p.filePath = f.Name()
		}
	}
	p.startPeriodicFlush()
	return p
}

// startPeriodicFlush uploads the dirty spool on a configurable interval so a long QC round
// archives progress without waiting for a checkpoint or task completion.
func (p *nodeLogPipeline) startPeriodicFlush() {
	if p.file == nil || p.cfg.BlobStore == nil || p.cfg.FlushInterval <= 0 {
		return
	}
	p.stopCh = make(chan struct{})
	p.tickerDone = make(chan struct{})
	ticker := time.NewTicker(p.cfg.FlushInterval)
	go func() {
		defer close(p.tickerDone)
		defer ticker.Stop()
		for {
			select {
			case <-p.stopCh:
				return
			case <-ticker.C:
				if p.reasoningGate != nil {
					p.reasoningGate.Flush(p.emitRaw)
				}
				p.mu.Lock()
				if !p.closed {
					p.uploadIfDirtyLocked()
				}
				p.mu.Unlock()
			}
		}
	}()
}

func (p *nodeLogPipeline) Emit(ev harnessruntime.Event) {
	if p.reasoningGate == nil {
		p.emitRaw(ev)
		return
	}
	p.reasoningGate.Process(ev, p.emitRaw)
}

func (p *nodeLogPipeline) emitRaw(ev harnessruntime.Event) {
	p.emitRawMode(ev, false)
}

// emitMetadata writes a structural reasoning record that overflowed the primary reasoning
// sub-quota directly into the separate bounded metadata allowance, preserving the reserved 75%
// primary pool for tool calls, outputs, and assistant messages.
func (p *nodeLogPipeline) emitMetadata(ev harnessruntime.Event) {
	p.emitRawMode(ev, true)
}

func (p *nodeLogPipeline) emitRawMode(ev harnessruntime.Event, metadataOnly bool) {
	logEv := p.buildLogEvent(ev)

	if p.cfg.PubSub != nil {
		pubCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = p.cfg.PubSub.PublishEvent(pubCtx, p.cfg.PubSubName, p.cfg.Topic, logEv)
		cancel()
	}

	line, err := encodeLogEventLine(logEv)
	if err != nil {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.file == nil {
		return
	}

	if !p.writeEventLineLocked(ev, line, metadataOnly) {
		p.droppedEvents++
		p.writeTruncationMarkerLocked()
	}

	transition := p.observeAttributionLocked(ev)
	switch {
	case ev.Kind == harnessruntime.EventToolExecutionComplete && ev.ToolName == "sofa_checkpoint":
		p.uploadLocked()
	case transition:
		p.uploadIfDirtyLocked()
	}
}

func (p *nodeLogPipeline) writeEventLineLocked(ev harnessruntime.Event, line []byte, metadataOnly bool) bool {
	if metadataOnly {
		return p.writeMetadataLineLocked(line)
	}
	if p.writeLineLocked(line, logEventIsStructural(ev)) {
		return true
	}
	p.preserveRejectedReasoningUsageLocked(ev)
	return false
}

// preserveRejectedReasoningUsageLocked keeps the first reasoning delta's TokenUsage when its
// coalesced text line cannot fit the spool, writing at most one attributed usage-only record.
func (p *nodeLogPipeline) preserveRejectedReasoningUsageLocked(ev harnessruntime.Event) {
	if ev.Kind != harnessruntime.EventAssistantReasoningDelta || ev.Usage == nil || ev.Text == "" {
		return
	}
	usageEv := ev
	usageEv.Text = ""
	usageEv.ArgumentsJSON = nil
	usageEv.ResultJSON = nil
	usageEv.RawSDKEventJSON = nil
	usageEv.ContextPressure = nil
	line, err := encodeLogEventLine(p.buildLogEvent(usageEv))
	if err != nil {
		return
	}
	_ = p.writeLineLocked(line, true)
}

func (p *nodeLogPipeline) buildLogEvent(ev harnessruntime.Event) LogEvent {
	ts := time.Now().UTC()
	if ev.TimestampUnixNano > 0 {
		ts = time.Unix(0, ev.TimestampUnixNano).UTC()
	}
	text := p.cfg.Redactor.Scrub(ev.Text)
	if strings.TrimSpace(text) == "" && ev.Kind == harnessruntime.EventToolExecutionStart && len(ev.ArgumentsJSON) > 0 {
		text = harnessruntime.SummarizeToolArguments(ev.ToolName, ev.ArgumentsJSON, p.cfg.Redactor.Scrub)
	}
	return LogEvent{
		Timestamp:   ts,
		RunID:       p.cfg.RunID,
		NodeAddr:    p.cfg.NodeAddr,
		Epoch:       p.cfg.Epoch,
		ProcessID:   p.cfg.ProcessID,
		EventID:     ev.EventID,
		Kind:        eventKindLabel(ev.Kind),
		ToolCallID:  ev.ToolCallID,
		ToolName:    ev.ToolName,
		Text:        text,
		Error:       p.cfg.Redactor.Scrub(ev.ErrorMessage),
		Usage:       ev.Usage,
		SessionRole: ev.SessionRole,
		Round:       ev.Round,
		SessionID:   ev.SessionID,
		Model:       ev.Model,
	}
}

func encodeLogEventLine(logEv LogEvent) ([]byte, error) {
	line, err := json.Marshal(logEv)
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

// maxEncodedTimestamp probes the longest RFC3339Nano UTC representation so encodedEventBytes
// never underestimates a zero-timestamp event's JSONL line length.
var maxEncodedTimestamp = time.Date(2006, 1, 2, 15, 4, 5, 123456789, time.UTC)

func (p *nodeLogPipeline) encodedEventBytes(ev harnessruntime.Event) int64 {
	logEv := p.buildLogEvent(ev)
	if ev.TimestampUnixNano == 0 {
		logEv.Timestamp = maxEncodedTimestamp
	}
	line, err := encodeLogEventLine(logEv)
	if err != nil {
		return int64(len(ev.Text))
	}
	return int64(len(line))
}

// writeLineLocked appends one JSONL line under the configured caps and reports whether the line
// was persisted. Streaming text is capped by MaxBytes; structural events may overflow into the
// bounded metadata allowance so runtime metadata survives the primary cap.
func (p *nodeLogPipeline) writeLineLocked(line []byte, structural bool) bool {
	maxBytes := p.cfg.MaxBytes
	if maxBytes <= 0 {
		return p.appendLineLocked(line)
	}
	n := int64(len(line))
	if p.primaryBytes+n <= maxBytes {
		p.primaryBytes += n
		return p.appendLineLocked(line)
	}
	if !structural || p.metadataBytes+n > p.metadataAllowance() {
		return false
	}
	p.metadataBytes += n
	return p.appendLineLocked(line)
}

func (p *nodeLogPipeline) writeMetadataLineLocked(line []byte) bool {
	if p.cfg.MaxBytes <= 0 {
		return p.appendLineLocked(line)
	}
	n := int64(len(line))
	if p.metadataBytes+n > p.metadataAllowance() {
		return false
	}
	p.metadataBytes += n
	return p.appendLineLocked(line)
}

func (p *nodeLogPipeline) appendLineLocked(line []byte) bool {
	n, err := p.file.Write(line)
	if err != nil {
		return false
	}
	p.writtenBytes += int64(n)
	return true
}

// metadataAllowance is the structural-event budget layered above the primary cap. Truncation
// markers bypass it, but at most two are written per task.
func (p *nodeLogPipeline) metadataAllowance() int64 {
	if p.cfg.MetadataBytes <= 0 {
		return 0
	}
	return p.cfg.MetadataBytes
}

// writeTruncationMarkerLocked records the first suppressed event explicitly in the archive.
func (p *nodeLogPipeline) writeTruncationMarkerLocked() {
	if p.truncationMarked {
		return
	}
	p.truncationMarked = true
	p.writeMarkerLocked(fmt.Sprintf(
		"streaming log text truncated at %d bytes; structural events continue within the %d byte metadata allowance",
		p.cfg.MaxBytes, p.metadataAllowance()))
}

// writeSuppressionSummaryLocked records how many events the cap suppressed at task teardown.
func (p *nodeLogPipeline) writeSuppressionSummaryLocked() {
	if p.droppedEvents == 0 {
		return
	}
	p.writeMarkerLocked(fmt.Sprintf("log truncated: suppressed %d log events after the streaming cap was reached", p.droppedEvents))
}

func (p *nodeLogPipeline) writeMarkerLocked(text string) {
	marker := LogEvent{
		Timestamp: time.Now().UTC(),
		RunID:     p.cfg.RunID,
		NodeAddr:  p.cfg.NodeAddr,
		Epoch:     p.cfg.Epoch,
		ProcessID: p.cfg.ProcessID,
		Kind:      logTruncationMarkerKind,
		Text:      text,
	}
	line, err := json.Marshal(marker)
	if err != nil {
		return
	}
	line = append(line, '\n')
	p.appendLineLocked(line)
}

// observeAttributionLocked records the latest session attribution and reports whether the event
// changed worker/QC role, changed round, or crossed a gatekeeper/idle phase boundary.
func (p *nodeLogPipeline) observeAttributionLocked(ev harnessruntime.Event) bool {
	transition := logEventIsPhaseBoundary(ev.Kind)
	if ev.SessionRole != "" {
		if p.lastRole != "" && p.lastRole != ev.SessionRole {
			transition = true
		}
		p.lastRole = ev.SessionRole
	}
	if ev.Round > 0 {
		if p.lastRound > 0 && p.lastRound != ev.Round {
			transition = true
		}
		p.lastRound = ev.Round
	}
	return transition
}

func (p *nodeLogPipeline) FlushAndClose() {
	p.stopTicker()
	if p.reasoningGate != nil {
		p.reasoningGate.Flush(p.emitRaw)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.closed = true
	if p.file != nil {
		p.writeSuppressionSummaryLocked()
		p.uploadLocked()
		_ = p.file.Close()
		p.file = nil
	}
	if p.filePath != "" {
		_ = os.Remove(p.filePath)
		p.filePath = ""
	}
}

// stopTicker cancels and joins the periodic flusher so it can never race the final upload.
func (p *nodeLogPipeline) stopTicker() {
	p.stopOnce.Do(func() {
		if p.stopCh != nil {
			close(p.stopCh)
		}
	})
	if p.tickerDone != nil {
		<-p.tickerDone
	}
}

// UploadError returns the first log archive failure recorded by the pipeline.
func (p *nodeLogPipeline) UploadError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.uploadErr
}

func (p *nodeLogPipeline) uploadLocked() {
	if p.cfg.BlobStore == nil || p.file == nil {
		return
	}
	if !blobStoreIsWritable(p.cfg.BlobStore) {
		// Zero-credential mode must never drop the archive silently nor fall back to
		// global credentials: the missing capability becomes an observable error.
		p.recordUploadErr(fmt.Errorf("zero-credential mode requires a URL minter for uploads: %w", blob.ErrPresignerUnavailable))
		return
	}
	if _, err := p.file.Seek(0, 0); err != nil {
		p.recordUploadErr(err)
		return
	}
	uploadCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := p.cfg.BlobStore.Put(uploadCtx, p.cfg.BlobKey, p.file, ""); err != nil {
		p.recordUploadErr(err)
		return
	}
	p.lastUploadedBytes = p.writtenBytes
}

// uploadIfDirtyLocked uploads only when the spool grew since the last successful upload, so
// transition and periodic triggers never issue redundant archives.
func (p *nodeLogPipeline) uploadIfDirtyLocked() {
	if p.writtenBytes == p.lastUploadedBytes {
		return
	}
	p.uploadLocked()
}

func (p *nodeLogPipeline) recordUploadErr(err error) {
	if err == nil || p.uploadErr != nil {
		return
	}
	p.uploadErr = err
}

// logEventIsStructural reports whether ev carries runtime metadata that must survive the primary
// streaming cap: token usage, phase/round transitions, gatekeeper results, and final summaries.
func logEventIsStructural(ev harnessruntime.Event) bool {
	if ev.Usage != nil {
		return true
	}
	switch ev.Kind {
	case harnessruntime.EventAssistantUsage,
		harnessruntime.EventGatekeeperStart,
		harnessruntime.EventGatekeeperFailure,
		harnessruntime.EventGatekeeperResult,
		harnessruntime.EventCompactionCompleted,
		harnessruntime.EventSessionWarning,
		harnessruntime.EventSessionIdle,
		harnessruntime.EventSubagentStarted,
		harnessruntime.EventSubagentCompleted,
		harnessruntime.EventSubagentFailed,
		harnessruntime.EventHumanInterjection,
		harnessruntime.EventBoardMessage,
		harnessruntime.EventToolExecutionComplete:
		return true
	default:
		return false
	}
}

// logEventIsPhaseBoundary reports whether ev marks a worker/QC/gatekeeper phase boundary that
// should archive the spool immediately.
func logEventIsPhaseBoundary(k harnessruntime.EventKind) bool {
	switch k {
	case harnessruntime.EventGatekeeperStart,
		harnessruntime.EventGatekeeperFailure,
		harnessruntime.EventGatekeeperResult,
		harnessruntime.EventSessionIdle:
		return true
	default:
		return false
	}
}

func eventKindLabel(k harnessruntime.EventKind) string {
	switch k {
	case harnessruntime.EventAssistantMessageDelta:
		return "assistant_message_delta"
	case harnessruntime.EventAssistantMessage:
		return "assistant_message"
	case harnessruntime.EventAssistantReasoningDelta:
		return "assistant_reasoning_delta"
	case harnessruntime.EventAssistantReasoning:
		return "assistant_reasoning"
	case harnessruntime.EventAssistantUsage:
		return "assistant_usage"
	case harnessruntime.EventAssistantToolCallDelta:
		return "assistant_tool_call_delta"
	case harnessruntime.EventToolExecutionStart:
		return "tool_execution_start"
	case harnessruntime.EventToolExecutionProgress:
		return "tool_execution_progress"
	case harnessruntime.EventToolShellOutput:
		return "tool_shell_output"
	case harnessruntime.EventToolExecutionComplete:
		return "tool_execution_complete"
	case harnessruntime.EventSubagentStarted:
		return "subagent_started"
	case harnessruntime.EventSubagentCompleted:
		return "subagent_completed"
	case harnessruntime.EventSubagentFailed:
		return "subagent_failed"
	case harnessruntime.EventSessionWarning:
		return "session_warning"
	case harnessruntime.EventSessionIdle:
		return "session_idle"
	case harnessruntime.EventGatekeeperStart:
		return "gatekeeper_start"
	case harnessruntime.EventGatekeeperFailure:
		return "gatekeeper_failure"
	case harnessruntime.EventGatekeeperResult:
		return "gatekeeper_result"
	case harnessruntime.EventHumanInterjection:
		return "human_interjection"
	case harnessruntime.EventBoardMessage:
		return "board_message"
	case harnessruntime.EventContextPressure:
		return "context_pressure"
	case harnessruntime.EventCompactionCompleted:
		return "compaction_completed"
	default:
		return "unspecified"
	}
}

type stubRegistryClient struct {
	stub *registry.ClientStub
}

// NewStubRegistryClient adapts a *registry.ClientStub to RegistryClient.
func NewStubRegistryClient(stub *registry.ClientStub) RegistryClient {
	return &stubRegistryClient{stub: stub}
}

// NewDaprRegistryClient builds a RegistryClient wired to ProcessRegistryActor("global") via client.
func NewDaprRegistryClient(client daprclient.Client) RegistryClient {
	return NewStubRegistryClient(registry.NewClientStub(client))
}

func (c *stubRegistryClient) RegisterProcess(ctx context.Context, req *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	return c.stub.RegisterProcess(ctx, req)
}

func (c *stubRegistryClient) Heartbeat(ctx context.Context, req *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	return c.stub.Heartbeat(ctx, req)
}

func (c *stubRegistryClient) ReleaseSlot(ctx context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	return c.stub.ReleaseSlot(ctx, req)
}

// ListProcesses exposes the live slot leases so a one-shot action, trap probe or merge can resolve
// the allocation granted to the node execution it serves. It stays off RegistryClient on purpose:
// the capability is optional, and keeping it out of the interface leaves existing fakes compatible
// while every production adapter built by NewDaprRegistryClient satisfies it.
func (c *stubRegistryClient) ListProcesses(ctx context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	if c.stub == nil || c.stub.ListProcesses == nil {
		return nil, errors.New("daemon: registry client has no ListProcesses implementation")
	}
	return c.stub.ListProcesses(ctx, req)
}

// ListSlotLeases reads the live slot leases through client. It is the single implementation shared
// by every production registry adapter so the fail-closed check cannot drift between them: a nil
// client or a stub without ListProcesses returns an error instead of panicking or claiming an empty
// lease table, which would silently disable one-shot device isolation.
func ListSlotLeases(ctx context.Context, client daprclient.Client, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	if client == nil {
		return nil, errors.New("daemon: dapr client unavailable for ListProcesses")
	}
	stub := registry.NewClientStub(client)
	if stub.ListProcesses == nil {
		return nil, errors.New("daemon: registry actor stub has no ListProcesses implementation")
	}
	return stub.ListProcesses(ctx, req)
}

// Compile-time guard: the adapter the CLI installs must always be able to serve the lease view, so
// a signature drift cannot silently reintroduce a nil one-shot allocation.
var _ LeaseLister = (*stubRegistryClient)(nil)

type daprPubSubPublisher struct {
	client daprclient.Client
}

// NewDaprPubSubPublisher adapts daprclient.Client to PubSubPublisher.
func NewDaprPubSubPublisher(client daprclient.Client) PubSubPublisher {
	return &daprPubSubPublisher{client: client}
}

func (p *daprPubSubPublisher) PublishEvent(ctx context.Context, pubsubName, topicName string, data any) error {
	return p.client.PublishEvent(ctx, pubsubName, topicName, data)
}

type bundleMarker struct {
	PlanBlobKey string `json:"plan_blob_key,omitempty"`
	PlanSHA256  string `json:"plan_sha256"`
}

type extractedBundle struct {
	ExtractDir string
	PluginLock harness.PluginLockFile
}

func (d *WorkerDaemon) effectiveTempDir() string {
	if t := strings.TrimSpace(d.opts.TempDir); t != "" {
		return t
	}
	return os.TempDir()
}

func (d *WorkerDaemon) runBundleExtractDir(runID string) string {
	return filepath.Join(d.effectiveTempDir(), "bundles", sanitizeSegment(runID, "run"))
}

func (d *WorkerDaemon) lockRunBundle(sanitizedRunID string) func() {
	d.bundleLockMu.Lock()
	if d.bundleLocks == nil {
		d.bundleLocks = make(map[string]*sync.Mutex)
	}
	mu, ok := d.bundleLocks[sanitizedRunID]
	if !ok {
		mu = &sync.Mutex{}
		d.bundleLocks[sanitizedRunID] = mu
	}
	d.bundleLockMu.Unlock()

	mu.Lock()
	return mu.Unlock
}

func (d *WorkerDaemon) registerLiveTaskLocked(runID string, generation uint64, aborted *atomic.Bool) uint64 {
	d.nextTaskSeq++
	seq := d.nextTaskSeq
	if d.liveTasks == nil {
		d.liveTasks = make(map[uint64]liveRunTask)
	}
	if d.liveTaskCh == nil {
		d.liveTaskCh = make(chan struct{})
	}
	d.liveTasks[seq] = liveRunTask{
		runID:      runID,
		generation: generation,
		aborted:    aborted,
	}
	return seq
}

func (d *WorkerDaemon) removeLiveTask(seq uint64) {
	d.mu.Lock()
	delete(d.liveTasks, seq)
	if d.liveTaskCh != nil {
		close(d.liveTaskCh)
		d.liveTaskCh = make(chan struct{})
	}
	d.mu.Unlock()
}

func (d *WorkerDaemon) inspectLiveTasksForRunLocked(runID string) (hasLive bool, hasNonAborting bool) {
	for _, t := range d.liveTasks {
		if t.runID != runID {
			continue
		}
		hasLive = true
		isAborting := (t.aborted != nil && t.aborted.Load()) || t.generation != d.generation
		if !isAborting {
			hasNonAborting = true
		}
	}
	return hasLive, hasNonAborting
}

func (d *WorkerDaemon) hasLiveTasksForRun(runID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	hasLive, _ := d.inspectLiveTasksForRunLocked(runID)
	return hasLive
}

func (d *WorkerDaemon) waitForAbortingRunTasks(ctx context.Context, runID string) bool {
	waitCtx, cancel := context.WithTimeout(ctx, cleanupAbortGraceTimeout)
	defer cancel()

	for {
		d.mu.Lock()
		hasLive, hasNonAborting := d.inspectLiveTasksForRunLocked(runID)
		ch := d.liveTaskCh
		d.mu.Unlock()

		if !hasLive {
			return true
		}
		if hasNonAborting || ch == nil {
			return false
		}

		select {
		case <-ch:
		case <-waitCtx.Done():
			return !d.hasLiveTasksForRun(runID)
		}
	}
}

func (d *WorkerDaemon) handleCleanupRunInvocation(ctx context.Context, in *common.InvocationEvent) (*common.Content, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if in == nil || len(in.Data) == 0 {
		return nil, errors.New("daemon: cleanup_run payload is required")
	}
	var req CleanupRunRequest
	if err := json.Unmarshal(in.Data, &req); err != nil {
		return nil, fmt.Errorf("daemon: decode cleanup_run request: %w", err)
	}
	runID := strings.TrimSpace(req.RunID)
	if runID == "" {
		return nil, errors.New("daemon: run_id is required")
	}

	if !d.waitForAbortingRunTasks(ctx, runID) {
		return marshalInvocationContent(CleanupRunResponse{
			Removed: false,
			Busy:    true,
		})
	}

	sanitized := sanitizeSegment(runID, "run")
	unlock := d.lockRunBundle(sanitized)
	defer unlock()

	if d.hasLiveTasksForRun(runID) {
		return marshalInvocationContent(CleanupRunResponse{
			Removed: false,
			Busy:    true,
		})
	}

	extractDir := d.runBundleExtractDir(runID)
	if _, err := os.Stat(extractDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return marshalInvocationContent(CleanupRunResponse{
				Removed: false,
			})
		}
		return nil, fmt.Errorf("daemon: inspect bundle dir %q: %w", extractDir, err)
	}
	if err := os.RemoveAll(extractDir); err != nil {
		return nil, fmt.Errorf("daemon: remove bundle dir %q: %w", extractDir, err)
	}
	return marshalInvocationContent(CleanupRunResponse{
		Removed: true,
	})
}

// TaskBlobURLMinterFunc is the injected factory signature for per-task URL minting.
type TaskBlobURLMinterFunc = func(ctx context.Context, runID, nodeAddr string, epoch uint64) (presigned.URLMinter, error)

// taskBlobStore resolves the blob store for one task. The global store always wins so
// explicitly configured compute planes keep the previous behaviour; otherwise a
// credential-free presigned store is built from the URLs carried by the request plus an
// optional per-task minter. Only the request-carried keys may be read: an unseeded key is
// a capability the task never received, so it fails closed with ErrPresignerUnavailable.
// A nil minter leaves the store read-only: uploads then fail closed instead of silently
// falling back to ambient credentials.
func (d *WorkerDaemon) taskBlobStore(
	ctx context.Context,
	runID, nodeAddr string,
	epoch uint64,
	presignedGet map[string]string,
) (blob.Store, error) {
	if d.opts.BlobStore != nil {
		return d.opts.BlobStore, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	initial := make(map[string]blob.PresignedURL, len(presignedGet))
	for key, raw := range presignedGet {
		key = strings.TrimSpace(key)
		raw = strings.TrimSpace(raw)
		if key == "" || raw == "" {
			continue
		}
		initial[key] = blob.PresignedURL{URL: raw, Method: http.MethodGet}
	}

	var minter presigned.URLMinter
	if d.opts.TaskBlobURLMinter != nil && strings.TrimSpace(runID) != "" && strings.TrimSpace(nodeAddr) != "" {
		minted, err := d.opts.TaskBlobURLMinter(ctx, runID, nodeAddr, epoch)
		if err != nil {
			return nil, fmt.Errorf("daemon: create per-task blob url minter for run %q node %q: %w", runID, nodeAddr, err)
		}
		minter = minted
	}

	if minter == nil && len(initial) == 0 {
		// Nothing was provisioned for this task: legacy tasks that never configured a
		// blob store keep running without an archive instead of failing the node.
		return nil, nil
	}

	factory := d.opts.NewPresignedStore
	if factory == nil {
		factory = func(opts presigned.Options) (blob.Store, error) { return presigned.New(opts) }
	}
	// The request-carried URLs are the read capability: their key set is the grant
	// envelope, so a key the task was never granted fails closed instead of minting
	// fresh read capability. The minter only refreshes granted reads and signs uploads.
	readKeys := make(map[string]struct{}, len(initial))
	for key := range initial {
		readKeys[key] = struct{}{}
	}
	store, err := factory(presigned.Options{
		Minter:     minter,
		PutMinter:  minter,
		InitialGet: initial,
		ReadKeys:   readKeys,
	})
	if err != nil {
		return nil, fmt.Errorf("daemon: create per-task presigned blob store for run %q: %w", runID, err)
	}
	return store, nil
}

// blobStoreIsWritable reports whether store can upload. Presigned compute-plane stores
// without a minter are read-only, so archiving must fail closed instead of being dropped.
func blobStoreIsWritable(store blob.Store) bool {
	if store == nil {
		return false
	}
	type putCapability interface{ SupportsPut() bool }
	if capability, ok := store.(putCapability); ok {
		return capability.SupportsPut()
	}
	return true
}

func (d *WorkerDaemon) ensureRunBundleExtracted(ctx context.Context, taskBlobStore blob.Store, runID, planBlobKey, expectedSHA string) (extractedBundle, error) {
	key := strings.TrimSpace(planBlobKey)
	expSHA := strings.TrimSpace(expectedSHA)
	if key == "" {
		if expSHA != "" {
			return extractedBundle{}, errors.New("daemon: plan_blob_key is required when plan_sha256 is set")
		}
		return extractedBundle{}, nil
	}

	sanitized := sanitizeSegment(runID, "run")
	ch := d.bundleSF.DoChan(sanitized, func() (any, error) {
		return d.loadOrExtractRunBundle(taskBlobStore, runID, sanitized, key, expSHA)
	})
	return waitForBundleExtraction(ctx, ch)
}

func waitForBundleExtraction(ctx context.Context, ch <-chan singleflight.Result) (extractedBundle, error) {
	select {
	case <-ctx.Done():
		return extractedBundle{}, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return extractedBundle{}, res.Err
		}
		bundle, ok := res.Val.(extractedBundle)
		if !ok {
			return extractedBundle{}, errors.New("daemon: unexpected bundle extraction result type")
		}
		return bundle, nil
	}
}

func (d *WorkerDaemon) loadOrExtractRunBundle(taskBlobStore blob.Store, runID, sanitized, key, expectedSHA string) (extractedBundle, error) {
	extractCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	unlock := d.lockRunBundle(sanitized)
	defer unlock()

	extractDir := d.runBundleExtractDir(runID)
	bundle, found, err := cachedRunBundle(runID, extractDir, expectedSHA)
	if err != nil || found {
		return bundle, err
	}
	if taskBlobStore == nil {
		return extractedBundle{}, fmt.Errorf("daemon: no blob store available for plan bundle %q (zero-credential mode requires presigned_get_urls)", key)
	}
	return d.extractRunBundle(extractCtx, taskBlobStore, runID, sanitized, key, expectedSHA, extractDir)
}

func cachedRunBundle(runID, extractDir, expectedSHA string) (extractedBundle, bool, error) {
	markerPath := filepath.Join(extractDir, bundleMarkerFile)
	markerBytes, err := os.ReadFile(markerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return extractedBundle{}, false, nil
		}
		return extractedBundle{}, false, fmt.Errorf("daemon: read bundle marker for run %q: %w", runID, err)
	}
	var marker bundleMarker
	if err := json.Unmarshal(markerBytes, &marker); err != nil {
		return extractedBundle{}, false, fmt.Errorf("daemon: invalid bundle marker for run %q: %w", runID, err)
	}
	if expectedSHA != "" && !strings.EqualFold(marker.PlanSHA256, expectedSHA) {
		return extractedBundle{}, false, fmt.Errorf("daemon: bundle sha256 mismatch for run %q: cached %s, requested %s", runID, marker.PlanSHA256, expectedSHA)
	}
	if !runBundleDirReady(extractDir) {
		return extractedBundle{}, false, nil
	}
	lockFile, err := loadPluginLockFromExtract(extractDir)
	if err != nil {
		return extractedBundle{}, false, err
	}
	return extractedBundle{ExtractDir: extractDir, PluginLock: lockFile}, true, nil
}

func runBundleDirReady(extractDir string) bool {
	info, err := os.Stat(extractDir)
	return err == nil && info.IsDir()
}

func (d *WorkerDaemon) extractRunBundle(
	ctx context.Context,
	taskBlobStore blob.Store,
	runID string,
	sanitized string,
	key string,
	expectedSHA string,
	extractDir string,
) (extractedBundle, error) {
	bundlesRoot := filepath.Join(d.effectiveTempDir(), "bundles")
	if err := os.MkdirAll(bundlesRoot, 0o755); err != nil {
		return extractedBundle{}, fmt.Errorf("daemon: create bundles root %q: %w", bundlesRoot, err)
	}
	tmpPath, actualSHA, err := fetchPlanArchive(ctx, taskBlobStore, key, expectedSHA, runID, bundlesRoot, sanitized)
	if err != nil {
		return extractedBundle{}, err
	}
	defer func() { _ = os.Remove(tmpPath) }()
	return activatePlanArchive(tmpPath, runID, key, actualSHA, extractDir, bundlesRoot, sanitized)
}

func fetchPlanArchive(ctx context.Context, store blob.Store, key, expectedSHA, runID, bundlesRoot, sanitized string) (string, string, error) {
	rc, _, err := store.Get(ctx, key, expectedSHA)
	if err != nil {
		return "", "", fmt.Errorf("daemon: fetch plan %q from blob store: %w", key, err)
	}
	defer func() { _ = rc.Close() }()

	tmpFile, err := os.CreateTemp(bundlesRoot, ".plan-"+sanitized+"-*.sofaplan")
	if err != nil {
		return "", "", fmt.Errorf("daemon: create temp plan file: %w", err)
	}
	tmpPath := tmpFile.Name()
	success := false
	defer func() {
		if !success {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmpFile, hasher), rc); err != nil {
		return "", "", fmt.Errorf("daemon: stream plan %q: %w", key, err)
	}
	if err := tmpFile.Close(); err != nil {
		return "", "", fmt.Errorf("daemon: close temp plan file: %w", err)
	}
	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if expectedSHA != "" && !strings.EqualFold(actualSHA, expectedSHA) {
		return "", "", fmt.Errorf("daemon: plan sha256 mismatch for run %q: expected %s, got %s", runID, expectedSHA, actualSHA)
	}
	success = true
	return tmpPath, actualSHA, nil
}

func activatePlanArchive(tmpPath, runID, key, actualSHA, extractDir, bundlesRoot, sanitized string) (extractedBundle, error) {
	stagingDir, err := os.MkdirTemp(bundlesRoot, ".staging-"+sanitized+"-*")
	if err != nil {
		return extractedBundle{}, fmt.Errorf("daemon: create staging bundle dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(stagingDir) }()

	loaded, err := plan.LoadArchive(tmpPath, stagingDir, plan.LoadArchiveOptions{})
	if err != nil {
		return extractedBundle{}, fmt.Errorf("daemon: load plan archive for run %q: %w", runID, err)
	}
	markerData, err := json.Marshal(bundleMarker{PlanBlobKey: key, PlanSHA256: actualSHA})
	if err != nil {
		return extractedBundle{}, fmt.Errorf("daemon: encode bundle marker: %w", err)
	}
	if err := os.WriteFile(filepath.Join(stagingDir, bundleMarkerFile), markerData, 0o600); err != nil {
		return extractedBundle{}, fmt.Errorf("daemon: write bundle marker: %w", err)
	}
	if err := os.RemoveAll(extractDir); err != nil {
		return extractedBundle{}, fmt.Errorf("daemon: clear stale bundle dir %q: %w", extractDir, err)
	}
	if err := os.Rename(stagingDir, extractDir); err != nil {
		return extractedBundle{}, fmt.Errorf("daemon: activate bundle dir %q: %w", extractDir, err)
	}

	var lockFile harness.PluginLockFile
	if loaded.PluginLock != nil {
		lockFile = *loaded.PluginLock
	}
	return extractedBundle{ExtractDir: extractDir, PluginLock: lockFile}, nil
}

func loadPluginLockFromExtract(extractDir string) (harness.PluginLockFile, error) {
	lockPath := filepath.Join(extractDir, "plugins.lock.json")
	raw, err := os.ReadFile(lockPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return harness.PluginLockFile{}, nil
		}
		return harness.PluginLockFile{}, fmt.Errorf("daemon: read %q: %w", lockPath, err)
	}
	var lockFile harness.PluginLockFile
	if err := json.Unmarshal(raw, &lockFile); err != nil {
		return harness.PluginLockFile{}, fmt.Errorf("daemon: decode %q: %w", lockPath, err)
	}
	if err := harness.ValidateLockFile(lockFile); err != nil {
		return harness.PluginLockFile{}, fmt.Errorf("daemon: invalid %q: %w", lockPath, err)
	}
	return lockFile, nil
}

func validateBundlePath(bundlePath string) error {
	bp := strings.TrimSpace(bundlePath)
	if bp == "" {
		return nil
	}
	if strings.Contains(bp, `\`) || strings.HasPrefix(bp, "/") || (len(bp) >= 2 && isASCIIAlpha(bp[0]) && bp[1] == ':') {
		return fmt.Errorf("daemon: invalid bundle_path %q", bundlePath)
	}
	cleaned := path.Clean(filepath.ToSlash(bp))
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return fmt.Errorf("daemon: invalid bundle_path %q", bundlePath)
	}
	return nil
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// ---------------------------------------------------------------------------
// Slice 049d — action execution
// ---------------------------------------------------------------------------

// ExecuteActionResponse is the `execute_action` reply. It is a Dapr wire contract consumed by
// the actor run side, so the field names and JSON tags are frozen.
type ExecuteActionResponse struct {
	ProcessID    string `json:"process_id"`
	RunID        string `json:"run_id"`
	HostNodeAddr string `json:"host_node_addr,omitempty"`
	Epoch        uint64 `json:"epoch,omitempty"`
	StepIndex    int    `json:"step_index"`

	Accepted      bool            `json:"accepted"`
	Output        ActionWireValue `json:"output"`
	Attempts      int             `json:"attempts"`
	DurationNanos int64           `json:"duration_nanoseconds"`

	UpdatedURL    string `json:"updated_url,omitempty"`
	UpdatedBranch string `json:"updated_branch,omitempty"`
	UpdatedSHA    string `json:"updated_sha,omitempty"`
}

func (d *WorkerDaemon) actionLookupEnv() func(string) (string, bool) {
	if d.opts.ActionLookupEnv != nil {
		return d.opts.ActionLookupEnv
	}
	return os.LookupEnv
}

// actionHostEngine always returns a concrete *sandboxruntime.HostEngine carrying the accelerator
// lease of the one-shot it serves. Options.SandboxEngine must never be used here: the tool handler
// only sanitizes BaseEnv for the concrete type, and the host engine applies the lease overlay last
// so host actions and trap probes cannot see unleased GPUs. The configured engine is cloned rather
// than mutated because it is shared by concurrent handlers.
func (d *WorkerDaemon) actionHostEngine(devices []sandboxspec.AllocatedDevice) *sandboxruntime.HostEngine {
	if d.opts.ActionHostEngine != nil {
		return d.opts.ActionHostEngine.WithAllocatedDevices(devices)
	}
	engine := sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{GitAdapter: d.opts.GitAdapter})
	return engine.WithAllocatedDevices(devices)
}

func (d *WorkerDaemon) actionContainerRunner(devices []sandboxspec.AllocatedDevice) ContainerRunner {
	if d.opts.ActionContainerRunnerFactory != nil {
		return d.opts.ActionContainerRunnerFactory(devices)
	}
	if d.opts.ActionContainerRunner != nil {
		return d.opts.ActionContainerRunner
	}
	return NewOneShotContainerRunner(devices)
}

// LeaseLister is the optional capability ProcessRegistryActor exposes for reading the live slot
// leases. It is probed by type assertion so existing registry clients stay source-compatible.
type LeaseLister interface {
	ListProcesses(ctx context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error)
}

// leaseKeyForNode mirrors the lease key a NodeActor claims so a one-shot can look up the exact
// grant that governs the node execution it serves. The epoch fences the lease: a successor epoch
// has a different key, so a released epoch can never lend its devices forward.
func leaseKeyForNode(runID, nodeAddr string, epoch uint64) string {
	return fmt.Sprintf("%s/%s/e%d", strings.TrimSpace(runID), strings.TrimSpace(nodeAddr), epoch)
}

func cloneAllocatedDevices(devices []sandboxspec.AllocatedDevice) []sandboxspec.AllocatedDevice {
	if len(devices) == 0 {
		return nil
	}
	return append([]sandboxspec.AllocatedDevice(nil), devices...)
}

// warnOneShotWithoutLeaseView reports a degradation that is safe but defeats device isolation:
// the one-shot still runs, it simply runs without a leased allocation. Silence would make an
// operator read "no --device flags" as "this execution leased no GPU".
func (d *WorkerDaemon) warnOneShotWithoutLeaseView(runID, nodeAddr string, epoch uint64, reason string) {
	if d.opts.Warnf == nil {
		return
	}
	d.opts.Warnf("cannot read the live slot lease (%s); one-shot %s/%s (epoch %d) runs without a leased device allocation",
		reason, runID, nodeAddr, epoch)
}

// resolveOneShotDevices returns the devices granted to the node execution a one-shot serves. An
// explicit request allocation wins; otherwise the live lease held by the control plane is read, so
// the answer is the control plane's authoritative grant and does not depend on which worker runs
// the one-shot. An unknown or released lease, and a lease that granted nothing, both resolve to no
// devices: a one-shot never inherits another node's or another epoch's allocation.
func (d *WorkerDaemon) resolveOneShotDevices(ctx context.Context, runID, nodeAddr string, epoch uint64, explicit []sandboxspec.AllocatedDevice) []sandboxspec.AllocatedDevice {
	if len(explicit) > 0 {
		return cloneAllocatedDevices(explicit)
	}
	if d.opts.Registry == nil || strings.TrimSpace(runID) == "" || strings.TrimSpace(nodeAddr) == "" {
		return nil
	}
	lister, ok := d.opts.Registry.(LeaseLister)
	if !ok {
		d.warnOneShotWithoutLeaseView(runID, nodeAddr, epoch, "registry client does not implement ListProcesses")
		return nil
	}
	listCtx := ctx
	if listCtx == nil {
		listCtx = context.Background()
	}
	resp, err := lister.ListProcesses(listCtx, &registry.ListProcessesReq{})
	if err != nil {
		d.warnOneShotWithoutLeaseView(runID, nodeAddr, epoch, err.Error())
		return nil
	}
	if resp == nil {
		d.warnOneShotWithoutLeaseView(runID, nodeAddr, epoch, "registry returned no lease view")
		return nil
	}
	key := leaseKeyForNode(runID, nodeAddr, epoch)
	for _, lease := range resp.Leases {
		if strings.TrimSpace(lease.LeaseKey) == key {
			return cloneAllocatedDevices(lease.AllocatedDevices)
		}
	}
	return nil
}

// ExecuteAction runs exactly one action step and returns its typed output. The request must
// carry an already evaluated config; the daemon only validates ownership and dev-mode gating.
func (d *WorkerDaemon) ExecuteAction(ctx context.Context, req ExecuteActionRequest) (ExecuteActionResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	pid, err := d.validateExecuteActionRequest(req)
	if err != nil {
		return ExecuteActionResponse{}, err
	}

	// Every secret known to this request is scrubbed from returned errors and hand-off fields.
	reqRedactor := d.actionRequestRedactor(req)
	if err := validateExecuteActionPayload(req, reqRedactor); err != nil {
		return ExecuteActionResponse{}, err
	}

	execEnv, err := d.buildActionExecutionEnv(ctx, req, reqRedactor)
	if err != nil {
		return ExecuteActionResponse{}, scrubError(reqRedactor, err)
	}

	if d.opts.ActionExecutor == nil {
		return ExecuteActionResponse{}, scrubError(reqRedactor, errors.New("daemon: action executor is not configured"))
	}
	result, err := d.opts.ActionExecutor.ExecuteAction(ctx, req, execEnv)
	if err != nil {
		return ExecuteActionResponse{}, scrubError(reqRedactor, err)
	}
	resp, err := encodeExecuteActionResponse(pid, req, result, reqRedactor)
	if err != nil {
		return ExecuteActionResponse{}, scrubError(reqRedactor, err)
	}
	return resp, nil
}

func (d *WorkerDaemon) validateExecuteActionRequest(req ExecuteActionRequest) (string, error) {
	if strings.TrimSpace(req.RunID) == "" || strings.TrimSpace(req.Action.Type) == "" || strings.TrimSpace(req.Action.Name) == "" {
		return "", errors.New("daemon: execute_action requires run_id, action.type, and action.name")
	}
	d.mu.Lock()
	pid := d.processID
	d.mu.Unlock()
	if expected := strings.TrimSpace(req.ProcessID); expected != "" && expected != pid {
		return "", fmt.Errorf("daemon: execute_action process_id mismatch: expected %q, active %q", expected, pid)
	}
	want := ActionNodeAddress{Type: req.Action.Type, Name: req.Action.Name, Key: req.Action.Key}
	if !d.hostSandboxAllowed() && req.Action.Type == actionTypeTool && strings.TrimSpace(req.Sandbox.Runtime) == sandboxspec.HostRuntime {
		return "", fmt.Errorf(
			"daemon: action %s: sandbox %q uses runtime %q, which requires \"sofa worker --allow-host-sandbox\" (or single-node \"sofa server --dev\" mode)",
			want.String(), req.SandboxAddress, sandboxspec.HostRuntime,
		)
	}
	return pid, nil
}

func validateExecuteActionPayload(req ExecuteActionRequest, redactor *redact.Redactor) error {
	// The substrate owns request validation, so an undecodable config/caller must fail here with
	// the daemon's own message before any handler runs.
	if !req.Config.IsEmpty() {
		if _, err := req.Config.Decode(); err != nil {
			return scrubError(redactor, fmt.Errorf("daemon: execute_action decode config: %w", err))
		}
	}
	if req.Caller != nil {
		if _, err := req.Caller.Decode(); err != nil {
			return scrubError(redactor, fmt.Errorf("daemon: execute_action decode caller: %w", err))
		}
	}
	return nil
}

func (d *WorkerDaemon) buildActionExecutionEnv(ctx context.Context, req ExecuteActionRequest, redactor *redact.Redactor) (ExecutionEnv, error) {
	// Zero-credential mode: actions resolve their own presigned store from the request so
	// the github_pr handler never needs ambient S3 credentials.
	taskStore, err := d.taskBlobStore(ctx, req.RunID, req.HostNodeAddr, req.Epoch, req.PresignedGetURLs)
	if err != nil {
		return ExecutionEnv{}, err
	}
	devices := d.resolveOneShotDevices(ctx, req.RunID, req.HostNodeAddr, req.Epoch, req.AllocatedDevices)
	return ExecutionEnv{
		RunID:         req.RunID,
		NodeAddr:      req.HostNodeAddr,
		Epoch:         req.Epoch,
		BlobStore:     taskStore,
		Redactor:      redactor,
		GitAdapter:    d.opts.GitAdapter,
		SandboxEngine: d.opts.SandboxEngine,
		HostEngineFor: func([]sandboxspec.AllocatedDevice) *sandboxruntime.HostEngine {
			return d.actionHostEngine(devices)
		},
		ContainerFor: func([]sandboxspec.AllocatedDevice) ContainerRunner {
			return d.actionContainerRunner(devices)
		},
		LookupEnv:         d.actionLookupEnv(),
		AllowHost:         d.hostSandboxAllowed(),
		GitHubAPIBase:     d.opts.ActionGitHubAPIBase,
		HTTPClient:        d.opts.ActionHTTPClient,
		RegisterProtected: d.opts.ActionRegisterProtected,
	}, nil
}

func encodeExecuteActionResponse(pid string, req ExecuteActionRequest, result ExecuteActionResult, redactor *redact.Redactor) (ExecuteActionResponse, error) {
	output, err := EncodeActionWireValue(result.Output)
	if err != nil {
		return ExecuteActionResponse{}, fmt.Errorf("daemon: execute_action encode output: %w", err)
	}
	resp := ExecuteActionResponse{
		ProcessID:     pid,
		RunID:         req.RunID,
		HostNodeAddr:  req.HostNodeAddr,
		Epoch:         req.Epoch,
		StepIndex:     req.StepIndex,
		Accepted:      true,
		Output:        output,
		Attempts:      result.Attempts,
		DurationNanos: result.DurationNanos,
	}
	resp.UpdatedURL, resp.UpdatedBranch, resp.UpdatedSHA = result.UpdatedURL, result.UpdatedBranch, result.UpdatedSHA
	resp.UpdatedURL = redactor.Scrub(resp.UpdatedURL)
	resp.UpdatedBranch = redactor.Scrub(resp.UpdatedBranch)
	resp.UpdatedSHA = redactor.Scrub(resp.UpdatedSHA)
	return resp, nil
}

// scrubResultJSON redacts known secrets inside a JSON document without breaking its shape: string
// values are scrubbed in place and any scalar token whose literal form equals a secret becomes the
// placeholder *string*, so the payload stays valid JSON. Secret-free bytes are returned untouched.
// scrubDecisionRequest returns dr with every human-visible field scrubbed. It returns a copy so the
// executor's own value is never mutated behind its back.
func scrubDecisionRequest(r *redact.Redactor, dr *session.DecisionRequest) *session.DecisionRequest {
	if dr == nil || r == nil {
		return dr
	}
	scrubbed := dr.Scrub(r.Scrub)
	return &scrubbed
}

func scrubResultJSON(r *redact.Redactor, raw json.RawMessage) json.RawMessage {
	if r == nil || len(raw) == 0 {
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		// Not a single JSON document: fall back to text replacement so secrets still cannot pass.
		return json.RawMessage(r.Scrub(string(raw)))
	}
	scrubbed, changed := scrubJSONValue(r, doc)
	if !changed {
		return raw
	}
	encoded, err := json.Marshal(scrubbed)
	if err != nil {
		return json.RawMessage(r.Scrub(string(raw)))
	}
	return encoded
}

// scrubJSONValue walks a decoded JSON value, reporting whether anything was redacted.
func scrubJSONValue(r *redact.Redactor, v any) (any, bool) {
	switch typed := v.(type) {
	case string:
		scrubbed := r.Scrub(typed)
		return scrubbed, scrubbed != typed
	case json.Number:
		literal := typed.String()
		if r.Scrub(literal) != literal {
			// A numeric token equal to a secret cannot be scrubbed in place without leaving invalid
			// JSON, so the token becomes the placeholder string.
			return redact.Placeholder, true
		}
		return typed, false
	case []any:
		changed := false
		for i := range typed {
			if replaced, ok := scrubJSONValue(r, typed[i]); ok {
				typed[i] = replaced
				changed = true
			}
		}
		return typed, changed
	case map[string]any:
		changed := false
		for key, item := range typed {
			if replaced, ok := scrubJSONValue(r, item); ok {
				typed[key] = replaced
				changed = true
			}
		}
		return typed, changed
	default:
		return v, false
	}
}

// scrubError rewrites an error message only when a known secret was actually present, so error
// identity and exact text stay untouched for secret-free failures.
func scrubError(r *redact.Redactor, err error) error {
	if err == nil {
		return nil
	}
	if msg := r.Scrub(err.Error()); msg != err.Error() {
		return errors.New(msg)
	}
	return err
}

// scrubMergeResult removes known secrets from every free-text field of a merge outcome.
func scrubMergeResult(r *redact.Redactor, res MergeCandidateResult) MergeCandidateResult {
	res.FailureReport = r.Scrub(res.FailureReport)
	if res.GatekeeperFailure != nil {
		gk := res.GatekeeperFailure
		gk.Name = r.Scrub(gk.Name)
		for i := range gk.Command {
			gk.Command[i] = r.Scrub(gk.Command[i])
		}
		for i := range gk.DirtyFiles {
			gk.DirtyFiles[i] = r.Scrub(gk.DirtyFiles[i])
		}
		gk.Stdout = r.Scrub(gk.Stdout)
		gk.Stderr = r.Scrub(gk.Stderr)
	}
	return res
}

// buildRequestRedactor collects the credential *values* a dispatched node/merge request already
// knows: the explicitly declared secret keys, the Git auth refs (even when absent from
// SecretKeys), and inline provider credentials.
func buildRequestRedactor(secretKeys []string, resolvedEnv map[string]string, auth AuthConfig, providers map[string]provider.Config, secretValues []string) *redact.Redactor {
	var secrets []string
	for _, value := range secretValues {
		if strings.TrimSpace(value) == "" {
			continue
		}
		secrets = append(secrets, value)
	}
	addEnv := func(ref string) {
		if ref = strings.TrimSpace(ref); ref == "" {
			return
		}
		if value, ok := resolvedEnv[ref]; ok && strings.TrimSpace(value) != "" {
			secrets = append(secrets, value)
		}
	}
	for _, key := range secretKeys {
		addEnv(key)
	}
	if auth.TokenRef != nil {
		addEnv(*auth.TokenRef)
	}
	if auth.SSHKeyRef != nil {
		addEnv(*auth.SSHKeyRef)
	}
	for _, cfg := range providers {
		if cfg.APIKey != nil {
			secrets = append(secrets, *cfg.APIKey)
		}
		if cfg.BearerToken != nil {
			secrets = append(secrets, *cfg.BearerToken)
		}
		if cfg.APIKeyRef != nil {
			addEnv(*cfg.APIKeyRef)
		}
		if cfg.BearerTokenRef != nil {
			addEnv(*cfg.BearerTokenRef)
		}
	}
	return redact.New(secrets)
}

// actionRequestRedactor resolves every ref an `execute_action` request carries through the same
// isolated lookup the executor uses, so failures never echo a credential value.
func (d *WorkerDaemon) actionRequestRedactor(req ExecuteActionRequest) *redact.Redactor {
	lookup := d.actionLookupEnv()
	var secrets []string
	addRef := func(ref string) {
		if ref = strings.TrimSpace(ref); ref == "" {
			return
		}
		if value, ok := lookup(ref); ok && strings.TrimSpace(value) != "" {
			secrets = append(secrets, value)
		}
	}
	for _, key := range req.SecretKeys {
		addRef(key)
	}
	for _, ref := range req.EnvRefs {
		addRef(ref)
	}
	for _, cred := range req.SourceCredentials {
		if cred.TokenRef != nil {
			addRef(*cred.TokenRef)
		}
		if cred.SSHKeyRef != nil {
			addRef(*cred.SSHKeyRef)
		}
	}
	return redact.New(secrets)
}

func (d *WorkerDaemon) handleExecuteActionInvocation(ctx context.Context, in *common.InvocationEvent) (*common.Content, error) {
	if in == nil || len(in.Data) == 0 {
		return nil, errors.New("daemon: execute_action request is required")
	}
	var req ExecuteActionRequest
	if err := json.Unmarshal(in.Data, &req); err != nil {
		return nil, fmt.Errorf("daemon: decode execute_action request: %w", err)
	}
	resp, err := d.ExecuteAction(ctx, req)
	if err != nil {
		return nil, err
	}
	return marshalInvocationContent(resp)
}

// ActionContainerExecFunc runs one container-runtime CLI invocation.
type ActionContainerExecFunc func(ctx context.Context, runtimeBin string, args []string, env []string, stdin []byte) (stdout, stderr string, exitCode int, err error)

// OneShotContainerRunner runs exactly one command in a fresh ephemeral container. All CLI
// flags come from sandboxruntime.BuildRunArgs so the daemon never hand-rolls them.
type OneShotContainerRunner struct {
	Exec ActionContainerExecFunc
	// AllocatedDevices is the lease granted to the node this one-shot container serves, so the
	// ephemeral container gets exactly the same per-device CDI flags as the node container.
	AllocatedDevices []sandboxspec.AllocatedDevice
}

// NewOneShotContainerRunner returns a runner backed by exec.CommandContext for a node holding the
// given device allocation.
func NewOneShotContainerRunner(allocatedDevices []sandboxspec.AllocatedDevice) *OneShotContainerRunner {
	return &OneShotContainerRunner{AllocatedDevices: append([]sandboxspec.AllocatedDevice(nil), allocatedDevices...)}
}

// RunOnce builds the ephemeral container args and executes them. A non-zero container exit
// is a normal result; only spawn/cancellation failures are errors.
func (r *OneShotContainerRunner) RunOnce(ctx context.Context, req ContainerRunRequest) (ContainerRunResult, error) {
	if req.Sandbox.ContainerNesting != nil {
		return ContainerRunResult{}, errors.New("action tool container runner: container_nesting is not supported for one-shot tool containers")
	}
	if len(req.Command) == 0 || strings.TrimSpace(req.Command[0]) == "" {
		return ContainerRunResult{}, errors.New("action tool container runner: command is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	backend, err := sandboxruntime.ResolveSandboxBackend(req.Sandbox, "")
	if err != nil {
		return ContainerRunResult{}, fmt.Errorf("action tool container runner: %w", err)
	}
	runtimeBin := backend.CLIBin
	containerName := "sofa-action-" + uuid.NewString()[:12]

	env := make([]string, 0, len(req.Env))
	for key, value := range req.Env {
		env = append(env, key+"="+value)
	}
	slices.Sort(env)

	layout := sandboxruntime.SessionMountLayout{
		Sandbox:          req.Sandbox,
		HostOS:           runtime.GOOS,
		ContainerName:    containerName,
		Entrypoint:       req.Command[0],
		Args:             req.Command[1:],
		WorkingDir:       req.WorkingDir,
		HostWorkspaceDir: req.HostWorkspaceDir,
		BundleDir:        req.BundleDir,
		ImportsDir:       req.ImportsDir,
		ToolsDir:         req.ToolsDir,
		ToolIPCDir:       req.ToolIPCDir,
		Env:              env,
		AllocatedDevices: r.AllocatedDevices,
	}

	execFn := r.Exec
	if execFn == nil {
		execFn = defaultActionContainerExec
	}

	args, err := sandboxruntime.BuildRunArgs(layout)
	if err != nil {
		return ContainerRunResult{}, fmt.Errorf("action tool container runner: build arguments: %w", err)
	}

	stdout, stderr, exitCode, execErr := execFn(ctx, runtimeBin, args, nil, req.Stdin)
	if execErr != nil {
		r.removeContainer(execFn, runtimeBin, containerName)
		// A spawn or cancellation failure carries no usable output: leaking a partial exit
		// code could be mistaken by callers for a classified container exit.
		return ContainerRunResult{},
			fmt.Errorf("action tool container runner: run %s: %w", runtimeBin, execErr)
	}
	return ContainerRunResult{Stdout: stdout, Stderr: stderr, ExitCode: exitCode}, nil
}

// removeContainer is a best-effort cleanup for cancellation and spawn failures. It never
// overrides the original error.
func (r *OneShotContainerRunner) removeContainer(execFn ActionContainerExecFunc, runtimeBin, containerName string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), 5*time.Second)
	defer cancel()
	_, _, _, _ = execFn(cleanupCtx, runtimeBin, []string{"rm", "-f", "-v", containerName}, nil, nil)
}

func defaultActionContainerExec(ctx context.Context, runtimeBin string, args []string, env []string, stdin []byte) (string, string, int, error) {
	cmd := exec.CommandContext(ctx, runtimeBin, args...)
	if len(env) > 0 {
		cmd.Env = env
	}
	cmd.WaitDelay = 2 * time.Second
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	stdoutBuf := sandboxruntime.NewCappedBuffer(sandboxruntime.DefaultMaxCapturedStdioBytes + 1)
	stderrBuf := sandboxruntime.NewCappedBuffer(sandboxruntime.DefaultMaxCapturedStdioBytes + 1)
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	runErr := cmd.Run()
	stdout := sandboxruntime.SanitizeProcessOutput(stdoutBuf.String())
	stderr := sandboxruntime.SanitizeProcessOutput(stderrBuf.String())
	if runErr == nil {
		return stdout, stderr, 0, nil
	}
	if ctx.Err() != nil {
		return stdout, stderr, -1, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return stdout, stderr, exitErr.ExitCode(), nil
	}
	return stdout, stderr, -1, fmt.Errorf("run %s: %w", runtimeBin, runErr)
}

// PollTrapResponse carries one mapped poll outcome plus the fencing tokens echoed from the
// request, so the RunActor can drop stale replies without a second round trip.
type PollTrapResponse struct {
	ProcessID    string `json:"process_id"`
	RunID        string `json:"run_id"`
	HostNodeAddr string `json:"host_node_addr,omitempty"`
	Epoch        uint64 `json:"epoch,omitempty"`
	StepIndex    int    `json:"step_index"`

	Accepted bool            `json:"accepted"`
	State    string          `json:"state"`
	Output   ActionWireValue `json:"output"`

	Summary      string            `json:"summary,omitempty"`
	ReworkName   string            `json:"rework_name,omitempty"`
	ReworkOn     string            `json:"rework_on,omitempty"`
	LastObserved string            `json:"last_observed,omitempty"`
	Details      map[string]string `json:"details,omitempty"`

	UpdatedURL    string `json:"updated_url,omitempty"`
	UpdatedBranch string `json:"updated_branch,omitempty"`
	UpdatedSHA    string `json:"updated_sha,omitempty"`

	ExpectedHeadSHA  string `json:"expected_head_sha,omitempty"`
	ArmedAtUnixNano  int64  `json:"armed_at_unix_nano,omitempty"`
	PolledAtUnixNano int64  `json:"polled_at_unix_nano,omitempty"`
}

// pollTrapRedactedValue replaces resolved environment values that would otherwise cross the
// `poll_trap` wire. The `[REDACTED]` convention matches internal/action/runtime and the frozen
// internal/trap/runtime diagnostics.
const pollTrapRedactedValue = "[REDACTED]"

// pollTrapRedactMinLength avoids mangling payloads with very short values, mirroring the tool
// action redaction convention.
const pollTrapRedactMinLength = 3

// pollTrapRedactor scrubs every resolved environment value the current poll hands out (probe
// `env_refs` sources and `github_pr` source credential refs) from the text and typed values the
// daemon serializes back to the RunActor. It is defence in depth: the frozen runtime already
// redacts the diagnostics it authors, and the endpoint contract forbids echoing values in the
// remaining daemon-authored fields.
type pollTrapRedactor struct {
	secrets []string
}

func newPollTrapRedactor(secrets []string) *pollTrapRedactor {
	return &pollTrapRedactor{secrets: secrets}
}

func (r *pollTrapRedactor) active() bool {
	return r != nil && len(r.secrets) > 0
}

func (r *pollTrapRedactor) redactText(text string) string {
	if !r.active() || text == "" {
		return text
	}
	for _, secret := range r.secrets {
		if len(secret) < pollTrapRedactMinLength {
			continue
		}
		text = strings.ReplaceAll(text, secret, pollTrapRedactedValue)
	}
	return text
}

// redactValue scrubs every string leaf of a typed value while preserving its exact type, so
// `output` stays decodable by the RunActor and `after.<host>.<step>.output` keeps its shape.
func (r *pollTrapRedactor) redactValue(val cty.Value) cty.Value {
	if !r.active() || val == cty.NilVal || val.IsNull() || !val.IsKnown() {
		return val
	}
	transformed, err := cty.Transform(val, func(_ cty.Path, v cty.Value) (cty.Value, error) {
		if v == cty.NilVal || v.IsNull() || !v.IsKnown() || !v.Type().Equals(cty.String) {
			return v, nil
		}
		redacted := r.redactText(v.AsString())
		if redacted == v.AsString() {
			return v, nil
		}
		return cty.StringVal(redacted), nil
	})
	if err != nil {
		return val
	}
	return transformed
}

func (r *pollTrapRedactor) redactError(err error) error {
	if err == nil || !r.active() {
		return err
	}
	text := r.redactText(err.Error())
	if text == err.Error() {
		return err
	}
	return &pollTrapRedactedError{cause: err, text: text}
}

// pollTrapRedactedError reports scrubbed text while keeping errors.Is/errors.As working on the
// wrapped cause.
type pollTrapRedactedError struct {
	cause error
	text  string
}

func (e *pollTrapRedactedError) Error() string { return e.text }

func (e *pollTrapRedactedError) Unwrap() error { return e.cause }

// redactPollTrapDetails scrubs the decision-card details map so a tool- or API-derived value
// can never carry a resolved credential to the RunActor.
func redactPollTrapDetails(redactor *pollTrapRedactor, details map[string]string) map[string]string {
	if len(details) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(details))
	for key, value := range details {
		cloned[key] = redactor.redactText(value)
	}
	return cloned
}

// pollTrapSecretValues resolves every environment value this poll may hand to the probe tool or
// the GitHub client. It only reads reference names carried by the request; values never leave
// the daemon process.
func (d *WorkerDaemon) pollTrapSecretValues(req PollTrapRequest) []string {
	refs := make([]string, 0, len(req.EnvRefs)+2*len(req.SourceCredentials))
	for _, source := range req.EnvRefs {
		refs = append(refs, source)
	}
	for _, credential := range req.SourceCredentials {
		if credential.TokenRef != nil {
			refs = append(refs, *credential.TokenRef)
		}
		if credential.SSHKeyRef != nil {
			refs = append(refs, *credential.SSHKeyRef)
		}
	}
	if len(refs) == 0 {
		return nil
	}
	slices.Sort(refs)
	lookup := d.actionLookupEnv()
	values := make([]string, 0, len(refs))
	for _, ref := range refs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		if value, ok := lookup(ref); ok && value != "" {
			values = append(values, value)
		}
	}
	// Longest first so a value containing another value is redacted as a whole.
	slices.SortStableFunc(values, func(a, b string) int { return len(b) - len(a) })
	return slices.Compact(values)
}

// PollTrap runs exactly one poll attempt of a polling trap after step. It never allocates a
// worker slot, never touches the active-task bookkeeping and never persists run state: any
// validation or poll failure returns an error so the RunActor keeps the step ARMED and treats
// the call as retryable transport instead of observing a fabricated WAITING.
//
// No resolved environment value may cross this endpoint: the text and typed values of the
// response and every returned error are scrubbed with the values resolved for this poll.
func (d *WorkerDaemon) PollTrap(ctx context.Context, req PollTrapRequest) (PollTrapResponse, error) {
	redactor := newPollTrapRedactor(d.pollTrapSecretValues(req))
	resp, err := d.pollTrapOnce(ctx, req, redactor)
	if err != nil {
		return PollTrapResponse{}, redactor.redactError(err)
	}
	return resp, nil
}

func (d *WorkerDaemon) pollTrapOnce(ctx context.Context, req PollTrapRequest, redactor *pollTrapRedactor) (PollTrapResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	pid, err := d.validatePollTrapRequest(req)
	if err != nil {
		return PollTrapResponse{}, err
	}
	execEnv := d.buildPollTrapExecutionEnv(ctx, req)
	if d.opts.TrapPoller == nil {
		return PollTrapResponse{}, errors.New("daemon: trap poller is not configured")
	}
	res, err := d.opts.TrapPoller.PollTrap(ctx, req, execEnv)
	if err != nil {
		return PollTrapResponse{}, err
	}
	return encodePollTrapResponse(pid, req, res, redactor)
}

func (d *WorkerDaemon) validatePollTrapRequest(req PollTrapRequest) (string, error) {
	if strings.TrimSpace(req.RunID) == "" {
		return "", errors.New("daemon: poll_trap requires run_id")
	}

	d.mu.Lock()
	pid := d.processID
	d.mu.Unlock()
	if expected := strings.TrimSpace(req.ProcessID); expected != "" && expected != pid {
		return "", fmt.Errorf("daemon: poll_trap process_id mismatch: expected %q, active %q", expected, pid)
	}

	if strings.TrimSpace(req.Address) == "" || strings.TrimSpace(req.TrapName) == "" {
		return "", errors.New("daemon: poll_trap requires address and trap_name")
	}

	switch req.TrapType {
	case trapTypeProbe:
		if strings.TrimSpace(req.ToolID) == "" || strings.TrimSpace(req.Tool.ID) == "" || strings.TrimSpace(req.SandboxAddress) == "" {
			return "", errors.New("daemon: poll_trap probe requires tool and sandbox")
		}
		if !d.hostSandboxAllowed() && req.Sandbox.Runtime == sandboxspec.HostRuntime {
			return "", fmt.Errorf(
				"daemon: trap %q with sandbox %q requires \"sofa worker --allow-host-sandbox\" (or single-node \"sofa server --dev\" mode)",
				req.Address, req.SandboxAddress,
			)
		}
	case trapTypeGitHubPR:
		if !positivePRNumber(req.PRNumber) {
			return "", errors.New("daemon: poll_trap github_pr requires a positive pr_number")
		}
	default:
		return "", fmt.Errorf("daemon: unsupported trap type %q for poll_trap", req.TrapType)
	}
	return pid, nil
}

func (d *WorkerDaemon) buildPollTrapExecutionEnv(ctx context.Context, req PollTrapRequest) ExecutionEnv {
	devices := d.resolveOneShotDevices(ctx, req.RunID, req.HostNodeAddr, req.Epoch, req.AllocatedDevices)
	return ExecutionEnv{
		RunID:         req.RunID,
		NodeAddr:      req.HostNodeAddr,
		Epoch:         req.Epoch,
		GitAdapter:    d.opts.GitAdapter,
		SandboxEngine: d.opts.SandboxEngine,
		HostEngineFor: func([]sandboxspec.AllocatedDevice) *sandboxruntime.HostEngine {
			return d.actionHostEngine(devices)
		},
		ContainerFor: func([]sandboxspec.AllocatedDevice) ContainerRunner {
			return d.actionContainerRunner(devices)
		},
		LookupEnv:         d.actionLookupEnv(),
		AllowHost:         d.hostSandboxAllowed(),
		GitHubAPIBase:     d.opts.ActionGitHubAPIBase,
		HTTPClient:        d.opts.ActionHTTPClient,
		RegisterProtected: d.opts.ActionRegisterProtected,
	}
}

func encodePollTrapResponse(pid string, req PollTrapRequest, res PollTrapResult, redactor *pollTrapRedactor) (PollTrapResponse, error) {
	output, err := EncodeActionWireValue(redactor.redactValue(res.Output))
	if err != nil {
		return PollTrapResponse{}, fmt.Errorf("daemon: poll_trap encode output: %w", err)
	}
	return PollTrapResponse{
		ProcessID:        pid,
		RunID:            req.RunID,
		HostNodeAddr:     req.HostNodeAddr,
		Epoch:            req.Epoch,
		StepIndex:        req.StepIndex,
		Accepted:         true,
		State:            res.State,
		Output:           output,
		Summary:          redactor.redactText(res.Summary),
		ReworkName:       redactor.redactText(res.ReworkName),
		ReworkOn:         redactor.redactText(res.ReworkOn),
		LastObserved:     redactor.redactText(res.LastObserved),
		Details:          redactPollTrapDetails(redactor, res.Details),
		UpdatedURL:       redactor.redactText(res.UpdatedURL),
		UpdatedBranch:    redactor.redactText(res.UpdatedBranch),
		UpdatedSHA:       redactor.redactText(res.UpdatedSHA),
		ExpectedHeadSHA:  req.ExpectedHeadSHA,
		ArmedAtUnixNano:  req.ArmedAtUnixNano,
		PolledAtUnixNano: res.PolledAtUnixNano,
	}, nil
}

// positivePRNumber reports whether value is a known positive whole number.
func positivePRNumber(value ActionWireValue) bool {
	if value.IsEmpty() {
		return false
	}
	decoded, err := value.Decode()
	if err != nil {
		return false
	}
	if decoded == cty.NilVal {
		return false
	}
	unmarked, _ := decoded.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.Number) {
		return false
	}
	number := unmarked.AsBigFloat()
	if !number.IsInt() || number.Sign() <= 0 {
		return false
	}
	whole, _ := number.Int(nil)
	if !whole.IsInt64() {
		return false
	}
	toInt := whole.Int64()
	return toInt > 0 && int64(int(toInt)) == toInt
}

func (d *WorkerDaemon) handlePollTrapInvocation(ctx context.Context, in *common.InvocationEvent) (*common.Content, error) {
	if in == nil || len(in.Data) == 0 {
		return nil, errors.New("daemon: poll_trap request is required")
	}
	var req PollTrapRequest
	if err := json.Unmarshal(in.Data, &req); err != nil {
		return nil, fmt.Errorf("daemon: decode poll_trap request: %w", err)
	}
	resp, err := d.PollTrap(ctx, req)
	if err != nil {
		return nil, err
	}
	return marshalInvocationContent(resp)
}
