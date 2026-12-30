// Package runner executes worker nodes through Work, QC, and publication phases.
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/brand"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	mcppkg "github.com/lonegunmanb/sofa/nib/mcp"
	"github.com/lonegunmanb/sofa/nib/redact"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/zclconf/go-cty/cty"
)

const toolSofaQCListIssues = "sofa_qc_list_issues"

// WorkerRunner orchestrates single-node Work -> Freeze -> Gatekeeper -> Read-Only QC -> Publish execution.
type WorkerRunner struct {
	deps WorkerRunnerDeps
}

// NewWorkerRunner validates deps and constructs a WorkerRunner.
func NewWorkerRunner(deps WorkerRunnerDeps) (*WorkerRunner, error) {
	if deps.ControlPlane == nil {
		return nil, errors.New("worker runner: control_plane is required")
	}
	if deps.GitAdapter == nil {
		return nil, errors.New("worker runner: git_adapter is required")
	}
	if deps.BlobStore == nil {
		return nil, errors.New("worker runner: blob_store is required")
	}
	if deps.ReviseTriage == nil {
		deps.ReviseTriage = newDefaultReviseTriageCompleter(deps.LLMProxy)
	}
	return &WorkerRunner{deps: deps}, nil
}

func (r *WorkerRunner) artifactService() *artifact.Service {
	if r.deps.ArtifactSvc != nil {
		return r.deps.ArtifactSvc
	}
	return artifact.NewService(r.deps.BlobStore, artifact.ServiceOptions{Brand: brand.DefaultSofa()})
}

func (r *WorkerRunner) sandboxEngine() sandboxruntime.Engine {
	if r.deps.SandboxEngine != nil {
		return r.deps.SandboxEngine
	}
	return sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{
		GitAdapter: r.deps.GitAdapter,
		Brand:      brand.DefaultSofa(),
	})
}

func (r *WorkerRunner) sessionLauncher() SessionLauncher {
	if r.deps.SessionLauncher != nil {
		return r.deps.SessionLauncher
	}
	return &ContainerSessionLauncher{
		Installer: harnessinstaller.NewInstaller(),
	}
}

func (r *WorkerRunner) toolExecForContainer(containerID string, devices []sandboxspec.AllocatedDevice) toolruntime.ContainerExecFunc {
	exec := r.resolveToolExec(containerID)
	// A blank container id dispatches to the host engine, so the child process would otherwise
	// inherit the parent's CUDA_VISIBLE_DEVICES. The overlay is resolved after selection so a
	// configured ToolExecFactory (the production wiring) cannot bypass it.
	if strings.TrimSpace(containerID) != "" {
		return exec
	}
	return withHostDeviceEnv(exec, devices)
}

// resolveToolExec selects the tool exec implementation without applying any device scoping.
func (r *WorkerRunner) resolveToolExec(containerID string) toolruntime.ContainerExecFunc {
	if r.deps.ToolExecFactory != nil {
		return r.deps.ToolExecFactory(containerID)
	}
	if strings.TrimSpace(containerID) == "" {
		if dispatcher, ok := r.deps.SandboxEngine.(*sandboxruntime.DispatchEngine); ok && dispatcher != nil {
			// Host go_tools and external_tools never need a direct os/exec call in the runner.
			return toolruntime.NewPodmanContainerExec(dispatcher, "")
		}
		return nil
	}
	return toolruntime.NewPodmanContainerExec(r.sandboxEngine(), containerID)
}

// withHostDeviceEnv overlays the lease's CUDA visibility onto a host tool subprocess env. The host
// engine merges the overlay last, so an inherited CUDA_VISIBLE_DEVICES from the parent process can
// never widen a tool's GPU view. Container exec is untouched (the CDI flags already scope it).
func withHostDeviceEnv(exec toolruntime.ContainerExecFunc, devices []sandboxspec.AllocatedDevice) toolruntime.ContainerExecFunc {
	if exec == nil {
		return nil
	}
	return func(ctx context.Context, workDir string, command []string, env map[string]string, stdin []byte) (string, string, int, error) {
		overlay := sandboxruntime.HostDeviceEnv(devices, goruntime.GOOS)
		if len(overlay) > 0 {
			merged := make(map[string]string, len(env)+len(overlay))
			for key, value := range env {
				merged[key] = value
			}
			for key := range merged {
				if strings.EqualFold(key, "CUDA_VISIBLE_DEVICES") {
					delete(merged, key)
				}
			}
			for key, value := range overlay {
				merged[key] = value
			}
			env = merged
		}
		return exec(ctx, workDir, command, env, stdin)
	}
}

// Run executes a single static or dynamically-expanded worker node end-to-end.
func (r *WorkerRunner) Run(ctx context.Context, req NodeExecutionRequest) (result NodeOutcome, runErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, err := r.resolveRunConfig(ctx, req)
	if err != nil {
		return failedOutcome(err)
	}
	var cleanup runCleanup
	defer cleanup.run(&runErr)
	st, err := r.prepareRunExecution(ctx, req, cfg, &cleanup)
	if err != nil {
		return failedOutcome(err)
	}
	if st.approveE2 {
		return r.publishApprovedE2Outcome(ctx, st)
	}
	if st.directive != nil && st.directive.Action == ArbitrationDirectiveFail {
		return NodeOutcome{
			Status:        StatusFailed,
			FailureReason: "duo_review arbitration budget exhausted: human operator chose fail",
		}, nil
	}
	if err := r.prepareRunWorkspace(ctx, req, st, &cleanup); err != nil {
		return failedOutcome(err)
	}
	outcome, done, loopErr := r.executeWorkQCLoop(ctx, st)
	if done {
		return outcome, loopErr
	}
	return r.finalizeRun(ctx, req, st)
}

// formatSquashCommitMessage builds the deterministic publication commit message. It contains no
// wall-clock time or random data, so replaying the same inputs after a crash recomputes an
// identical commit SHA. Source-Head-SHA keeps the raw checkpoint chain reverse-lookupable.
func formatSquashCommitMessage(runID, nodeAddr string, epoch uint64, baseSHA, sourceHeadSHA string) string {
	return fmt.Sprintf(
		"sofa: %s\n\nRun-ID: %s\nNode: %s\nEpoch: %d\nBase-SHA: %s\nSource-Head-SHA: %s\n",
		nodeAddr, runID, nodeAddr, epoch, baseSHA, sourceHeadSHA,
	)
}

func (r *WorkerRunner) publishWorkBranch(
	ctx context.Context,
	req NodeExecutionRequest,
	basedSource, baseSHA, workspaceDir string,
	finalCommitSHA string,
	publishedArts []artifact.PublishedArtifact,
	resultJSON json.RawMessage,
) (NodeOutcome, error) {
	if baseSHA == "" {
		var err error
		baseSHA, err = r.deps.GitAdapter.ResolveBranchSHA(ctx, req.RepoURL, basedSource, req.Auth)
		if err != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
		}
	}

	candidateBranch := git.CandidateBranchName(req.RunID, req.NodeAddr, req.Epoch)
	// Squash before branch registration/push so only the single squashed commit is published.
	squashMsg := formatSquashCommitMessage(req.RunID, req.NodeAddr, req.Epoch, baseSHA, finalCommitSHA)
	publishSHA, _, err := r.deps.GitAdapter.SquashCommitsSinceBase(ctx, workspaceDir, baseSHA, finalCommitSHA, squashMsg)
	if err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	if err := r.deps.ControlPlane.RegisterWorkBranch(ctx, req.Epoch, req.RepoURL, candidateBranch, baseSHA); err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	// A worker only ever writes its own epoch-scoped candidate ref. The ref is create-only: an
	// absent tip is pushed with no lease, an identical tip is an idempotent no-op, and a different
	// tip is a hard conflict - a candidate ref is never moved by a worker.
	existingTip, _, err := r.deps.GitAdapter.BranchContainsSHA(ctx, req.RepoURL, candidateBranch, publishSHA, req.Auth)
	if err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	switch existingTip {
	case "":
		if err := r.deps.GitAdapter.PushCommit(ctx, workspaceDir, req.RepoURL, candidateBranch, publishSHA, "", req.Auth); err != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
		}
	case publishSHA:
		// Idempotent replay: the candidate already serves exactly the squashed commit.
	default:
		err := fmt.Errorf("candidate branch %q already exists at %s; refusing to move it to %s", candidateBranch, existingTip, publishSHA)
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	return NodeOutcome{
		Status:     StatusSucceeded,
		WorkBranch: candidateBranch,
		CommitSHA:  publishSHA,
		ResultJSON: append([]byte(nil), resultJSON...),
		Artifacts:  slices.Clone(publishedArts),
	}, nil
}

