package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	goruntime "runtime"

	"github.com/google/uuid"
	arbitratorspec "github.com/lonegunmanb/sofa/internal/arbitrator/spec"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	internalharness "github.com/lonegunmanb/sofa/internal/harness"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/artifact"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
)

// runInputError marks a request-validation failure whose reported reason is the bare message rather
// than the prefixed error text.
type runInputError struct {
	reason string
}

func (e *runInputError) Error() string { return "worker runner: " + e.reason }

func failedOutcome(err error) (NodeOutcome, error) {
	reason := err.Error()
	var inputErr *runInputError
	if errors.As(err, &inputErr) {
		reason = inputErr.reason
	}
	return NodeOutcome{Status: StatusFailed, FailureReason: reason}, err
}

type runConfig struct {
	basedSource       string
	systemPrompt      string
	initialPrompt     string
	lookupEnv         func(string) (string, bool)
	hostOS            string
	workSandbox       sandboxspec.SandboxConfig
	qcSandbox         sandboxspec.SandboxConfig
	workHarness       harnessspec.HarnessConfig
	workProvider      provider.Config
	hasWorkProvider   bool
	workRetry         provider.RetryPolicy
	duo               *arbitratorspec.DuoReviewConfig
	workIsHost        bool
	qcIsHost          bool
	hostGit           hostWorkspaceGit
	forbiddenPrefixes []string
	nestingActive     bool
}

type runRoots struct {
	execRoot            string
	sofaRORoot          string
	sofaRWRoot          string
	mountSourceDir      string
	mountSources        containerMountSources
	workspaceDir        string
	bundleDir           string
	previousEpochDir    string
	importsDir          string
	artifactsDir        string
	workStoreDir        string
	qcStoreDir          string
	workToolsDir        string
	qcToolsDir          string
	skillsRoot          string
	workSkillsRoot      string
	qcSkillsRoot        string
	pluginSocketDir     string
	pluginSocketDialDir string
	toolIPCRoot         string
	workToolIPCDir      string
	qcToolIPCDir        string
	qcReprosDir         string
	expert1Paths        expertRolePaths
	expert2Paths        expertRolePaths
}

type runCleanup struct {
	steps []func(*error)
}

func (c *runCleanup) add(step func(*error)) {
	c.steps = append(c.steps, step)
}

func (c *runCleanup) run(runErr *error) {
	for i := len(c.steps) - 1; i >= 0; i-- {
		c.steps[i](runErr)
	}
}

func removeAllCleanup(path string) func(*error) {
	return func(*error) { _ = os.RemoveAll(path) }
}

func removePathCleanup(path string) func(*error) {
	return func(*error) { _ = os.Remove(path) }
}

func (r *WorkerRunner) nestingVolumeCleanup(req NodeExecutionRequest, sandbox sandboxspec.SandboxConfig, mgr sandboxruntime.VolumeManager, name string) func(*error) {
	return func(runErr *error) {
		*runErr = r.releaseNestingVolume(req, sandbox, mgr, name, *runErr)
	}
}

func (r *WorkerRunner) releaseNestingVolume(req NodeExecutionRequest, sandbox sandboxspec.SandboxConfig, mgr sandboxruntime.VolumeManager, name string, runErr error) error {
	rmCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rmErr := mgr.RemoveVolume(rmCtx, sandbox, name)
	if rmErr == nil {
		return runErr
	}
	leakErr := fmt.Errorf("remove work image-store volume %q: %w", name, rmErr)
	if req.OnEvent != nil {
		req.OnEvent(harnessruntime.Event{
			TimestampUnixNano: time.Now().UnixNano(),
			Kind:              harnessruntime.EventSessionWarning,
			ErrorMessage:      leakErr.Error(),
		})
	}
	return errors.Join(runErr, leakErr)
}

func (r *WorkerRunner) nodeContainerCleanup(req NodeExecutionRequest, target *NodeContainerTarget) func(*error) {
	return func(runErr *error) {
		if stopErr := r.stopNodeContainerForEpoch(target); stopErr != nil {
			emitNodeContainerWarning(req, stopErr)
			*runErr = errors.Join(*runErr, stopErr)
		}
	}
}

type runState struct {
	runner *WorkerRunner
	ctx    context.Context
	req    NodeExecutionRequest
	cfg    runConfig
	roots  runRoots

	volumeMgr       sandboxruntime.VolumeManager
	workStoreVolume string
	workPlatform    harnessinstaller.Platform
	qcPlatform      harnessinstaller.Platform

	artSvc        *artifact.Service
	artifactDecls []workerspec.Artifact
	ckptMgr       *checkpoint.Manager
	qcLedger      *session.QCLedger
	qcCriteria    map[string]string

	baseSHA               string
	recErr                error
	directive             *ArbitrationResumeDirective
	approveE2             bool
	restoredCheckpointSeq uint64
	// recoveredPedanticCircuit* carry the QC circuit-breaker state embedded in the restored
	// checkpoint record so a replacement with a fresh control plane does not lose it.
	hasRecoveredPedanticCircuit  bool
	recoveredConsecutivePedantic int
	recoveredQCCircuitBroken     bool
	diaryContext                 string
	recoveredQCPrompt            string
	recentDiaries                []session.TimelineCheckpoint
	recentDiarySeq               uint64

	arbitrationExecuted         bool
	forceFreshNextQC            bool
	resumeRound                 int
	resumeArbitrationWorkPrompt string
	freshQCHumanDecision        string
	freshQCHumanPlan            string

	bootstrapConversation []session.ConversationEntry
	bootstrapUnreplied    int

	migrationContext string
	nesting          *nestingWorkspace
	workWorkspaceDir string
	saveCheckpoint   func(context.Context, session.DiaryInput) (checkpoint.CheckpointRecord, error)
	handoffRecover   func(context.Context, []string) error

	nodeContainer   *NodeContainerTarget
	expert1Resolved *resolvedDuoReviewExpert
	expert2Resolved *resolvedDuoReviewExpert

	workBindings      []toolruntime.ToolBinding
	workGoTools       []plan.ToolSpec
	workMCPServers    []harnessruntime.MCPServerConfig
	workMCPResources  []toolruntime.MCPResourceSpec
	matWorkProvider   *harnessruntime.ProviderConfig
	matWorkHarnessEnv map[string]string
	workHarnessOpts   []byte

	maxGKReworks  int
	maxArtReworks int

	lastWorkSessionID string
	lastQCSessionID   string
	prevQCRoundSHA    string
	lastWorkSummary   string
	lastWorkBase      harnessruntime.SessionConfig
	lastQCBase        harnessruntime.SessionConfig
	lastQCHarness     harnessspec.HarnessConfig
	lastQCRetry       provider.RetryPolicy
	lastDiary         *session.DiaryInput
	resultJSON        json.RawMessage
	reworkPrompt      string
	stripRepairHints  bool
	gatekeeperResults []GatekeeperRunResult
	// gatekeeperVerifiedTree is the Git tree object SHA of the exact trusted worktree the last
	// passing gatekeeper run tested. Empty means no proven tree hashes; markers are never written.
	gatekeeperVerifiedTree string
	artifactReworks        int
	gatekeeperReworks      int
	qcRound                int
	workAttempt            int
	gatekeeperAttempt      int

	qcVerdictOriginalDecision    string
	qcVerdictTriagedDowngrades   int
	qcVerdictTriageDowngradedIDs []string
	prevQCVerdictSummaryDigest   string
	consecutivePedanticQCRounds  int
	qcCircuitBroken              bool

	workLayout            sandboxruntime.SessionMountLayout
	workContainerToolsDir string
	qcContainerToolsDir   string
	qcContainerSkillsRoot string

	boardConversation []session.ConversationEntry
	boardUnreplied    int
	refreshBoard      func()

	hostQC         *hostQCWorkspace
	qcWorkspaceDir string
	qcImportsDir   string
	qcArtifactsDir string
}

