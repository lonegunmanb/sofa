package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/go-hclog"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	mcppkg "github.com/lonegunmanb/sofa/nib/mcp"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
)

// DefaultMaxGatekeeperReworks bounds deterministic gatekeeper rework loops when not overridden.
const DefaultMaxGatekeeperReworks = workerspec.DefaultMaxGatekeeperReworks

// DefaultMaxArtifactReworks bounds post-freeze artifact validation rework loops.
const DefaultMaxArtifactReworks = 3

// ContainerQCReprosDir is the in-container QC repros directory for sofa container sessions.
const ContainerQCReprosDir = "/.sofa/qc-repros"

// ContainerDualRootQCReprosDir is the canonical in-container QC repros directory inside the
// writable dual-root mount for sofa container sessions.
const ContainerDualRootQCReprosDir = "/.sofa/rw/qc-repros"

// QCReprosEnvVar advertises the QC repros directory to harness plugins.
const QCReprosEnvVar = "SOFA_QC_REPROS_DIR"

// SessionLaunchRequest describes the container and plugin parameters for launching a Work or QC session.
type SessionLaunchRequest struct {
	Phase        string
	Sandbox      sandboxspec.SandboxConfig
	Harness      harnessspec.HarnessConfig
	MountLayout  sandboxruntime.SessionMountLayout
	GoTools      []plan.ToolSpec
	Platform     harnessinstaller.Platform
	ResolveOpts  harnessinstaller.ResolveOptions
	StartTimeout time.Duration
	// PluginLogger and PluginStderr receive harness plugin diagnostics for this session. Both are
	// optional; nil values keep go-plugin's silent defaults.
	PluginLogger hclog.Logger
	PluginStderr io.Writer
	// NestingStorageVolume names the runtime-native volume that persists nested images across
	// Work rework rounds. It is always empty for Gatekeeper and read-only QC sessions.
	NestingStorageVolume string
	// NodeContainer, when non-nil, makes the launcher exec the role entrypoint into the shared
	// per-epoch node container instead of starting a per-session container (slice 057).
	NodeContainer *NodeContainerTarget
}

// NodeContainerTarget identifies the single long-lived node container of one (node, epoch)
// execution. Work, Gatekeeper and QC sessions all exec into it, so the epoch toolchain cache is
// shared across rework rounds instead of being rebuilt in every round.
type NodeContainerTarget struct {
	// ContainerName is the runtime container name; it is never removed by a session launcher.
	ContainerName string
	// HostOS selects unix-socket (linux) or loopback TCP (darwin/windows) plugin transport.
	HostOS string
	// RuntimeBin is the container runtime binary used for `exec`.
	RuntimeBin string
	// PluginSocketDir is the host directory of the cross-round plugin socket directory (Linux).
	PluginSocketDir string
	// HostPluginPort is the published loopback plugin port (non-Linux hosts).
	HostPluginPort int
	// UseTCPPlugin forces the loopback TCP plugin transport on a Linux host, which an isolated
	// kernel (Kata MicroVM, gVisor Sentry) requires because it cannot forward host AF_UNIX.
	UseTCPPlugin bool
	// ExtraHostPluginPorts maps each extra container plugin port (19501/19502) to the host port the
	// runtime published for it. It is only populated for hosts that publish plugin ports.
	ExtraHostPluginPorts map[int]int
	// HarnessMountByRole maps each node role to the deduplicated read-only harness mount
	// directory inside the shared node container (for example /.sofa/harness/h0). It is
	// populated for the dual-root node container layout.
	HarnessMountByRole map[string]string
	// ContainerPluginDir is the in-container directory holding the per-round plugin unix
	// socket. The dual-root node container sets it to /.sofa/rw/plugin, while the legacy
	// layout sets it to /.sofa/plugin.
	ContainerPluginDir string
	// DualRoot reports whether this target is a shared dual security-domain node container.
	// Its QC repros directory is already inside the writable /.sofa/rw mount, so sessions must
	// address it canonically instead of adding a separate /.sofa/qc-repros bind.
	DualRoot bool
}

// Role reports the harness role the container path belongs to: "work" for Work and Work
// negotiation sessions, "qc" for read-only QC and QC negotiation sessions, and "expert1"/"expert2"
// for the read-only expert reviews of duo_review arbitration.
func (t *NodeContainerTarget) Role(phase string) string {
	switch {
	case strings.HasPrefix(phase, NodeExpert1Role):
		return NodeExpert1Role
	case strings.HasPrefix(phase, NodeExpert2Role):
		return NodeExpert2Role
	case strings.HasPrefix(phase, "qc"):
		return NodeQCRole
	default:
		return NodeWorkRole
	}
}

