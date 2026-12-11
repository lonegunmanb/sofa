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

	"github.com/google/uuid"
	"github.com/lonegunmanb/sofa/internal/artifact"
	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessinstaller "github.com/lonegunmanb/sofa/internal/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	mcppkg "github.com/lonegunmanb/sofa/internal/mcp"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/lonegunmanb/sofa/internal/redact"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	toolruntime "github.com/lonegunmanb/sofa/internal/tool/runtime"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/zclconf/go-cty/cty"
)

// secretRedactorKey scopes the per-execution secret redactor on the runner context, so the single
// trusted checkpoint writer can scrub agent-authored diary text before it is persisted.
type secretRedactorKey struct{}

// WithSecretRedactor attaches the execution redactor to ctx. A nil redactor leaves ctx untouched.
func WithSecretRedactor(ctx context.Context, r *redact.Redactor) context.Context {
	if r == nil {
		return ctx
	}
	return context.WithValue(ctx, secretRedactorKey{}, r)
}

// SecretRedactorFromContext returns the redactor attached by WithSecretRedactor, if any.
func SecretRedactorFromContext(ctx context.Context) *redact.Redactor {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(secretRedactorKey{}).(*redact.Redactor)
	return r
}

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
	return &WorkerRunner{deps: deps}, nil
}

func (r *WorkerRunner) artifactService() *artifact.Service {
	if r.deps.ArtifactSvc != nil {
		return r.deps.ArtifactSvc
	}
	return artifact.NewService(r.deps.BlobStore, artifact.ServiceOptions{})
}