type loopAction int

const (
	loopNext loopAction = iota
	loopContinue
	loopReturn
)

func validateRunRequest(ctx context.Context, req NodeExecutionRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(req.RunID) == "" {
		return &runInputError{reason: "run_id is required"}
	}
	if strings.TrimSpace(req.NodeAddr) == "" {
		return &runInputError{reason: "node_addr is required"}
	}
	if req.Epoch == 0 {
		return &runInputError{reason: "epoch must be > 0"}
	}
	if strings.TrimSpace(req.RepoURL) == "" {
		return &runInputError{reason: "repo_url is required"}
	}
	return nil
}

func (r *WorkerRunner) resolveRunConfig(ctx context.Context, req NodeExecutionRequest) (*runConfig, error) {
	if err := validateRunRequest(ctx, req); err != nil {
		return nil, err
	}
	basedSource := firstNonBlank(req.BasedSource, req.Worker.UpstreamRef, req.Worker.UpstreamSHA)
	if basedSource == "" {
		return nil, &runInputError{reason: "the resolved upstream ref is required"}
	}
	systemPrompt, err := resolveStringOrCty(req.SystemPrompt, req.Worker.SystemPrompt, "system_prompt")
	if err != nil {
		return nil, err
	}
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
		return nil, err
	}
	workHarness, err := lookupHarness(req.Harnesses, req.Worker.Harness, "worker harness")
	if err != nil {
		return nil, err
	}
	workProvider, hasWorkProvider, err := lookupOptionalProvider(req.ModelProviders, req.Worker.ModelProvider, "worker model_provider")
	if err != nil {
		return nil, err
	}
	workRetry, err := computeRetryPolicy(hasWorkProvider, workProvider, req.Worker.Retry, nil)
	if err != nil {
		return nil, err
	}
	cfg := &runConfig{
		basedSource:       basedSource,
		systemPrompt:      systemPrompt,
		initialPrompt:     resolveOptionalStringOrCty(req.Prompt, req.Worker.Prompt),
		lookupEnv:         lookupEnv,
		hostOS:            hostOS,
		workSandbox:       workSandbox,
		qcSandbox:         workSandbox,
		workHarness:       workHarness,
		workProvider:      workProvider,
		hasWorkProvider:   hasWorkProvider,
		workRetry:         workRetry,
		duo:               duoReviewConfig(req.Worker.QC),
		workIsHost:        sandboxspec.HostRuntime == workSandbox.Runtime,
		forbiddenPrefixes: forbiddenPrefixesForPhases(sandboxspec.HostRuntime == workSandbox.Runtime),
		nestingActive:     workSandbox.ContainerNesting != nil,
	}
	cfg.qcIsHost = cfg.workIsHost
	if cfg.workIsHost {
		cfg.hostGit, err = hostWorkspaceGitFor(r.deps.GitAdapter)
		if err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

func (r *WorkerRunner) ensureNestingVolume(ctx context.Context, req NodeExecutionRequest, cfg *runConfig) (sandboxruntime.VolumeManager, string, error) {
	if cfg.workSandbox.ContainerNesting == nil {
		return nil, "", nil
	}
	volumeMgr, ok := r.sandboxEngine().(sandboxruntime.VolumeManager)
	if !ok {
		return nil, "", fmt.Errorf("worker runner: sandbox engine %T cannot own the named volume required by container_nesting", r.sandboxEngine())
	}
	workStoreVolume := nestingVolumeName(req)
	if createErr := volumeMgr.CreateVolume(ctx, cfg.workSandbox, workStoreVolume); createErr != nil {
		return nil, "", fmt.Errorf("create work image-store volume %q: %w", workStoreVolume, createErr)
	}
	return volumeMgr, workStoreVolume, nil
}

func computeRunRoots(req NodeExecutionRequest, cfg *runConfig) *runRoots {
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
	if cfg.nestingActive {
		workspaceDir = filepath.Join(execRoot, trustedRepoDirName)
	}
	roots := &runRoots{
		execRoot:     execRoot,
		workspaceDir: workspaceDir,
	}
	if cfg.workIsHost {
		computeHostRunRoots(roots, req, cfg)
		return roots
	}
	computeContainerRunRoots(roots, cfg)
	return roots
}

func computeContainerRunRoots(roots *runRoots, cfg *runConfig) {
	execRoot := roots.execRoot
	sofaRO := filepath.Join(execRoot, "sofa-ro")
	sofaRW := filepath.Join(execRoot, "sofa-rw")
	toolIPCRoot := filepath.Join(sofaRW, "tool-ipc")
	roots.sofaRORoot = sofaRO
	roots.sofaRWRoot = sofaRW
	roots.bundleDir = filepath.Join(sofaRO, "bundle")
	roots.previousEpochDir = filepath.Join(sofaRO, "prev_epoch")
	roots.importsDir = filepath.Join(sofaRO, "imports")
	roots.artifactsDir = filepath.Join(sofaRW, "artifacts")
	roots.workStoreDir = filepath.Join(sofaRW, "session-store", NodeWorkRole)
	roots.qcStoreDir = filepath.Join(sofaRW, "session-store", NodeQCRole)
	roots.workToolsDir = filepath.Join(sofaRO, "tools", NodeWorkRole)
	roots.qcToolsDir = filepath.Join(sofaRO, "tools", NodeQCRole)
	roots.skillsRoot = filepath.Join(sofaRO, "skills")
	roots.workSkillsRoot = filepath.Join(roots.skillsRoot, NodeWorkRole)
	roots.qcSkillsRoot = filepath.Join(roots.skillsRoot, NodeQCRole)
	roots.pluginSocketDir = filepath.Join(sofaRW, "plugin")
	roots.toolIPCRoot = toolIPCRoot
	roots.workToolIPCDir = filepath.Join(toolIPCRoot, NodeWorkRole)
	roots.qcToolIPCDir = filepath.Join(toolIPCRoot, NodeQCRole)
	roots.qcReprosDir = filepath.Join(sofaRW, "qc-repros")
	if cfg.duo != nil {
		roots.expert1Paths = expertRolePathsForDualRoot(sofaRO, sofaRW, NodeExpert1Role)
		roots.expert2Paths = expertRolePathsForDualRoot(sofaRO, sofaRW, NodeExpert2Role)
	}
}

func computeHostRunRoots(roots *runRoots, req NodeExecutionRequest, cfg *runConfig) {
	execRoot := roots.execRoot
	hostSofaRoot := roots.workspaceDir
	if cfg.nestingActive {
		hostSofaRoot = filepath.Join(execRoot, workWorkspaceDirName)
	}
	toolIPCRoot := filepath.Join(execRoot, "tool-ipc")
	roots.bundleDir = req.BundleDir
	roots.previousEpochDir = filepath.Join(execRoot, previousEpochRefDirName)
	roots.importsDir = filepath.Join(hostSofaRoot, workerspec.HostImportsRoot)
	roots.artifactsDir = filepath.Join(hostSofaRoot, workerspec.HostArtifactsRoot)
	roots.workStoreDir = filepath.Join(execRoot, "work-session-store")
	roots.qcStoreDir = filepath.Join(execRoot, "qc-session-store")
	roots.workToolsDir = filepath.Join(execRoot, "tools", NodeWorkRole)
	roots.qcToolsDir = filepath.Join(execRoot, "tools", NodeQCRole)
	roots.skillsRoot = filepath.Join(execRoot, "skills")
	roots.workSkillsRoot = filepath.Join(roots.skillsRoot, NodeWorkRole)
	roots.qcSkillsRoot = filepath.Join(roots.skillsRoot, NodeQCRole)
	roots.pluginSocketDir = filepath.Join(execRoot, "plugin-sock")
	roots.toolIPCRoot = toolIPCRoot
	roots.workToolIPCDir = filepath.Join(toolIPCRoot, NodeWorkRole)
	roots.qcToolIPCDir = filepath.Join(toolIPCRoot, NodeQCRole)
	roots.qcReprosDir = filepath.Join(execRoot, "qc-repros")
	if cfg.duo != nil {
		roots.expert1Paths = expertRolePathsFor(execRoot, NodeExpert1Role)
		roots.expert2Paths = expertRolePathsFor(execRoot, NodeExpert2Role)
	}
}

func createRunRootDirs(roots *runRoots, cfg *runConfig) error {
	if !cfg.workIsHost {
		if err := prepareContainerExecRoot(roots); err != nil {
			return err
		}
	}
	dirs := []string{roots.workStoreDir, roots.qcStoreDir, roots.workToolsDir, roots.qcToolsDir, roots.toolIPCRoot, roots.workToolIPCDir, roots.qcToolIPCDir}
	if strings.TrimSpace(roots.qcReprosDir) != "" {
		dirs = append(dirs, roots.qcReprosDir)
	}
	if cfg.duo != nil {
		for _, paths := range []expertRolePaths{roots.expert1Paths, roots.expert2Paths} {
			dirs = append(dirs, paths.StoreDir, paths.ToolsDir, paths.SkillsDir, paths.ToolIPCDir)
		}
	}
	switch {
	case !cfg.workIsHost:
		dirs = append(dirs, roots.bundleDir, roots.importsDir, roots.artifactsDir, roots.workSkillsRoot, roots.qcSkillsRoot, roots.previousEpochDir)
		if !sandboxruntime.RequiresTCPPluginTransport(cfg.hostOS, cfg.workSandbox.Runtime) {
			dirs = append(dirs, roots.pluginSocketDir)
		}
	case cfg.nestingActive:
		dirs = append(dirs, roots.workspaceDir)
	default:
		dirs = append(dirs, roots.workspaceDir, roots.importsDir, roots.artifactsDir)
	}
	for _, dir := range dirs {
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			return fmt.Errorf("create worker temp dir %q: %w", dir, mkErr)
		}
	}
	if cfg.workIsHost {
		return nil
	}
	ipcDirs := []string{roots.toolIPCRoot, roots.workToolIPCDir, roots.qcToolIPCDir}
	if cfg.duo != nil {
		ipcDirs = append(ipcDirs, roots.expert1Paths.ToolIPCDir, roots.expert2Paths.ToolIPCDir)
	}
	for _, dir := range ipcDirs {
		if chmodErr := os.Chmod(dir, 0o711); chmodErr != nil { //nolint:gosec // G302: 0711 tool-ipc root lets non-root container users traverse without listing
			return fmt.Errorf("prepare tool ipc dir %q: %w", dir, chmodErr)
		}
	}
	if strings.TrimSpace(roots.qcReprosDir) != "" {
		if chmodErr := os.Chmod(roots.qcReprosDir, 0o777); chmodErr != nil { //nolint:gosec // G302: 0777 qc-repros under 0700 execRoot lets non-root/rootless QC container users save repro files
			return fmt.Errorf("prepare qc-repros dir %q: %w", roots.qcReprosDir, chmodErr)
		}
	}
	return prepareContainerMountSources(roots, cfg)
}