// HarnessDirForRole returns the in-container directory where the harness of one node role is
// mounted. Minimal test constructions that do not populate HarnessMountByRole fall back to the
// legacy per-role directory so existing launchers keep working.
func (t *NodeContainerTarget) HarnessDirForRole(role string) string {
	role = strings.TrimSpace(role)
	if t != nil && t.HarnessMountByRole != nil {
		if dir := strings.TrimSpace(t.HarnessMountByRole[role]); dir != "" {
			return path.Clean(strings.ReplaceAll(dir, `\`, "/"))
		}
	}
	return path.Join("/", sandboxruntime.ContainerHarnessDir, role)
}

// SessionHandle represents an active launched harness plugin session container.
type SessionHandle interface {
	Opener() harnessruntime.Opener
	ContainerID() string
	Close() error
}

// SessionLauncher abstracts launching an isolated Work or QC harness session container.
type SessionLauncher interface {
	Launch(ctx context.Context, req SessionLaunchRequest) (SessionHandle, error)
}

// ContainerSessionLauncher is the default Stage 2 SessionLauncher using installer.Prepare,
// toolruntime.Compiler, toolruntime.StageToolsDir, and harnessruntime.NewContainerOpener.
type ContainerSessionLauncher struct {
	Installer    *harnessinstaller.Installer
	Compiler     *toolruntime.Compiler
	ToolCacheDir string
	StartTimeout time.Duration
}

type containerSessionHandle struct {
	opener *harnessruntime.GRPCClientOpener
}

func (h *containerSessionHandle) Opener() harnessruntime.Opener { return h.opener }
func (h *containerSessionHandle) ContainerID() string {
	if h.opener == nil {
		return ""
	}
	return h.opener.ContainerID()
}
func (h *containerSessionHandle) Close() error {
	if h.opener == nil {
		return nil
	}
	return h.opener.Close()
}

// newContainerOpener is the harness runtime opener factory. Tests substitute it to observe the
// OpenerOptions ContainerSessionLauncher builds without starting a container runtime.
var newContainerOpener = harnessruntime.NewContainerOpener

// newExecContainerOpener is the exec-based opener factory used for the shared node container.
// Tests substitute it to observe the ExecRunnerSpec without starting a container runtime.
var newExecContainerOpener = harnessruntime.NewExecContainerOpener

// newHostSubprocessOpener is the host plugin opener factory. Tests substitute it to observe the
// env the host launcher hands to the plugin subprocess without starting one.
var newHostSubprocessOpener = harnessruntime.NewHostSubprocessOpener

// sessionMountLayoutFor assembles the container mount layout for a launch request. The launcher owns
// the derived fields (sandbox, harness dir, entrypoint, agent-session marker); everything else is
// caller-supplied. NestingStorageVolume is forwarded so 043's sidecar path receives the
// caller-owned work image store unchanged.
func sessionMountLayoutFor(req SessionLaunchRequest, prepared harnessinstaller.PreparedPlugin) sandboxruntime.SessionMountLayout {
	layout := req.MountLayout
	layout.Sandbox = req.Sandbox
	layout.HarnessDir = prepared.HostDir
	layout.Entrypoint = prepared.ContainerPath
	layout.ForAgentSession = true
	layout.NestingStorageVolume = req.NestingStorageVolume
	if req.NodeContainer != nil {
		// The shared node container mounts one harness tree per role (or one deduplicated slot per
		// distinct host directory), so the entrypoint moves under that role's harness mount and no
		// per-session harness mount is created.
		role := req.NodeContainer.Role(req.Phase)
		layout.Entrypoint = NodeHarnessEntrypoint(req.NodeContainer.HarnessDirForRole(role), prepared.ContainerPath)
	}
	return layout
}

// execContainerWorkingDir reports the optional in-container working directory of an exec launch.
// The legacy per-session layouts address `/workspace` relatively (WorkingDir "."), and the shared
// node container already runs in /workspace, so a relative spec adds no `-w` flag.
func execContainerWorkingDir(layout sandboxruntime.SessionMountLayout) string {
	workDir := strings.TrimSpace(layout.WorkingDir)
	if workDir == "" || workDir == "." {
		return ""
	}
	return workDir
}

// NodeHarnessEntrypoint maps a prepared harness container path to the executable under a
// specific in-container harness directory (legacy role tree or deduplicated dual-root slot).
func NodeHarnessEntrypoint(harnessDir, containerPath string) string {
	base := path.Base(strings.TrimSpace(containerPath))
	if base == "" || base == "." || base == "/" {
		base = "harness"
	}
	return path.Join(harnessDir, base)
}

// Launch prepares the harness plugin, compiles any go_tools, and starts the container opener.
func (l *ContainerSessionLauncher) Launch(ctx context.Context, req SessionLaunchRequest) (SessionHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	inst := l.Installer
	if inst == nil {
		inst = harnessinstaller.NewInstaller()
	}
	prepared, err := prepareHarnessPlugin(ctx, inst, req.Harness, req.Platform, req.ResolveOpts)
	if err != nil {
		return nil, fmt.Errorf("prepare harness %q: %w", req.Harness.Name, err)
	}

	layout := sessionMountLayoutFor(req, prepared)
	if err := l.prepareLaunchTools(ctx, req, &layout); err != nil {
		return nil, err
	}

	timeout := req.StartTimeout
	if timeout <= 0 {
		timeout = l.StartTimeout
	}
	if req.NodeContainer != nil {
		return openNodeContainerLauncher(req, layout, timeout)
	}
	return openContainerLauncher(req, layout, timeout)
}

func (l *ContainerSessionLauncher) prepareLaunchTools(ctx context.Context, req SessionLaunchRequest, layout *sandboxruntime.SessionMountLayout) error {
	if len(req.GoTools) == 0 {
		layout.ToolsDir = ""
		return nil
	}
	comp := l.Compiler
	if comp == nil {
		comp = toolruntime.NewCompiler(toolruntime.CompilerOptions{
			CacheDir:   l.ToolCacheDir,
			TargetOS:   req.Platform.OS,
			TargetArch: req.Platform.Arch,
		})
	}
	compiled := make([]toolruntime.CompiledTool, 0, len(req.GoTools))
	for _, toolSpec := range req.GoTools {
		ct, err := comp.Compile(ctx, toolSpec.RuntimeDTO())
		if err != nil {
			return fmt.Errorf("compile go_tool %q: %w", toolSpec.ID, err)
		}
		compiled = append(compiled, ct)
	}
	if err := toolruntime.StageToolsDir(ctx, layout.ToolsDir, compiled); err != nil {
		return fmt.Errorf("stage tools dir: %w", err)
	}
	return nil
}

func openNodeContainerLauncher(req SessionLaunchRequest, layout sandboxruntime.SessionMountLayout, timeout time.Duration) (SessionHandle, error) {
	// Slice 057: exec the role entrypoint into the shared node container. The container owns the
	// mounts, so no per-session container is started and the plugin address is translated back
	// from the container socket/TCP namespace.
	// A caller that forwards sandbox.runtime verbatim must not turn the virtual runtime name
	// ("katacontainer") into a container CLI binary.
	rawBin := strings.TrimSpace(req.NodeContainer.RuntimeBin)
	if strings.EqualFold(rawBin, strings.TrimSpace(req.Sandbox.Runtime)) {
		rawBin = ""
	}
	backend, err := sandboxruntime.ResolveSandboxBackend(req.Sandbox, rawBin)
	if err != nil {
		return nil, err
	}
	runtimeBin := backend.CLIBin
	// Each role listens on its own container port, so work/qc and both experts can run at the
	// same time without colliding on 19500.
	containerPort, roleHostPort, _ := req.NodeContainer.PluginPortForRole(req.NodeContainer.Role(req.Phase))
	opener, err := newExecContainerOpener(harnessruntime.ExecRunnerSpec{
		RuntimeBin:          runtimeBin,
		HostOS:              req.NodeContainer.HostOS,
		ContainerName:       req.NodeContainer.ContainerName,
		Entrypoint:          layout.Entrypoint,
		WorkingDir:          execContainerWorkingDir(layout),
		PluginSocketDir:     req.NodeContainer.PluginSocketDir,
		ContainerPluginDir:  req.NodeContainer.ContainerPluginDir,
		HostPluginPort:      roleHostPort,
		ContainerPluginPort: containerPort,
		UseTCPPlugin:        req.NodeContainer.UseTCPPlugin || backend.IsolatedKernel,
	}, harnessruntime.OpenerOptions{
		Logger:       req.PluginLogger,
		SyncStderr:   req.PluginStderr,
		RuntimeBin:   runtimeBin,
		StartTimeout: timeout,
	})
	if err != nil {
		return nil, fmt.Errorf("open node container harness %q: %w", req.Harness.Name, err)
	}
	return &containerSessionHandle{opener: opener}, nil
}

func openContainerLauncher(req SessionLaunchRequest, layout sandboxruntime.SessionMountLayout, timeout time.Duration) (SessionHandle, error) {
	backend, err := sandboxruntime.ResolveSandboxBackend(req.Sandbox, "")
	if err != nil {
		return nil, err
	}
	opener, err := newContainerOpener(layout, harnessruntime.OpenerOptions{
		Logger:       req.PluginLogger,
		SyncStderr:   req.PluginStderr,
		RuntimeBin:   backend.CLIBin,
		StartTimeout: timeout,
	})
	if err != nil {
		return nil, fmt.Errorf("open container harness %q: %w", req.Harness.Name, err)
	}
	return &containerSessionHandle{opener: opener}, nil
}

// NodeExecutionRequest provides all planned inputs and resolved dependencies for running one worker node.
type NodeExecutionRequest struct {
	RunID    string
	NodeAddr string
	Epoch    uint64
	RepoURL  string
	// BasedSource carries the resolved upstream ref (ResolvedUpstream.Ref); the legacy HCL attribute was removed in 045.
	BasedSource string
	BaseSHA     string
	Auth        git.AuthConfig

	Worker workerspec.Config
	// GrantedWritablePaths carries the node's accumulated temporary writable_paths grants (Issue #167).
	GrantedWritablePaths []string
	SystemPrompt         string
	Prompt               string
	QCPrompt             string

	Sandboxes      map[string]sandboxspec.SandboxConfig
	Harnesses      map[string]harnessspec.HarnessConfig
	ModelProviders map[string]provider.Config
	MCPServers     []mcppkg.Config
	MCPResources   []toolruntime.MCPResourceSpec
	Tools          map[string]plan.ToolSpec
	ToolEnvs       map[string]ExternalToolEnvConfig
	Imports        []artifact.ImportRequest

	BundleDir             string
	TempRoot              string
	HostOS                string
	TargetPlatform        *harnessinstaller.Platform
	PluginResolveOpts     harnessinstaller.ResolveOptions
	LookupEnv             func(string) (string, bool)
	MaxGatekeeperReworks  int
	MaxArtifactReworks    int
	StallTimeout          time.Duration
	WatchdogCheckInterval time.Duration
	Sleep                 func(ctx context.Context, d time.Duration) error
	Jitter                func(d time.Duration) time.Duration
	OnEvent               func(harnessruntime.Event)

	// NodeContainer is resolved by Run itself once the epoch workspace is prepared: it describes the
	// single long-lived container Work, Gatekeeper and QC exec into. It is nil for host-runtime
	// sandboxes and must never be set by callers.
	NodeContainer *NodeContainerTarget

	// AllocatedDevices are the concrete devices the control plane leased to this execution. They are
	// forwarded verbatim to the sandbox boundaries; empty keeps the unconstrained behaviour.
	AllocatedDevices []sandboxspec.AllocatedDevice

	// ArbitrationDirective carries the human ruling for a paused duo_review arbitration, so the next
	// epoch can approve e2, adopt an expert plan, or rework with the human clarification.
	ArbitrationDirective *ArbitrationResumeDirective
	// ArbitrationCompleted marks that the single duo_review arbitration already ran for this node.
	ArbitrationCompleted bool
	// PreviousBaselineCheckpoints is the read-only baseline a rework replaced. It is never resumed
	// automatically; the runner extracts the newest restorable candidate into a read-only reference.
	PreviousBaselineCheckpoints []checkpoint.CheckpointRecord
	// PreviousEpochReference is filled by Run after extraction so every Work session can mount the
	// read-only previous-baseline protocol tools. It is nil when no candidate could be restored.
	PreviousEpochReference *session.PreviousEpochReference
	// RequiredCheckpointSeq pins the sequence nib assigned for resume. When non-zero, recovery
	// must restore that exact verified checkpoint instead of falling back to a fresh workspace.
	RequiredCheckpointSeq uint64
	// ResumeCheckpointSeq/Digest/BlobKey carry a failed node's latest persisted checkpoint when
	// the resumed nib task generation has no checkpoint of its own yet.
	ResumeCheckpointSeq     uint64
	ResumeCheckpointDigest  string
	ResumeCheckpointBlobKey string
	// ResumeInheritedCheckpoint is true only when this attempt restores the pre-resume checkpoint
	// inherited from the previous generation. Replacement workers restoring a checkpoint produced
	// natively in the current generation must preserve its QC accounting.
	ResumeInheritedCheckpoint bool
	// ResetQCRounds resets the QC round counter and ledger on a resumed failed node.
	ResetQCRounds bool
	// QCRoundBudget, when > 0, overrides the configured max QC rounds for this attempt.
	QCRoundBudget int
	// ResumeGuidance is an operator message queued for the resumed worker's first turn.
	ResumeGuidance string
	// ResumeGuidanceID/Source preserve the stable identity and provenance shared with the board row.
	ResumeGuidanceID     string
	ResumeGuidanceSource session.CallerSource
	// ResumeConversation/NextTimelineSeq carry prior board context into the resumed generation.
	ResumeConversation    []session.ConversationEntry
	ResumeNextTimelineSeq uint64
	// ResumeConsumedQCRound preserves the consumed round count when reset_qc_rounds=false.
	ResumeConsumedQCRound int

	// PauseRequested is the pull-based cooperative-pause signal handed to the Work session. It is nil
	// when the controller has no pause channel, and it is never serialized because functions cannot be.
	PauseRequested func() bool `json:"-"`

	// LiveSessions, when non-nil, receives the live Work and QC harness session records of this
	// execution so a read-only sidecar ask can natively fork them. duo_review expert sessions are
	// never registered.
	LiveSessions *LiveSessionRegistry
}

// WorkerRunnerDeps injects external boundaries into WorkerRunner.
type WorkerRunnerDeps struct {
	ControlPlane    NodeControlPlane
	GitAdapter      git.Adapter
	BlobStore       blob.Store
	ArtifactSvc     *artifact.Service
	SandboxEngine   sandboxruntime.Engine
	SessionLauncher SessionLauncher
	ToolExecFactory func(containerID string) toolruntime.ContainerExecFunc
	ReviseTriage    ReviseTriageCompleter
	LLMProxy        *ReviseTriageProxyConfig
}

// MergeCandidateRequest configures a single deterministic candidate rebase + gatekeeper merge check.
type MergeCandidateRequest struct {
	RunID         string
	MergeNodeAddr string
	Epoch         uint64
	RepoURL       string
	// BasedSource carries the resolved upstream ref (ResolvedUpstream.Ref); the legacy HCL attribute was removed in 045.
	BasedSource     string
	BaseSHA         string
	CandidateBranch string
	// CandidateCommitSHA is the publication-confirmed / control-plane-approved commit of
	// CandidateBranch. When set, Merge verifies the fetched branch tip equals it before any
	// integration work happens and integrates that exact object.
	CandidateCommitSHA string
	// Strategy selects the integration strategy (rebase, merge, squash); empty normalizes to rebase.
	Strategy    string
	Auth        git.AuthConfig
	Sandbox     sandboxspec.SandboxConfig
	Gatekeepers []workerspec.GatekeeperConfig
	GitAdapter  git.Adapter
	Ledger      *git.Ledger
	// AttemptScope, when set, derives the physical g{generation}-a{attempt}
	// target branch before ownership registration so the ledger pins the exact
	// branch that will be created and pushed.
	AttemptScope  *attemptScope
	SandboxEngine sandboxruntime.Engine
	BundleDir     string
	ImportsDir    string
	HostOS        string
	TempRoot      string
	// AllocatedDevices carries the accelerator devices leased for this merge execution so merge
	// gatekeeper containers emit the same per-device CDI flags as the node container (slice 065).
	AllocatedDevices []sandboxspec.AllocatedDevice
	// LookupEnv resolves container_nesting env_refs for the merge sandbox's nesting sidecar.
	LookupEnv func(string) (string, bool)
}

// LocalNodeControlPlaneOptions configures a Stage 2 LocalNodeControlPlane.
type LocalNodeControlPlaneOptions struct {
	StateStore          *checkpoint.LocalNodeStateStore
	InitialEpoch        uint64
	CheckpointStatePath string
	Ledger              *git.Ledger
	OwnerNode           string
	StatePath           string
}

type registeredWorkBranchEntry struct {
	RepoURL string `json:"repo_url"`
	Branch  string `json:"branch"`
	BaseSHA string `json:"base_sha"`
	Epoch   uint64 `json:"epoch"`
}

type persistedControlPlaneState struct {
	Interjections          []session.HumanInterjection          `json:"interjections,omitempty"`
	QCLedgerSnapshot       []byte                               `json:"qc_ledger_snapshot,omitempty"`
	RegisteredWorkBranches map[string]registeredWorkBranchEntry `json:"registered_work_branches,omitempty"`
	Conversation           []session.ConversationEntry          `json:"conversation,omitempty"`
	NextTimelineSeq        uint64                               `json:"next_timeline_seq,omitempty"`
	PendingUnrepliedCount  int                                  `json:"pending_unreplied_count,omitempty"`
	// InterjectionDelivered is the per-role consumption ledger that keeps a `both` interjection
	// deliverable to the QC session after the Worker session already consumed it.
	InterjectionDelivered map[string][]string `json:"interjection_delivered,omitempty"`
	// CheckpointTimelineSeqs maps a checkpoint Seq to the TimelineSeq it occupies, so standalone
	// recovery interleaves checkpoints with board messages exactly like the Dapr actor.
	CheckpointTimelineSeqs map[uint64]uint64 `json:"checkpoint_timeline_seqs,omitempty"`
	// MigrationStartSHA/Epoch record the atomic first-writer-wins baseline migration start so a
	// restarted standalone control plane reads the same immutable R1 the original bind produced.
	MigrationStartSHA   string `json:"migration_start_sha,omitempty"`
	MigrationStartEpoch uint64 `json:"migration_start_epoch,omitempty"`
}

// ResumeBoardState carries the prior node board conversation and timeline watermark into a
// freshly bootstrapped resumed worker generation.
type ResumeBoardState struct {
	Conversation    []session.ConversationEntry
	NextTimelineSeq uint64
}

// LocalNodeControlPlane is a thread-safe in-memory and optional JSON-backed Stage 2 NodeControlPlane
// wrapping checkpoint.LocalNodeStateStore with strict epoch fencing.
type LocalNodeControlPlane struct {
	*checkpoint.LocalNodeStateStore

	mu                     sync.RWMutex
	ledger                 *git.Ledger
	ownerNode              string
	statePath              string
	interjections          []session.HumanInterjection
	qcLedgerSnapshot       []byte
	registeredWorkBranches map[string]registeredWorkBranchEntry
	conversation           []session.ConversationEntry
	nextTimelineSeq        uint64
	pendingUnrepliedCount  int
	interjectionDelivered  map[string][]string
	checkpointTimelineSeqs map[uint64]uint64
	migrationStartSHA      string
	migrationStartEpoch    uint64
	epochCond              *sync.Cond
	activeCheckpointBegins int
	activeMigrationBinds   int
}

var _ NodeControlPlane = (*LocalNodeControlPlane)(nil)

// NewLocalNodeControlPlane constructs a LocalNodeControlPlane wrapping LocalNodeStateStore.
func NewLocalNodeControlPlane(opts LocalNodeControlPlaneOptions) (*LocalNodeControlPlane, error) {
	store := opts.StateStore
	if store == nil {
		var err error
		store, err = checkpoint.NewLocalNodeStateStore(checkpoint.LocalNodeStateStoreOptions{
			InitialEpoch: opts.InitialEpoch,
			Ledger:       opts.Ledger,
			OwnerNode:    opts.OwnerNode,
			StatePath:    opts.CheckpointStatePath,
		})
		if err != nil {
			return nil, err
		}
	}
	if opts.Ledger != nil && strings.TrimSpace(opts.OwnerNode) == "" {
		return nil, errors.New("owner_node is required when ledger is configured")
	}

	cp := &LocalNodeControlPlane{
		LocalNodeStateStore:    store,
		ledger:                 opts.Ledger,
		ownerNode:              strings.TrimSpace(opts.OwnerNode),
		statePath:              strings.TrimSpace(opts.StatePath),
		registeredWorkBranches: make(map[string]registeredWorkBranchEntry),
		interjectionDelivered:  make(map[string][]string),
	}
	cp.epochCond = sync.NewCond(&cp.mu)

	if cp.statePath != "" {
		absPath, err := filepath.Abs(cp.statePath)
		if err != nil {
			return nil, fmt.Errorf("resolve control-plane state path %q: %w", cp.statePath, err)
		}
		cp.statePath = filepath.Clean(absPath)
		if err := os.MkdirAll(filepath.Dir(cp.statePath), 0o700); err != nil {
			return nil, fmt.Errorf("create control-plane state directory: %w", err)
		}
		data, err := os.ReadFile(cp.statePath)
		if err == nil {
			var loaded persistedControlPlaneState
			if uerr := json.Unmarshal(data, &loaded); uerr != nil {
				return nil, fmt.Errorf("decode control-plane state %q: %w", cp.statePath, uerr)
			}
			cp.interjections = append([]session.HumanInterjection(nil), loaded.Interjections...)
			cp.qcLedgerSnapshot = append([]byte(nil), loaded.QCLedgerSnapshot...)
			cp.conversation = append([]session.ConversationEntry(nil), loaded.Conversation...)
			cp.nextTimelineSeq = loaded.NextTimelineSeq
			cp.pendingUnrepliedCount = loaded.PendingUnrepliedCount
			if loaded.InterjectionDelivered != nil {
				cp.interjectionDelivered = loaded.InterjectionDelivered
			}
			if loaded.CheckpointTimelineSeqs != nil {
				cp.checkpointTimelineSeqs = loaded.CheckpointTimelineSeqs
			}
			cp.migrationStartSHA = loaded.MigrationStartSHA
			cp.migrationStartEpoch = loaded.MigrationStartEpoch
			if loaded.RegisteredWorkBranches != nil {
				cp.registeredWorkBranches = loaded.RegisteredWorkBranches
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read control-plane state %q: %w", cp.statePath, err)
		}
	}

	return cp, nil
}

// EnqueueInterjection queues a human interjection for the sessions selected by its Target.
func (c *LocalNodeControlPlane) EnqueueInterjection(item session.HumanInterjection) error {
	target, err := session.NormalizeInterjectionTarget(item.Target)
	if err != nil {
		return err
	}
	item.Target = target
	if strings.TrimSpace(item.ID) == "" {
		item.ID = uuid.NewString()
	}
	workerTargeted := session.InterjectionTargetIncludesRole(target, session.InterjectionTargetWorker)

	c.mu.Lock()
	defer c.mu.Unlock()
	queued := slices.IndexFunc(c.interjections, func(existing session.HumanInterjection) bool {
		return existing.ID == item.ID
	}) >= 0
	if item.Idempotent {
		if queued || session.InterjectionTargetsFullyDelivered(item.Target, c.interjectionDelivered[item.ID]) {
			return nil
		}
	}
	snap := c.snapshotLocked()
	next := append(append([]session.HumanInterjection(nil), c.interjections...), item)
	c.interjections = next
	if !item.Idempotent {
		// A re-queued identity is a fresh delivery obligation, so a stale ledger entry must not make the
		// new record look already consumed.
		delete(c.interjectionDelivered, item.ID)
	}
	// Mirror the message onto the same timeline the Dapr actor keeps, so a message queued on the
	// local path is visible to the prompt composition and counts against the unreplied hard gate.
	// The entry carries the interjection identity and target so a later bootstrap consumes this
	// record instead of delivering the same words a second time, and so a QC-only message is never
	// shown to the Worker. An idempotent replay of an already-seen identity keeps its original entry.
	if !item.Idempotent || (!queued && len(c.interjectionDelivered[item.ID]) == 0) {
		c.appendTimelineEntryWithSourceLocked(session.ConversationKindHumanMessage, item.Message, item.ID, target, workerTargeted, item.Source.Normalize())
	}
	return c.commitLocked(snap, "queued interjection")
}

// DrainInterjections atomically drains and returns queued human interjections for the Worker session.
func (c *LocalNodeControlPlane) DrainInterjections(ctx context.Context) ([]session.HumanInterjection, error) {
	return c.DrainInterjectionsForRole(ctx, session.InterjectionTargetWorker)
}

// DrainInterjectionsForRole drains only the messages addressed to one session role. Delivery is
// tracked per role, so a `both` message stays queued until the other role drains it too.
func (c *LocalNodeControlPlane) DrainInterjectionsForRole(ctx context.Context, role string) ([]session.HumanInterjection, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	normalizedRole, roleErr := normalizeLocalInterjectionRole(role)
	if roleErr != nil {
		return nil, roleErr
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.interjections) == 0 {
		return nil, nil
	}
	snap := c.snapshotLocked()
	remaining := make([]session.HumanInterjection, 0, len(c.interjections))
	drained := make([]session.HumanInterjection, 0, len(c.interjections))
	for _, item := range c.interjections {
		if !session.InterjectionTargetIncludesRole(item.Target, normalizedRole) {
			remaining = append(remaining, item)
			continue
		}
		if slices.Contains(c.interjectionDelivered[item.ID], normalizedRole) {
			// Already handed to this role: never deliver the same words twice.
			if !session.InterjectionTargetsFullyDelivered(item.Target, c.interjectionDelivered[item.ID]) {
				remaining = append(remaining, item)
			}
			continue
		}
		c.interjectionDelivered[item.ID] = append(c.interjectionDelivered[item.ID], normalizedRole)
		drained = append(drained, item)
		if !session.InterjectionTargetsFullyDelivered(item.Target, c.interjectionDelivered[item.ID]) {
			remaining = append(remaining, item)
		}
	}
	if len(drained) == 0 {
		return nil, nil
	}
	c.interjections = remaining
	if err := c.persistLocked(); err != nil {
		// Nothing was handed to the caller, so the queue and the ledger must survive the failed write.
		c.restoreLocked(snap)
		return nil, err
	}
	return drained, nil
}

// normalizeLocalInterjectionRole maps any session role spelling onto worker or qc. "both" is not a
// session, so it falls back to the Worker; an unknown role is rejected instead of being silently
// delivered to the Worker, which would hand QC-only instructions to the wrong session.
func normalizeLocalInterjectionRole(role string) (string, error) {
	normalized, err := session.NormalizeInterjectionTarget(role)
	if err != nil {
		return "", err
	}
	if normalized == session.InterjectionTargetBoth {
		return session.InterjectionTargetWorker, nil
	}
	return normalized, nil
}

// controlPlaneStateSnapshot captures every field a standalone board write mutates. A write that
// cannot be persisted must be behaviourally a no-op: without the rollback a failed enqueue duplicates
// the record on retry, and a failed agent reply clears the in-memory reply gate even though the reply
// was never committed, so the next phase-boundary refresh would let the node finish with an
// unanswered operator message.
type controlPlaneStateSnapshot struct {
	interjections          []session.HumanInterjection
	conversation           []session.ConversationEntry
	nextTimelineSeq        uint64
	pendingUnrepliedCount  int
	qcLedgerSnapshot       []byte
	registeredWorkBranches map[string]registeredWorkBranchEntry
	interjectionDelivered  map[string][]string
	migrationStartSHA      string
	migrationStartEpoch    uint64
}

// snapshotLocked deep-copies the mutable state so in-place appends cannot corrupt the snapshot.
// Callers must hold c.mu.
func (c *LocalNodeControlPlane) snapshotLocked() controlPlaneStateSnapshot {
	branches := make(map[string]registeredWorkBranchEntry, len(c.registeredWorkBranches))
	for k, v := range c.registeredWorkBranches {
		branches[k] = v
	}
	delivered := make(map[string][]string, len(c.interjectionDelivered))
	for k, v := range c.interjectionDelivered {
		delivered[k] = append([]string(nil), v...)
	}
	return controlPlaneStateSnapshot{
		interjections:          append([]session.HumanInterjection(nil), c.interjections...),
		conversation:           append([]session.ConversationEntry(nil), c.conversation...),
		nextTimelineSeq:        c.nextTimelineSeq,
		pendingUnrepliedCount:  c.pendingUnrepliedCount,
		qcLedgerSnapshot:       append([]byte(nil), c.qcLedgerSnapshot...),
		registeredWorkBranches: branches,
		interjectionDelivered:  delivered,
		migrationStartSHA:      c.migrationStartSHA,
		migrationStartEpoch:    c.migrationStartEpoch,
	}
}

// restoreLocked republishes a snapshot taken before a failed write. Callers must hold c.mu.
func (c *LocalNodeControlPlane) restoreLocked(snap controlPlaneStateSnapshot) {
	c.interjections = snap.interjections
	c.conversation = snap.conversation
	c.nextTimelineSeq = snap.nextTimelineSeq
	c.pendingUnrepliedCount = snap.pendingUnrepliedCount
	c.qcLedgerSnapshot = snap.qcLedgerSnapshot
	c.registeredWorkBranches = snap.registeredWorkBranches
	c.interjectionDelivered = snap.interjectionDelivered
	c.migrationStartSHA = snap.migrationStartSHA
	c.migrationStartEpoch = snap.migrationStartEpoch
}

// commitLocked persists the staged state and rolls the entire mutation back when the write fails, so
// the file and memory can never disagree and a caller can safely retry. Callers must hold c.mu.
func (c *LocalNodeControlPlane) commitLocked(snap controlPlaneStateSnapshot, what string) error {
	if err := c.persistLocked(); err != nil {
		c.restoreLocked(snap)
		return fmt.Errorf("persist %s: %w", what, err)
	}
	return nil
}

// AdvanceEpoch advances the authoritative epoch under the control-plane ownership lock, so an epoch
// advance can never interleave with BootstrapSessionContext's fence-then-drain: the embedded store's
// own mutex only serializes the store, which would let an old execution pass the fence, get preempted,
// and then drain the queue after the authoritative epoch had already moved on.
func (c *LocalNodeControlPlane) AdvanceEpoch(nextEpoch uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waitForEpochAdvanceLocked()
	return c.LocalNodeStateStore.AdvanceEpoch(nextEpoch)
}

// initEpochCondLocked prepares the condition variable used to coordinate in-flight store
// transactions with epoch advance. Callers must hold c.mu.
func (c *LocalNodeControlPlane) initEpochCondLocked() {
	if c.epochCond == nil {
		c.epochCond = sync.NewCond(&c.mu)
	}
}

// waitForEpochAdvanceLocked blocks until no checkpoint begin or migration bind is in flight, so an
// epoch advance can never interleave with a fenced store transition and its timeline publication.
// Callers must hold c.mu.
func (c *LocalNodeControlPlane) waitForEpochAdvanceLocked() {
	c.initEpochCondLocked()
	for c.activeCheckpointBegins > 0 || c.activeMigrationBinds > 0 {
		c.epochCond.Wait()
	}
}

// finishCheckpointBeginLocked releases one checkpoint-begin reservation and wakes epoch waiters.
// Callers must hold c.mu.
func (c *LocalNodeControlPlane) finishCheckpointBeginLocked() {
	c.activeCheckpointBegins--
	if c.epochCond != nil {
		c.epochCond.Broadcast()
	}
}

// finishMigrationBindLocked releases one migration-bind reservation and wakes epoch waiters.
// Callers must hold c.mu.
func (c *LocalNodeControlPlane) finishMigrationBindLocked() {
	c.activeMigrationBinds--
	if c.epochCond != nil {
		c.epochCond.Broadcast()
	}
}

// HasPendingInterjections reports whether one or more operator interjections are still queued for
// the Worker session.
func (c *LocalNodeControlPlane) HasPendingInterjections(ctx context.Context) (bool, error) {
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, item := range c.interjections {
		if !session.InterjectionTargetIncludesRole(item.Target, session.InterjectionTargetWorker) {
			continue
		}
		if slices.Contains(c.interjectionDelivered[item.ID], session.InterjectionTargetWorker) {
			continue
		}
		return true, nil
	}
	return false, nil
}

// SaveQCLedgerSnapshot persists the cross-round QC ledger snapshot under strict epoch fencing.
func (c *LocalNodeControlPlane) SaveQCLedgerSnapshot(ctx context.Context, epoch uint64, snapshot []byte) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if epoch != c.CurrentEpoch() {
		return checkpoint.ErrStaleEpoch
	}
	snap := c.snapshotLocked()
	copied := append([]byte(nil), snapshot...)
	c.qcLedgerSnapshot = copied
	return c.commitLocked(snap, "QC ledger snapshot")
}

// LoadQCLedgerSnapshot returns a defensive copy of the saved QC ledger snapshot, if any.
func (c *LocalNodeControlPlane) LoadQCLedgerSnapshot(ctx context.Context) ([]byte, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.qcLedgerSnapshot) == 0 {
		return nil, nil
	}
	return append([]byte(nil), c.qcLedgerSnapshot...), nil
}

// ImportCheckpoint seeds the wrapped store with a verified prior-generation checkpoint and
// restores the QC ledger snapshot carried by its record for reset_qc_rounds=false resumes.
func (c *LocalNodeControlPlane) ImportCheckpoint(ctx context.Context, rec checkpoint.CheckpointRecord) error {
	if err := c.LocalNodeStateStore.ImportCheckpoint(ctx, rec); err != nil {
		return err
	}
	if len(rec.QCLedgerSnapshot) == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	snap := c.snapshotLocked()
	c.qcLedgerSnapshot = append([]byte(nil), rec.QCLedgerSnapshot...)
	return c.commitLocked(snap, "imported checkpoint QC ledger snapshot")
}

// RestoreResumeBoardState seeds prior board conversation and timeline identity into a fresh
// resumed control plane. Pending interjections are intentionally not restored because prior board
// rows were already delivered to the failed generation; their IDs and provenance remain visible
// as conversation history.
func (c *LocalNodeControlPlane) RestoreResumeBoardState(ctx context.Context, state ResumeBoardState) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	snap := c.snapshotLocked()
	entries := append([]session.ConversationEntry(nil), state.Conversation...)
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].TimelineSeq < entries[j].TimelineSeq
	})
	next := state.NextTimelineSeq
	for _, entry := range entries {
		if entry.TimelineSeq >= next {
			next = entry.TimelineSeq + 1
		}
	}
	if next == 0 {
		next = 1
	}
	c.conversation = mergeResumeConversation(c.conversation, entries)
	if next > c.nextTimelineSeq {
		c.nextTimelineSeq = next
	}
	if err := c.commitLocked(snap, "resumed board history"); err != nil {
		return err
	}
	return nil
}

func mergeResumeConversation(current, restored []session.ConversationEntry) []session.ConversationEntry {
	seen := make(map[string]struct{}, len(current)+len(restored))
	out := make([]session.ConversationEntry, 0, len(current)+len(restored))
	for _, entry := range current {
		if entry.ID != "" {
			seen[entry.ID] = struct{}{}
		}
		out = append(out, entry)
	}
	for _, entry := range restored {
		if entry.ID != "" {
			if _, ok := seen[entry.ID]; ok {
				continue
			}
			seen[entry.ID] = struct{}{}
		}
		out = append(out, entry)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].TimelineSeq < out[j].TimelineSeq })
	return out
}

// RegisterWorkBranch enforces epoch fencing and registers the node's work_branch in git.Ledger.
func (c *LocalNodeControlPlane) RegisterWorkBranch(ctx context.Context, epoch uint64, repoURL, branch, baseSHA string) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if strings.TrimSpace(repoURL) == "" {
		return errors.New("repository url is required")
	}
	cleanBranch, err := git.NormalizeBranchName(branch)
	if err != nil {
		return err
	}
	if !git.IsValidCommitSHA(baseSHA) {
		return fmt.Errorf("%w: %q", git.ErrInvalidBaseSHA, baseSHA)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if epoch != c.CurrentEpoch() {
		return checkpoint.ErrStaleEpoch
	}
	key := git.NormalizeRepoURL(repoURL) + "\x00" + cleanBranch
	if existing, ok := c.registeredWorkBranches[key]; ok {
		if epoch < existing.Epoch {
			return checkpoint.ErrStaleEpoch
		}
		if existing.Epoch == epoch && existing.BaseSHA != baseSHA {
			return fmt.Errorf("work branch %q already registered at epoch %d with base_sha %s (got %s)",
				cleanBranch, epoch, existing.BaseSHA, baseSHA)
		}
	}
	if c.ledger != nil {
		kind := git.KindWorkBranch
		if git.IsCandidateBranch(cleanBranch) {
			kind = git.KindCandidateBranch
		}
		if err := c.ledger.Register(repoURL, cleanBranch, baseSHA, kind, c.ownerNode, epoch); err != nil {
			return err
		}
	}

	nextBranches := make(map[string]registeredWorkBranchEntry, len(c.registeredWorkBranches)+1)
	for k, v := range c.registeredWorkBranches {
		nextBranches[k] = v
	}
	nextBranches[key] = registeredWorkBranchEntry{
		RepoURL: strings.TrimSpace(repoURL),
		Branch:  cleanBranch,
		BaseSHA: baseSHA,
		Epoch:   epoch,
	}
	snap := c.snapshotLocked()
	c.registeredWorkBranches = nextBranches
	return c.commitLocked(snap, "registered work branch")
}

// BindMigrationStart atomically binds the epoch's deterministic migration start in the standalone
// control plane and registers the epoch checkpoint branch with the same base. Repeated binds return
// the first writer's SHA without rewriting state.
func (c *LocalNodeControlPlane) BindMigrationStart(ctx context.Context, epoch uint64, repoURL, branch, baseSHA string) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	if strings.TrimSpace(repoURL) == "" {
		return "", errors.New("repository url is required")
	}
	cleanBranch, err := git.NormalizeBranchName(branch)
	if err != nil {
		return "", err
	}
	if !git.IsValidCommitSHA(baseSHA) {
		return "", fmt.Errorf("%w: %q", git.ErrInvalidBaseSHA, baseSHA)
	}
	baseSHA = strings.ToLower(baseSHA)

	c.mu.Lock()
	c.initEpochCondLocked()
	for c.activeMigrationBinds > 0 {
		c.epochCond.Wait()
	}
	if epoch != c.CurrentEpoch() {
		c.mu.Unlock()
		return "", checkpoint.ErrStaleEpoch
	}
	if c.migrationStartSHA != "" && c.migrationStartEpoch == epoch {
		sha := c.migrationStartSHA
		c.mu.Unlock()
		return sha, nil
	}
	c.activeMigrationBinds++
	c.mu.Unlock()

	// The reservation keeps epoch advance and competing binds behind this store transaction, so
	// the first writer persists and binds its candidate while every later caller returns that SHA.
	err = c.RegisterCheckpointBranch(ctx, epoch, repoURL, cleanBranch, baseSHA)
	if err != nil {
		c.mu.Lock()
		c.finishMigrationBindLocked()
		c.mu.Unlock()
		return "", err
	}
	c.mu.Lock()
	snap := c.snapshotLocked()
	c.migrationStartSHA = baseSHA
	c.migrationStartEpoch = epoch
	commitErr := c.commitLocked(snap, "bound migration start")
	c.finishMigrationBindLocked()
	c.mu.Unlock()
	if commitErr != nil {
		return "", commitErr
	}
	return baseSHA, nil
}

// GetMigrationStart returns the migration start bound to epoch, if any.
func (c *LocalNodeControlPlane) GetMigrationStart(ctx context.Context, epoch uint64) (string, bool, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", false, ctx.Err()
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.migrationStartSHA != "" && c.migrationStartEpoch == epoch {
		return c.migrationStartSHA, true, nil
	}
	return "", false, nil
}

var _ MigrationStartBinder = (*LocalNodeControlPlane)(nil)

// BootstrapSessionContext returns checkpoints, conversation and the drained pending interjections
// in one call so the local (non-Dapr) path has the exact same single-delivery guarantee as the
// remote NodeControlPlane.
func (c *LocalNodeControlPlane) BootstrapSessionContext(ctx context.Context, epoch uint64) (SessionBootstrap, error) {
	if ctx != nil && ctx.Err() != nil {
		return SessionBootstrap{}, ctx.Err()
	}
	// The epoch fence and the queue drain share the ownership lock so an advance can never land
	// between them: a zero or stale epoch is rejected before anything is read, exactly like the Dapr
	// actor's BootstrapSessionContext. A zero epoch is never a valid owner, so it is refused
	// explicitly rather than comparing it against the stored value. The embedded store reads the
	// checkpoint snapshot outside the lock, then the fence is re-validated before the drain so a
	// stale execution is rejected instead of draining the queue after the authoritative epoch has
	// advanced.
	c.mu.Lock()
	current := c.CurrentEpoch()
	if epoch == 0 || epoch != current {
		c.mu.Unlock()
		return SessionBootstrap{}, fmt.Errorf("%w: bootstrap for epoch %d, node is at %d",
			checkpoint.ErrStaleEpoch, epoch, current)
	}
	c.mu.Unlock()
	checkpointsOut, err := c.LocalNodeStateStore.ListCheckpoints(ctx)
	if err != nil {
		return SessionBootstrap{}, err
	}
	c.mu.Lock()
	// Defence in depth: the ownership lock stops an epoch advance from interleaving with the drain,
	// but the checkpoint snapshot was read outside it, so re-validate the fence before mutating state.
	if fresh := c.CurrentEpoch(); fresh != current {
		c.mu.Unlock()
		return SessionBootstrap{}, fmt.Errorf("%w: bootstrap for epoch %d, node is at %d",
			checkpoint.ErrStaleEpoch, epoch, fresh)
	}
	// The drain is a transaction: the pre-drain snapshot is kept so a failed write can be rolled back.
	// A bootstrap that returns an error delivered nothing, so a retry must still see every message.
	snap := c.snapshotLocked()
	c.projectCheckpointTimelineSeqsLocked(checkpointsOut)
	drained := c.drainWorkerInterjectionsLocked()
	if err := c.persistLocked(); err != nil {
		c.restoreLocked(snap)
		c.mu.Unlock()
		return SessionBootstrap{}, fmt.Errorf("persist drained control-plane state: %w", err)
	}
	c.mu.Unlock()

	var restored uint64
	for _, rec := range checkpointsOut {
		if rec.Status == checkpoint.StatusComplete && rec.Seq > restored {
			restored = rec.Seq
		}
	}
	sort.Slice(checkpointsOut, func(i, j int) bool { return checkpointsOut[i].Seq < checkpointsOut[j].Seq })
	sort.Slice(drained.conversation, func(i, j int) bool { return drained.conversation[i].TimelineSeq < drained.conversation[j].TimelineSeq })
	if drained.nextSeq == 0 {
		drained.nextSeq = 1
	}
	return SessionBootstrap{
		CurrentEpoch:          current,
		Checkpoints:           checkpointsOut,
		Conversation:          drained.conversation,
		UnrepliedHumanCount:   drained.count,
		RestoredCheckpointSeq: restored,
		NextTimelineSeq:       drained.nextSeq,
		PendingInterjections:  drained.pending,
	}, nil
}

type drainedWorkerInterjections struct {
	conversation []session.ConversationEntry
	pending      []session.HumanInterjection
	count        int
	nextSeq      uint64
}

// drainWorkerInterjectionsLocked removes the worker-targeted pending interjections and collects
// the conversation snapshot in the same critical section. Callers must hold c.mu.
func (c *LocalNodeControlPlane) drainWorkerInterjectionsLocked() drainedWorkerInterjections {
	conversationOut := session.FilterConversationForRole(append([]session.ConversationEntry(nil), c.conversation...), session.InterjectionTargetWorker)
	pending := make([]session.HumanInterjection, 0, len(c.interjections))
	remaining := make([]session.HumanInterjection, 0, len(c.interjections))
	for _, item := range c.interjections {
		if !session.InterjectionTargetIncludesRole(item.Target, session.InterjectionTargetWorker) ||
			slices.Contains(c.interjectionDelivered[item.ID], session.InterjectionTargetWorker) {
			remaining = append(remaining, item)
			continue
		}
		c.interjectionDelivered[item.ID] = append(c.interjectionDelivered[item.ID], session.InterjectionTargetWorker)
		pending = append(pending, item)
		if !session.InterjectionTargetsFullyDelivered(item.Target, c.interjectionDelivered[item.ID]) {
			remaining = append(remaining, item)
		}
	}
	c.interjections = remaining
	return drainedWorkerInterjections{
		conversation: conversationOut,
		pending:      pending,
		count:        c.pendingUnrepliedCount,
		nextSeq:      c.nextTimelineSeq,
	}
}

// ListConversation returns conversation entries after the exclusive afterSeq cursor.
func (c *LocalNodeControlPlane) ListConversation(ctx context.Context, afterSeq uint64) ([]session.ConversationEntry, int, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, 0, ctx.Err()
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	entries := make([]session.ConversationEntry, 0, len(c.conversation))
	for _, entry := range c.conversation {
		if entry.TimelineSeq > afterSeq {
			entries = append(entries, entry)
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].TimelineSeq < entries[j].TimelineSeq })
	return entries, c.pendingUnrepliedCount, nil
}

// PostHumanBoardMessage appends a human board message. It is the human-side counterpart of
// PostBoardMessage (which records the agent reply) and is what raises the unreplied counter that
// the hard gate reads after a bootstrap.
func (c *LocalNodeControlPlane) PostHumanBoardMessage(ctx context.Context, text string) (BoardPostResult, error) {
	return c.PostHumanBoardMessageWithTarget(ctx, text, session.InterjectionTargetWorker)
}

// PostHumanBoardMessageWithTarget is PostHumanBoardMessage for a message that may be addressed to the
// QC role (or to both roles) instead of the Worker alone.
func (c *LocalNodeControlPlane) PostHumanBoardMessageWithTarget(ctx context.Context, text, target string) (BoardPostResult, error) {
	if ctx != nil && ctx.Err() != nil {
		return BoardPostResult{}, ctx.Err()
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return BoardPostResult{}, errors.New("board message text is required")
	}
	normalizedTarget, targetErr := session.NormalizeInterjectionTarget(target)
	if targetErr != nil {
		return BoardPostResult{}, targetErr
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	snap := c.snapshotLocked()
	seq := c.appendTimelineEntryWithTargetLocked(
		session.ConversationKindHumanMessage,
		trimmed,
		"",
		normalizedTarget,
		session.InterjectionTargetIncludesRole(normalizedTarget, session.InterjectionTargetWorker),
	)
	if err := c.commitLocked(snap, "human board message"); err != nil {
		return BoardPostResult{}, err
	}
	return BoardPostResult{Seq: seq, CurrentEpoch: c.CurrentEpoch()}, nil
}

func (c *LocalNodeControlPlane) PostBoardMessage(ctx context.Context, text string) (BoardPostResult, error) {
	if ctx != nil && ctx.Err() != nil {
		return BoardPostResult{}, ctx.Err()
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return BoardPostResult{}, errors.New("board message text is required")
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	snap := c.snapshotLocked()
	seq := c.appendTimelineEntryLocked(session.ConversationKindAgentReply, trimmed)
	c.pendingUnrepliedCount = 0
	if err := c.commitLocked(snap, "agent board reply"); err != nil {
		return BoardPostResult{}, err
	}
	return BoardPostResult{Seq: seq, CurrentEpoch: c.CurrentEpoch(), Reply: trimmed}, nil
}

// conversationIdentityTag delimits the queue identity a mirrored timeline entry stands for. The
// Dapr NodeActor writes the same encoding (internal/actor/node.ConversationIdentityTag); it lives in
// the entry ID because session.ConversationEntry is a frozen contract with no free field.
const conversationIdentityTag = "#int="

// conversationEntryID builds a persisted entry ID, tagging a mirror with the queue identity it
// stands for so message text is never used as an identity.
func conversationEntryID(seq uint64, identity string) string {
	id := fmt.Sprintf("conv-%d", seq)
	if trimmed := strings.TrimSpace(identity); trimmed != "" {
		id += conversationIdentityTag + trimmed
	}
	return id
}

// conversationEntryIdentity returns the queue identity a timeline entry mirrors, if any.
func conversationEntryIdentity(entry session.ConversationEntry) (string, bool) {
	idx := strings.Index(entry.ID, conversationIdentityTag)
	if idx < 0 {
		return "", false
	}
	identity := strings.TrimSpace(entry.ID[idx+len(conversationIdentityTag):])
	return identity, identity != ""
}

// allocateTimelineSeqLocked hands out the next repo-wide monotonic TimelineSeq. Callers must hold c.mu.
func (c *LocalNodeControlPlane) allocateTimelineSeqLocked() uint64 {
	if c.nextTimelineSeq == 0 {
		var highest uint64
		for _, entry := range c.conversation {
			if entry.TimelineSeq > highest {
				highest = entry.TimelineSeq
			}
		}
		for _, seq := range c.checkpointTimelineSeqs {
			if seq > highest {
				highest = seq
			}
		}
		c.nextTimelineSeq = highest + 1
	}
	seq := c.nextTimelineSeq
	c.nextTimelineSeq++
	return seq
}

// BeginCheckpoint allocates the checkpoint's position on the same persisted timeline the board
// messages use, so standalone recovery interleaves checkpoints and messages exactly like the Dapr
// actor does. Without the override the record would carry TimelineSeq zero and replay as a legacy
// checkpoint ahead of every message.
func (c *LocalNodeControlPlane) BeginCheckpoint(ctx context.Context, epoch uint64, branch, initialSHA string, diary session.DiaryInput) (uint64, error) {
	if ctx != nil && ctx.Err() != nil {
		return 0, ctx.Err()
	}
	c.mu.Lock()
	if epoch != c.CurrentEpoch() {
		c.mu.Unlock()
		return 0, checkpoint.ErrStaleEpoch
	}
	c.activeCheckpointBegins++
	c.mu.Unlock()

	// The reservation keeps AdvanceEpoch behind this store transition, so a successful begin always
	// wins its epoch and publishes a nonzero TimelineSeq, while a stale begin never writes a record.
	seq, err := c.LocalNodeStateStore.BeginCheckpoint(ctx, epoch, branch, initialSHA, diary)
	if err != nil {
		c.mu.Lock()
		c.finishCheckpointBeginLocked()
		c.mu.Unlock()
		return 0, err
	}
	c.mu.Lock()
	if c.checkpointTimelineSeqs == nil {
		c.checkpointTimelineSeqs = make(map[uint64]uint64)
	}
	c.checkpointTimelineSeqs[seq] = c.allocateTimelineSeqLocked()
	if err := c.persistLocked(); err != nil {
		// The position was never published, so the ordinal must not be reported as interleaved.
		delete(c.checkpointTimelineSeqs, seq)
		c.finishCheckpointBeginLocked()
		c.mu.Unlock()
		return 0, fmt.Errorf("persist checkpoint timeline position: %w", err)
	}
	c.finishCheckpointBeginLocked()
	c.mu.Unlock()
	return seq, nil
}

// ListCheckpoints projects the persisted checkpoint timeline positions onto the store's records.
func (c *LocalNodeControlPlane) ListCheckpoints(ctx context.Context) ([]checkpoint.CheckpointRecord, error) {
	records, err := c.LocalNodeStateStore.ListCheckpoints(ctx)
	if err != nil {
		return nil, err
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	c.projectCheckpointTimelineSeqsLocked(records)
	return records, nil
}

// projectCheckpointTimelineSeqsLocked fills in the interleaved position of every checkpoint this
// control plane sequenced. Records that predate the allocation keep zero and stay legacy.
func (c *LocalNodeControlPlane) projectCheckpointTimelineSeqsLocked(records []checkpoint.CheckpointRecord) {
	if len(c.checkpointTimelineSeqs) == 0 {
		return
	}
	for i := range records {
		if records[i].TimelineSeq != 0 {
			continue
		}
		if timelineSeq, ok := c.checkpointTimelineSeqs[records[i].Seq]; ok {
			records[i].TimelineSeq = timelineSeq
		}
	}
}

// appendTimelineEntryLocked allocates the next repo-wide monotonic TimelineSeq and appends the entry
// to the local conversation, counting human messages exactly like the Dapr actor does.
func (c *LocalNodeControlPlane) appendTimelineEntryLocked(kind session.ConversationKind, text string) uint64 {
	return c.appendTimelineEntryWithIdentityLocked(kind, text, "")
}

// appendTimelineEntryWithIdentityLocked is appendTimelineEntryLocked for an entry that mirrors a
// queued human input, tagged with the identity of the FIFO record it stands for.
func (c *LocalNodeControlPlane) appendTimelineEntryWithIdentityLocked(kind session.ConversationKind, text, identity string) uint64 {
	return c.appendTimelineEntryWithTargetLocked(kind, text, identity, "", kind == session.ConversationKindHumanMessage)
}

// appendTimelineEntryWithTargetLocked appends a timeline entry carrying its interjection target and
// whether it may arm the unreplied-human gate. A QC-only message is not a Worker board message, so it
// must never arm that gate.
func (c *LocalNodeControlPlane) appendTimelineEntryWithTargetLocked(kind session.ConversationKind, text, identity, target string, countsUnreplied bool) uint64 {
	return c.appendTimelineEntryWithSourceLocked(kind, text, identity, target, countsUnreplied, session.CallerSource{})
}

// appendTimelineEntryWithSourceLocked mirrors caller provenance onto the timeline so downstream
// prompt gates can distinguish MCP-authored guidance from binding operator rulings.
func (c *LocalNodeControlPlane) appendTimelineEntryWithSourceLocked(kind session.ConversationKind, text, identity, target string, countsUnreplied bool, source session.CallerSource) uint64 {
	seq := c.allocateTimelineSeqLocked()
	trimmed := strings.TrimSpace(text)
	c.conversation = append(c.conversation, session.ConversationEntry{
		ID:          conversationEntryID(seq, identity),
		TimelineSeq: seq,
		Epoch:       c.CurrentEpoch(),
		Kind:        kind,
		Text:        trimmed,
		Target:      target,
		Source:      source,
		CreatedAt:   time.Now().UTC(),
	})
	if kind == session.ConversationKindHumanMessage && countsUnreplied {
		c.pendingUnrepliedCount++
	}
	return seq
}

// persistLocked snapshots the receiver's in-memory state. Callers must mutate the fields first so
// the file can never disagree with memory.
func (c *LocalNodeControlPlane) persistLocked() error {
	if c.statePath == "" {
		return nil
	}
	data, err := json.MarshalIndent(persistedControlPlaneState{
		Interjections:          c.interjections,
		QCLedgerSnapshot:       c.qcLedgerSnapshot,
		RegisteredWorkBranches: c.registeredWorkBranches,
		Conversation:           c.conversation,
		NextTimelineSeq:        c.nextTimelineSeq,
		PendingUnrepliedCount:  c.pendingUnrepliedCount,
		InterjectionDelivered:  c.interjectionDelivered,
		CheckpointTimelineSeqs: c.checkpointTimelineSeqs,
		MigrationStartSHA:      c.migrationStartSHA,
		MigrationStartEpoch:    c.migrationStartEpoch,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode control-plane state: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(c.statePath)
	tmpFile, err := os.CreateTemp(dir, ".cp-state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp control-plane state file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	_, writeErr := tmpFile.Write(data)
	closeErr := tmpFile.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return fmt.Errorf("write temp control-plane state file: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return fmt.Errorf("restrict temp control-plane state permissions: %w", err)
	}
	if err := os.Rename(tmpPath, c.statePath); err != nil {
		return fmt.Errorf("commit control-plane state %q: %w", c.statePath, err)
	}
	cleanup = false
	return nil
}

func sanitizePathSegment(raw, fallback string) string {
	var b strings.Builder
	prevDash := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
			prevDash = false
			continue
		}
		if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return fallback
	}
	return out
}

func sanitizeNodeDirSegment(nodeAddr string) string {
	sum := sha256.Sum256([]byte(nodeAddr))
	shortHash := hex.EncodeToString(sum[:4])
	prefix := sanitizePathSegment(nodeAddr, "node")
	if len(prefix) > 48 {
		prefix = strings.TrimRight(prefix[:48], "-_")
		if prefix == "" {
			prefix = "node"
		}
	}
	return prefix + "_" + shortHash
}