type workAttemptParams struct {
	Req          NodeExecutionRequest
	Sandbox      sandboxspec.SandboxConfig
	Harness      harnessspec.HarnessConfig
	MountLayout  sandboxruntime.SessionMountLayout
	GoTools      []plan.ToolSpec
	Platform     harnessinstaller.Platform
	BaseSession  harnessruntime.SessionConfig
	Prompt       string
	DiarySummary string
	// InitialRecentDiaries seeds the Work session's bounded latest-two diary window.
	InitialRecentDiaries []session.TimelineCheckpoint
	// Ledger mounts the read-only sofa_qc_list_issues host tool in this Work session.
	Ledger *session.QCLedger
	// StripRepairHints omits repair_hint from sofa_qc_list_issues during post-arbitration rework.
	StripRepairHints bool
	// InitialUnrepliedHumanCount seeds the unreplied board-message hard gate from the bootstrap.
	InitialUnrepliedHumanCount int
	// ControlPlane persists sofa_post_message replies as agent conversation entries.
	ControlPlane NodeControlPlane
	ToolBindings []toolruntime.ToolBinding
	MCPResources []toolruntime.MCPResourceSpec
	RetryPolicy  provider.RetryPolicy
	// WorkspaceDir is the directory the Work container (and container-hosted tools) operate on.
	WorkspaceDir string
	// VerdictDir is the directory handoff verdicts are derived from. It defaults to WorkspaceDir
	// and is the host-only trusted repo when container_nesting is active.
	VerdictDir string
	// SyncVerdictState mirrors the Work worktree into VerdictDir before a verdict runs.
	SyncVerdictState func(context.Context) error
	// RecoverUnauthorized restores both trees when a handoff gate rejects an unauthorized write.
	RecoverUnauthorized func(context.Context, []string) error
	// NestingStorageVolume is the node-level image store handed to the nesting sidecar.
	NestingStorageVolume string
	ImportsDir           string
	ArtifactsDir         string
	ForbiddenPrefixes    []string
	HostMode             bool
	HostToolsDir         string
	// ContainerToolsDir is the role-scoped tool directory inside the shared node container.
	ContainerToolsDir string
	SkillDirs         []string
	// ToolIPCDir is the host root of the Work role's out-of-band tool result channel.
	ToolIPCDir string
	// ExecRoot is the node execution root, used for sidecar-local derived directories.
	ExecRoot     string
	Round        int
	CheckpointFn func(context.Context, session.DiaryInput) (checkpoint.CheckpointRecord, error)
	// OnSessionOpened persists a replacement session ID before the phase returns.
	OnSessionOpened func(string, harnessruntime.Capabilities)
}

type workNegotiationParams struct {
	Req              NodeExecutionRequest
	Sandbox          sandboxspec.SandboxConfig
	Harness          harnessspec.HarnessConfig
	MountLayout      sandboxruntime.SessionMountLayout
	Platform         harnessinstaller.Platform
	BaseSession      harnessruntime.SessionConfig
	SessionID        string
	Prompt           string
	Ledger           *session.QCLedger
	PendingIssueIDs  []string
	NegotiationRound int
	RetryPolicy      provider.RetryPolicy
}

type qcNegotiationParams struct {
	Req              NodeExecutionRequest
	Sandbox          sandboxspec.SandboxConfig
	Harness          harnessspec.HarnessConfig
	Platform         harnessinstaller.Platform
	BaseSession      harnessruntime.SessionConfig
	SessionID        string
	Prompt           string
	Ledger           *session.QCLedger
	DisputedIDs      []string
	NegotiationRound int
	// QCRound is the read-only QC round this negotiation belongs to, used by the container tamper
	// guard so a tampered negotiation reports the frozen `read-only QC round <n>` text.
	QCRound         int
	WorkspaceDir    string
	ImportsDir      string
	ArtifactsDir    string
	ToolsDir        string
	SessionStoreDir string
	ToolIPCDir      string
	QCReprosDir     string
	DualRoot        bool
	HostQC          *hostQCWorkspace
	RetryPolicy     provider.RetryPolicy
	HostOS          string
}

var errQCNegotiationExhausted = errors.New("qc negotiation exhausted")

type qcNegotiationLoopConfig struct {
	Ledger *session.QCLedger
	// Conversation is the node board conversation, rendered read-only into both negotiation
	// prompts so neither side re-litigates a decision the human already made.
	Conversation []session.ConversationEntry
	MaxRounds    int
	QCReprosRoot string
	WorkTurn     func(context.Context, []string, int, string) (session.NegotiationResult, error)
	QCTurn       func(context.Context, []string, int, string) (session.NegotiationResult, error)
	Persist      func(context.Context) error
}

func runQCNegotiationLoop(ctx context.Context, cfg qcNegotiationLoopConfig) (bool, string, error) {
	if cfg.Ledger == nil {
		return false, "", errors.New("qc negotiation ledger is required")
	}
	if cfg.MaxRounds <= 0 {
		return false, "", errors.New("qc negotiation round budget must be positive")
	}
	if cfg.WorkTurn == nil || cfg.QCTurn == nil || cfg.Persist == nil {
		return false, "", errors.New("qc negotiation turn callbacks are required")
	}

	openBlockers := cfg.Ledger.OpenBlockerIssuesSnapshot()
	pendingDisputeIDs := issueIDStrings(openBlockers)
	acceptedIDs := make(map[string]bool, len(openBlockers))

	for negRound := 1; ; negRound++ {
		pendingIssues := ledgerIssuesByIDs(cfg.Ledger, pendingDisputeIDs)
		workPrompt := buildWorkNegotiationPrompt(pendingIssues, cfg.Ledger, cfg.Conversation, negRound, cfg.MaxRounds)
		workResult, err := cfg.WorkTurn(ctx, slices.Clone(pendingDisputeIDs), negRound, workPrompt)
		if err != nil {
			return false, "", err
		}
		if persistErr := cfg.Persist(ctx); persistErr != nil {
			return false, "", persistErr
		}
		if workResult.Outcome.Status == session.OutcomeWaitingHuman {
			return false, "", nil
		}
		for _, id := range workResult.AcceptedIDs {
			acceptedIDs[id] = true
		}
		disputedIDs := sortedUniqueStrings(workResult.DisputedIDs)
		if len(disputedIDs) == 0 {
			remaining := filterOpenBlockers(cfg.Ledger.OpenBlockerIssuesSnapshot(), acceptedIDs)
			return false, formatQCNegotiationReworkPromptWithReprosRoot(remaining, cfg.QCReprosRoot), nil
		}
		if negRound > cfg.MaxRounds {
			return false, "", fmt.Errorf(
				"%w after %d rounds: disputed blockers %s",
				errQCNegotiationExhausted,
				cfg.MaxRounds,
				strings.Join(disputedIDs, ", "),
			)
		}

		disputedIssues := ledgerIssuesByIDs(cfg.Ledger, disputedIDs)
		qcPrompt := buildQCNegotiationPrompt(disputedIssues, cfg.Ledger, cfg.Conversation, negRound)
		qcResult, qcErr := cfg.QCTurn(ctx, slices.Clone(disputedIDs), negRound, qcPrompt)
		// The turn mutates the ledger in place, so a rejected turn (for example a tampered container
		// round) must not be persisted: its rulings never took effect.
		var persistErr error
		if qcErr == nil {
			persistErr = cfg.Persist(ctx)
		}
		if qcErr != nil || persistErr != nil {
			return false, "", errors.Join(qcErr, persistErr)
		}

		upheldIDs := sortedUniqueStrings(qcResult.UpheldIDs)
		if len(upheldIDs) == 0 {
			remaining := cfg.Ledger.OpenBlockerIssuesSnapshot()
			if len(remaining) == 0 {
				return true, "", nil
			}
			return false, formatQCNegotiationReworkPromptWithReprosRoot(remaining, cfg.QCReprosRoot), nil
		}
		pendingDisputeIDs = upheldIDs
	}
}

func issueIDStrings(issues []session.QCIssue) []string {
	ids := make([]string, len(issues))
	for i, issue := range issues {
		ids[i] = issue.ID
	}
	slices.Sort(ids)
	return ids
}