func prepareContainerExecRoot(roots *runRoots) error {
	if err := os.MkdirAll(roots.execRoot, 0o700); err != nil {
		return fmt.Errorf("create worker exec root %q: %w", roots.execRoot, err)
	}
	if err := os.Chmod(roots.execRoot, 0o700); err != nil { //nolint:gosec // G302: execRoot is a directory that must stay owner-traversable at 0700
		return fmt.Errorf("restrict worker exec root %q: %w", roots.execRoot, err)
	}
	for _, root := range []string{roots.sofaRORoot, roots.sofaRWRoot} {
		if strings.TrimSpace(root) == "" {
			continue
		}
		if err := os.MkdirAll(root, 0o755); err != nil { //nolint:gosec // G301: dual-root mount dirs must be traversable by non-root container users
			return fmt.Errorf("create dual-root mount dir %q: %w", root, err)
		}
		if err := os.Chmod(root, 0o755); err != nil { //nolint:gosec // G302: dual-root mount dirs must be traversable by non-root container users
			return fmt.Errorf("open dual-root mount dir %q: %w", root, err)
		}
	}
	return nil
}

func preparePluginSocketDialDir(roots *runRoots, cfg *runConfig) (string, error) {
	if cfg.workIsHost || sandboxruntime.RequiresTCPPluginTransport(cfg.hostOS, cfg.workSandbox.Runtime) {
		return "", nil
	}
	return shortNodePluginSocketDir(roots.pluginSocketDir)
}

func (r *WorkerRunner) prepareRunRoots(req NodeExecutionRequest, cfg *runConfig) (*runRoots, error) {
	roots := computeRunRoots(req, cfg)
	if err := createRunRootDirs(roots, cfg); err != nil {
		return nil, err
	}
	dialDir, err := preparePluginSocketDialDir(roots, cfg)
	if err != nil {
		_ = os.RemoveAll(roots.execRoot)
		_ = os.RemoveAll(roots.mountSourceDir)
		return nil, err
	}
	roots.pluginSocketDialDir = dialDir
	return roots, nil
}

func (r *WorkerRunner) prepareRunExecution(ctx context.Context, req NodeExecutionRequest, cfg *runConfig, cleanup *runCleanup) (*runState, error) {
	volumeMgr, workStoreVolume, err := r.ensureNestingVolume(ctx, req, cfg)
	if err != nil {
		return nil, err
	}
	if volumeMgr != nil {
		cleanup.add(r.nestingVolumeCleanup(req, cfg.workSandbox, volumeMgr, workStoreVolume))
	}
	workPlatform, err := r.resolvePhasePlatforms(ctx, req, cfg.workIsHost)
	if err != nil {
		return nil, err
	}
	roots, err := r.prepareRunRoots(req, cfg)
	if err != nil {
		return nil, err
	}
	cleanup.add(removeAllCleanup(roots.execRoot))
	if roots.mountSourceDir != "" {
		cleanup.add(removeAllCleanup(roots.mountSourceDir))
	}
	if roots.pluginSocketDialDir != "" {
		cleanup.add(removePathCleanup(roots.pluginSocketDialDir))
	}
	return r.prepareRunState(ctx, req, cfg, roots, workPlatform, volumeMgr, workStoreVolume)
}

func (r *WorkerRunner) prepareRunState(ctx context.Context, req NodeExecutionRequest, cfg *runConfig, roots *runRoots, platform harnessinstaller.Platform, volumeMgr sandboxruntime.VolumeManager, workStoreVolume string) (*runState, error) {
	st := &runState{
		runner:          r,
		ctx:             ctx,
		req:             req,
		cfg:             *cfg,
		roots:           *roots,
		workPlatform:    platform,
		qcPlatform:      platform,
		volumeMgr:       volumeMgr,
		workStoreVolume: workStoreVolume,
	}
	if err := r.initRunEnvironment(ctx, st); err != nil {
		return nil, err
	}
	if err := r.recoverRunCheckpoint(ctx, req, st); err != nil {
		return nil, err
	}
	if err := r.restoreQCLedgerSnapshot(ctx, st); err != nil {
		return nil, err
	}
	if err := r.applyResumeDirective(ctx, req, st); err != nil {
		return nil, err
	}
	applyResumeQCBudget(st, req)
	st.initRecoveredQCPrompt()
	if err := r.loadBootstrapTimeline(ctx, req, st); err != nil {
		return nil, err
	}
	if cfg.workIsHost {
		if exclErr := ensureHostWorkspaceExclude(ctx, cfg.hostGit, st.roots.workspaceDir); exclErr != nil {
			return nil, exclErr
		}
	}
	st.initLoopState()
	return st, nil
}