func (r *WorkerRunner) sandboxEngine() sandboxruntime.Engine {
	if r.deps.SandboxEngine != nil {
		return r.deps.SandboxEngine
	}
	return sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{
		GitAdapter: r.deps.GitAdapter,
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
	if err := ctx.Err(); err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	if strings.TrimSpace(req.RunID) == "" {
		return NodeOutcome{Status: StatusFailed, FailureReason: "run_id is required"}, errors.New("worker runner: run_id is required")
	}
	if strings.TrimSpace(req.NodeAddr) == "" {
		return NodeOutcome{Status: StatusFailed, FailureReason: "node_addr is required"}, errors.New("worker runner: node_addr is required")
	}
	if req.Epoch == 0 {
		return NodeOutcome{Status: StatusFailed, FailureReason: "epoch must be > 0"}, errors.New("worker runner: epoch must be > 0")
	}
	if strings.TrimSpace(req.RepoURL) == "" {
		return NodeOutcome{Status: StatusFailed, FailureReason: "repo_url is required"}, errors.New("worker runner: repo_url is required")
	}

	basedSource := firstNonBlank(req.BasedSource, req.Worker.UpstreamRef, req.Worker.UpstreamSHA)
	if basedSource == "" {
		const msg = "the resolved upstream ref is required"
		return NodeOutcome{Status: StatusFailed, FailureReason: msg}, errors.New("worker runner: " + msg)
	}
	systemPrompt, err := resolveStringOrCty(req.SystemPrompt, req.Worker.SystemPrompt, "system_prompt")
	if err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	initialPrompt := resolveOptionalStringOrCty(req.Prompt, req.Worker.Prompt)
	lookupEnv := req.LookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	hostOS := strings.TrimSpace(req.HostOS)
	if hostOS == "" {
		hostOS = goruntime.GOOS
	}

	workSandbox, err := lookupSandbox(req.Sandboxes, req.Worker.Sandbox, "worker sandbox")
	if err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	// QC and Gatekeeper always run with the owning worker's sandbox config; the qc block has no
	// sandbox dimension to override.
	qcSandbox := workSandbox
	workHarness, err := lookupHarness(req.Harnesses, req.Worker.Harness, "worker harness")
	if err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	workProvider, hasWorkProvider, err := lookupOptionalProvider(req.ModelProviders, req.Worker.ModelProvider, "worker model_provider")
	if err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	workRetry, err := computeRetryPolicy(hasWorkProvider, workProvider, req.Worker.Retry, nil)
	if err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	// A configured duo_review arbitrator changes the QC loop shape for the whole execution: the
	// Worker<->QC negotiation is disabled, and two independent read-only experts may run once.
	duo := duoReviewConfig(req.Worker.QC)

	workIsHost := sandboxspec.HostRuntime == workSandbox.Runtime
	qcIsHost := workIsHost
	var hostGit hostWorkspaceGit
	if workIsHost {
		hg, hostErr := hostWorkspaceGitFor(r.deps.GitAdapter)
		if hostErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: hostErr.Error()}, hostErr
		}
		hostGit = hg
	}
	forbiddenPrefixes := forbiddenPrefixesForPhases(workIsHost)

	// container_nesting requires a privileged nested engine inside the Work sandbox, so the work
	// directory it sees is corruptible. Every verdict below is therefore taken against the
	// host-only trusted repo instead (see nesting_workspace.go).
	nestingActive := workSandbox.ContainerNesting != nil
	workStoreVolume := ""
	if workSandbox.ContainerNesting != nil {
		volumeMgr, ok := r.sandboxEngine().(sandboxruntime.VolumeManager)
		if !ok {
			nestingErr := fmt.Errorf("worker runner: sandbox engine %T cannot own the named volume required by container_nesting", r.sandboxEngine())
			return NodeOutcome{Status: StatusFailed, FailureReason: nestingErr.Error()}, nestingErr
		}
		workStoreVolume = nestingVolumeName(req)
		if createErr := volumeMgr.CreateVolume(ctx, workSandbox, workStoreVolume); createErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: createErr.Error()}, fmt.Errorf("create work image-store volume %q: %w", workStoreVolume, createErr)
		}
		// The node-level image store is caller-owned: the engine never removes it, so this defer is
		// the single place that releases it on success, failure, timeout and cancellation. It runs
		// under its own timeout so a cancelled or stalled node still releases the volume.
		defer func() {
			rmCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			rmErr := volumeMgr.RemoveVolume(rmCtx, workSandbox, workStoreVolume)
			if rmErr == nil {
				return
			}
			leakErr := fmt.Errorf("remove work image-store volume %q: %w", workStoreVolume, rmErr)
			if req.OnEvent != nil {
				req.OnEvent(harnessruntime.Event{
					TimestampUnixNano: time.Now().UnixNano(),
					Kind:              harnessruntime.EventSessionWarning,
					ErrorMessage:      leakErr.Error(),
				})
			}
			// This codebase has no logger, so the returned error is the only reliable surface. It is
			// joined into the node outcome's ErrMessage without rewriting an already-decided status,
			// which keeps a leaked named volume from disappearing when no event callback is wired.
			runErr = errors.Join(runErr, leakErr)
		}()
	}

	workPlatform, err := r.resolvePhasePlatforms(ctx, req, workIsHost)
	if err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	qcPlatform := workPlatform

	// Step 1: Prepare isolated host working directory and clean up unconditionally on return.
	baseTempRoot := strings.TrimSpace(req.TempRoot)
	if baseTempRoot == "" {
		baseTempRoot = os.TempDir()
	}
	execRoot := filepath.Join(
		baseTempRoot,
		sanitizePathSegment(req.RunID, "run"),
		fmt.Sprintf("%s-e%d-%s", sanitizeNodeDirSegment(req.NodeAddr), req.Epoch, uuid.NewString()[:8]),
	)
	workspaceDir := filepath.Join(execRoot, "workspace")
	if nestingActive {
		// The single workspace dir becomes the host-only trusted repo: it is prepared from the
		// remote, never mounted into a container, and it is where every commit is created.
		workspaceDir = filepath.Join(execRoot, trustedRepoDirName)
	}
	importsDir := filepath.Join(execRoot, "imports")
	artifactsDir := filepath.Join(execRoot, "artifacts")
	workStoreDir := filepath.Join(execRoot, "work-session-store")
	qcStoreDir := filepath.Join(execRoot, "qc-session-store")
	workToolsDir := filepath.Join(execRoot, "tools", "work")
	qcToolsDir := filepath.Join(execRoot, "tools", "qc")
	if workIsHost {
		// A host Work phase runs with its working directory set to the Work workspace and addresses
		// `.sofa/artifacts` and `.sofa/imports` relative to it. With nesting the Work workspace is
		// the corruptible work clone rather than the trusted repo, so the host bookkeeping roots
		// follow the directory the host session actually sees; they are created after the clone.
		hostSofaRoot := workspaceDir
		if nestingActive {
			hostSofaRoot = filepath.Join(execRoot, workWorkspaceDirName)
		}
		importsDir = filepath.Join(hostSofaRoot, workerspec.HostImportsRoot)
		artifactsDir = filepath.Join(hostSofaRoot, workerspec.HostArtifactsRoot)
	}

	workSkillsRoot := filepath.Join(execRoot, "skills", sandboxruntime.NodeWorkRole)
	qcSkillsRoot := filepath.Join(execRoot, "skills", sandboxruntime.NodeQCRole)
	pluginSocketDir := filepath.Join(execRoot, "plugin-sock")
	// The out-of-band tool result channel lives outside every workspace and is split per role so a
	// Work tool can never write into the QC channel (or the reverse).
	toolIPCRoot := filepath.Join(execRoot, "tool-ipc")
	workToolIPCDir := filepath.Join(toolIPCRoot, sandboxruntime.NodeWorkRole)
	qcToolIPCDir := filepath.Join(toolIPCRoot, sandboxruntime.NodeQCRole)
	var expert1Paths, expert2Paths expertRolePaths
	execRootDirs := []string{workStoreDir, qcStoreDir, workToolsDir, qcToolsDir, toolIPCRoot, workToolIPCDir, qcToolIPCDir}
	if duo != nil {
		expert1Paths = expertRolePathsFor(execRoot, sandboxruntime.NodeExpert1Role)
		expert2Paths = expertRolePathsFor(execRoot, sandboxruntime.NodeExpert2Role)
		for _, paths := range []expertRolePaths{expert1Paths, expert2Paths} {
			execRootDirs = append(execRootDirs, paths.StoreDir, paths.ToolsDir, paths.SkillsDir, paths.ToolIPCDir)
		}
	}
	switch {
	case !workIsHost:
		// Container mode mounts one shared node container, so the role trees and the cross-round
		// go-plugin socket directory have to exist before it starts.
		execRootDirs = append(execRootDirs, importsDir, artifactsDir, workSkillsRoot, qcSkillsRoot, pluginSocketDir)
	case nestingActive:
		// Only the trusted repo exists yet; the work clone and its `.sofa` bookkeeping follow once
		// the trusted repo has been prepared and cloned.
		execRootDirs = append(execRootDirs, workspaceDir)
	default:
		execRootDirs = append(execRootDirs, workspaceDir, importsDir, artifactsDir)
	}
	for _, dir := range execRootDirs {
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: mkErr.Error()}, fmt.Errorf("create worker temp dir %q: %w", dir, mkErr)
		}
	}
	if !workIsHost {
		// A non-root container user must be able to traverse into the channel root but never list
		// it; the per-call directory is widened separately at call time.
		ipcDirs := []string{toolIPCRoot, workToolIPCDir, qcToolIPCDir}
		if duo != nil {
			ipcDirs = append(ipcDirs, expert1Paths.ToolIPCDir, expert2Paths.ToolIPCDir)
		}
		for _, dir := range ipcDirs {
			if chmodErr := os.Chmod(dir, 0o711); chmodErr != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: chmodErr.Error()}, fmt.Errorf("prepare tool ipc dir %q: %w", dir, chmodErr)
			}
		}
	}
	defer func() {
		_ = os.RemoveAll(execRoot)
	}()

	// Linux caps a unix socket pathname at 108 bytes, and the epoch plugin socket directory is
	// derived from TempRoot, the run id and the node segment. The container keeps the epoch-owned
	// mount; the host dials through a short private alias so an ordinary long run cannot overflow
	// the limit.
	pluginSocketDialDir := pluginSocketDir
	if !workIsHost && hostOS == "linux" {
		dialDir, dialErr := shortNodePluginSocketDir(pluginSocketDir)
		if dialErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: dialErr.Error()}, dialErr
		}
		defer func() {
			_ = os.Remove(dialDir)
		}()
		pluginSocketDialDir = dialDir
	}

	artSvc := r.artifactService()
	// The artifact declarations are needed by the approve_e2 fast path, which publishes before any
	// container, nesting workspace or import staging exists.
	artifactDecls := sortedArtifactDecls(req.Worker.Artifacts)
	ckptMgr, err := checkpoint.NewManager(checkpoint.ManagerConfig{
		RunID:       req.RunID,
		NodeAddr:    req.NodeAddr,
		RepoURL:     req.RepoURL,
		Auth:        req.Auth,
		StateStore:  r.deps.ControlPlane,
		GitAdapter:  r.deps.GitAdapter,
		BlobStore:   r.deps.BlobStore,
		ArtifactSvc: artSvc,
	})
	if err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}

	var qcLedger *session.QCLedger
	var qcCriteria map[string]string
	if req.Worker.QC != nil {
		if hasNonEmptyQCCriteria(req.Worker.QC.Criteria) {
			qcCriteria, err = extractQCCriteria(req.Worker.QC.Criteria)
			if err != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
			}
			qcLedger, err = session.NewQCLedger(qcCriteria)
			if err != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
			}
		} else if len(req.Worker.QC.Gatekeepers) == 0 {
			err := errors.New("worker runner: qc requires at least one gatekeeper or non-empty criteria")
			return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
		}
	}

	baseSHA := strings.TrimSpace(req.BaseSHA)
	var diaryContext string
	var recoveredQCPrompt string
	var restoredCheckpointSeq uint64
	var recRes checkpoint.RecoveryResult
	var recErr error
	directive := req.ArbitrationDirective
	approveE2 := directive != nil && directive.Action == ArbitrationDirectiveApproveE2
	if approveE2 {
		// approve_e2 publishes the frozen e2 tree verbatim. It must be bound to the exact pause
		// checkpoint persisted on the card; missing/malformed fingerprints and any restore failure
		// are hard failures, and RecoverLatestAligned's older-checkpoint fallback is forbidden.
		if fpErr := directive.ValidateApproveE2Fingerprint(); fpErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: fpErr.Error()}, fpErr
		}
		if _, verifyErr := r.verifyApproveE2Checkpoint(ctx, req, directive); verifyErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: verifyErr.Error()}, verifyErr
		}
		recRes, recErr = ckptMgr.RecoverCheckpointExact(ctx, req.Epoch, directive.CheckpointSeq, workspaceDir, artifactsDir)
	} else {
		recRes, recErr = ckptMgr.RecoverLatestAligned(ctx, req.Epoch, workspaceDir, artifactsDir)
	}
	if approveE2 {
		if recErr != nil {
			failErr := fmt.Errorf("worker runner: approve_e2 requires the exact restorable e2 checkpoint: %w", recErr)
			return NodeOutcome{Status: StatusFailed, FailureReason: failErr.Error()}, failErr
		}
		if recRes.Record.Seq == 0 || recRes.Record.Seq != directive.CheckpointSeq {
			failErr := fmt.Errorf("worker runner: approve_e2 requires the exact restorable e2 checkpoint: restored sequence %d does not match bound sequence %d",
				recRes.Record.Seq, directive.CheckpointSeq)
			return NodeOutcome{Status: StatusFailed, FailureReason: failErr.Error()}, failErr
		}
	}
	switch {
	case recErr == nil:
		// The watermark is the checkpoint recovery actually aligned the workspace to. It may be older
		// than the newest complete ordinal: RecoverLatestAligned deliberately falls back when the
		// newest candidate lost its branch or its artifact snapshot, and the replayed timeline must
		// only describe the tree the agent is really standing on.
		restoredCheckpointSeq = recRes.Record.Seq
		// Pre-060c context: replaced by the interleaved timeline below, but kept so a control plane
		// without BootstrapSessionContext still recovers its diary history.
		diaryContext = recRes.DiaryPromptContext
	case errors.Is(recErr, checkpoint.ErrNoAlignedCheckpoint):
		if baseSHA == "" {
			baseSHA, err = r.deps.GitAdapter.ResolveBranchSHA(ctx, req.RepoURL, basedSource, req.Auth)
			if err != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
			}
		}
		if err := r.deps.GitAdapter.PrepareWorkspace(ctx, req.RepoURL, basedSource, baseSHA, workspaceDir, req.Auth); err != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
		}

	default:
		return NodeOutcome{Status: StatusFailed, FailureReason: recErr.Error()}, recErr
	}

	// The QC ledger snapshot lives on the node, not in the workspace, so it is restored on every
	// epoch: a node that failed with qc_exhausted before writing its first complete checkpoint still
	// owes the human the blockers it opened, and the recovered prompt tells the agent to close them.
	if qcLedger != nil {
		snapBytes, snapErr := r.deps.ControlPlane.LoadQCLedgerSnapshot(ctx)
		if snapErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: snapErr.Error()}, snapErr
		}
		if len(snapBytes) > 0 {
			if restErr := qcLedger.Restore(snapBytes); restErr != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: restErr.Error()}, restErr
			}
			if len(qcLedger.OpenBlockerIssuesSnapshot()) > 0 {
				recoveredQCPrompt = formatRecoveredQCPrompt(qcLedger)
			}
		}
	}
	// Arbitration is a once-per-execution decision. Both flags live in the persisted QC ledger so
	// an e3 crash or an ordinary human pause can never rerun the experts.
	arbitrationExecuted := req.ArbitrationCompleted || directive != nil || (qcLedger != nil && qcLedger.ArbitrationExecuted())
	forceFreshNextQC := qcLedger != nil && qcLedger.PendingFreshQC()

	// A human ruling that adopts an expert plan or supplies a clarification resumes directly at e3:
	// the round watermark becomes the round the experts arbitrated, so the next QC increment is e3,
	// and the Work prompt carries the human-selected plan instead of the stale QC remediation hints.
	resumeRound := 0
	resumeArbitrationWorkPrompt := ""
	freshQCHumanDecision := ""
	freshQCHumanPlan := ""
	if directive != nil && !approveE2 {
		resumeRound = directive.TriggerRound
		resumeArbitrationWorkPrompt = formatArbitrationResumeWorkPrompt(req, qcCriteria, qcLedger, directive)
		freshQCHumanDecision, freshQCHumanPlan = arbitrationFreshQCHumanNotice(directive)
		if duo != nil {
			forceFreshNextQC = duo.FreshQCAfterArbitration
		}
		if qcLedger != nil {
			qcLedger.MarkArbitrationExecuted(forceFreshNextQC)
			if persistErr := r.persistQCLedger(ctx, req.Epoch, qcLedger); persistErr != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: persistErr.Error()}, persistErr
			}
		}
	}

	// One bootstrap read is the single source of the persisted timeline: checkpoints, board
	// conversation and the not-yet-drained interjections all arrive together, so the runner can
	// never double-deliver a human message by mixing a recovery read with a separate diary read.
	bootstrap, bootErr := r.deps.ControlPlane.BootstrapSessionContext(ctx, req.Epoch)
	switch {
	case bootErr != nil:
		// A control plane that predates BootstrapSessionContext keeps the pre-060c behaviour and
		// falls back to the recovered diary. A fenced epoch is not a missing feature though: it means
		// another epoch already owns this node, so it must never be downgraded to that fallback.
		if errors.Is(bootErr, checkpoint.ErrStaleEpoch) {
			return NodeOutcome{Status: StatusFailed, FailureReason: bootErr.Error()}, bootErr
		}
	case bootstrap.StaleEpoch:
		err := fmt.Errorf("worker runner: bootstrap session context rejected epoch %d as stale", req.Epoch)
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	default:
		// Only a restored workspace ahead of the persisted timeline is a real divergence; a timeline
		// ahead of the restored checkpoint is the normal fallback case above.
		if restoredCheckpointSeq > bootstrap.RestoredCheckpointSeq {
			err := fmt.Errorf(
				"worker runner: restored checkpoint seq %d is newer than the bootstrap timeline watermark %d",
				restoredCheckpointSeq, bootstrap.RestoredCheckpointSeq,
			)
			return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
		}
		if timeline := session.FormatInterleavedTimeline(
			timelineCheckpointsFromRecords(bootstrap.Checkpoints, restoredCheckpointSeq),
			mergePendingInterjections(bootstrap.Conversation, bootstrap.PendingInterjections, bootstrap.NextTimelineSeq),
			restoredCheckpointSeq,
		); timeline != "" {
			diaryContext = timeline
		}
	}

	if workIsHost {
		if exclErr := ensureHostWorkspaceExclude(ctx, hostGit, workspaceDir); exclErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: exclErr.Error()}, exclErr
		}
	}

	var nesting *nestingWorkspace
	if approveE2 {
		// Nothing below this point is needed: the human approved the frozen e2 tree, so no nesting
		// workspace, import staging, container or session may be created before publishing it.
		var approvedResult json.RawMessage
		if directive.ResultJSON != nil {
			approvedResult = append(json.RawMessage(nil), directive.ResultJSON...)
		}
		return r.publishApprovedE2(
			ctx, req, ckptMgr, artSvc, basedSource, baseSHA, restoredCheckpointSeq,
			workspaceDir, artifactsDir, artifactDecls, approvedResult,
		)
	}
	// The previous baseline is read-only evidence for the resumed agent. Extract it before the
	// shared node container starts so the read-only bind mount exists at / .sofa/prev_epoch.
	req.PreviousEpochReference = r.preparePreviousEpochReference(ctx, req, execRoot)
	// Track 3b: only a clean-baseline rework (no aligned current-baseline checkpoint) is eligible for
	// deterministic migration. A recoverable checkpoint always wins over replaying the old diff.
	var migrationContext string
	if recErr != nil && errors.Is(recErr, checkpoint.ErrNoAlignedCheckpoint) && strings.TrimSpace(baseSHA) != "" {
		migration, migrationErr := r.resolveMigrationStart(
			ctx, req, workspaceDir, baseSHA,
			git.CheckpointBranchName(req.RunID, req.NodeAddr, req.Epoch),
			forbiddenPrefixes,
		)
		if migrationErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: migrationErr.Error()}, migrationErr
		}
		if migration.Conflicted {
			migrationContext = formatMigrationConflictPrompt(migration)
		}
	}
	if nestingActive {
		nesting, err = newNestingWorkspace(ctx, execRoot, workspaceDir, r.deps.GitAdapter)
		if err != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
		}
	}
	// workWorkspaceDir is the directory the Work container sees. Without nesting it is the single
	// workspace dir, which keeps the non-nesting path behaviourally identical.
	workWorkspaceDir := workspaceDir
	if nesting != nil {
		workWorkspaceDir = nesting.WorkDir()
	}
	if workIsHost && nestingActive {
		// The work clone directories are created by CloneLocalIsolated, so the host `.sofa`
		// bookkeeping roots can only be created afterwards. Host prompts read `.sofa/imports` and
		// write `.sofa/artifacts` relative to workWorkspaceDir, so these must exist there before
		// staging, validation, and publication read them.
		for _, dir := range []string{importsDir, artifactsDir} {
			if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: mkErr.Error()}, fmt.Errorf("create worker temp dir %q: %w", dir, mkErr)
			}
		}
	}

	// saveCheckpoint is the only path that writes checkpoints on the trusted repo. With nesting it
	// first mirrors the (untrusted) work worktree into the trusted repo and then re-points the work
	// workspace at the new commit so the next round starts from published state.
	//
	// Every diary field is scrubbed here, because the trusted repo is the durable copy: an agent
	// question carrying a credential would otherwise be replayed from a checkpoint in a later epoch
	// even though the reported decision card was scrubbed.
	runRedactor := SecretRedactorFromContext(ctx)
	saveCheckpoint := func(cctx context.Context, diary session.DiaryInput) (checkpoint.CheckpointRecord, error) {
		diary = scrubDiaryInput(runRedactor, diary)
		if syncErr := nesting.SyncWorktree(cctx); syncErr != nil {
			return checkpoint.CheckpointRecord{}, syncErr
		}
		if gateErr := r.revertForbiddenPathsIfPresent(cctx, workspaceDir, forbiddenPrefixes); gateErr != nil {
			return checkpoint.CheckpointRecord{}, gateErr
		}
		rec, saveErr := ckptMgr.SaveCheckpoint(cctx, req.Epoch, workspaceDir, artifactsDir, req.Worker.WritablePaths, diary)
		if saveErr != nil {
			return rec, saveErr
		}
		if refreshErr := nesting.Refresh(cctx); refreshErr != nil {
			return rec, refreshErr
		}
		return rec, nil
	}

	// handoffRecover restores both trees when sofa_checkpoint / sofa_complete_work reject an
	// unauthorized write. The frozen contract requires a hard reset of BOTH trees to the last
	// trusted commit, because the mirrored offending write already sits in the trusted repo and
	// would be published by the next checkpoint. It is nil without nesting so the single-directory
	// layout keeps its existing behaviour of leaving the offending writes for the model to correct.
	var handoffRecover func(context.Context, []string) error
	if nesting != nil {
		handoffRecover = func(hctx context.Context, _ []string) error {
			return nesting.ResetToTrusted(hctx)
		}
	}

	if err := artSvc.StageImports(ctx, importsDir, req.Imports); err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}

	// Slice 057: a container Work phase runs every session of this epoch inside ONE long-lived node
	// container, so the toolchain/image cache of round 1 is reused by every later Work, Gatekeeper and
	// QC round. Teardown is deferred immediately after a successful start and runs under its own
	// timeout, so success, failure, cancellation and pause all release the container.
	var nodeContainer *NodeContainerTarget
	var expert1Resolved, expert2Resolved *resolvedDuoReviewExpert
	if duo != nil {
		e1, resolveErr := r.resolveDuoReviewExpert(duoReviewArbitrationParams{
			Req:             req,
			ExecRoot:        execRoot,
			HasWorkProvider: hasWorkProvider,
			WorkProvider:    workProvider,
		}, sandboxruntime.NodeExpert1Role, duo.Expert1)
		if resolveErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: resolveErr.Error()}, resolveErr
		}
		e2, resolveErr := r.resolveDuoReviewExpert(duoReviewArbitrationParams{
			Req:             req,
			ExecRoot:        execRoot,
			HasWorkProvider: hasWorkProvider,
			WorkProvider:    workProvider,
		}, sandboxruntime.NodeExpert2Role, duo.Expert2)
		if resolveErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: resolveErr.Error()}, resolveErr
		}
		expert1Resolved = &e1
		expert2Resolved = &e2
	}
	if !workIsHost {
		qcHarnessForNode, nodeHarnessErr := nodeQCHarnessForContainer(req, qcCriteria)
		if nodeHarnessErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: nodeHarnessErr.Error()}, nodeHarnessErr
		}
		startParams := nodeContainerStartParams{
			Req:                  req,
			Sandbox:              workSandbox,
			Platform:             workPlatform,
			HostOS:               hostOS,
			HostWorkspaceDir:     workWorkspaceDir,
			WritablePaths:        req.Worker.WritablePaths,
			BundleDir:            req.BundleDir,
			ImportsDir:           importsDir,
			ArtifactsDir:         artifactsDir,
			WorkToolsDir:         workToolsDir,
			QCToolsDir:           qcToolsDir,
			SkillsRootDir:        filepath.Join(execRoot, "skills"),
			WorkStoreDir:         workStoreDir,
			QCStoreDir:           qcStoreDir,
			WorkToolIPCDir:       workToolIPCDir,
			QCToolIPCDir:         qcToolIPCDir,
			PluginSocketDir:      pluginSocketDir,
			PluginSocketDialDir:  pluginSocketDialDir,
			PreviousEpochDir:     previousEpochHostDir(req.PreviousEpochReference),
			WorkHarness:          workHarness,
			QCHarness:            qcHarnessForNode,
			NestingStorageVolume: workStoreVolume,
		}
		if duo != nil {
			startParams.Expert1Harness = &expert1Resolved.Harness
			startParams.Expert1SkillsDir = expert1Paths.SkillsDir
			startParams.Expert1ToolsDir = expert1Paths.ToolsDir
			startParams.Expert1StoreDir = expert1Paths.StoreDir
			startParams.Expert1ToolIPCDir = expert1Paths.ToolIPCDir
			startParams.Expert2Harness = &expert2Resolved.Harness
			startParams.Expert2SkillsDir = expert2Paths.SkillsDir
			startParams.Expert2ToolsDir = expert2Paths.ToolsDir
			startParams.Expert2StoreDir = expert2Paths.StoreDir
			startParams.Expert2ToolIPCDir = expert2Paths.ToolIPCDir
		}
		target, nodeErr := r.startNodeContainerForEpoch(ctx, startParams)
		if nodeErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: nodeErr.Error()}, nodeErr
		}
		nodeContainer = target
		req.NodeContainer = target
		defer func() {
			if stopErr := r.stopNodeContainerForEpoch(target); stopErr != nil {
				emitNodeContainerWarning(req, stopErr)
				runErr = errors.Join(runErr, stopErr)
			}
		}()
	}

	workBindings, workGoTools, err := resolveToolBindings(req.Worker.ToolIDs, req.Worker.TerminateToolID, req.Worker.ToolUses, req.Tools, req.ToolEnvs)
	if err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	workMCPServers, err := materializeMCPServers(req.MCPServers, req.Worker.MCPToolIDs, req.Worker.MCPResourceIDs, lookupEnv)
	if err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	workMCPResources := filterMCPResources(req.MCPResources, req.Worker.MCPResourceIDs)

	var matWorkProvider *harnessruntime.ProviderConfig
	if hasWorkProvider {
		p, matErr := harnessruntime.MaterializeProviderConfig(workProvider, req.Worker.Model, effectiveModelID(req.Worker.Model, req.Worker.Profile), lookupEnv)
		if matErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: matErr.Error()}, matErr
		}
		matWorkProvider = &p
	}
	matWorkHarnessEnv, err := harnessruntime.MaterializeHarnessEnv(workHarness.EnvRefs, lookupEnv)
	if err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	workHarnessOpts, err := harnessruntime.MarshalHarnessOptions(workHarness.Options)
	if err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}

	maxGKReworks := DefaultMaxGatekeeperReworks
	if req.MaxGatekeeperReworks > 0 {
		maxGKReworks = req.MaxGatekeeperReworks
	}
	if req.Worker.QC != nil {
		if req.Worker.QC.MaxGatekeeperReworksSet {
			maxGKReworks = req.Worker.QC.MaxGatekeeperReworks
		} else if req.MaxGatekeeperReworks <= 0 && req.Worker.QC.MaxGatekeeperReworks > 0 {
			maxGKReworks = req.Worker.QC.MaxGatekeeperReworks
		}
	}
	maxArtReworks := req.MaxArtifactReworks
	if maxArtReworks <= 0 {
		maxArtReworks = DefaultMaxArtifactReworks
	}

	var (
		lastWorkSessionID string
		lastQCSessionID   string
		lastWorkBase      harnessruntime.SessionConfig
		lastQCBase        harnessruntime.SessionConfig
		lastQCHarness     harnessspec.HarnessConfig
		lastQCRetry       provider.RetryPolicy
		lastDiary         *session.DiaryInput
		resultJSON        json.RawMessage
		reworkPrompt      string
		gatekeeperResults []sandboxruntime.GatekeeperRunResult
		artifactReworks   int
		gatekeeperReworks int
		qcRound           int
		workAttempt       int
		gatekeeperAttempt int
	)
	// An arbitration resume continues after round TriggerRound, so the next QC round it reaches is
	// TriggerRound+1 (the e3 round) and never re-opens e1/e2.
	qcRound = resumeRound

	// emitGatekeeper publishes a host-only gatekeeper lifecycle event attributed to the 1-based
	// gatekeeper attempt so the log stream can attribute every line to its emitter.
	emitGatekeeper := func(kind harnessruntime.EventKind, round int, text string) {
		if req.OnEvent == nil {
			return
		}
		req.OnEvent(harnessruntime.Event{
			TimestampUnixNano: time.Now().UnixNano(),
			Kind:              kind,
			SessionRole:       "gatekeeper",
			Round:             round,
			Text:              text,
		})
	}

	workContainerToolsDir := ""
	qcContainerToolsDir := ""
	qcContainerSkillsRoot := ""
	if nodeContainer != nil {
		workContainerToolsDir = dirJoin(sandboxruntime.ContainerToolsDir, sandboxruntime.NodeWorkRole)
		qcContainerToolsDir = dirJoin(sandboxruntime.ContainerToolsDir, sandboxruntime.NodeQCRole)
		qcContainerSkillsRoot = dirJoin(sandboxruntime.ContainerSkillsDir, sandboxruntime.NodeQCRole)
	}

	// The board snapshot is re-read at every phase boundary: a human can post while the epoch is
	// running, and a reply settled by an earlier attempt must never be demanded again by a rework.
	boardConversation := bootstrap.Conversation
	boardUnreplied := bootstrap.UnrepliedHumanCount
	refreshBoard := func() {
		entries, pending, listErr := r.deps.ControlPlane.ListConversation(ctx, 0)
		if listErr != nil {
			// A read failure keeps the last snapshot: the bootstrap already fenced this epoch, and a
			// transient control-plane error must never downgrade the board to an empty history.
			return
		}
		boardConversation = entries
		boardUnreplied = pending
	}

	// Step 2: Main Work -> Freeze -> Artifact Validate -> Gatekeeper -> Read-Only QC rework loop.