func ledgerIssuesByIDs(ledger *session.QCLedger, ids []string) []session.QCIssue {
	wanted := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		wanted[id] = struct{}{}
	}
	all := ledger.AllIssues()
	out := make([]session.QCIssue, 0, len(ids))
	for _, issue := range all {
		if _, ok := wanted[issue.ID]; ok {
			out = append(out, issue)
		}
	}
	slices.SortFunc(out, func(a, b session.QCIssue) int {
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func filterOpenBlockers(issues []session.QCIssue, wanted map[string]bool) []session.QCIssue {
	if len(wanted) == 0 {
		return nil
	}
	out := make([]session.QCIssue, 0, len(issues))
	for _, issue := range issues {
		if wanted[issue.ID] {
			out = append(out, issue)
		}
	}
	return out
}

func formatQCNegotiationReworkPrompt(issues []session.QCIssue) string {
	return formatQCNegotiationReworkPromptWithReprosRoot(issues, ContainerQCReprosDir)
}

func formatQCNegotiationReworkPromptWithReprosRoot(issues []session.QCIssue, qcReprosRoot string) string {
	if len(issues) == 0 {
		return "All QC blockers were accepted as fixed by negotiation. No Work rework is required."
	}
	return formatQCRevisePromptWithReprosRoot(session.QCVerdict{
		Decision: "revise",
		Summary:  "QC negotiation ended with accepted blockers that must be repaired.",
	}, issues, qcReprosRoot)
}

func sortedUniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		value := strings.TrimSpace(raw)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	slices.Sort(out)
	return out
}

func (r *WorkerRunner) runWorkNegotiationAttempt(ctx context.Context, p workNegotiationParams) (session.NegotiationResult, error) {
	sink, _ := newRoundPluginLogSink(p.Req, "work-negotiation", p.NegotiationRound)
	defer func() { _ = sink.Close() }()

	handle, err := r.sessionLauncher().Launch(ctx, SessionLaunchRequest{
		Phase:         "work-negotiation",
		NodeContainer: p.Req.NodeContainer,
		Sandbox:       p.Sandbox,
		Harness:       p.Harness,
		MountLayout:   p.MountLayout,
		Platform:      p.Platform,
		ResolveOpts:   p.Req.PluginResolveOpts,
		PluginLogger:  sink.Logger(),
		PluginStderr:  sink.StderrWriter(),
	})
	if err != nil {
		return session.NegotiationResult{}, err
	}
	closed := false
	defer func() {
		if !closed {
			_ = handle.Close()
		}
	}()

	base := p.BaseSession
	base.SessionID = p.SessionID
	base.ResumeSessionID = p.SessionID
	base.SystemPrompt = buildWorkNegotiationSystemPrompt(base.SystemPrompt, p.Ledger)
	negotiationCfg := session.WorkNegotiationConfig{
		Opener:                handle.Opener(),
		BaseSession:           base,
		Prompt:                p.Prompt,
		PendingIssueIDs:       p.PendingIssueIDs,
		NegotiationRound:      p.NegotiationRound,
		MaxProtocolAttempts:   p.Req.Worker.MaxProtocolAttempts,
		RetryPolicy:           p.RetryPolicy,
		StallTimeout:          p.Req.StallTimeout,
		WatchdogCheckInterval: p.Req.WatchdogCheckInterval,
		OnEvent:               p.Req.OnEvent,
		SessionRole:           "worker-negotiation",
		Model:                 p.Req.Worker.Model,
		Sleep:                 p.Req.Sleep,
		Jitter:                p.Req.Jitter,
	}
	if p.Ledger != nil {
		negotiationCfg.Ledger = p.Ledger
	}
	res, runErr := session.RunWorkNegotiationTurn(ctx, negotiationCfg)

	closed = true
	closeErr := handle.Close()
	_ = sink.Close()
	r.reapNodeContainerProcesses(p.Req)
	if closeErr != nil && runErr == nil {
		return res, closeErr
	}
	return res, runErr
}

func (r *WorkerRunner) runQCNegotiationAttempt(ctx context.Context, p qcNegotiationParams) (session.NegotiationResult, error) {
	containerGuard, guardErr := captureContainerQCGuard(p.Req.NodeContainer, p.WorkspaceDir, hostQCStateDirs{ArtifactsDir: p.ArtifactsDir, ImportsDir: p.ImportsDir, QCReprosDir: p.QCReprosDir}, p.QCRound, qcWorkspaceRestorerFor(r.deps.GitAdapter))
	if guardErr != nil {
		return session.NegotiationResult{}, guardErr
	}
	reprosGuard, reprosGuardErr := captureQCReprosGuard(p.QCReprosDir, "qc negotiation")
	if reprosGuardErr != nil {
		return session.NegotiationResult{}, reprosGuardErr
	}
	res, runErr := r.executeQCNegotiationTurn(ctx, p, qcNegotiationMountLayout(p))
	containerGuard.restoreWorkspace(ctx, p.QCRound, qcWorkspaceWarnFunc(p.Req))
	if tamperErr := containerGuard.verify(); tamperErr != nil {
		return res, tamperErr
	}
	if tamperErr := reprosGuard.verify(); tamperErr != nil {
		return res, tamperErr
	}
	if runErr == nil && p.HostQC != nil {
		if tamperErr := p.HostQC.verifyIsolation(); tamperErr != nil {
			return res, tamperErr
		}
	}
	return res, runErr
}

// newRoundPluginLogSink opens the per-round plugin log outside execRoot so it survives the
// attempt's deferred os.RemoveAll. Capture is best-effort: a failure is reported once through
// OnEvent and the caller continues with a nil (safe) sink.
func newRoundPluginLogSink(req NodeExecutionRequest, phase string, round int) (*pluginLogSink, error) {
	baseTempRoot := strings.TrimSpace(req.TempRoot)
	if baseTempRoot == "" {
		baseTempRoot = os.TempDir()
	}
	logPath := filepath.Join(
		baseTempRoot,
		"plugin-logs",
		sanitizePathSegment(req.RunID, "run"),
		fmt.Sprintf("%s-e%d-%s-r%d.log",
			sanitizeNodeDirSegment(req.NodeAddr), req.Epoch, phase, round),
	)
	emitWarning := func(text string) {
		if req.OnEvent == nil {
			return
		}
		req.OnEvent(harnessruntime.Event{
			TimestampUnixNano: time.Now().UnixNano(),
			Kind:              harnessruntime.EventSessionWarning,
			SessionRole:       phase,
			Round:             round,
			Text:              text,
		})
	}
	sink, err := newPluginLogSink(logPath, emitWarning)
	if err != nil {
		emitWarning("plugin log capture disabled: " + err.Error())
		return nil, err
	}
	return sink, nil
}

func (r *WorkerRunner) runWorkAttempt(ctx context.Context, p workAttemptParams) (session.WorkResult, error) {
	sink, _ := newRoundPluginLogSink(p.Req, "work", p.Round)
	defer func() { _ = sink.Close() }()
	handle, err := r.launchWorkSession(ctx, p, sink)
	if err != nil {
		return session.WorkResult{}, err
	}
	closed := false
	defer func() {
		if !closed {
			_ = handle.Close()
		}
	}()
	cfg, err := r.buildWorkAttemptSessionConfig(ctx, p, handle)
	if err != nil {
		return session.WorkResult{}, err
	}
	res, runErr := session.RunWorkPhase(ctx, cfg)
	closed = true
	closeErr := handle.Close()
	_ = sink.Close()
	r.reapNodeContainerProcesses(p.Req)
	if closeErr != nil && runErr == nil {
		return res, closeErr
	}
	return res, runErr
}

// boardHooks adapts the node control plane to the session board tool so a sofa_post_message
// reply is persisted as an agent_reply conversation entry, which is what clears the hard gate.
type boardHooks struct {
	cp NodeControlPlane
}

func (h boardHooks) PostBoardMessage(ctx context.Context, message string) error {
	if h.cp == nil {
		return errors.New("worker runner: no node control plane for board messages")
	}
	_, err := h.cp.PostBoardMessage(ctx, message)
	return err
}

// timelineCheckpointsFromRecords projects the persisted checkpoint records that were actually
// restored onto the interleaved timeline view, preserving TimelineSeq so the timeline order never
// depends on per-node Seq. Unfinished records and records newer than the aligned watermark are
// dropped: replaying them would describe work whose commits the agent can no longer see.
func timelineCheckpointsFromRecords(records []checkpoint.CheckpointRecord, restoredCheckpointSeq uint64) []session.TimelineCheckpoint {
	out := make([]session.TimelineCheckpoint, 0, len(records))
	for _, rec := range records {
		if rec.Status != checkpoint.StatusComplete || !git.IsValidCommitSHA(rec.FinalSHA) {
			continue
		}
		if rec.Seq > restoredCheckpointSeq {
			continue
		}
		out = append(out, session.TimelineCheckpoint{
			Seq:         rec.Seq,
			TimelineSeq: rec.TimelineSeq,
			Epoch:       rec.Epoch,
			FinalSHA:    rec.FinalSHA,
			Diary:       rec.Diary,
		})
	}
	return out
}

// mergePendingInterjections folds human messages that were drained out of the FIFO but never made it
// onto the persisted timeline back into the Turn-1 conversation. Both control planes clear the queue
// they hand out, so dropping them here would lose them forever.
//
// The match is by identity, never by text: a timeline entry records the queue identity it stands for
// (chat interjection ID, or "decision:<card id>" for an answered card), and a drained record is
// consumed only when exactly that identity is present. Text matching would swallow a legacy
// FIFO-only message whose words happen to repeat an unrelated historical entry, and would let an
// answered card render a second synthetic copy of its own answer.
func mergePendingInterjections(entries []session.ConversationEntry, pending []session.HumanInterjection, nextSeq uint64) []session.ConversationEntry {
	if len(pending) == 0 {
		return entries
	}
	mirrored := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if entry.Archived {
			continue
		}
		if identity, ok := conversationEntryIdentity(entry); ok {
			mirrored[identity] = struct{}{}
		}
	}
	if nextSeq == 0 {
		for _, entry := range entries {
			if entry.TimelineSeq >= nextSeq {
				nextSeq = entry.TimelineSeq + 1
			}
		}
		if nextSeq == 0 {
			nextSeq = 1
		}
	}
	out := append([]session.ConversationEntry(nil), entries...)
	for _, item := range pending {
		text := strings.TrimSpace(item.Message)
		if text == "" {
			continue
		}
		identity := strings.TrimSpace(item.ID)
		if _, ok := mirrored[identity]; ok && identity != "" {
			delete(mirrored, identity)
			continue
		}
		if identity == "" {
			identity = fmt.Sprintf("pending-%d", nextSeq)
		}
		out = append(out, session.ConversationEntry{
			ID:                  identity,
			TimelineSeq:         nextSeq,
			Kind:                session.ConversationKindHumanMessage,
			Text:                text,
			WaitForConfirmation: item.WaitForConfirmation,
			Source:              item.Source.Normalize(),
		})
		nextSeq++
	}
	return out
}