func (r *WorkerRunner) initRunEnvironment(ctx context.Context, st *runState) error {
	st.artSvc = r.artifactService()
	st.artifactDecls = sortedArtifactDecls(st.req.Worker.Artifacts)
	ckptMgr, err := checkpoint.NewManager(checkpoint.ManagerConfig{
		RunID:       st.req.RunID,
		NodeAddr:    st.req.NodeAddr,
		RepoURL:     st.req.RepoURL,
		Auth:        st.req.Auth,
		StateStore:  r.deps.ControlPlane,
		GitAdapter:  r.deps.GitAdapter,
		BlobStore:   r.deps.BlobStore,
		ArtifactSvc: st.artSvc,
		QCReprosDir: st.roots.qcReprosDir,
	})
	if err != nil {
		return err
	}
	st.ckptMgr = ckptMgr
	return st.initQCLedger()
}

func (s *runState) initQCLedger() error {
	qc := s.req.Worker.QC
	if qc == nil {
		return nil
	}
	if hasNonEmptyQCCriteria(qc.Criteria) {
		criteria, err := extractQCCriteria(qc.Criteria)
		if err != nil {
			return err
		}
		ledger, err := session.NewQCLedger(criteria)
		if err != nil {
			return err
		}
		s.qcCriteria = criteria
		s.qcLedger = ledger
		return nil
	}
	if len(qc.Gatekeepers) == 0 {
		return errors.New("worker runner: qc requires at least one gatekeeper or non-empty criteria")
	}
	return nil
}

func (r *WorkerRunner) recoverRunCheckpoint(ctx context.Context, req NodeExecutionRequest, st *runState) error {
	st.baseSHA = strings.TrimSpace(req.BaseSHA)
	st.directive = req.ArbitrationDirective
	st.approveE2 = st.directive != nil && st.directive.Action == ArbitrationDirectiveApproveE2
	var recRes checkpoint.RecoveryResult
	var recErr error
	if st.approveE2 {
		if fpErr := st.directive.ValidateApproveE2Fingerprint(); fpErr != nil {
			return fpErr
		}
		if _, verifyErr := r.verifyApproveE2Checkpoint(ctx, req, st.directive); verifyErr != nil {
			return verifyErr
		}
		recRes, recErr = st.ckptMgr.RecoverCheckpointExact(ctx, req.Epoch, st.directive.CheckpointSeq, st.roots.workspaceDir, st.roots.artifactsDir)
	} else {
		recRes, recErr = st.ckptMgr.RecoverLatestAligned(ctx, req.Epoch, st.roots.workspaceDir, st.roots.artifactsDir)
	}
	if st.approveE2 {
		if recErr != nil {
			return fmt.Errorf("worker runner: approve_e2 requires the exact restorable e2 checkpoint: %w", recErr)
		}
		if recRes.Record.Seq == 0 || recRes.Record.Seq != st.directive.CheckpointSeq {
			return fmt.Errorf("worker runner: approve_e2 requires the exact restorable e2 checkpoint: restored sequence %d does not match bound sequence %d",
				recRes.Record.Seq, st.directive.CheckpointSeq)
		}
	}
	if req.RequiredCheckpointSeq > 0 {
		if recErr != nil {
			return fmt.Errorf("worker runner: assigned checkpoint %d is not restorable: %w", req.RequiredCheckpointSeq, recErr)
		}
		if recRes.Record.Seq != req.RequiredCheckpointSeq {
			return fmt.Errorf("worker runner: assigned checkpoint %d restored as sequence %d", req.RequiredCheckpointSeq, recRes.Record.Seq)
		}
	}
	switch {
	case recErr == nil:
		st.restoredCheckpointSeq = recRes.Record.Seq
		applyCheckpointPedanticCircuit(st, req.Epoch, recRes.Record)
		st.diaryContext = recRes.DiaryPromptContext
		st.seedRecentDiariesFromRecords(recRes.ChronologicalDiaries)
	case errors.Is(recErr, checkpoint.ErrNoAlignedCheckpoint):
		if st.baseSHA == "" {
			var err error
			st.baseSHA, err = r.deps.GitAdapter.ResolveBranchSHA(ctx, req.RepoURL, st.cfg.basedSource, req.Auth)
			if err != nil {
				return err
			}
		}
		if err := r.deps.GitAdapter.PrepareWorkspace(ctx, req.RepoURL, st.cfg.basedSource, st.baseSHA, st.roots.workspaceDir, req.Auth); err != nil {
			return err
		}
	default:
		return recErr
	}
	st.recErr = recErr
	return nil
}

// applyCheckpointPedanticCircuit captures QC breaker state embedded in a restored
// checkpoint record, but only for same-epoch recovery; cross-epoch records must not
// carry breaker verdicts into the new epoch.
func applyCheckpointPedanticCircuit(st *runState, reqEpoch uint64, rec checkpoint.CheckpointRecord) {
	if rec.Epoch != reqEpoch {
		return
	}
	st.hasRecoveredPedanticCircuit = true
	st.recoveredConsecutivePedantic = rec.ConsecutivePedanticRounds
	st.recoveredQCCircuitBroken = rec.QCCircuitBroken
}

func (r *WorkerRunner) restoreQCLedgerSnapshot(ctx context.Context, st *runState) error {
	if st.qcLedger == nil {
		return nil
	}
	snapBytes, snapErr := r.deps.ControlPlane.LoadQCLedgerSnapshot(ctx)
	if snapErr != nil {
		return snapErr
	}
	if len(snapBytes) == 0 {
		if len(st.req.GrantedWritablePaths) > 0 {
			st.qcLedger.SetLastGrantedWritablePathsCount(len(st.req.GrantedWritablePaths))
		}
		if st.req.ResumeInheritedCheckpoint {
			applyResumeConsumedQCRound(st, st.req.ResumeConsumedQCRound)
		}
		return r.restoreRecoveredPedanticCircuit(ctx, st)
	}
	if restErr := st.qcLedger.Restore(snapBytes); restErr != nil {
		return restErr
	}
	if prevDigest := extractPrevQCVerdictSummaryDigest(snapBytes, SecretRedactorFromContext(ctx)); prevDigest != "" {
		st.prevQCVerdictSummaryDigest = prevDigest
	}
	if err := r.restoreQCReprosFromLedger(ctx, st); err != nil {
		return err
	}
	if !st.hasRecoveredPedanticCircuit {
		st.qcLedger.SetPedanticCircuitState(0, false)
	}
	consumed := st.qcLedger.CurrentRound()
	if consumed == 0 && st.req.ResumeInheritedCheckpoint && st.req.ResumeConsumedQCRound > 0 {
		consumed = st.req.ResumeConsumedQCRound
		st.qcLedger.SetCurrentRound(consumed)
	}
	if grantedCount := len(st.req.GrantedWritablePaths); grantedCount > st.qcLedger.LastGrantedWritablePathsCount() {
		priorEffective := st.qcLedger.PriorAuditRounds() + consumed
		if priorEffective > 0 {
			st.qcLedger.AdvanceFreezeBaselineForScopeExpansion(priorEffective)
		}
		st.qcLedger.SetLastGrantedWritablePathsCount(grantedCount)
	}
	st.resumeRound = consumed
	st.prevQCRoundSHA = strings.TrimSpace(st.qcLedger.LastAuditedSHA())
	st.consecutivePedanticQCRounds, st.qcCircuitBroken = st.qcLedger.PedanticCircuitState()
	return nil
}

func applyResumeConsumedQCRound(st *runState, consumed int) {
	if st == nil || st.qcLedger == nil || consumed <= 0 {
		return
	}
	st.qcLedger.SetCurrentRound(consumed)
	st.resumeRound = consumed
}