workQCLoop:
	for {
		refreshBoard()
		workAttempt++
		effectiveSysPrompt := systemPrompt
		turnPrompt := initialPrompt
		resumeID := ""
		if lastWorkSessionID != "" {
			resumeID = lastWorkSessionID
			turnPrompt = reworkPrompt
		} else if resumeArbitrationWorkPrompt != "" {
			// The human ruling replaces the QC remediation hints entirely: only the interleaved
			// timeline is appended so a stale RepairHint can never leak into the e3 turn.
			turnPrompt = appendPromptSection(resumeArbitrationWorkPrompt, diaryContext)
		} else {
			// The interleaved timeline is the single diary view: it replaces journalDiaryPrompt
			// entirely, so HistorySummaryStyle text and the timeline can never both appear. A
			// migration-conflict notice is appended once, for the first clean-baseline turn.
			turnPrompt = appendPromptSection(appendPromptSection(appendPromptSection(initialPrompt, recoveredQCPrompt), diaryContext), migrationContext)
		}
		effectiveSysPrompt = composeWorkSystemPrompt(effectiveSysPrompt, "", buildWorkRuntimeContractPrompt(workRuntimeContractInput{
			SandboxRuntime:   workSandbox.Runtime,
			WorkingDir:       workWorkspaceDir,
			WritablePaths:    req.Worker.WritablePaths,
			Artifacts:        req.Worker.Artifacts,
			Imports:          mergeImportArtifacts(req.Worker.Imports, req.Imports),
			TerminateTool:    terminateToolName(workBindings),
			Fallbacks:        req.Worker.Fallbacks,
			ContainerNesting: workSandbox.ContainerNesting,
			QCLedger:         qcLedger,
		}))

		workSkillsStageRoot := filepath.Join(execRoot, fmt.Sprintf("work-skills-r%d", workAttempt))
		workContainerSkillsRoot := ""
		if nodeContainer != nil {
			// The shared container mounts one stable role tree, so staged skills must land in
			// <execRoot>/skills/work and be addressed as /.sofa/skills/work/dir-NN.
			workSkillsStageRoot = workSkillsRoot
			workContainerSkillsRoot = dirJoin(sandboxruntime.ContainerSkillsDir, sandboxruntime.NodeWorkRole)
		}
		workSkills, skillErr := prepareSessionSkills(sessionSkillsInput{
			SkillDirectories:    req.Worker.SkillDirectories,
			Skills:              req.Worker.Skills,
			DisabledSkills:      req.Worker.DisabledSkills,
			BundleDir:           req.BundleDir,
			WorkspaceDir:        workWorkspaceDir,
			ImportsDir:          importsDir,
			SandboxMounts:       workSandbox.Mounts,
			StageRootDir:        workSkillsStageRoot,
			ContainerSkillsRoot: workContainerSkillsRoot,
			HostMode:            sandboxspec.HostRuntime == workSandbox.Runtime,
		})
		if skillErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: skillErr.Error()}, skillErr
		}

		workLayout := sandboxruntime.SessionMountLayout{
			Sandbox:           workSandbox,
			HostOS:            hostOS,
			ForAgentSession:   true,
			Entrypoint:        "/.sofa/harness/sofa-harness-" + workHarness.Name,
			WorkingDir:        ".",
			HostWorkspaceDir:  workWorkspaceDir,
			ReadOnlyWorkspace: false,
			WritablePaths:     slices.Clone(req.Worker.WritablePaths),
			BundleDir:         req.BundleDir,
			SkillsDir:         workSkills.HostSkillsDir,
			ImportsDir:        importsDir,
			ArtifactsDir:      artifactsDir,
			ReadOnlyArtifacts: false,
			ToolsDir:          workToolsDir,
			SessionStoreDir:   workStoreDir,
			ToolIPCDir:        workToolIPCDir,
			AllocatedDevices:  req.AllocatedDevices,
		}

		workWorkingDir := sandboxruntime.DefaultContainerWorkingDir
		workSessionStoreDir := sandboxruntime.ContainerSessionStoreDir
		if nodeContainer != nil {
			workSessionStoreDir = dirJoin(sandboxruntime.ContainerSessionStoreDir, sandboxruntime.NodeWorkRole)
		}
		if workIsHost {
			workWorkingDir = workWorkspaceDir
			workSessionStoreDir = workStoreDir
		}

		workBaseSession := harnessruntime.SessionConfig{
			SessionID:             lastWorkSessionID,
			ResumeSessionID:       resumeID,
			Model:                 req.Worker.Model,
			Profile:               req.Worker.Profile,
			ReasoningEffort:       req.Worker.ReasoningEffort,
			SystemPrompt:          effectiveSysPrompt,
			WorkingDirectory:      workWorkingDir,
			SessionStoreDirectory: workSessionStoreDir,
			PermissionMode:        effectivePermission(req.Worker.Permission),
			Provider:              matWorkProvider,
			HarnessEnv:            matWorkHarnessEnv,
			HarnessOptionsJSON:    workHarnessOpts,
			AvailableTools:        toToolFilter(req.Worker.AllowedTools),
			ExcludedTools:         toToolFilter(req.Worker.DisallowedTools),
			SkillDirectories:      workSkills.SkillDirectories,
			Skills:                workSkills.Skills,
			DisabledSkills:        workSkills.DisabledSkills,
			MCPServers:            workMCPServers,
		}
		lastWorkBase = workBaseSession

		workRes, workErr := r.runWorkAttempt(ctx, workAttemptParams{
			Req:                        req,
			Sandbox:                    workSandbox,
			Harness:                    workHarness,
			MountLayout:                workLayout,
			GoTools:                    workGoTools,
			Platform:                   workPlatform,
			BaseSession:                workBaseSession,
			Prompt:                     turnPrompt,
			DiarySummary:               "",
			InitialUnrepliedHumanCount: boardUnreplied,
			ControlPlane:               r.deps.ControlPlane,
			ToolBindings:               workBindings,
			MCPResources:               workMCPResources,
			RetryPolicy:                workRetry,
			WorkspaceDir:               workWorkspaceDir,
			VerdictDir:                 workspaceDir,
			SyncVerdictState:           nesting.SyncWorktree,
			RecoverUnauthorized:        handoffRecover,
			NestingStorageVolume:       workStoreVolume,
			ImportsDir:                 importsDir,
			ArtifactsDir:               artifactsDir,
			ForbiddenPrefixes:          forbiddenPrefixes,
			HostMode:                   workIsHost,
			HostToolsDir:               workToolsDir,
			ContainerToolsDir:          workContainerToolsDir,
			SkillDirs:                  absoluteSkillDirs(workSkills.SkillDirectories),
			ToolIPCDir:                 workToolIPCDir,
			ExecRoot:                   execRoot,
			Round:                      workAttempt,
			CheckpointFn: func(cctx context.Context, d session.DiaryInput) error {
				_, saveErr := saveCheckpoint(cctx, d)
				return saveErr
			},
			OnSessionOpened: func(sessionID string, _ harnessruntime.Capabilities) {
				if sessionID != "" {
					lastWorkSessionID = sessionID
				}
			},
		})
		if workErr != nil {
			if rbErr := r.rollbackUnauthorizedState(ctx, nesting, workspaceDir, req.Worker.WritablePaths, forbiddenPrefixes); rbErr != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: rbErr.Error()}, rbErr
			}
			if errors.Is(workErr, session.ErrProtocolAttemptsExhausted) {
				return NodeOutcome{Status: StatusFailed, FailureReason: workErr.Error()}, nil
			}
			return NodeOutcome{Status: StatusFailed, FailureReason: workErr.Error()}, workErr
		}

		if workRes.SessionID != "" {
			lastWorkSessionID = workRes.SessionID
		}
		if len(workRes.Diaries) > 0 {
			d := workRes.Diaries[len(workRes.Diaries)-1]
			lastDiary = &d
		}
		if len(workRes.Outcome.ResultJSON) > 0 {
			resultJSON = append([]byte(nil), workRes.Outcome.ResultJSON...)
		}

		switch workRes.Outcome.Status {
		case session.OutcomeWaitingHuman:
			pauseDiary := pauseCheckpointDiary(lastDiary, workRes.Outcome.DecisionRequest, workRes.Outcome.PauseReason)
			if _, ckptErr := saveCheckpoint(ctx, pauseDiary); ckptErr != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: ckptErr.Error()}, ckptErr
			}
			if err := r.persistQCLedger(ctx, req.Epoch, qcLedger); err != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
			}
			return NodeOutcome{
				Status:          StatusWaitingHuman,
				DecisionRequest: workRes.Outcome.DecisionRequest,
				PauseReason:     workRes.Outcome.PauseReason,
			}, nil

		case session.OutcomePaused:
			// sofa_pause already persisted the checkpoint through OnCheckpointRequested, so the
			// runner must not save a second one before handing control back to the controller.
			if err := r.persistQCLedger(ctx, req.Epoch, qcLedger); err != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
			}
			return NodeOutcome{Status: StatusPaused}, nil

		case session.OutcomeAgentEscalated:
			escName := ""
			if workRes.Outcome.Escalation != nil {
				escName = workRes.Outcome.Escalation.FallbackName
			}
			fb, found := findFallback(req.Worker.Fallbacks, "agent_escalated", escName)
			if !found {
				return NodeOutcome{Status: StatusFailed, FailureReason: "agent escalated without matching fallback"}, nil
			}
			if rbErr := r.rollbackUnauthorizedState(ctx, nesting, workspaceDir, req.Worker.WritablePaths, forbiddenPrefixes); rbErr != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: rbErr.Error()}, rbErr
			}
			escDiary := effectiveCheckpointDiary(lastDiary, "agent escalated to fallback "+fb.Name, "hand off to "+fb.Target)
			if _, ckptErr := saveCheckpoint(ctx, escDiary); ckptErr != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: ckptErr.Error()}, ckptErr
			}
			fbArts, pubErr := r.publishFallbackArtifacts(ctx, artSvc, req.RunID, artifactsDir, req.Worker.Artifacts, fb.Artifacts)
			if pubErr != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: pubErr.Error()}, pubErr
			}
			return NodeOutcome{
				Status:            StatusFallbackTriggered,
				FallbackName:      fb.Name,
				FallbackTarget:    fb.Target,
				FallbackReason:    "agent_escalated",
				FallbackArtifacts: fbArts,
			}, nil
		}

		// Step 2b: Host post-freeze verification (writable_paths + artifact.Validate). With nesting the
		// verdict is taken against the trusted repo after mirroring the work worktree into it, because
		// the work directory itself is writable by privileged inner containers.
		if syncErr := nesting.SyncWorktree(ctx); syncErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: syncErr.Error()}, syncErr
		}
		changed, err := r.deps.GitAdapter.StatusPaths(ctx, workspaceDir)
		if err != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
		}
		if unauth := git.FilterTrustedGitignore(
			git.FindUnauthorizedPathsWithForbidden(changed, req.Worker.WritablePaths, forbiddenPrefixes),
			workspaceDir); len(unauth) > 0 {
			if rbErr := r.deps.GitAdapter.RevertPaths(ctx, workspaceDir, unauth); rbErr != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: rbErr.Error()}, rbErr
			}
			if resetErr := nesting.ResetToTrusted(ctx); resetErr != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: resetErr.Error()}, resetErr
			}
			return NodeOutcome{
				Status:        StatusFailed,
				FailureReason: fmt.Sprintf("unauthorized paths detected after work freeze and reverted: %s", strings.Join(unauth, ", ")),
			}, nil
		}

		if len(artifactDecls) > 0 {
			_, artIssues, artErr := artifact.Validate(artifactsDir, artifactDecls)
			if artErr != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: artErr.Error()}, artErr
			}
			if len(artIssues) > 0 {
				if artifactReworks < maxArtReworks {
					artifactReworks++
					reworkPrompt = formatArtifactIssuesPrompt(artIssues)
					continue
				}
				return NodeOutcome{
					Status:        StatusFailed,
					FailureReason: formatArtifactIssuesPrompt(artIssues),
				}, nil
			}
		}

		// Step 2b2: Host QC isolation. On the host runtime QC (gatekeepers and the read-only session)
		// must never receive the main workspace, so it runs against a disposable
		// `git clone --depth=1 --no-local`. A container Work phase instead audits the shared node
		// workspace in place and is guarded by containerQCWorkspace snapshots.
		var hostQC *hostQCWorkspace
		if qcIsHost && req.Worker.QC != nil && (len(req.Worker.QC.Gatekeepers) > 0 || len(qcCriteria) > 0) {
			hostQC, err = r.prepareHostQCWorkspace(ctx, execRoot, sandboxruntime.NodeQCRole, workspaceDir, hostQCStateDirs{ArtifactsDir: artifactsDir, ImportsDir: importsDir}, qcRound+1)
			if err != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
			}
		}
		qcWorkspaceDir := workspaceDir
		qcImportsDir := importsDir
		qcArtifactsDir := artifactsDir
		if hostQC != nil {
			qcWorkspaceDir = hostQC.WorkspaceDir
			qcImportsDir = hostQC.ImportsDir
			qcArtifactsDir = hostQC.ArtifactsDir
		}
		if nodeContainer != nil {
			// The shared container has exactly one workspace mount, so QC audits the epoch workspace
			// in place; the containerQCWorkspace guard is what makes that safe.
			qcWorkspaceDir = workWorkspaceDir
			qcImportsDir = importsDir
			qcArtifactsDir = artifactsDir
		}

		// Step 2c: Deterministic gatekeeper containers inside QC phase (using qcSandbox).
		hasQCGatekeepers := req.Worker.QC != nil && len(req.Worker.QC.Gatekeepers) > 0
		if hasQCGatekeepers {
			gatekeeperAttempt++
			emitGatekeeper(harnessruntime.EventGatekeeperStart, gatekeeperAttempt, fmt.Sprintf("running %d gatekeeper(s)", len(req.Worker.QC.Gatekeepers)))
			// Slice 057 / QC: every gatekeeper command gets its own guard boundary. The container
			// engine restores a clean-tree violation before reporting it, and a daemon spawned by one
			// command must not survive into the next, so container mode snapshots, reaps and verifies
			// per command instead of once around the whole batch.
			var gkFail *sandboxruntime.GatekeeperFailure
			var gkErr error
			var roundGatekeeperResults []sandboxruntime.GatekeeperRunResult
			for _, gatekeeper := range req.Worker.QC.Gatekeepers {
				// Container mode audits the shared node workspace in place, so the pre-command state
				// is anchored here and restored as soon as that command returns.
				gatekeeperQCGuard, guardErr := captureContainerQCGuard(nodeContainer, workWorkspaceDir, hostQCStateDirs{ArtifactsDir: artifactsDir, ImportsDir: importsDir}, gatekeeperAttempt, qcWorkspaceRestorerFor(r.deps.GitAdapter))
				if guardErr != nil {
					return NodeOutcome{Status: StatusFailed, FailureReason: guardErr.Error()}, guardErr
				}
				gkFail, gkErr = r.sandboxEngine().RunGatekeepers(ctx, sandboxruntime.GatekeeperRunSpec{
					Sandbox:          qcSandbox,
					HostWorkspaceDir: qcWorkspaceDir,
					BundleDir:        req.BundleDir,
					ImportsDir:       qcImportsDir,
					ArtifactsDir:     qcArtifactsDir,
					HostOS:           hostOS,
					// Gatekeeper sidecars are always clean: the work image store is never mounted into
					// anything that produces a verdict.
					NestingStorageVolume: "",
					// In container mode the gatekeepers exec into the epoch container instead of
					// starting short-lived containers, so they observe the same toolchain state as Work.
					ExistingContainerName: nodeContainerName(nodeContainer),
					AllocatedDevices:      req.AllocatedDevices,
					Results:               &roundGatekeeperResults,
				}, []workerspec.GatekeeperConfig{gatekeeper})
				if nodeContainer != nil {
					r.reapNodeContainerProcesses(req)
				}
				// Step 2c2: verify isolation as soon as the command returns and before its result is
				// interpreted. Every gatekeeper exit - error, rework, exhausted-gatekeeper fallback or
				// plain failure - must observe the pre-command state, so a mutating gatekeeper can
				// never become the state QC audits or the artifacts that get published.
				if tamperErr := hostQC.verifyIsolation(); tamperErr != nil {
					return NodeOutcome{Status: StatusFailed, FailureReason: tamperErr.Error()}, tamperErr
				}
				if tamperErr := gatekeeperQCGuard.verify(); tamperErr != nil {
					return NodeOutcome{Status: StatusFailed, FailureReason: tamperErr.Error()}, tamperErr
				}
				// Workspace writes by a gatekeeper command are never fatal: the host restore rolls them
				// back, warns about the reverted paths and lets the command keep its own verdict.
				gatekeeperQCGuard.restoreWorkspace(ctx, gatekeeperAttempt, qcWorkspaceWarnFunc(req))
				if gkErr != nil || gkFail != nil {
					break
				}
			}
			if gkErr != nil {
				emitGatekeeper(harnessruntime.EventGatekeeperFailure, gatekeeperAttempt, gkErr.Error())
				return NodeOutcome{Status: StatusFailed, FailureReason: gkErr.Error()}, gkErr
			}
			if gkFail != nil {
				emitGatekeeper(harnessruntime.EventGatekeeperFailure, gatekeeperAttempt, formatGatekeeperFailurePrompt(gkFail))
				if gatekeeperReworks < maxGKReworks {
					gatekeeperReworks++
					reworkPrompt = formatGatekeeperFailurePrompt(gkFail)
					continue
				}
				if fb, found := findFallback(req.Worker.Fallbacks, "gatekeeper_exhausted", ""); found {
					fbArts, pubErr := r.publishFallbackArtifacts(ctx, artSvc, req.RunID, artifactsDir, req.Worker.Artifacts, fb.Artifacts)
					if pubErr != nil {
						return NodeOutcome{Status: StatusFailed, FailureReason: pubErr.Error()}, pubErr
					}
					return NodeOutcome{
						Status:            StatusFallbackTriggered,
						FallbackName:      fb.Name,
						FallbackTarget:    fb.Target,
						FallbackReason:    "gatekeeper_exhausted",
						FallbackArtifacts: fbArts,
					}, nil
				}
				return NodeOutcome{
					Status:        StatusFailed,
					FailureReason: formatGatekeeperFailurePrompt(gkFail),
				}, nil
			}
			// Only a fully passing batch becomes the "latest passing" summary experts and fresh QC see.
			gatekeeperResults = roundGatekeeperResults
			emitGatekeeper(harnessruntime.EventGatekeeperResult, gatekeeperAttempt, "gatekeeper passed")
		}

		// Step 2c3: gatekeeper-free host QC rounds still need the pre-QC isolation check, so the LLM
		// session never starts against a clone or Work state that has already diverged.
		if hostQC != nil && !hasQCGatekeepers {
			if tamperErr := hostQC.verifyIsolation(); tamperErr != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: tamperErr.Error()}, tamperErr
			}
		}

		// Step 2d: Independent read-only container QC session (only when criteria present).
		if req.Worker.QC != nil && len(qcCriteria) > 0 {
			refreshBoard()
			qcRound++
			qcLedger.SetCurrentRound(qcRound)
			// The post-arbitration auditor is stateless: every earlier issue is superseded and the
			// prompt carries the frozen final diff instead of a resumable QC session.
			qcPromptOverride := ""
			if forceFreshNextQC {
				forceFreshNextQC = false
				lastQCSessionID = ""
				qcLedger.SupersedeAllOpenIssues(session.QCSupersededByArbitrationReason, qcRound)
				if persistErr := r.persistQCLedger(ctx, req.Epoch, qcLedger); persistErr != nil {
					return NodeOutcome{Status: StatusFailed, FailureReason: persistErr.Error()}, persistErr
				}
				freshBase := strings.TrimSpace(baseSHA)
				diff, headSHA, _, diffErr := r.captureWorkspaceDiff(ctx, qcWorkspaceDir, freshBase, arbitrationDiffLimitBytes)
				if diffErr != nil {
					return NodeOutcome{Status: StatusFailed, FailureReason: diffErr.Error()}, diffErr
				}
				qcPromptOverride = session.FormatFreshQCArbitrationNotice(session.FreshQCArbitrationInput{
					SpecPrompt:        req.QCPrompt,
					Criteria:          qcCriteria,
					GatekeeperSummary: formatGatekeeperPassSummary(gatekeeperResults),
					BaseSHA:           freshBase,
					HeadSHA:           headSHA,
					Diff:              diff,
					MaxDiffBytes:      arbitrationDiffLimitBytes,
					HumanDecision:     freshQCHumanDecision,
					HumanPlan:         freshQCHumanPlan,
				})
			}
			containerQC, guardErr := captureContainerQCGuard(nodeContainer, workWorkspaceDir, hostQCStateDirs{ArtifactsDir: artifactsDir, ImportsDir: importsDir}, qcRound, qcWorkspaceRestorerFor(r.deps.GitAdapter))
			if guardErr != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: guardErr.Error()}, guardErr
			}
			qcRes, qcErr := r.runQCRound(ctx, req, qcRoundParams{
				Round:               qcRound,
				BoardConversation:   boardConversation,
				Req:                 req,
				Criteria:            qcCriteria,
				Ledger:              qcLedger,
				Platform:            qcPlatform,
				HostOS:              hostOS,
				LookupEnv:           lookupEnv,
				QCSandbox:           qcSandbox,
				WorkHarness:         workHarness,
				HasWorkProvider:     hasWorkProvider,
				WorkProvider:        workProvider,
				WorkRetry:           workRetry,
				WorkspaceDir:        qcWorkspaceDir,
				ImportsDir:          qcImportsDir,
				ArtifactsDir:        qcArtifactsDir,
				ToolsDir:            qcToolsDir,
				SessionStoreDir:     qcStoreDir,
				ExecRoot:            execRoot,
				HostQC:              hostQC,
				ContainerQC:         containerQC,
				ContainerToolsDir:   qcContainerToolsDir,
				ContainerSkillsRoot: qcContainerSkillsRoot,
				ToolIPCDir:          qcToolIPCDir,
				OnSessionConfig: func(cfg harnessruntime.SessionConfig) {
					lastQCBase = cfg
				},
				OnPrepared: func(harness harnessspec.HarnessConfig, retry provider.RetryPolicy) {
					lastQCHarness = harness
					lastQCRetry = retry
				},
				PromptOverride: qcPromptOverride,
				OnSessionOpened: func(sessionID string, _ harnessruntime.Capabilities) {
					if sessionID != "" {
						lastQCSessionID = sessionID
					}
				},
			})
			// Workspace writes are restored, never fatal: ignored caches survive while tracked edits
			// and stray source files are reverted before the artifact/import comparison runs.
			containerQC.restoreWorkspace(ctx, qcRound, qcWorkspaceWarnFunc(req))
			// The in-place audit is verified before the verdict is interpreted, so a QC session that
			// wrote through the mount can never pass or rework the node.
			if tamperErr := containerQC.verify(); tamperErr != nil {
				persistErr := r.persistQCLedger(ctx, req.Epoch, qcLedger)
				_ = persistErr
				return NodeOutcome{Status: StatusFailed, FailureReason: tamperErr.Error()}, tamperErr
			}
			if snapErr := r.persistQCLedger(ctx, req.Epoch, qcLedger); snapErr != nil {
				return NodeOutcome{Status: StatusFailed, FailureReason: snapErr.Error()}, snapErr
			}
			if qcErr != nil {
				if errors.Is(qcErr, session.ErrProtocolAttemptsExhausted) {
					return NodeOutcome{Status: StatusFailed, FailureReason: qcErr.Error()}, nil
				}
				return NodeOutcome{Status: StatusFailed, FailureReason: qcErr.Error()}, qcErr
			}
			lastQCSessionID = qcRes.SessionID
			if qcRes.Verdict.Decision == "revise" {
				if duo != nil && qcRound == duo.TriggerAfterRound && !arbitrationExecuted {
					arbitrationExecuted = true
					arbRes, arbErr := r.runDuoReviewArbitration(ctx, duoReviewArbitrationParams{
						Req:               req,
						Round:             qcRound,
						Criteria:          qcCriteria,
						Ledger:            qcLedger,
						QCSummary:         qcRes.Verdict.Summary,
						ResultJSON:        resultJSON,
						GatekeeperResults: gatekeeperResults,
						QCSandbox:         qcSandbox,
						Platform:          qcPlatform,
						HostOS:            hostOS,
						LookupEnv:         lookupEnv,
						HasWorkProvider:   hasWorkProvider,
						WorkProvider:      workProvider,
						ExecRoot:          execRoot,
						BaseSHA:           baseSHA,
						WorkspaceDir:      qcWorkspaceDir,
						ArtifactsDir:      qcArtifactsDir,
						ImportsDir:        qcImportsDir,
						NodeContainer:     nodeContainer,
					})
					if arbErr != nil {
						return NodeOutcome{Status: StatusFailed, FailureReason: arbErr.Error()}, arbErr
					}
					switch arbRes.Outcome.Action {
					case session.ArbitrationActionPassOverride:
						// The experts overruled a false QC rejection: no rework and no fresh audit,
						// only the final verified publish remains.
						qcLedger.MarkArbitrationExecuted(false)
						if persistErr := r.persistQCLedger(ctx, req.Epoch, qcLedger); persistErr != nil {
							return NodeOutcome{Status: StatusFailed, FailureReason: persistErr.Error()}, persistErr
						}
						forceFreshNextQC = false
						lastQCSessionID = ""
						break workQCLoop
					case session.ArbitrationActionProceedE3:
						qcLedger.MarkArbitrationExecuted(duo.FreshQCAfterArbitration)
						if persistErr := r.persistQCLedger(ctx, req.Epoch, qcLedger); persistErr != nil {
							return NodeOutcome{Status: StatusFailed, FailureReason: persistErr.Error()}, persistErr
						}
						forceFreshNextQC = duo.FreshQCAfterArbitration
						lastQCSessionID = ""
						reworkPrompt = session.FormatArbitrationReworkPrompt(session.ArbitrationReworkPromptInput{
							SpecPrompt:  req.QCPrompt,
							Criteria:    qcCriteria,
							UnmetIssues: qcRes.OpenIssues,
							Expert1:     &arbRes.Expert1,
							Expert2:     &arbRes.Expert2,
						})
						continue
					default:
						// confirm_override_human and escalate_split_human both pause. The pause is
						// the durable record, so no fresh-QC flag is set.
						qcLedger.MarkArbitrationExecuted(false)
						if persistErr := r.persistQCLedger(ctx, req.Epoch, qcLedger); persistErr != nil {
							return NodeOutcome{Status: StatusFailed, FailureReason: persistErr.Error()}, persistErr
						}
						pauseRec, ckptErr := saveCheckpoint(ctx, pauseCheckpointDiary(lastDiary, nil, arbRes.Outcome.Reason))
						if ckptErr != nil {
							return NodeOutcome{Status: StatusFailed, FailureReason: ckptErr.Error()}, ckptErr
						}
						if arbRes.Payload != nil {
							arbRes.Payload.CheckpointSeq = pauseRec.Seq
							arbRes.Payload.FinalSHA = pauseRec.FinalSHA
							arbRes.Payload.HasArtifacts = pauseRec.ArtifactsSnapshot != nil
							if pauseRec.ArtifactsSnapshot != nil {
								arbRes.Payload.ArtifactsSHA256 = pauseRec.ArtifactsSnapshot.SHA256
							}
						}
						return NodeOutcome{
							Status:              StatusWaitingHuman,
							PauseReason:         arbRes.Outcome.Reason,
							ArbitrationDecision: arbRes.Payload,
						}, nil
					}
				}
				if qcRound < req.Worker.QC.MaxQCRounds {
					maxNegotiationRounds := req.Worker.QC.MaxQCNegotiationRounds
					if duo == nil && maxNegotiationRounds > 0 {
						refreshBoard()
						directPass, negotiatedRework, negErr := runQCNegotiationLoop(ctx, qcNegotiationLoopConfig{
							Ledger:       qcLedger,
							Conversation: boardConversation,
							MaxRounds:    maxNegotiationRounds,
							WorkTurn: func(turnCtx context.Context, pendingIDs []string, round int, prompt string) (session.NegotiationResult, error) {
								return r.runWorkNegotiationAttempt(turnCtx, workNegotiationParams{
									Req:              req,
									Sandbox:          workSandbox,
									Harness:          workHarness,
									MountLayout:      workLayout,
									Platform:         workPlatform,
									BaseSession:      lastWorkBase,
									SessionID:        lastWorkSessionID,
									Prompt:           prompt,
									Ledger:           qcLedger,
									PendingIssueIDs:  pendingIDs,
									NegotiationRound: round,
									RetryPolicy:      workRetry,
								})
							},
							QCTurn: func(turnCtx context.Context, disputedIDs []string, round int, prompt string) (session.NegotiationResult, error) {
								return r.runQCNegotiationAttempt(turnCtx, qcNegotiationParams{
									Req:              req,
									Sandbox:          qcSandbox,
									Harness:          lastQCHarness,
									Platform:         qcPlatform,
									BaseSession:      lastQCBase,
									SessionID:        lastQCSessionID,
									Prompt:           prompt,
									Ledger:           qcLedger,
									DisputedIDs:      disputedIDs,
									NegotiationRound: round,
									QCRound:          qcRound,
									WorkspaceDir:     qcWorkspaceDir,
									ImportsDir:       qcImportsDir,
									ArtifactsDir:     qcArtifactsDir,
									ToolsDir:         qcToolsDir,
									SessionStoreDir:  qcStoreDir,
									ToolIPCDir:       qcToolIPCDir,
									HostQC:           hostQC,
									RetryPolicy:      lastQCRetry,
									HostOS:           hostOS,
								})
							},
							Persist: func(persistCtx context.Context) error {
								return r.persistQCLedger(persistCtx, req.Epoch, qcLedger)
							},
						})
						if negErr != nil {
							if errors.Is(negErr, errQCNegotiationExhausted) {
								return NodeOutcome{Status: StatusFailed, FailureReason: negErr.Error()}, nil
							}
							return NodeOutcome{Status: StatusFailed, FailureReason: negErr.Error()}, negErr
						}
						if directPass {
							break workQCLoop
						}
						reworkPrompt = negotiatedRework
						continue
					}
					reworkPrompt = formatQCRevisePrompt(qcRes.Verdict, qcRes.OpenIssues)
					continue
				}
				if fb, found := findFallback(req.Worker.Fallbacks, "qc_exhausted", ""); found {
					fbArts, pubErr := r.publishFallbackArtifacts(ctx, artSvc, req.RunID, artifactsDir, req.Worker.Artifacts, fb.Artifacts)
					if pubErr != nil {
						return NodeOutcome{Status: StatusFailed, FailureReason: pubErr.Error()}, pubErr
					}
					return NodeOutcome{
						Status:            StatusFallbackTriggered,
						FallbackName:      fb.Name,
						FallbackTarget:    fb.Target,
						FallbackReason:    "qc_exhausted",
						FallbackArtifacts: fbArts,
					}, nil
				}
				return NodeOutcome{
					Status:        StatusFailed,
					FailureReason: fmt.Sprintf("qc exhausted after %d rounds: %s", qcRound, qcRes.Verdict.Summary),
				}, nil
			}
		}

		break
	}

	// Step 3: Final verified checkpoint, immutable artifact publication, and work_branch push.
	finalDiary := effectiveCheckpointDiary(lastDiary, "verified worker completion", "publish work branch")
	finalRec, err := saveCheckpoint(ctx, finalDiary)
	if err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	finalCommitSHA := finalRec.FinalSHA

	var publishedArts []artifact.PublishedArtifact
	if len(artifactDecls) > 0 {
		validDecls, issues, valErr := artifact.Validate(artifactsDir, artifactDecls)
		if valErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: valErr.Error()}, valErr
		}
		if len(issues) > 0 {
			return NodeOutcome{Status: StatusFailed, FailureReason: formatArtifactIssuesPrompt(issues)}, nil
		}
		sort.Slice(validDecls, func(i, j int) bool {
			return validDecls[i].Name < validDecls[j].Name
		})
		publishedArts, err = artSvc.Publish(ctx, req.RunID, artifactsDir, validDecls)
		if err != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
		}
	}
	return r.publishWorkBranch(
		ctx, req, basedSource, baseSHA, workspaceDir,
		finalCommitSHA, publishedArts, resultJSON,
	)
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
	CheckpointFn func(context.Context, session.DiaryInput) error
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
		for _, id := range workResult.AcceptedIDs {
			acceptedIDs[id] = true
		}
		disputedIDs := sortedUniqueStrings(workResult.DisputedIDs)
		if len(disputedIDs) == 0 {
			remaining := filterOpenBlockers(cfg.Ledger.OpenBlockerIssuesSnapshot(), acceptedIDs)
			return false, formatQCNegotiationReworkPrompt(remaining), nil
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
			return false, formatQCNegotiationReworkPrompt(remaining), nil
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
	if len(issues) == 0 {
		return "All QC blockers were accepted as fixed by negotiation. No Work rework is required."
	}
	return formatQCRevisePrompt(session.QCVerdict{
		Decision: "revise",
		Summary:  "QC negotiation ended with accepted blockers that must be repaired.",
	}, issues)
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
	res, runErr := session.RunWorkNegotiationTurn(ctx, session.WorkNegotiationConfig{
		Opener:                handle.Opener(),
		BaseSession:           base,
		Prompt:                p.Prompt,
		Ledger:                p.Ledger,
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
	})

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
	// The negotiation runs in the shared writable epoch container exactly like the QC round it
	// belongs to, so it needs the same read-only guard: snapshot the protected roots first, then
	// close, reap and verify before the result can be persisted or turned into a direct pass.
	containerGuard, guardErr := captureContainerQCGuard(p.Req.NodeContainer, p.WorkspaceDir, hostQCStateDirs{ArtifactsDir: p.ArtifactsDir, ImportsDir: p.ImportsDir}, p.QCRound, qcWorkspaceRestorerFor(r.deps.GitAdapter))
	if guardErr != nil {
		return session.NegotiationResult{}, guardErr
	}
	layout := sandboxruntime.SessionMountLayout{
		Sandbox:           p.Sandbox,
		HostOS:            p.HostOS,
		ForAgentSession:   true,
		Entrypoint:        "/.sofa/harness/sofa-harness-" + p.Harness.Name,
		WorkingDir:        ".",
		HostWorkspaceDir:  p.WorkspaceDir,
		ReadOnlyWorkspace: true,
		WritablePaths:     nil,
		BundleDir:         p.Req.BundleDir,
		ImportsDir:        p.ImportsDir,
		ArtifactsDir:      p.ArtifactsDir,
		ReadOnlyArtifacts: true,
		ToolsDir:          p.ToolsDir,
		SessionStoreDir:   p.SessionStoreDir,
		ToolIPCDir:        p.ToolIPCDir,
		AllocatedDevices:  p.Req.AllocatedDevices,
	}
	sink, _ := newRoundPluginLogSink(p.Req, "qc-negotiation", p.NegotiationRound)
	defer func() { _ = sink.Close() }()

	handle, err := r.sessionLauncher().Launch(ctx, SessionLaunchRequest{
		Phase:         "qc-negotiation",
		NodeContainer: p.Req.NodeContainer,
		Sandbox:       p.Sandbox,
		Harness:       p.Harness,
		MountLayout:   layout,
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
	base.SystemPrompt = buildQCNegotiationSystemPrompt(base.SystemPrompt, p.Ledger)
	res, runErr := session.RunQCNegotiationTurn(ctx, session.QCNegotiationConfig{
		Opener:                handle.Opener(),
		BaseSession:           base,
		Prompt:                p.Prompt,
		Ledger:                p.Ledger,
		DisputedIssueIDs:      p.DisputedIDs,
		NegotiationRound:      p.NegotiationRound,
		MaxProtocolAttempts:   p.Req.Worker.MaxProtocolAttempts,
		RetryPolicy:           p.RetryPolicy,
		StallTimeout:          p.Req.StallTimeout,
		WatchdogCheckInterval: p.Req.WatchdogCheckInterval,
		OnEvent:               p.Req.OnEvent,
		SessionRole:           "qc-negotiation",
		Model:                 p.BaseSession.Model,
		Sleep:                 p.Req.Sleep,
		Jitter:                p.Req.Jitter,
	})

	closed = true
	closeErr := handle.Close()
	_ = sink.Close()
	if p.Req.NodeContainer != nil {
		// Reap before verifying: the negotiation execs into the shared writable container, so a
		// daemon it left behind could otherwise rewrite the audited trees after verification.
		r.reapNodeContainerProcesses(p.Req)
	}
	// Workspace writes during the negotiation attempt are restored, never fatal; the artifact and
	// import trees stay strictly compared below.
	containerGuard.restoreWorkspace(ctx, p.QCRound, qcWorkspaceWarnFunc(p.Req))
	if tamperErr := containerGuard.verify(); tamperErr != nil {
		return res, tamperErr
	}
	if closeErr != nil && runErr == nil {
		return res, closeErr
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
	// Deferred before the handle so the plugin client (which drains its stderr readers) closes
	// first and the final diagnostics still reach the file.
	defer func() { _ = sink.Close() }()

	handle, err := r.sessionLauncher().Launch(ctx, SessionLaunchRequest{
		Phase:         "work",
		NodeContainer: p.Req.NodeContainer,
		Sandbox:       p.Sandbox,
		Harness:       p.Harness,
		MountLayout:   p.MountLayout,
		GoTools:       p.GoTools,
		Platform:      p.Platform,
		ResolveOpts:   p.Req.PluginResolveOpts,
		PluginLogger:  sink.Logger(),
		PluginStderr:  sink.StderrWriter(),

		NestingStorageVolume: p.NestingStorageVolume,
	})
	if err != nil {
		return session.WorkResult{}, err
	}
	closed := false
	defer func() {
		if !closed {
			_ = handle.Close()
		}
	}()

	verdictDir := p.VerdictDir
	if verdictDir == "" {
		verdictDir = p.WorkspaceDir
	}
	// The Windows executable-mode tool only makes sense when the Git repository lives on the host.
	// Container sessions expose a container-relative WorkingDirectory that must never be staged by
	// the host git binary.
	hostGitWorkspaceDir := ""
	if p.HostMode {
		hostGitWorkspaceDir = verdictDir
	}

	var toolExec *toolruntime.Executor
	if len(p.ToolBindings) > 0 {
		if scrubErr := toolruntime.ScrubToolIPCDir(p.ToolIPCDir, p.HostMode); scrubErr != nil {
			return session.WorkResult{}, scrubErr
		}
		containerIPCDir := sandboxruntime.NodeWorkToolIPCDir
		if p.HostMode {
			containerIPCDir = ""
		}
		toolExec = toolruntime.NewExecutor(toolruntime.ExecutorOptions{
			WorkspaceDir:        p.WorkspaceDir,
			ImportsDir:          p.ImportsDir,
			BundleDir:           p.Req.BundleDir,
			Exec:                r.toolExecForContainer(handle.ContainerID(), p.Req.AllocatedDevices),
			LookupEnv:           p.Req.LookupEnv,
			HostMode:            p.HostMode,
			HostToolsDir:        p.HostToolsDir,
			ContainerToolsDir:   p.ContainerToolsDir,
			SkillDirs:           p.SkillDirs,
			HostToolIPCDir:      p.ToolIPCDir,
			ContainerToolIPCDir: containerIPCDir,
			Redactor:            SecretRedactorFromContext(ctx),
		})
	}

	workLiveReg := liveSessionRegistration{
		Registry:    p.Req.LiveSessions,
		Role:        SidecarRoleWork,
		Layout:      p.MountLayout,
		Base:        p.BaseSession,
		Harness:     p.Harness,
		Platform:    p.Platform,
		ResolveOpts: p.Req.PluginResolveOpts,
		ExecRoot:    p.ExecRoot,
	}.callback()

	res, runErr := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:                handle.Opener(),
		BaseSession:           p.BaseSession,
		Prompt:                p.Prompt,
		DiarySummary:          p.DiarySummary,
		ToolExecutor:          toolExec,
		ToolBindings:          p.ToolBindings,
		MCPResources:          p.MCPResources,
		WritablePaths:         p.Req.Worker.WritablePaths,
		HostWorkspaceDir:      hostGitWorkspaceDir,
		GitExecutableMode:     gitExecutableModeSetterFor(r.deps.GitAdapter),
		GitignoreHost:         gitignoreEditorFor(r.deps.GitAdapter),
		GitignoreWorkspaceDir: hostGitWorkspaceDir,
		PreviousEpoch:         p.Req.PreviousEpochReference,
		CheckpointEveryRounds: p.Req.Worker.CheckpointRounds,
		CheckpointToolCalls:   checkpointToolCallsOrDefault(p.Req.Worker.CheckpointToolCalls),
		CheckpointInterval:    checkpointIntervalOrDefault(p.Req.Worker.CheckpointInterval),
		MaxProtocolAttempts:   p.Req.Worker.MaxProtocolAttempts,
		ToolCallQuota:         p.Req.Worker.ToolCallQuota,
		Fallbacks:             p.Req.Worker.Fallbacks,
		RetryPolicy:           p.RetryPolicy,
		StallTimeout:          p.Req.StallTimeout,
		WatchdogCheckInterval: p.Req.WatchdogCheckInterval,
		OnEvent:               p.Req.OnEvent,
		OnSessionOpened: func(sessionID string, caps harnessruntime.Capabilities) {
			if p.OnSessionOpened != nil {
				p.OnSessionOpened(sessionID, caps)
			}
			if workLiveReg != nil {
				workLiveReg(sessionID, caps)
			}
		},
		SessionRole:                "worker",
		Round:                      p.Round,
		PauseRequested:             p.Req.PauseRequested,
		Model:                      p.Req.Worker.Model,
		Sleep:                      p.Req.Sleep,
		Jitter:                     p.Req.Jitter,
		InitialUnrepliedHumanCount: p.InitialUnrepliedHumanCount,
		BoardHooks:                 boardHooks{p.ControlPlane},
		Hooks: &workerControlHooks{
			cp:                  r.deps.ControlPlane,
			gitAdapter:          r.deps.GitAdapter,
			workspaceDir:        verdictDir,
			syncVerdictState:    p.SyncVerdictState,
			recoverUnauthorized: p.RecoverUnauthorized,
			writablePaths:       p.Req.Worker.WritablePaths,
			forbiddenPrefixes:   p.ForbiddenPrefixes,
			onCheckpoint:        p.CheckpointFn,
		},
	})

	closed = true
	closeErr := handle.Close()
	_ = sink.Close()
	// A closed Work session must never keep running inside the shared node container, where it would
	// race the gatekeepers and QC of the next round.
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
	// ToolIPCDir is the host root of the QC role's out-of-band tool result channel.
	ToolIPCDir string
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
	// OnSessionOpened persists a replacement session ID before the phase returns.
	OnSessionOpened func(string, harnessruntime.Capabilities)
}

func (r *WorkerRunner) runQCRound(ctx context.Context, req NodeExecutionRequest, p qcRoundParams) (session.QCResult, error) {
	qc := req.Worker.QC
	effective := workerspec.EffectiveQCSettings(req.Worker)

	qcSandbox := p.QCSandbox
	qcHarness := p.WorkHarness
	if effective.HarnessOverridden {
		var err error
		qcHarness, err = lookupHarness(req.Harnesses, qc.Harness, "qc harness")
		if err != nil {
			return session.QCResult{}, err
		}
	}

	qcProvider := p.WorkProvider
	hasQCProvider := p.HasWorkProvider
	if qc.ModelProviderSet {
		var err error
		qcProvider, hasQCProvider, err = lookupOptionalProvider(req.ModelProviders, qc.ModelProvider, "qc model_provider")
		if err != nil {
			return session.QCResult{}, err
		}
	}

	qcModel := effective.Model
	qcProfile := effective.Profile
	qcEffort := effective.ReasoningEffort
	qcPermission := qc.Permission
	if strings.TrimSpace(qcPermission) == "" {
		qcPermission = effectivePermission(req.Worker.Permission)
	}

	qcRetry, err := computeRetryPolicy(hasQCProvider, qcProvider, req.Worker.Retry, &qc.Retry)
	if err != nil {
		return session.QCResult{}, err
	}
	if p.OnPrepared != nil {
		p.OnPrepared(qcHarness, qcRetry)
	}

	var matQCProvider *harnessruntime.ProviderConfig
	if hasQCProvider {
		mat, err := harnessruntime.MaterializeProviderConfig(qcProvider, qcModel, effectiveModelID(qcModel, qcProfile), p.LookupEnv)
		if err != nil {
			return session.QCResult{}, err
		}
		matQCProvider = &mat
	}
	matQCHarnessEnv, err := harnessruntime.MaterializeHarnessEnv(qcHarness.EnvRefs, p.LookupEnv)
	if err != nil {
		return session.QCResult{}, err
	}
	qcHarnessOpts, err := harnessruntime.MarshalHarnessOptions(qcHarness.Options)
	if err != nil {
		return session.QCResult{}, err
	}

	qcBindings, qcGoTools, err := resolveToolBindings(qc.ToolIDs, "", nil, req.Tools, req.ToolEnvs)
	if err != nil {
		return session.QCResult{}, err
	}

	qcSkillsStageRoot := filepath.Join(p.ExecRoot, fmt.Sprintf("qc-skills-r%d", p.Round))
	if strings.TrimSpace(p.ContainerSkillsRoot) != "" {
		// The shared container mounts one stable role tree across every QC round.
		qcSkillsStageRoot = dirJoin(p.ExecRoot, "skills", sandboxruntime.NodeQCRole)
	}
	qcSkills, err := prepareSessionSkills(sessionSkillsInput{
		SkillDirectories:    qc.SkillDirectories,
		Skills:              qc.Skills,
		DisabledSkills:      qc.DisabledSkills,
		BundleDir:           req.BundleDir,
		WorkspaceDir:        p.WorkspaceDir,
		ImportsDir:          p.ImportsDir,
		SandboxMounts:       qcSandbox.Mounts,
		StageRootDir:        qcSkillsStageRoot,
		ContainerSkillsRoot: p.ContainerSkillsRoot,
		HostMode:            sandboxspec.HostRuntime == qcSandbox.Runtime,
	})
	if err != nil {
		return session.QCResult{}, err
	}

	qcLayout := sandboxruntime.SessionMountLayout{
		Sandbox:           qcSandbox,
		HostOS:            p.HostOS,
		ForAgentSession:   true,
		Entrypoint:        "/.sofa/harness/sofa-harness-" + qcHarness.Name,
		WorkingDir:        ".",
		HostWorkspaceDir:  p.WorkspaceDir,
		ReadOnlyWorkspace: true,
		WritablePaths:     nil,
		BundleDir:         req.BundleDir,
		SkillsDir:         qcSkills.HostSkillsDir,
		ImportsDir:        p.ImportsDir,
		ArtifactsDir:      p.ArtifactsDir,
		ReadOnlyArtifacts: true,
		ToolsDir:          p.ToolsDir,
		SessionStoreDir:   p.SessionStoreDir,
		ToolIPCDir:        p.ToolIPCDir,
		// QC sidecars are always clean: the per-node work image store must never be mounted into a
		// session that produces a verdict, so rework-round container image state cannot leak into QC.
		NestingStorageVolume: "",
		AllocatedDevices:     req.AllocatedDevices,
	}

	qcSink, _ := newRoundPluginLogSink(req, "qc", p.Round)
	// Registered before the handle so the plugin client drains its stderr readers before Close.
	defer func() { _ = qcSink.Close() }()

	handle, err := r.sessionLauncher().Launch(ctx, SessionLaunchRequest{
		Phase:         "qc",
		NodeContainer: p.Req.NodeContainer,
		Sandbox:       qcSandbox,
		Harness:       qcHarness,
		MountLayout:   qcLayout,
		GoTools:       qcGoTools,
		Platform:      p.Platform,
		ResolveOpts:   req.PluginResolveOpts,
		PluginLogger:  qcSink.Logger(),
		PluginStderr:  qcSink.StderrWriter(),
	})
	if err != nil {
		return session.QCResult{}, err
	}
	closed := false
	defer func() {
		if !closed {
			_ = handle.Close()
		}
	}()

	qcIsHost := sandboxspec.HostRuntime == qcSandbox.Runtime
	var toolExec *toolruntime.Executor
	if len(qcBindings) > 0 {
		if scrubErr := toolruntime.ScrubToolIPCDir(p.ToolIPCDir, qcIsHost); scrubErr != nil {
			return session.QCResult{}, scrubErr
		}
		qcContainerIPCDir := sandboxruntime.NodeQCToolIPCDir
		if qcIsHost {
			qcContainerIPCDir = ""
		}
		toolExec = toolruntime.NewExecutor(toolruntime.ExecutorOptions{
			WorkspaceDir:        p.WorkspaceDir,
			ImportsDir:          p.ImportsDir,
			BundleDir:           req.BundleDir,
			Exec:                r.toolExecForContainer(handle.ContainerID(), p.Req.AllocatedDevices),
			LookupEnv:           p.LookupEnv,
			HostMode:            qcIsHost,
			HostToolsDir:        p.ToolsDir,
			ContainerToolsDir:   p.ContainerToolsDir,
			SkillDirs:           absoluteSkillDirs(qcSkills.SkillDirectories),
			HostToolIPCDir:      p.ToolIPCDir,
			ContainerToolIPCDir: qcContainerIPCDir,
			Redactor:            SecretRedactorFromContext(ctx),
		})
	}

	qcWorkingDir := sandboxruntime.DefaultContainerWorkingDir
	qcSessionStoreDir := sandboxruntime.ContainerSessionStoreDir
	if strings.TrimSpace(p.ContainerSkillsRoot) != "" {
		qcSessionStoreDir = dirJoin(sandboxruntime.ContainerSessionStoreDir, sandboxruntime.NodeQCRole)
	}
	if qcIsHost {
		qcWorkingDir = p.WorkspaceDir
		qcSessionStoreDir = p.SessionStoreDir
	}
	qcPrompt := buildQCPrompt(req.QCPrompt, p.Round, p.Criteria, p.Ledger)
	if strings.TrimSpace(p.PromptOverride) != "" {
		qcPrompt = p.PromptOverride
	}
	qcBaseSession := harnessruntime.SessionConfig{
		Model:           qcModel,
		Profile:         qcProfile,
		ReasoningEffort: qcEffort,
		SystemPrompt: buildQCSystemPrompt(qcRuntimeContractInput{
			SandboxRuntime:   qcSandbox.Runtime,
			WorkingDir:       p.WorkspaceDir,
			Artifacts:        req.Worker.Artifacts,
			ContainerNesting: qcSandbox.ContainerNesting,
			// Worker-only guidance must never leak into the audit prompt, while a `qc`/`both`
			// message is visible to the QC session on its next round.
			BoardConversation: session.FilterConversationForRole(p.BoardConversation, session.InterjectionTargetQC),
		}),
		WorkingDirectory:      qcWorkingDir,
		SessionStoreDirectory: qcSessionStoreDir,
		PermissionMode:        qcPermission,
		Provider:              matQCProvider,
		HarnessEnv:            matQCHarnessEnv,
		HarnessOptionsJSON:    qcHarnessOpts,
		AvailableTools:        toToolFilter(qc.AllowedTools),
		ExcludedTools:         toToolFilter(qc.DisallowedTools),
		SkillDirectories:      qcSkills.SkillDirectories,
		Skills:                qcSkills.Skills,
		DisabledSkills:        qcSkills.DisabledSkills,
	}
	if p.OnSessionConfig != nil {
		p.OnSessionConfig(qcBaseSession)
	}

	qcLiveReg := liveSessionRegistration{
		Registry:    req.LiveSessions,
		Role:        SidecarRoleQC,
		Layout:      qcLayout,
		Base:        qcBaseSession,
		Harness:     qcHarness,
		Platform:    p.Platform,
		ResolveOpts: req.PluginResolveOpts,
		ExecRoot:    p.ExecRoot,
	}.callback()

	qcRes, qcErr := session.RunQCPhase(ctx, session.QCSessionConfig{
		Opener:                handle.Opener(),
		BaseSession:           qcBaseSession,
		Prompt:                qcPrompt,
		Ledger:                p.Ledger,
		Criteria:              p.Criteria,
		ToolExecutor:          toolExec,
		ToolBindings:          qcBindings,
		MaxProtocolAttempts:   req.Worker.MaxProtocolAttempts,
		ToolCallQuota:         qc.ToolCallQuota,
		RetryPolicy:           qcRetry,
		StallTimeout:          req.StallTimeout,
		WatchdogCheckInterval: req.WatchdogCheckInterval,
		OnEvent:               req.OnEvent,
		OnSessionOpened: func(sessionID string, caps harnessruntime.Capabilities) {
			if p.OnSessionOpened != nil {
				p.OnSessionOpened(sessionID, caps)
			}
			if qcLiveReg != nil {
				qcLiveReg(sessionID, caps)
			}
		},
		SessionRole: "qc",
		Round:       p.Round,
		Model:       qcModel,
		Sleep:       req.Sleep,
		Jitter:      req.Jitter,
		Hooks:       qcControlHooks{cp: r.deps.ControlPlane},
	})

	closed = true
	closeErr := handle.Close()
	_ = qcSink.Close()
	// A closed QC session must never keep running inside the shared node container.
	r.reapNodeContainerProcesses(p.Req)
	if closeErr != nil && qcErr == nil {
		return qcRes, closeErr
	}
	// The baseline captured before the gatekeepers ran is reused here, so neither a mutating
	// gatekeeper nor the read-only QC session itself can become the reference state. The Work
	// workspace and the artifact/import directories that will be published are verified as well,
	// because a tracked symlink inside the clone can resolve back into them.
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
	onCheckpoint      func(context.Context, session.DiaryInput) error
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
	return h.onCheckpoint(ctx, diary)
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
		return nil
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

func (r *WorkerRunner) persistQCLedger(ctx context.Context, epoch uint64, ledger *session.QCLedger) error {
	if ledger == nil {
		return nil
	}
	snap, err := ledger.Snapshot()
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

func verifyPendingArtifactsInBlobStore(ctx context.Context, store blob.Store, arts []artifact.PublishedArtifact) (bool, error) {
	for _, art := range arts {
		meta, err := store.Stat(ctx, art.BlobKey)
		if errors.Is(err, blob.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if meta.SHA256 != art.SHA256 {
			return false, nil
		}
	}
	return true, nil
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
		bindings = append(bindings, toolruntime.ToolBinding{
			Spec:        spec,
			ExposedName: exposed,
			PresetInput: preset,
			Terminate:   terminate,
			Env:         envCfg.Env,
			EnvRefs:     envCfg.EnvRefs,
			Timeout:     envCfg.Timeout,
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
			out[i] = r.Scrub(line)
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

func formatArtifactIssuesPrompt(issues []artifact.Issue) string {
	var b strings.Builder
	b.WriteString("Artifact validation failed after Work completion. Fix all missing/invalid artifacts under /.sofa/artifacts and resubmit:\n")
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

func formatGatekeeperFailurePrompt(f *sandboxruntime.GatekeeperFailure) string {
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
	var b strings.Builder
	fmt.Fprintf(&b, "QC returned verdict %q: %s\nOpen QC issues to resolve:\n", verdict.Decision, verdict.Summary)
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
		b.WriteByte('\n')
	}
	return strings.TrimSpace(b.String())
}

func formatRecoveredQCPrompt(ledger *session.QCLedger) string {
	open := ledger.OpenIssuesSnapshot()
	base := formatQCRevisePrompt(session.QCVerdict{
		Decision: "revise",
		Summary:  "Unresolved blocker issues were recovered from a previous epoch.",
	}, open)
	return appendPromptSection(base, ledger.FormatHistoryForPrompt())
}

func buildQCPrompt(explicit string, round int, criteria map[string]string, ledger *session.QCLedger) string {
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
	if ledger != nil {
		open := ledger.OpenIssuesSnapshot()
		if len(open) > 0 {
			b.WriteString("\nPreviously opened unresolved issues (verify and close via sofa_qc_resolve_issues if fixed):\n")
			for _, iss := range open {
				fmt.Fprintf(&b, "- %s [%s/%s]: %s\n", iss.ID, iss.Criterion, iss.Code, iss.Message)
			}
		}
	}
	b.WriteString("\nInspect frozen /workspace and /.sofa/artifacts, use sofa_qc_open_issues / sofa_qc_resolve_issues as needed, and finish with sofa_qc_submit_verdict.")
	return strings.TrimSpace(b.String())
}