func checkpointToolCallsOrDefault(configured int) int {
	if configured == 0 {
		return workerspec.DefaultCheckpointToolCalls
	}
	return configured
}

func checkpointIntervalOrDefault(configured time.Duration) time.Duration {
	if configured == 0 {
		return workerspec.DefaultCheckpointInterval
	}
	return configured
}

type qcRoundParams struct {
	Round int
	// BoardConversation is rendered read-only into the QC audit prompt.
	BoardConversation []session.ConversationEntry
	Criteria          map[string]string
	Ledger            *session.QCLedger
	Platform          harnessinstaller.Platform
	HostOS            string
	LookupEnv         func(string) (string, bool)
	QCSandbox         sandboxspec.SandboxConfig
	WorkHarness       harnessspec.HarnessConfig
	HasWorkProvider   bool
	WorkProvider      provider.Config
	WorkRetry         provider.RetryPolicy
	WorkspaceDir      string
	ImportsDir        string
	ArtifactsDir      string
	ToolsDir          string
	SessionStoreDir   string
	ExecRoot          string
	// HostQC is non-nil when the QC sandbox runs on the host runtime and QC must use the isolated
	// shallow clone instead of the main workspace.
	HostQC *hostQCWorkspace
	// ContainerQC guards the in-place audit performed by the shared node container. It is nil on the
	// host runtime, where HostQC owns the disposable clone.
	ContainerQC *containerQCWorkspace
	// ContainerToolsDir and ContainerSkillsRoot are the role-scoped container paths of the shared
	// node container; both are empty on the host runtime.
	ContainerToolsDir   string
	ContainerSkillsRoot string
	// QCSkillsRoot is the host directory backing the QC role's skills tree in the shared node
	// container (for example <execRoot>/sofa-ro/skills/qc). Empty falls back to the legacy layout.
	QCSkillsRoot string
	// ToolIPCDir is the host root of the QC role's out-of-band tool result channel.
	ToolIPCDir string
	// QCReprosDir is the per-node host directory backing /.sofa/qc-repros for QC-to-Worker repro handoff.
	QCReprosDir string
	// DualRoot selects the canonical /.sofa/rw/qc-repros path inside a shared dual-root node container.
	DualRoot bool
	// Req carries the node execution request so a container-mode QC session can exec into the shared
	// epoch container and reap its orphans.
	Req NodeExecutionRequest
	// OnSessionConfig exposes the exact base config to the caller so a later negotiation
	// turn can resume the same repository context and session store.
	OnSessionConfig func(harnessruntime.SessionConfig)
	// OnPrepared exposes the resolved QC harness and retry policy for later negotiation turns.
	OnPrepared func(harnessspec.HarnessConfig, provider.RetryPolicy)
	// PromptOverride replaces the regular round prompt. The fresh post-arbitration auditor uses it to
	// receive the frozen BaseSHA..HEAD diff and the two expert opinions in one self-contained turn.
	PromptOverride string
	// PrevRoundSHA is the commit SHA audited in the previous QC round, used in Round 2+ prompts
	// to scope incremental regression review to git diff <prev_round_sha>..HEAD.
	PrevRoundSHA string
	// ConvergencePolicy is the N-round convergence schedule resolved from Worker.QC.
	ConvergencePolicy session.ConvergencePolicy
	// RelRound is the 1-based relative effective round (max(1, effectiveRound - FreezeBaselineRound)).
	RelRound int
	// Frozen indicates a frozen verification round (RelRound > F).
	Frozen bool
	// DeltaSpans holds the parsed unified diff line spans for incremental Round 2..F.
	DeltaSpans *session.UnifiedDiffDeltaSpans
	// MaxNonHostToolCalls caps admitted non-host tool calls for this QC session (0 = uncapped).
	MaxNonHostToolCalls int
	// PriorTriageCalibration holds prior revise_triage downgrade rulings injected into the
	// Round 2..F QC system prompt.
	PriorTriageCalibration string
	// OnSessionOpened persists a replacement session ID before the phase returns.
	OnSessionOpened func(string, harnessruntime.Capabilities)
}

func (r *WorkerRunner) runQCRound(ctx context.Context, req NodeExecutionRequest, p qcRoundParams) (session.QCResult, error) {
	qc := req.Worker.QC
	settings, err := resolveQCRoundSettings(req, p)
	if err != nil {
		return session.QCResult{}, err
	}
	if p.OnPrepared != nil {
		p.OnPrepared(settings.Harness, settings.Retry)
	}
	materialized, err := materializeQCRoundSettings(settings, p)
	if err != nil {
		return session.QCResult{}, err
	}
	qcBindings, qcGoTools, err := resolveToolBindings(qc.ToolIDs, "", nil, req.Tools, req.ToolEnvs)
	if err != nil {
		return session.QCResult{}, err
	}
	qcSkills, err := prepareQCRoundSkills(req, p, qc, p.QCSandbox)
	if err != nil {
		return session.QCResult{}, err
	}
	qcLayout := qcRoundMountLayout(req, p, settings.Harness, qcSkills)
	qcSink, _ := newRoundPluginLogSink(req, "qc", p.Round)
	defer func() { _ = qcSink.Close() }()
	handle, err := r.launchQCSession(ctx, req, p, settings.Harness, qcLayout, qcGoTools, qcSink)
	if err != nil {
		return session.QCResult{}, err
	}
	closed := false
	defer func() {
		if !closed {
			_ = handle.Close()
		}
	}()
	toolExec, err := r.qcRoundToolExecutor(ctx, req, p, handle.ContainerID(), qcBindings, qcSkills)
	if err != nil {
		return session.QCResult{}, err
	}
	qcBaseSession := qcRoundBaseSession(req, p, qc, settings, materialized, qcSkills)
	if p.OnSessionConfig != nil {
		p.OnSessionConfig(qcBaseSession)
	}
	qcPrompt := buildQCPromptForRound(SecretRedactorFromContext(ctx), req.QCPrompt, p)
	if strings.TrimSpace(p.PromptOverride) != "" {
		qcPrompt = p.PromptOverride
	}
	qcLiveReg := liveSessionRegistration{
		Registry:    req.LiveSessions,
		Role:        SidecarRoleQC,
		Layout:      qcLayout,
		Base:        qcBaseSession,
		Harness:     settings.Harness,
		Platform:    p.Platform,
		ResolveOpts: req.PluginResolveOpts,
		ExecRoot:    p.ExecRoot,
	}.callback()
	qcCfg := qcRoundPhaseConfig(r, req, p, qc, settings, handle, qcBindings, toolExec, qcBaseSession, qcPrompt, qcLiveReg)
	if redactor := SecretRedactorFromContext(ctx); redactor != nil {
		qcCfg.Scrub = redactor.Scrub
	}
	qcRes, qcErr := session.RunQCPhase(ctx, qcCfg)
	closed = true
	closeErr := handle.Close()
	_ = qcSink.Close()
	r.reapNodeContainerProcesses(p.Req)
	if closeErr != nil && qcErr == nil {
		return qcRes, closeErr
	}
	if qcErr == nil {
		if tamperErr := p.HostQC.verifyIsolation(); tamperErr != nil {
			return qcRes, tamperErr
		}
		if tamperErr := p.ContainerQC.verify(); tamperErr != nil {
			return qcRes, tamperErr
		}
	}
	return qcRes, qcErr
}

type workerControlHooks struct {
	cp                NodeControlPlane
	gitAdapter        git.Adapter
	workspaceDir      string
	writablePaths     []string
	forbiddenPrefixes []string
	onCheckpoint      func(context.Context, session.DiaryInput) (checkpoint.CheckpointRecord, error)
	// syncVerdictState mirrors the untrusted Work worktree into workspaceDir before a verdict is
	// derived. It is nil when the trusted-repo dual-directory layout is inactive.
	syncVerdictState func(context.Context) error
	// recoverUnauthorized restores both trees after a handoff gate rejects an unauthorized write. It
	// is nil for the single-directory layout, where the offending writes stay in place so the model
	// can correct them - the pre-nesting behaviour.
	recoverUnauthorized func(context.Context, []string) error
}