// restoreRecoveredPedanticCircuit rehydrates breaker state embedded in the restored checkpoint
// record when a replacement worker starts with a fresh control plane (no ledger snapshot). The
// state is persisted immediately so later checkpoint mirrors keep carrying it.
func (r *WorkerRunner) restoreRecoveredPedanticCircuit(ctx context.Context, st *runState) error {
	if !st.hasRecoveredPedanticCircuit {
		return nil
	}
	if st.recoveredConsecutivePedantic < 0 {
		return fmt.Errorf("worker runner: restored checkpoint carries negative consecutive_pedantic_rounds %d", st.recoveredConsecutivePedantic)
	}
	if st.recoveredConsecutivePedantic == 0 && !st.recoveredQCCircuitBroken {
		return nil
	}
	st.qcLedger.SetPedanticCircuitState(st.recoveredConsecutivePedantic, st.recoveredQCCircuitBroken)
	st.consecutivePedanticQCRounds = st.recoveredConsecutivePedantic
	st.qcCircuitBroken = st.recoveredQCCircuitBroken
	if err := r.persistQCLedgerForState(ctx, st); err != nil {
		return err
	}
	return nil
}

func (r *WorkerRunner) applyResumeDirective(ctx context.Context, req NodeExecutionRequest, st *runState) error {
	st.arbitrationExecuted = req.ArbitrationCompleted || st.directive != nil || (st.qcLedger != nil && st.qcLedger.ArbitrationExecuted())
	st.forceFreshNextQC = st.qcLedger != nil && st.qcLedger.PendingFreshQC()
	st.stripRepairHints = shouldStripRepairHintsOnRestore(st)
	if st.directive == nil || st.approveE2 || st.directive.Action == ArbitrationDirectiveFail {
		return nil
	}
	st.resumeRound = st.directive.TriggerRound
	st.resumeArbitrationWorkPrompt = formatArbitrationResumeWorkPromptWithReprosRoot(req, st.qcCriteria, st.qcLedger, st.directive, st.qcReprosPromptRoot())
	st.stripRepairHints = true
	st.freshQCHumanDecision, st.freshQCHumanPlan = arbitrationFreshQCHumanNotice(st.directive)
	if st.cfg.duo != nil {
		st.forceFreshNextQC = st.cfg.duo.FreshQCAfterArbitration
	}
	if st.qcLedger == nil {
		return nil
	}
	st.qcLedger.MarkArbitrationExecuted(st.forceFreshNextQC)
	return r.persistQCLedgerForState(ctx, st)
}

func (s *runState) initRecoveredQCPrompt() {
	if s.qcLedger == nil || len(s.qcLedger.OpenBlockerIssuesSnapshot()) == 0 {
		return
	}
	s.recoveredQCPrompt = formatRecoveredQCPromptWithReprosRoot(s.qcLedger, s.stripRepairHints, s.qcReprosPromptRoot())
}

func (s *runState) currentRecoveredQCPrompt() string {
	if s.qcLedger == nil {
		return s.recoveredQCPrompt
	}
	return formatRecoveredQCPromptWithReprosRoot(s.qcLedger, s.stripRepairHints, s.qcReprosPromptRoot())
}

func (s *runState) currentArbitrationResumeWorkPrompt() string {
	if s.resumeArbitrationWorkPrompt == "" || s.directive == nil || s.directive.Action == ArbitrationDirectiveFail {
		return s.resumeArbitrationWorkPrompt
	}
	if prompt := formatArbitrationResumeWorkPromptWithReprosRoot(
		s.req, s.qcCriteria, s.qcLedger, s.directive, s.qcReprosPromptRoot(),
	); prompt != "" {
		return prompt
	}
	return s.resumeArbitrationWorkPrompt
}

func (s *runState) qcReprosPromptRoot() string {
	return qcReprosPromptRootFor(s.cfg.workSandbox.Runtime, s.roots.qcReprosDir, s.usesDualRootNodeContainer())
}

func (s *runState) promptPathLayout() promptPathLayout {
	return newPromptPathLayoutWithQCRepros(s.cfg.workSandbox.Runtime, s.roots.workspaceDir, s.roots.qcReprosDir, s.usesDualRootNodeContainer())
}

func (s *runState) usesDualRootNodeContainer() bool {
	return s != nil && s.nodeContainer != nil && s.nodeContainer.DualRoot
}

func (s *runState) effectiveQCAuditRound() int {
	if s == nil {
		return 0
	}
	if s.qcLedger == nil {
		return s.qcRound
	}
	return s.qcLedger.PriorAuditRounds() + s.qcRound
}

func normalizeReviseTriageVerdictSummary(summary string) string {
	return strings.Join(strings.Fields(summary), " ")
}

// qcVerdictSummaryChanged reports whether the current QC round's normalized, scrubbed
// verdict summary differs from the previous QC round's summary. It only fires on Round 2+
// once a previous summary has been observed and the current rationale is non-empty.
func (s *runState) qcVerdictSummaryChanged(ctx context.Context, summary string) bool {
	if s == nil || s.effectiveQCAuditRound() < 2 {
		return false
	}
	digest := qcVerdictSummaryDigest(summary, SecretRedactorFromContext(ctx))
	if digest == "" || s.prevQCVerdictSummaryDigest == "" {
		return false
	}
	return digest != s.prevQCVerdictSummaryDigest
}

func (s *runState) recordQCVerdictSummary(ctx context.Context, summary string) {
	if s == nil {
		return
	}
	s.prevQCVerdictSummaryDigest = qcVerdictSummaryDigest(summary, SecretRedactorFromContext(ctx))
}

// restoreQCReprosFromLedger restores the latest post-QC qc-repros snapshot recorded on the QC
// ledger. It intentionally runs after recoverRunCheckpoint so a post-QC ledger snapshot supersedes
// any older Work checkpoint snapshot when a node paused or crashed after QC before the next Work
// checkpoint.
func (r *WorkerRunner) restoreQCReprosFromLedger(ctx context.Context, st *runState) error {
	if st == nil || st.qcLedger == nil || st.artSvc == nil || strings.TrimSpace(st.roots.qcReprosDir) == "" {
		return nil
	}
	meta := st.qcLedger.QCReprosSnapshot()
	if meta == nil {
		return nil
	}
	if err := st.artSvc.RestoreStagingDir(ctx, *meta, st.roots.qcReprosDir); err != nil {
		return fmt.Errorf("worker runner: restore qc-repros from ledger snapshot: %w", err)
	}
	if !st.cfg.workIsHost {
		_ = os.Chmod(st.roots.qcReprosDir, 0o777) //nolint:gosec // G302: keep qc-repros writable for non-root QC containers after restore
	}
	return nil
}

func (r *WorkerRunner) snapshotQCReprosToLedger(ctx context.Context, st *runState) error {
	if st == nil || st.qcLedger == nil || st.artSvc == nil || strings.TrimSpace(st.roots.qcReprosDir) == "" {
		return nil
	}
	blobKey := fmt.Sprintf("runs/%s/checkpoints/%s/qc-repros-e%d-r%d.zip",
		sanitizePathSegment(st.req.RunID, "run"),
		sanitizeNodeDirSegment(st.req.NodeAddr),
		st.req.Epoch,
		st.qcRound,
	)
	meta, err := st.artSvc.SnapshotStagingDir(ctx, blobKey, st.roots.qcReprosDir)
	if err != nil {
		return fmt.Errorf("worker runner: snapshot qc-repros: %w", err)
	}
	if meta != nil {
		st.qcLedger.SetQCReprosSnapshot(meta)
	}
	return nil
}

func shouldStripRepairHintsOnRestore(s *runState) bool {
	if s.qcLedger == nil {
		return false
	}
	if s.qcLedger.PendingFreshQC() {
		return true
	}
	if !s.qcLedger.ArbitrationExecuted() {
		return false
	}
	triggerRound := 0
	if s.cfg.duo != nil {
		triggerRound = s.cfg.duo.TriggerAfterRound
	}
	return !qcLedgerAdvancedPastArbitration(s.qcLedger, triggerRound)
}

func qcLedgerAdvancedPastArbitration(ledger *session.QCLedger, triggerRound int) bool {
	for _, issue := range ledger.AllIssues() {
		if issue.ResolutionEvidence == session.QCSupersededByArbitrationReason {
			return true
		}
		if triggerRound > 0 && issue.OpenedRound > triggerRound {
			return true
		}
	}
	return false
}

func (r *WorkerRunner) loadBootstrapTimeline(ctx context.Context, req NodeExecutionRequest, st *runState) error {
	bootstrap, bootErr := r.deps.ControlPlane.BootstrapSessionContext(ctx, req.Epoch)
	switch {
	case bootErr != nil:
		if errors.Is(bootErr, checkpoint.ErrStaleEpoch) {
			return bootErr
		}
	case bootstrap.StaleEpoch:
		return fmt.Errorf("worker runner: bootstrap session context rejected epoch %d as stale", req.Epoch)
	default:
		if st.restoredCheckpointSeq > bootstrap.RestoredCheckpointSeq {
			return fmt.Errorf(
				"worker runner: restored checkpoint seq %d is newer than the bootstrap timeline watermark %d",
				st.restoredCheckpointSeq, bootstrap.RestoredCheckpointSeq,
			)
		}
		if timeline := session.FormatInterleavedTimeline(
			timelineCheckpointsFromRecords(bootstrap.Checkpoints, st.restoredCheckpointSeq),
			mergePendingInterjections(bootstrap.Conversation, bootstrap.PendingInterjections, bootstrap.NextTimelineSeq),
			st.restoredCheckpointSeq,
		); timeline != "" {
			st.diaryContext = timeline
		}
		st.seedRecentDiariesFromBootstrap(bootstrap.Checkpoints, st.restoredCheckpointSeq)
	}
	st.bootstrapConversation = bootstrap.Conversation
	st.bootstrapUnreplied = bootstrap.UnrepliedHumanCount
	return nil
}

func (s *runState) initLoopState() {
	s.qcRound = s.resumeRound
	s.boardConversation = s.bootstrapConversation
	s.boardUnreplied = s.bootstrapUnreplied
	s.refreshBoard = func() {
		entries, pending, listErr := s.runner.deps.ControlPlane.ListConversation(s.ctx, 0)
		if listErr != nil {
			return
		}
		s.boardConversation = entries
		s.boardUnreplied = pending
	}
	s.maxGKReworks = DefaultMaxGatekeeperReworks
	if s.req.MaxGatekeeperReworks > 0 {
		s.maxGKReworks = s.req.MaxGatekeeperReworks
	}
	if s.req.Worker.QC != nil {
		if s.req.Worker.QC.MaxGatekeeperReworksSet {
			s.maxGKReworks = s.req.Worker.QC.MaxGatekeeperReworks
		} else if s.req.MaxGatekeeperReworks <= 0 && s.req.Worker.QC.MaxGatekeeperReworks > 0 {
			s.maxGKReworks = s.req.Worker.QC.MaxGatekeeperReworks
		}
	}
	s.maxArtReworks = s.req.MaxArtifactReworks
	if s.maxArtReworks <= 0 {
		s.maxArtReworks = DefaultMaxArtifactReworks
	}
}

func (r *WorkerRunner) prepareRunWorkspace(ctx context.Context, req NodeExecutionRequest, st *runState, cleanup *runCleanup) error {
	if st.cfg.workIsHost {
		st.req.PreviousEpochReference = r.preparePreviousEpochReference(ctx, st.req, st.roots.execRoot)
	} else {
		st.req.PreviousEpochReference = r.preparePreviousEpochReferenceTo(ctx, st.req, st.roots.execRoot, st.roots.previousEpochDir)
	}
	if err := stageRunBundle(st); err != nil {
		return err
	}
	if err := r.prepareMigrationContext(ctx, st); err != nil {
		return err
	}
	if err := r.prepareNestingWorkspace(ctx, st); err != nil {
		return err
	}
	st.workWorkspaceDir = st.roots.workspaceDir
	if st.nesting != nil {
		st.workWorkspaceDir = st.nesting.WorkDir()
	}
	if err := st.createNestedHostDirs(); err != nil {
		return err
	}
	st.installCheckpointHelpers(ctx)
	if err := st.artSvc.StageImports(ctx, st.roots.importsDir, req.Imports); err != nil {
		return err
	}
	if err := r.startRunNodeContainer(ctx, st, cleanup); err != nil {
		return err
	}
	return r.prepareRunToolBindings(st)
}

func stageRunBundle(st *runState) error {
	if st == nil || st.cfg.workIsHost || strings.TrimSpace(st.req.BundleDir) == "" {
		return nil
	}
	if err := stageBundleDir(st.req.BundleDir, st.roots.bundleDir); err != nil {
		return err
	}
	st.req.BundleDir = st.roots.bundleDir
	return nil
}

func (r *WorkerRunner) prepareRunToolBindings(st *runState) error {
	workBindings, workGoTools, err := resolveToolBindings(st.req.Worker.ToolIDs, st.req.Worker.TerminateToolID, st.req.Worker.ToolUses, st.req.Tools, st.req.ToolEnvs)
	if err != nil {
		return err
	}
	st.workBindings = workBindings
	st.workGoTools = workGoTools
	servers, err := materializeMCPServers(st.req.MCPServers, st.req.Worker.MCPToolIDs, st.req.Worker.MCPResourceIDs, st.cfg.lookupEnv)
	if err != nil {
		return err
	}
	st.workMCPServers = servers
	st.workMCPResources = filterMCPResources(st.req.MCPResources, st.req.Worker.MCPResourceIDs)
	if st.cfg.hasWorkProvider {
		materialized, matErr := materializeHarnessProviderConfig(st.cfg.workProvider, st.req.Worker.Model, effectiveModelID(st.req.Worker.Model, st.req.Worker.Profile), st.cfg.lookupEnv)
		if matErr != nil {
			return matErr
		}
		st.matWorkProvider = &materialized
	}
	harnessEnv, err := harnessruntime.MaterializeHarnessEnv(st.cfg.workHarness.EnvRefs, st.cfg.lookupEnv)
	if err != nil {
		return err
	}
	st.matWorkHarnessEnv = harnessEnv
	harnessOpts, err := internalharness.MarshalHarnessOptions(st.cfg.workHarness.Options)
	if err != nil {
		return err
	}
	st.workHarnessOpts = harnessOpts
	return nil
}

func (r *WorkerRunner) prepareMigrationContext(ctx context.Context, st *runState) error {
	if st.recErr == nil || !errors.Is(st.recErr, checkpoint.ErrNoAlignedCheckpoint) || strings.TrimSpace(st.baseSHA) == "" {
		return nil
	}
	migration, migrationErr := r.resolveMigrationStart(
		ctx, st.req, st.roots.workspaceDir, st.baseSHA,
		git.CheckpointBranchName(st.req.RunID, st.req.NodeAddr, st.req.Epoch),
		st.cfg.forbiddenPrefixes,
	)
	if migrationErr != nil {
		return migrationErr
	}
	if migration.Conflicted {
		st.migrationContext = formatMigrationConflictPrompt(migration)
	}
	return nil
}

func (r *WorkerRunner) prepareNestingWorkspace(ctx context.Context, st *runState) error {
	if !st.cfg.nestingActive {
		return nil
	}
	nesting, err := newNestingWorkspace(ctx, st.roots.execRoot, st.roots.workspaceDir, r.deps.GitAdapter)
	if err != nil {
		return err
	}
	st.nesting = nesting
	return nil
}