func (h *workerControlHooks) DrainInterjections(ctx context.Context) ([]session.HumanInterjection, error) {
	return h.cp.DrainInterjections(ctx)
}

// qcControlHooks delivers operator guidance addressed to the QC session. The embedded no-op hooks
// keep the QC session read-only: it has no checkpoint persistence, no handoff validation and no
// board reply, so only the interjection queue is coupled to the control plane.
type qcControlHooks struct {
	session.NoopControlHooks
	cp NodeControlPlane
}

func (h qcControlHooks) DrainInterjections(ctx context.Context) ([]session.HumanInterjection, error) {
	if h.cp == nil {
		return nil, nil
	}
	// A `both` interjection is tracked per role, so the QC session receives it even when the Worker
	// session already consumed it.
	return h.cp.DrainInterjectionsForRole(ctx, session.InterjectionTargetQC)
}

func (h *workerControlHooks) OnCheckpointRequested(ctx context.Context, diary session.DiaryInput) error {
	if h.onCheckpoint == nil {
		return nil
	}
	_, err := h.onCheckpoint(ctx, diary)
	return err
}

func (h *workerControlHooks) OnCheckpointRequestedWithProgress(
	ctx context.Context,
	diary session.DiaryInput,
) (bool, string, error) {
	if h.onCheckpoint == nil {
		return false, "", nil
	}
	rec, err := h.onCheckpoint(ctx, diary)
	if err != nil {
		return false, "", err
	}
	return rec.InitialSHA != "" && rec.InitialSHA == rec.FinalSHA, rec.FinalSHA, nil
}

func (h *workerControlHooks) ValidateWorkspaceForHandoff(ctx context.Context) ([]string, error) {
	if h.syncVerdictState != nil {
		if err := h.syncVerdictState(ctx); err != nil {
			return nil, err
		}
	}
	// Both sofa_checkpoint and sofa_complete_work pass through here, so the pre-stage limits are
	// enforced on the same trusted state a checkpoint would commit. The guard runs before
	// StatusPaths so an oversized workspace is reported as a remediable, typed error.
	if limiter, ok := h.gitAdapter.(git.WorkspaceLimiter); ok && limiter != nil {
		if guardErr := limiter.ValidateWorkspaceLimits(ctx, h.workspaceDir); guardErr != nil {
			return nil, guardErr
		}
	}
	changed, err := h.gitAdapter.StatusPaths(ctx, h.workspaceDir)
	if err != nil {
		return nil, err
	}
	unauth := git.FilterTrustedGitignore(
		git.FindUnauthorizedPathsWithForbidden(changed, h.writablePaths, h.forbiddenPrefixes),
		h.workspaceDir)
	if len(unauth) > 0 && h.recoverUnauthorized != nil {
		// Rejecting the tool call alone would leave the mirrored write in the trusted repo; the two
		// trees are restored before the rejection reaches the model.
		if rbErr := h.recoverUnauthorized(ctx, unauth); rbErr != nil {
			return nil, rbErr
		}
	}
	return unauth, nil
}

func (r *WorkerRunner) resolveTargetPlatform(ctx context.Context, req NodeExecutionRequest) (harnessinstaller.Platform, error) {
	if req.TargetPlatform != nil {
		if err := req.TargetPlatform.Validate(); err != nil {
			return harnessinstaller.Platform{}, err
		}
		return *req.TargetPlatform, nil
	}
	if r.deps.SandboxEngine != nil {
		return r.deps.SandboxEngine.DetectPlatform(ctx)
	}
	return harnessinstaller.Platform{OS: "linux", Arch: "amd64"}, nil
}

// resolvePhasePlatforms returns the target platform shared by the Work and QC phases. Both phases
// always run in the owning worker's sandbox, so a node can never mix a host phase with a container
// phase.
func (r *WorkerRunner) resolvePhasePlatforms(ctx context.Context, req NodeExecutionRequest, workIsHost bool) (harnessinstaller.Platform, error) {
	if !workIsHost {
		return r.resolveTargetPlatform(ctx, req)
	}
	return hostPlatform()
}

// rollbackUnauthorizedState is the single recovery routine shared by the Work error and escalation
// paths. With nesting it first mirrors the untrusted work tree into the trusted repo, then re-applies
// the authorization gate there and reverts every offending path in BOTH trees; a privileged
// container must not be able to leave a rejected write behind in either directory.
func (r *WorkerRunner) rollbackUnauthorizedState(ctx context.Context, n *nestingWorkspace, workspaceDir string, writablePaths []string, forbiddenPrefixes []string) error {
	if err := n.SyncWorktree(ctx); err != nil {
		return err
	}
	if writablePaths == nil && len(forbiddenPrefixes) == 0 {
		return nil
	}
	if _, err := os.Stat(workspaceDir); err != nil {
		return nil //nolint:nilerr // a missing workspace has no unauthorized state to roll back
	}
	changed, err := r.deps.GitAdapter.StatusPaths(ctx, workspaceDir)
	if err != nil {
		return err
	}
	unauth := git.FilterTrustedGitignore(
		git.FindUnauthorizedPathsWithForbidden(changed, writablePaths, forbiddenPrefixes),
		workspaceDir)
	if len(unauth) == 0 {
		return nil
	}
	if n != nil {
		// Both trees go back to the last trusted commit; a partial revert would keep the mirrored
		// offending write reachable and let the next checkpoint publish it.
		return n.ResetToTrusted(ctx)
	}
	return r.deps.GitAdapter.RevertPaths(ctx, workspaceDir, unauth)
}

// revertForbiddenPathsIfPresent reverts any changed path under a host forbidden prefix (for
// example `.sofa/`) before a checkpoint is written. Automatic pause, escalation, and periodic
// checkpoints therefore can never publish non-committable state, regardless of the configured
// writable_paths allowlist (including `**`) or a missing allowlist.
func (r *WorkerRunner) revertForbiddenPathsIfPresent(ctx context.Context, workspaceDir string, forbiddenPrefixes []string) error {
	if len(forbiddenPrefixes) == 0 {
		return nil
	}
	if _, err := os.Stat(workspaceDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	changed, err := r.deps.GitAdapter.StatusPaths(ctx, workspaceDir)
	if err != nil {
		return err
	}
	unauth := git.FindUnauthorizedPathsWithForbidden(changed, nil, forbiddenPrefixes)
	if len(unauth) == 0 {
		return nil
	}
	return r.deps.GitAdapter.RevertPaths(ctx, workspaceDir, unauth)
}

// persistQCLedgerForState persists the QC ledger snapshot together with the runner-owned
// previous-round verdict summary digest so a replacement worker can still detect a changed
// Round 2+ revise rationale after resuming from the saved ledger without persisting rationale text.
func (r *WorkerRunner) persistQCLedgerForState(ctx context.Context, st *runState) error {
	if st == nil || st.qcLedger == nil {
		return nil
	}
	return r.persistQCLedgerWithSummary(ctx, st.req.Epoch, st.qcLedger, st.prevQCVerdictSummaryDigest)
}

func (r *WorkerRunner) persistQCLedgerWithSummary(ctx context.Context, epoch uint64, ledger *session.QCLedger, summaryDigest string) error {
	if ledger == nil {
		return nil
	}
	snap, err := ledger.Snapshot()
	if err != nil {
		return err
	}
	snap, err = attachPrevQCVerdictSummaryDigest(snap, summaryDigest)
	if err != nil {
		return err
	}
	return r.deps.ControlPlane.SaveQCLedgerSnapshot(ctx, epoch, snap)
}

func (r *WorkerRunner) publishFallbackArtifacts(
	ctx context.Context,
	artSvc *artifact.Service,
	runID, artifactsDir string,
	allArtifacts map[string]workerspec.Artifact,
	fallbackNames []string,
) ([]artifact.PublishedArtifact, error) {
	if len(fallbackNames) == 0 {
		return nil, nil
	}
	decls := make([]workerspec.Artifact, 0, len(fallbackNames))
	for _, name := range fallbackNames {
		if decl, ok := allArtifacts[name]; ok {
			decls = append(decls, decl)
		}
	}
	if len(decls) == 0 {
		return nil, nil
	}
	validDecls, _, err := artifact.Validate(artifactsDir, decls)
	if err != nil || len(validDecls) == 0 {
		return nil, err
	}
	sort.Slice(validDecls, func(i, j int) bool {
		return validDecls[i].Name < validDecls[j].Name
	})
	return artSvc.Publish(ctx, runID, artifactsDir, validDecls)
}

func firstNonBlank(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func resolveStringOrCty(explicit string, val cty.Value, field string) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		return explicit, nil
	}
	if val != cty.NilVal {
		unmarked, _ := val.UnmarkDeep()
		if !unmarked.IsNull() && unmarked.IsWhollyKnown() && unmarked.Type().Equals(cty.String) {
			if s := unmarked.AsString(); strings.TrimSpace(s) != "" {
				return s, nil
			}
		}
	}
	return "", fmt.Errorf("worker runner: %s is required", field)
}