func (s *runState) createNestedHostDirs() error {
	if !s.cfg.workIsHost || !s.cfg.nestingActive {
		return nil
	}
	for _, dir := range []string{s.roots.importsDir, s.roots.artifactsDir} {
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			return fmt.Errorf("create worker temp dir %q: %w", dir, mkErr)
		}
	}
	return nil
}

func (s *runState) installCheckpointHelpers(ctx context.Context) {
	runRedactor := SecretRedactorFromContext(ctx)
	s.saveCheckpoint = func(cctx context.Context, diary session.DiaryInput) (checkpoint.CheckpointRecord, error) {
		diary = scrubDiaryInput(runRedactor, diary)
		if syncErr := s.nesting.SyncWorktree(cctx); syncErr != nil {
			return checkpoint.CheckpointRecord{}, syncErr
		}
		if gateErr := s.runner.revertForbiddenPathsIfPresent(cctx, s.roots.workspaceDir, s.cfg.forbiddenPrefixes); gateErr != nil {
			return checkpoint.CheckpointRecord{}, gateErr
		}
		rec, saveErr := s.ckptMgr.SaveCheckpoint(cctx, s.req.Epoch, s.roots.workspaceDir, s.roots.artifactsDir, s.req.Worker.WritablePaths, diary)
		if saveErr != nil {
			return rec, saveErr
		}
		if refreshErr := s.nesting.Refresh(cctx); refreshErr != nil {
			return rec, refreshErr
		}
		if s.gatekeeperVerifiedTree != "" {
			s.runner.markCheckpointIfTreeMatches(cctx, s, rec, s.gatekeeperVerifiedTree)
		}
		return rec, nil
	}
	if s.nesting != nil {
		s.handoffRecover = func(hctx context.Context, _ []string) error {
			return s.nesting.ResetToTrusted(hctx)
		}
	}
}

type gatekeeperMarkerControlPlane interface {
	MarkCheckpointGatekeeperVerified(ctx context.Context, epoch, seq uint64, sha, treeSHA string) error
}

func checkpointRecordCommitSHA(rec checkpoint.CheckpointRecord) string {
	if sha := strings.TrimSpace(rec.CommitSHA); sha != "" {
		return sha
	}
	return strings.TrimSpace(rec.FinalSHA)
}

func treeHasherFor(adapter git.Adapter) git.TreeHasher {
	hasher, ok := adapter.(git.TreeHasher)
	if !ok || hasher == nil {
		return nil
	}
	return hasher
}

// captureGatekeeperTestedTree returns the tree SHA of workspaceDir's current worktree content. It
// fails closed with an empty string when the adapter cannot hash trees or the hash fails, so no
// verification marker is ever written from an unproven tree.
func (r *WorkerRunner) captureGatekeeperTestedTree(ctx context.Context, workspaceDir string) string {
	hasher := treeHasherFor(r.deps.GitAdapter)
	if hasher == nil || strings.TrimSpace(workspaceDir) == "" {
		return ""
	}
	tree, err := hasher.WorktreeTreeSHA(ctx, workspaceDir)
	if err != nil || !git.IsValidCommitSHA(tree) {
		return ""
	}
	return tree
}

func (r *WorkerRunner) markCheckpointGatekeeperVerified(ctx context.Context, st *runState, rec checkpoint.CheckpointRecord, treeSHA string) {
	if r == nil || st == nil || r.deps.ControlPlane == nil {
		return
	}
	marker, ok := r.deps.ControlPlane.(gatekeeperMarkerControlPlane)
	if !ok {
		return
	}
	sha := checkpointRecordCommitSHA(rec)
	treeSHA = strings.TrimSpace(treeSHA)
	if rec.Seq == 0 || !git.IsValidCommitSHA(sha) || !git.IsValidCommitSHA(treeSHA) {
		return
	}
	_ = marker.MarkCheckpointGatekeeperVerified(ctx, st.req.Epoch, rec.Seq, sha, treeSHA)
}

// markCheckpointIfTreeMatches writes a gatekeeper verification marker only when the checkpoint's
// committed tree equals the exact trusted tree a passing gatekeeper tested.
func (r *WorkerRunner) markCheckpointIfTreeMatches(ctx context.Context, st *runState, rec checkpoint.CheckpointRecord, testedTree string) {
	if r == nil || st == nil || rec.Seq == 0 || rec.Status != checkpoint.StatusComplete {
		return
	}
	if _, ok := r.deps.ControlPlane.(gatekeeperMarkerControlPlane); !ok {
		return
	}
	hasher := treeHasherFor(r.deps.GitAdapter)
	if hasher == nil {
		return
	}
	sha := checkpointRecordCommitSHA(rec)
	if !git.IsValidCommitSHA(sha) || !git.IsValidCommitSHA(testedTree) {
		return
	}
	commitTree, err := hasher.CommitTreeSHA(ctx, st.roots.workspaceDir, sha)
	if err != nil || !strings.EqualFold(strings.TrimSpace(commitTree), strings.TrimSpace(testedTree)) {
		return
	}
	r.markCheckpointGatekeeperVerified(ctx, st, rec, testedTree)
}

// markCheckpointsMatchingTree marks every completed checkpoint whose committed tree matches the
// exact trusted tree a passing gatekeeper tested. A checkpoint whose commit differs never gets a
// marker even when its sequence is higher than the tested one.
func (r *WorkerRunner) markCheckpointsMatchingTree(ctx context.Context, st *runState, testedTree string) {
	if r == nil || st == nil || r.deps.ControlPlane == nil {
		return
	}
	if _, ok := r.deps.ControlPlane.(gatekeeperMarkerControlPlane); !ok {
		return
	}
	if treeHasherFor(r.deps.GitAdapter) == nil || !git.IsValidCommitSHA(testedTree) {
		return
	}
	records, err := r.deps.ControlPlane.ListCheckpoints(ctx)
	if err != nil {
		return
	}
	for _, rec := range records {
		if rec.Status != checkpoint.StatusComplete || rec.Seq == 0 {
			continue
		}
		r.markCheckpointIfTreeMatches(ctx, st, rec, testedTree)
	}
}

func (r *WorkerRunner) startRunNodeContainer(ctx context.Context, st *runState, cleanup *runCleanup) error {
	expert1, expert2, err := r.resolveRunExperts(ctx, st)
	if err != nil {
		return err
	}
	if st.cfg.workIsHost {
		return nil
	}
	nestingEnv, envErr := materializeContainerNestingEnv(st.cfg.workSandbox.ContainerNesting, st.cfg.lookupEnv)
	if envErr != nil {
		return envErr
	}
	qcHarnessForNode, nodeHarnessErr := nodeQCHarnessForContainer(st.req, st.qcCriteria)
	if nodeHarnessErr != nil {
		return nodeHarnessErr
	}
	startParams := st.nodeContainerStartParams(qcHarnessForNode, expert1, expert2)
	startParams.NestingEnv = nestingEnv
	target, nodeErr := r.startNodeContainerForEpoch(ctx, startParams)
	if nodeErr != nil {
		return nodeErr
	}
	st.nodeContainer = target
	st.req.NodeContainer = target
	cleanup.add(r.nodeContainerCleanup(st.req, target))
	st.initContainerDirs()
	return nil
}

func (r *WorkerRunner) resolveRunExperts(ctx context.Context, st *runState) (*resolvedDuoReviewExpert, *resolvedDuoReviewExpert, error) {
	if st.cfg.duo == nil {
		return nil, nil, nil
	}
	base := duoReviewArbitrationParams{
		Req:             st.req,
		ExecRoot:        st.roots.execRoot,
		Expert1Paths:    st.roots.expert1Paths,
		Expert2Paths:    st.roots.expert2Paths,
		SofaRORoot:      st.roots.sofaRORoot,
		SofaRWRoot:      st.roots.sofaRWRoot,
		HasWorkProvider: st.cfg.hasWorkProvider,
		WorkProvider:    st.cfg.workProvider,
	}
	e1, err := r.resolveDuoReviewExpert(base, NodeExpert1Role, st.cfg.duo.Expert1)
	if err != nil {
		return nil, nil, err
	}
	e2, err := r.resolveDuoReviewExpert(base, NodeExpert2Role, st.cfg.duo.Expert2)
	if err != nil {
		return nil, nil, err
	}
	st.expert1Resolved = &e1
	st.expert2Resolved = &e2
	return &e1, &e2, nil
}