func resolveOptionalStringOrCty(explicit string, val cty.Value) string {
	if strings.TrimSpace(explicit) != "" {
		return explicit
	}
	if val != cty.NilVal {
		unmarked, _ := val.UnmarkDeep()
		if !unmarked.IsNull() && unmarked.IsWhollyKnown() && unmarked.Type().Equals(cty.String) {
			return unmarked.AsString()
		}
	}
	return ""
}

func extractBlockAddress(val cty.Value) string {
	return workerspec.BlockAddress(val)
}

func extractBlockName(val cty.Value) string {
	if val == cty.NilVal {
		return ""
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsWhollyKnown() || !unmarked.Type().IsObjectType() {
		return ""
	}
	if unmarked.Type().HasAttribute("name") {
		n := unmarked.GetAttr("name")
		if !n.IsNull() && n.IsKnown() && n.Type().Equals(cty.String) {
			return strings.TrimSpace(n.AsString())
		}
	}
	return ""
}

func lookupSandbox(catalog map[string]sandboxspec.SandboxConfig, ref cty.Value, label string) (sandboxspec.SandboxConfig, error) {
	addr := extractBlockAddress(ref)
	if addr == "" {
		return sandboxspec.SandboxConfig{}, fmt.Errorf("worker runner: %s reference is required", label)
	}
	if cfg, ok := catalog[addr]; ok {
		return cfg, nil
	}
	if name := extractBlockName(ref); name != "" {
		if cfg, ok := catalog[name]; ok {
			return cfg, nil
		}
	}
	return sandboxspec.SandboxConfig{}, fmt.Errorf("worker runner: %s %q not found in catalog", label, addr)
}

func lookupHarness(catalog map[string]harnessspec.HarnessConfig, ref cty.Value, label string) (harnessspec.HarnessConfig, error) {
	addr := extractBlockAddress(ref)
	if addr == "" {
		return harnessspec.HarnessConfig{}, fmt.Errorf("worker runner: %s reference is required", label)
	}
	if cfg, ok := catalog[addr]; ok {
		return cfg.Clone(), nil
	}
	if name := extractBlockName(ref); name != "" {
		if cfg, ok := catalog[name]; ok {
			return cfg.Clone(), nil
		}
	}
	return harnessspec.HarnessConfig{}, fmt.Errorf("worker runner: %s %q not found in catalog", label, addr)
}

func lookupOptionalProvider(catalog map[string]provider.Config, ref cty.Value, label string) (provider.Config, bool, error) {
	addr := extractBlockAddress(ref)
	if addr == "" {
		return provider.Config{}, false, nil
	}
	if cfg, ok := catalog[addr]; ok {
		return cfg.Clone(), true, nil
	}
	if name := extractBlockName(ref); name != "" {
		if cfg, ok := catalog[name]; ok {
			return cfg.Clone(), true, nil
		}
	}
	return provider.Config{}, false, fmt.Errorf("worker runner: %s %q not found in catalog", label, addr)
}

func computeRetryPolicy(hasProvider bool, prov provider.Config, workerOverride provider.RetryOverride, qcOverride *provider.RetryOverride) (provider.RetryPolicy, error) {
	policy := provider.DefaultRetryPolicy()
	var err error
	if hasProvider {
		policy, err = provider.MergeRetry(policy, prov.Retry)
		if err != nil {
			return provider.RetryPolicy{}, err
		}
	}
	policy, err = provider.MergeRetry(policy, workerOverride)
	if err != nil {
		return provider.RetryPolicy{}, err
	}
	if qcOverride != nil {
		policy, err = provider.MergeRetry(policy, *qcOverride)
		if err != nil {
			return provider.RetryPolicy{}, err
		}
	}
	return policy, nil
}

func hasNonEmptyQCCriteria(val cty.Value) bool {
	if val == cty.NilVal {
		return false
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() {
		return false
	}
	if !unmarked.IsWhollyKnown() {
		return true
	}
	if !unmarked.Type().IsMapType() && !unmarked.Type().IsObjectType() {
		return true
	}
	return unmarked.LengthInt() > 0
}

func extractQCCriteria(val cty.Value) (map[string]string, error) {
	if val == cty.NilVal {
		return nil, errors.New("qc criteria is required")
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsWhollyKnown() || (!unmarked.Type().IsMapType() && !unmarked.Type().IsObjectType()) {
		return nil, errors.New("qc criteria must be a known map(string)")
	}
	out := make(map[string]string, unmarked.LengthInt())
	for it := unmarked.ElementIterator(); it.Next(); {
		k, v := it.Element()
		out[k.AsString()] = v.AsString()
	}
	return out, nil
}

func sortedArtifactDecls(arts map[string]workerspec.Artifact) []workerspec.Artifact {
	if len(arts) == 0 {
		return nil
	}
	out := make([]workerspec.Artifact, 0, len(arts))
	for _, a := range arts {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

func resolveToolBindings(
	toolIDs []string,
	terminateToolID string,
	toolUses []workerspec.ToolUse,
	catalog map[string]plan.ToolSpec,
	envs map[string]ExternalToolEnvConfig,
) ([]toolruntime.ToolBinding, []plan.ToolSpec, error) {
	var bindings []toolruntime.ToolBinding
	var goTools []plan.ToolSpec
	seenGo := make(map[string]struct{})

	appendTool := func(id string, exposed string, preset cty.Value, terminate bool) error {
		spec, ok := catalog[id]
		if !ok {
			return fmt.Errorf("worker runner: tool %q not found in catalog", id)
		}
		var envCfg ExternalToolEnvConfig
		if envs != nil {
			envCfg = envs[id]
		}
		presetJSON, err := marshalPresetInputJSON(preset)
		if err != nil {
			return err
		}
		bindings = append(bindings, toolruntime.ToolBinding{
			Spec:            spec.RuntimeDTO(),
			ExposedName:     exposed,
			PresetInputJSON: presetJSON,
			Terminate:       terminate,
			Env:             envCfg.Env,
			EnvRefs:         envCfg.EnvRefs,
			Timeout:         envCfg.Timeout,
		})
		if spec.Kind == "go" {
			if _, dup := seenGo[spec.ID]; !dup {
				seenGo[spec.ID] = struct{}{}
				goTools = append(goTools, spec)
			}
		}
		return nil
	}

	if len(toolUses) > 0 {
		for _, tu := range toolUses {
			if err := appendTool(tu.ToolID, tu.Name, tu.Input, tu.Terminate); err != nil {
				return nil, nil, err
			}
		}
		return bindings, goTools, nil
	}

	seen := make(map[string]struct{}, len(toolIDs)+1)
	for _, id := range toolIDs {
		seen[id] = struct{}{}
		if err := appendTool(id, "", cty.NilVal, id == terminateToolID); err != nil {
			return nil, nil, err
		}
	}
	if terminateToolID != "" {
		if _, exists := seen[terminateToolID]; !exists {
			if err := appendTool(terminateToolID, "", cty.NilVal, true); err != nil {
				return nil, nil, err
			}
		}
	}
	return bindings, goTools, nil
}

func materializeMCPServers(servers []mcppkg.Config, toolIDs, resourceIDs []string, lookupEnv func(string) (string, bool)) ([]harnessruntime.MCPServerConfig, error) {
	if len(servers) == 0 || (len(toolIDs) == 0 && len(resourceIDs) == 0) {
		return nil, nil
	}
	out := make([]harnessruntime.MCPServerConfig, 0, len(servers))
	for _, srv := range servers {
		mat, err := harnessruntime.MaterializeMCPServerConfig(srv, lookupEnv)
		if err != nil {
			return nil, err
		}
		out = append(out, mat)
	}
	return out, nil
}

func filterMCPResources(all []toolruntime.MCPResourceSpec, resourceIDs []string) []toolruntime.MCPResourceSpec {
	if len(all) == 0 || len(resourceIDs) == 0 {
		return nil
	}
	allowed := make(map[string]struct{}, len(resourceIDs))
	for _, id := range resourceIDs {
		allowed[id] = struct{}{}
	}
	var out []toolruntime.MCPResourceSpec
	for _, spec := range all {
		if _, ok := allowed[spec.ID]; ok {
			out = append(out, spec)
		}
	}
	return out
}

func toToolFilter(names []string) harnessruntime.ToolFilter {
	if names == nil {
		return harnessruntime.ToolFilter{}
	}
	return harnessruntime.ToolFilter{
		Configured: true,
		Names:      slices.Clone(names),
	}
}

func effectivePermission(perm string) string {
	if strings.TrimSpace(perm) == "" {
		return workerspec.DefaultPermission
	}
	return perm
}

func effectiveModelID(model, profile string) string {
	if strings.TrimSpace(profile) != "" {
		return profile
	}
	return model
}

func effectiveCheckpointDiary(last *session.DiaryInput, completed, next string) session.DiaryInput {
	if last != nil {
		return *last
	}
	return session.DiaryInput{
		Completed: []string{completed},
		NextSteps: []string{next},
	}
}

// pauseCheckpointDiary builds the auto-checkpoint diary taken right before a human pause. When the
// turn never called sofa_checkpoint the diary is synthesized, and the asked question must land in
// OpenQuestions so the pause is always reconstructible from the checkpoint branch alone.
func pauseCheckpointDiary(last *session.DiaryInput, decision *session.DecisionRequest, pauseReason string) session.DiaryInput {
	diary := effectiveCheckpointDiary(last, "paused for human input", "resume after human decision")
	if last != nil {
		return diary
	}
	question := ""
	if decision != nil {
		question = strings.TrimSpace(decision.Question)
	}
	open := make([]string, 0, 2)
	if question != "" {
		open = append(open, question)
	}
	if reason := strings.TrimSpace(pauseReason); reason != "" && reason != question {
		open = append(open, reason)
	}
	if len(open) > 0 {
		diary.OpenQuestions = open
	}
	return diary
}

// scrubDiaryInput redacts every free-text diary field with the execution redactor. A nil redactor is
// an exact pass-through, so callers without a secret set keep the pre-068 behaviour.
func scrubDiaryInput(r *redact.Redactor, diary session.DiaryInput) session.DiaryInput {
	if r == nil {
		return diary
	}
	scrub := func(in []string) []string {
		if len(in) == 0 {
			return in
		}
		out := make([]string, len(in))
		for i, line := range in {
			out[i] = r.ScrubStrict(line)
		}
		return out
	}
	diary.Completed = scrub(diary.Completed)
	diary.Hypotheses = scrub(diary.Hypotheses)
	diary.Decisions = scrub(diary.Decisions)
	diary.TestEvidence = scrub(diary.TestEvidence)
	diary.OpenQuestions = scrub(diary.OpenQuestions)
	diary.NextSteps = scrub(diary.NextSteps)
	return diary
}

func findFallback(fallbacks []workerspec.FallbackConfig, reason, preferredName string) (workerspec.FallbackConfig, bool) {
	for _, fb := range fallbacks {
		if !slices.Contains(fb.On, reason) {
			continue
		}
		if preferredName != "" && fb.Name != preferredName {
			continue
		}
		return fb, true
	}
	return workerspec.FallbackConfig{}, false
}

func appendPromptSection(base, extra string) string {
	if strings.TrimSpace(extra) == "" {
		return base
	}
	if strings.TrimSpace(base) == "" {
		return extra
	}
	return base + "\n\n" + extra
}

func formatArtifactIssuesPromptWithRoot(issues []artifact.Issue, artifactsRoot string) string {
	root := strings.TrimSpace(artifactsRoot)
	if root == "" {
		root = workerspec.ContainerArtifactsRoot
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Artifact validation failed after Work completion. Fix all missing/invalid artifacts under %s and resubmit:\n", root)
	for _, iss := range issues {
		pathStr := ""
		if iss.Path != nil {
			pathStr = *iss.Path
		}
		hint := ""
		if iss.RepairHint != nil {
			hint = *iss.RepairHint
		}
		fmt.Fprintf(&b, "- [%s] %s (%s) %s\n", iss.Code, iss.Message, pathStr, hint)
	}
	return strings.TrimSpace(b.String())
}

func formatGatekeeperFailurePrompt(f *GatekeeperFailure) string {
	if f == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Gatekeeper %q failed:\n", sandboxruntime.SanitizeProcessOutput(f.Name))
	fmt.Fprintf(&b, "- command: %s\n", sandboxruntime.SanitizeProcessOutput(strings.Join(f.Command, " ")))
	fmt.Fprintf(&b, "- exit_code: %d (expected %d, timed_out=%v)\n", f.ExitCode, f.ExpectedExitCode, f.TimedOut)
	if len(f.DirtyFiles) > 0 {
		fmt.Fprintf(&b, "- dirty_files: %s\n", sandboxruntime.SanitizeProcessOutput(strings.Join(f.DirtyFiles, ", ")))
	}
	if stdout := sandboxruntime.SanitizeProcessOutput(f.Stdout); strings.TrimSpace(stdout) != "" {
		fmt.Fprintf(&b, "- stdout:\n%s\n", strings.TrimSpace(stdout))
	}
	if stderr := sandboxruntime.SanitizeProcessOutput(f.Stderr); strings.TrimSpace(stderr) != "" {
		fmt.Fprintf(&b, "- stderr:\n%s\n", strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(b.String())
}

func formatQCRevisePrompt(verdict session.QCVerdict, openIssues []session.QCIssue) string {
	return formatQCRevisePromptWithReprosRoot(verdict, openIssues, ContainerQCReprosDir)
}

func formatQCRevisePromptWithReprosRoot(verdict session.QCVerdict, openIssues []session.QCIssue, qcReprosRoot string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "QC returned verdict %q: %s\nOpen QC issues to resolve:\n", verdict.Decision, verdict.Summary)
	hasReproFile := false
	for _, iss := range openIssues {
		severity := strings.ToUpper(iss.Severity)
		if severity == "" {
			severity = strings.ToUpper(session.QCSeverityBlocker)
		}
		fmt.Fprintf(&b, "- %s [%s] [%s/%s]: %s", iss.ID, severity, iss.Criterion, iss.Code, iss.Message)
		if iss.Path != "" {
			fmt.Fprintf(&b, " (path: %s)", iss.Path)
		}
		if iss.Evidence != "" {
			fmt.Fprintf(&b, " — evidence: %s", iss.Evidence)
		}
		if iss.RepairHint != "" {
			fmt.Fprintf(&b, " — hint: %s", iss.RepairHint)
		}
		if reproFile := strings.TrimSpace(iss.ReproFile); reproFile != "" {
			hasReproFile = true
			fmt.Fprintf(&b, "\n  Repro test file (read-only): %s", formatQCReproFilePath(qcReprosRoot, reproFile))
		}
		b.WriteByte('\n')
	}
	if hasReproFile {
		b.WriteString("\nRepro test files: for every blocker with a read-only repro test file above, inspect or copy it into the workspace, run it first to confirm it fails (red), then implement the fix and verify it passes (green).")
	}
	b.WriteString("\nRegression tests: for every blocker you fix, you MUST also implement the concrete regression test case(s) specified in QC's hint (such as its `Regression test:` block) to lock in the fix and prevent follow-up regressions.")
	fmt.Fprintf(&b, "\nScope-boundary deadlock fast path: if QC raised a scope-boundary blocker alongside a functional blocker, immediately call `%s` to request operator scope approval instead of burning extra QC rounds debating scope with QC.", session.ToolSofaRequestDecision)
	fmt.Fprintf(&b, "\nIf context compaction or session resume has dropped this list, call `%s` to re-fetch the current QC ledger instead of re-reading files.", toolSofaQCListIssues)
	return strings.TrimSpace(b.String())
}

func formatQCReproFilePath(qcReprosRoot, rel string) string {
	root := strings.TrimSpace(qcReprosRoot)
	if root == "" {
		root = ContainerQCReprosDir
	}
	return strings.TrimRight(root, `/\`) + "/" + strings.TrimLeft(rel, "/")
}

func appendQCListIssuesRecoveryHint(prompt string) string {
	hint := fmt.Sprintf("If context compaction or session resume has dropped the open QC issue list, call `%s` to re-fetch the current QC ledger.", toolSofaQCListIssues)
	if strings.TrimSpace(prompt) == "" {
		return hint
	}
	return prompt + "\n\n" + hint
}

func formatRecoveredQCPrompt(ledger *session.QCLedger, stripRepairHints bool) string {
	return formatRecoveredQCPromptWithReprosRoot(ledger, stripRepairHints, ContainerQCReprosDir)
}

func formatRecoveredQCPromptWithReprosRoot(ledger *session.QCLedger, stripRepairHints bool, qcReprosRoot string) string {
	if ledger == nil {
		return ""
	}
	open := ledger.OpenBlockerIssuesSnapshot()
	if len(open) == 0 {
		return ""
	}
	if stripRepairHints {
		for i := range open {
			open[i].RepairHint = ""
		}
	}
	base := formatQCRevisePromptWithReprosRoot(session.QCVerdict{
		Decision: "revise",
		Summary:  "Unresolved blocker issues were recovered from a previous epoch.",
	}, open, qcReprosRoot)
	return appendPromptSection(base, formatQCLedgerHistoryForPrompt(ledger, stripRepairHints))
}

func qcDeltaLineSet(spans *session.UnifiedDiffDeltaSpans) session.DeltaLineSet {
	if spans == nil {
		return nil
	}
	return spans
}

func buildQCPromptForRound(redactor *redact.Redactor, explicit string, p qcRoundParams) string {
	layout := newPromptPathLayoutWithQCRepros(p.QCSandbox.Runtime, p.WorkspaceDir, p.QCReprosDir, p.DualRoot)
	if p.Frozen {
		return buildFrozenQCPrompt(p.Round, p.Ledger, layout)
	}
	base := buildQCPromptWithPrevSHALayout(redactor, explicit, p.Round, p.Criteria, p.Ledger, p.PrevRoundSHA, layout)
	if p.RelRound < 2 {
		return base
	}
	var extra strings.Builder
	limit, limited := p.ConvergencePolicy.QuotaForRelRound(p.RelRound)
	if limited {
		fmt.Fprintf(&extra, "## Round %d Incremental Convergence Budget\n", p.RelRound)
		fmt.Fprintf(&extra, "- Remaining new `blocker` quota for this round: %d (any blocker beyond this quota is automatically downgraded to `nit`).\n", limit)
		extra.WriteString("- Every new `blocker` MUST include `anchor_line` (1-based line number) falling inside the changed diff spans below; any blocker outside these spans is automatically downgraded to `nit`.\n")
	}
	if p.DeltaSpans != nil && !p.DeltaSpans.IsEmpty() {
		extra.WriteString("\n### Allowed Delta Diff Spans (`git diff -U0 prev..HEAD` ±10 lines)\n")
		extra.WriteString(p.DeltaSpans.FormatSummary())
		extra.WriteByte('\n')
	}
	return appendPromptSection(base, strings.TrimSpace(extra.String()))
}

func buildFrozenQCPrompt(round int, ledger *session.QCLedger, layout promptPathLayout) string {
	var b strings.Builder
	fmt.Fprintf(&b, "QC Audit Round %d (Frozen Verification Round)\n\n", round)
	b.WriteString(frozenQCAuditSystemPromptFor(layout))
	b.WriteString("\n\n")
	if ledger != nil {
		open := ledger.OpenBlockerIssuesSnapshot()
		if len(open) > 0 {
			b.WriteString("Open blockers to verify and resolve:\n")
			for _, iss := range open {
				fmt.Fprintf(&b, "- %s [%s/%s]: %s", iss.ID, iss.Criterion, iss.Code, iss.Message)
				if iss.ReproFile != "" {
					fmt.Fprintf(&b, " — locked repro_file: %s", formatQCReproFilePath(layout.qcReprosRoot, iss.ReproFile))
				}
				if iss.RepairHint != "" {
					fmt.Fprintf(&b, " — repair_hint: %s", iss.RepairHint)
				}
				b.WriteByte('\n')
			}
		} else {
			b.WriteString("No open blockers remain in the ledger.\n")
		}
	}
	fmt.Fprintf(&b, "\nFor blockers with a locked repro_file, run the locked repro file. For blockers without a repro_file, verify the repair_hint closure condition against the latest diff or an exact named test. Resolve every verified blocker via `%s`, and finish by calling `%s` (`pass` when 0 open blockers remain; `revise` if any open blocker still fails).",
		session.ToolSofaQCResolveIssues, session.ToolSofaQCSubmitVerdict)
	return strings.TrimSpace(b.String())
}

func buildQCPrompt(redactor *redact.Redactor, explicit string, round int, criteria map[string]string, ledger *session.QCLedger) string {
	return buildQCPromptWithPrevSHALayout(redactor, explicit, round, criteria, ledger, "", newPromptPathLayout("podman", sandboxruntime.DefaultContainerWorkingDir))
}

func buildQCPromptWithPrevSHALayout(redactor *redact.Redactor, explicit string, round int, criteria map[string]string, ledger *session.QCLedger, prevRoundSHA string, layout promptPathLayout) string {
	var b strings.Builder
	if strings.TrimSpace(explicit) != "" {
		b.WriteString(strings.TrimSpace(explicit))
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "QC Audit Round %d\nCriteria:\n", round)
	keys := make([]string, 0, len(criteria))
	for k := range criteria {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "- %s: %s\n", k, criteria[k])
	}
	b.WriteString("\n")
	b.WriteString(formatQCRoundAuditDisciplineLayout(round, prevRoundSHA, layout))
	b.WriteString("\n")
	if ledger != nil {
		writeQCPromptLedgerSection(&b, redactor, round, ledger, prevRoundSHA)
	}
	fmt.Fprintf(&b, "\nInspect frozen %s and %s, use %s to inspect the ledger, %s / %s / %s as needed, and finish with %s.",
		layout.workingDir, layout.artifactsRoot,
		toolSofaQCListIssues, session.ToolSofaQCOpenIssues, session.ToolSofaQCUpdateIssueHint, session.ToolSofaQCResolveIssues, session.ToolSofaQCSubmitVerdict)
	return strings.TrimSpace(b.String())
}

func writeQCPromptLedgerSection(b *strings.Builder, redactor *redact.Redactor, round int, ledger *session.QCLedger, prevRoundSHA string) {
	open := ledger.OpenIssuesSnapshot()
	var blockers, informational []session.QCIssue
	for _, iss := range open {
		if normalizeQCIssueSeverity(iss.Severity) == session.QCSeverityBlocker {
			blockers = append(blockers, iss)
		} else {
			informational = append(informational, iss)
		}
	}
	if len(blockers) > 0 {
		b.WriteString("\nPreviously opened unresolved issues (verify and close via sofa_qc_resolve_issues if fixed):\n")
		for _, iss := range blockers {
			fmt.Fprintf(b, "- %s [%s/%s]: %s", iss.ID, iss.Criterion, iss.Code, iss.Message)
			if iss.ReproFile != "" {
				fmt.Fprintf(b, " — repro_file: %s", iss.ReproFile)
			}
			if iss.RepairHint != "" {
				fmt.Fprintf(b, " — repair_hint: %s", iss.RepairHint)
			}
			b.WriteByte('\n')
		}
		if round >= 2 || git.IsValidCommitSHA(strings.TrimSpace(prevRoundSHA)) {
			fmt.Fprintf(b, "\nFor every blocker that is still not fixed, call %s to update its repair_hint with the exact per-issue residual gap and any required Regression test: case(s) so the next Work round receives a per-issue directive.\n", session.ToolSofaQCUpdateIssueHint)
		}
	}
	if len(informational) > 0 {
		b.WriteString("\nPreviously recorded non-blocking nits/suggestions (informational only; do not block pass):\n")
		for _, iss := range informational {
			fmt.Fprintf(b, "- %s [%s] [%s/%s]: %s\n", iss.ID, normalizeQCIssueSeverity(iss.Severity), iss.Criterion, iss.Code, iss.Message)
		}
	}
	effectiveRound := round + ledger.PriorAuditRounds()
	if notice := formatTriageAntiResurrectionNotice(triageDowngradedIssuesFromLedger(ledger, effectiveRound, redactor)); notice != "" {
		b.WriteString("\n")
		b.WriteString(notice)
		b.WriteString("\n")
	}
}

func formatQCRoundAuditDisciplineLayout(round int, prevRoundSHA string, layout promptPathLayout) string {
	validPrevSHA := strings.TrimSpace(prevRoundSHA)
	if !git.IsValidCommitSHA(validPrevSHA) {
		validPrevSHA = ""
	}
	if round <= 1 && validPrevSHA == "" {
		return "Round 1 Audit Discipline (Exhaustive Single-Pass Scan):\n" +
			"- Conduct a thorough, exhaustive single-pass audit of all delivered changes and artifacts against every declared criterion.\n" +
			"- Report ALL genuine blockers in Round 1 — never stop scanning early after finding the first 1-2 blockers so rework can resolve everything in one pass."
	}
	diffTarget := "the latest incremental rework diff"
	if validPrevSHA != "" {
		diffTarget = fmt.Sprintf("`git diff %s..HEAD`", validPrevSHA)
	}
	return "Round 2+ Audit Discipline (Convergence & Regression Verification):\n" +
		"- This is a fresh-session convergence & regression verification round. Focus strictly on:\n" +
		"  1. (1) verifying whether previously opened blockers are fixed using each blocker's locked `repro_file` / closure condition. If the original repro now passes, you MUST resolve that `issue_id` via `sofa_qc_resolve_issues` (never swap `repro_file` on an existing `issue_id`; `sofa_qc_update_issue_hint` rejects replacing a locked `repro_file`).\n" +
		"  2. (2) inspecting ONLY the incremental fix diff (" + diffTarget + ") to verify the fix did not introduce genuine regressions or break a gate/invariant.\n" +
		"  3. Do NOT re-audit unchanged pre-existing code to hunt for brand-new secondary edge cases. Do NOT open new blockers on untouched code from earlier rounds unless it is a severe production defect (security vulnerability, data corruption/loss, panic/crash, or deadlock/fencing bypass).\n" +
		"- Any genuine regression found in " + diffTarget + " MUST be opened as a new `issue_id` via `sofa_qc_open_issues` (which automatically stamps `opened_in_round`) with a runnable repro in `" + qcReprosDisplayRoot(layout) + "/`.\n" +
		"- Newly noticed minor or esoteric edge cases on untouched code MUST be recorded as `nit`/`suggestion` (non-blocking) or omitted so rounds converge cleanly."
}