func (s *runState) nodeContainerStartParams(qcHarness *harnessspec.HarnessConfig, expert1, expert2 *resolvedDuoReviewExpert) nodeContainerStartParams {
	bundleDir := s.req.BundleDir
	if bundleDir != "" && bundleDir == s.roots.bundleDir {
		bundleDir = preferShortMountSource(s.roots.mountSources.bundleDir, bundleDir)
	}
	prevEpochDir := previousEpochHostDir(s.req.PreviousEpochReference)
	if prevEpochDir != "" && prevEpochDir == s.roots.previousEpochDir {
		prevEpochDir = preferShortMountSource(s.roots.mountSources.previousEpochDir, prevEpochDir)
	}
	pluginSocketDir := preferShortMountSource(s.roots.mountSources.pluginSocketDir, s.roots.pluginSocketDir)
	if sandboxruntime.RequiresTCPPluginTransport(s.cfg.hostOS, s.cfg.workSandbox.Runtime) {
		pluginSocketDir = ""
	}
	params := nodeContainerStartParams{
		Req:                  s.req,
		Sandbox:              s.cfg.workSandbox,
		Platform:             s.workPlatform,
		HostOS:               s.cfg.hostOS,
		HostWorkspaceDir:     s.workWorkspaceDir,
		WritablePaths:        s.req.Worker.WritablePaths,
		BundleDir:            bundleDir,
		ImportsDir:           preferShortMountSource(s.roots.mountSources.importsDir, s.roots.importsDir),
		ArtifactsDir:         preferShortMountSource(s.roots.mountSources.artifactsDir, s.roots.artifactsDir),
		WorkToolsDir:         preferShortMountSource(s.roots.mountSources.workToolsDir, s.roots.workToolsDir),
		QCToolsDir:           preferShortMountSource(s.roots.mountSources.qcToolsDir, s.roots.qcToolsDir),
		SkillsRootDir:        preferShortMountSource(s.roots.mountSources.skillsRoot, s.roots.skillsRoot),
		WorkStoreDir:         preferShortMountSource(s.roots.mountSources.workStoreDir, s.roots.workStoreDir),
		QCStoreDir:           preferShortMountSource(s.roots.mountSources.qcStoreDir, s.roots.qcStoreDir),
		WorkToolIPCDir:       preferShortMountSource(s.roots.mountSources.workToolIPCDir, s.roots.workToolIPCDir),
		QCToolIPCDir:         preferShortMountSource(s.roots.mountSources.qcToolIPCDir, s.roots.qcToolIPCDir),
		QCReprosDir:          preferShortMountSource(s.roots.mountSources.qcReprosDir, s.roots.qcReprosDir),
		PluginSocketDir:      pluginSocketDir,
		PluginSocketDialDir:  s.roots.pluginSocketDialDir,
		PreviousEpochDir:     prevEpochDir,
		WorkHarness:          s.cfg.workHarness,
		QCHarness:            qcHarness,
		NestingStorageVolume: s.workStoreVolume,
		NibRORootDir:         s.roots.sofaRORoot,
		NibRWRootDir:         s.roots.sofaRWRoot,
	}
	if s.cfg.duo != nil && expert1 != nil && expert2 != nil {
		params.Expert1Harness = &expert1.Harness
		params.Expert1SkillsDir = preferShortMountSource(s.roots.mountSources.expert1Paths.SkillsDir, s.roots.expert1Paths.SkillsDir)
		params.Expert1ToolsDir = preferShortMountSource(s.roots.mountSources.expert1Paths.ToolsDir, s.roots.expert1Paths.ToolsDir)
		params.Expert1StoreDir = preferShortMountSource(s.roots.mountSources.expert1Paths.StoreDir, s.roots.expert1Paths.StoreDir)
		params.Expert1ToolIPCDir = preferShortMountSource(s.roots.mountSources.expert1Paths.ToolIPCDir, s.roots.expert1Paths.ToolIPCDir)
		params.Expert2Harness = &expert2.Harness
		params.Expert2SkillsDir = preferShortMountSource(s.roots.mountSources.expert2Paths.SkillsDir, s.roots.expert2Paths.SkillsDir)
		params.Expert2ToolsDir = preferShortMountSource(s.roots.mountSources.expert2Paths.ToolsDir, s.roots.expert2Paths.ToolsDir)
		params.Expert2StoreDir = preferShortMountSource(s.roots.mountSources.expert2Paths.StoreDir, s.roots.expert2Paths.StoreDir)
		params.Expert2ToolIPCDir = preferShortMountSource(s.roots.mountSources.expert2Paths.ToolIPCDir, s.roots.expert2Paths.ToolIPCDir)
	}
	return params
}

func (s *runState) initContainerDirs() {
	if s.nodeContainer == nil {
		return
	}
	s.workContainerToolsDir = dirJoin(sandboxruntime.ContainerROToolsDir, NodeWorkRole)
	s.qcContainerToolsDir = dirJoin(sandboxruntime.ContainerROToolsDir, NodeQCRole)
	s.qcContainerSkillsRoot = dirJoin(sandboxruntime.ContainerROSkillsDir, NodeQCRole)
}

func (r *WorkerRunner) finalizeRun(ctx context.Context, req NodeExecutionRequest, st *runState) (NodeOutcome, error) {
	finalDiary := effectiveCheckpointDiary(st.lastDiary, "verified worker completion", "publish work branch")
	finalRec, err := st.saveCheckpoint(ctx, finalDiary)
	if err != nil {
		return failedOutcome(err)
	}
	var publishedArts []artifact.PublishedArtifact
	if len(st.artifactDecls) > 0 {
		validDecls, issues, valErr := artifact.ValidateWithOptions(st.roots.artifactsDir, st.artifactDecls, artifact.ValidationOptions{ArtifactsRoot: st.promptPathLayout().artifactsRoot})
		if valErr != nil {
			return failedOutcome(valErr)
		}
		if len(issues) > 0 {
			return NodeOutcome{Status: StatusFailed, FailureReason: formatArtifactIssuesPromptWithRoot(issues, st.promptPathLayout().artifactsRoot)}, nil
		}
		sort.Slice(validDecls, func(i, j int) bool {
			return validDecls[i].Name < validDecls[j].Name
		})
		publishedArts, err = st.artSvc.Publish(ctx, req.RunID, st.roots.artifactsDir, validDecls)
		if err != nil {
			return failedOutcome(err)
		}
	}
	return r.publishWorkBranch(
		ctx, req, st.cfg.basedSource, st.baseSHA, st.roots.workspaceDir,
		finalRec.FinalSHA, publishedArts, st.resultJSON,
	)
}

func (r *WorkerRunner) publishApprovedE2Outcome(ctx context.Context, st *runState) (NodeOutcome, error) {
	var approvedResult json.RawMessage
	if st.directive.ResultJSON != nil {
		approvedResult = append(json.RawMessage(nil), st.directive.ResultJSON...)
	}
	return r.publishApprovedE2(
		ctx, st.req, st.ckptMgr, st.artSvc, st.cfg.basedSource, st.baseSHA, st.restoredCheckpointSeq,
		st.roots.workspaceDir, st.roots.artifactsDir, st.promptPathLayout().artifactsRoot, st.artifactDecls, approvedResult,
	)
}
