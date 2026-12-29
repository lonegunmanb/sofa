package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	ctyvalidator "github.com/lonegunmanb/sofa/internal/tool/ctyvalidator"
	"io"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sync/errgroup"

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
	"github.com/lonegunmanb/sofa/nib/brand"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/zclconf/go-cty/cty"
)

// arbitrationDiffLimitBytes is the frozen hard cap of the final BaseSHA..HEAD diff fed to the fresh
// QC session. The prompt formatter reports the truncation and points the auditor at git for the full
// diff, so the model never receives an unbounded transcript.
const arbitrationDiffLimitBytes = 64 * 1024

// expertRolePaths is the role-scoped directory layout shared by the node container mounts, the host
// session launcher and the expert sessions themselves.
type expertRolePaths struct {
	StoreDir   string
	ToolsDir   string
	SkillsDir  string
	ToolIPCDir string
}

func expertRolePathsFor(execRoot, role string) expertRolePaths {
	return expertRolePaths{
		StoreDir:   filepath.Join(execRoot, role+"-session-store"),
		ToolsDir:   filepath.Join(execRoot, "tools", role),
		SkillsDir:  filepath.Join(execRoot, "skills", role),
		ToolIPCDir: filepath.Join(execRoot, "tool-ipc", role),
	}
}

func expertRolePathsForDualRoot(sofaRORoot, sofaRWRoot, role string) expertRolePaths {
	return expertRolePaths{
		StoreDir:   filepath.Join(sofaRWRoot, "session-store", role),
		ToolsDir:   filepath.Join(sofaRORoot, "tools", role),
		SkillsDir:  filepath.Join(sofaRORoot, "skills", role),
		ToolIPCDir: filepath.Join(sofaRWRoot, "tool-ipc", role),
	}
}

// duoReviewConfig returns the configured duo_review snapshot, or nil for a node without an
// arbitrator. It never synthesizes defaults: the plan-time decoder owns them.
func duoReviewConfig(qc *workerspec.QCConfig) *arbitratorspec.DuoReviewConfig {
	if qc == nil || qc.ArbitratorConfig == nil {
		return nil
	}
	return qc.ArbitratorConfig.DuoReview
}

func effectiveMaxArbitrations(duo *arbitratorspec.DuoReviewConfig) int {
	if duo == nil || duo.MaxArbitrations < 1 {
		return arbitratorspec.DefaultMaxArbitrations
	}
	return duo.MaxArbitrations
}

func qcLedgerArbitrationsUsed(ledger *session.QCLedger) int {
	if ledger == nil {
		return 0
	}
	return ledger.ArbitrationsUsed()
}

func buildExhaustionArbitrationPayload(
	round int,
	qcRes session.QCResult,
	resultJSON json.RawMessage,
	used, maxArbitrations int,
) *ArbitrationDecisionPayload {
	return &ArbitrationDecisionPayload{
		TriggerRound:      round,
		RouteReason:       fmt.Sprintf("duo_review arbitration budget exhausted after %d of %d consultations", used, maxArbitrations),
		IsBudgetExhausted: true,
		ArbitrationsUsed:  used,
		MaxArbitrations:   maxArbitrations,
		FailedCriteria:    openIssueCriteria(qcRes.OpenIssues),
		QCSummary:         qcRes.Verdict.Summary,
		ResultJSON:        append(json.RawMessage(nil), resultJSON...),
	}
}

func openIssueCriteria(issues []session.QCIssue) []string {
	seen := make(map[string]struct{}, len(issues))
	out := make([]string, 0, len(issues))
	for _, issue := range issues {
		criterion := strings.TrimSpace(issue.Criterion)
		if criterion == "" {
			continue
		}
		if _, ok := seen[criterion]; ok {
			continue
		}
		seen[criterion] = struct{}{}
		out = append(out, criterion)
	}
	sortStrings(out)
	return out
}

// duoReviewArbitrationParams is the complete, caller-assembled input of one concurrent expert
// consultation. The helper never reads mutable Run state directly, so it stays independently
// testable and cannot accidentally trigger twice.
type duoReviewArbitrationParams struct {
	Req               NodeExecutionRequest
	Round             int
	Criteria          map[string]string
	Ledger            *session.QCLedger
	QCSummary         string
	ResultJSON        json.RawMessage
	GatekeeperResults []GatekeeperRunResult
	QCSandbox         sandboxspec.SandboxConfig
	Platform          harnessinstaller.Platform
	HostOS            string
	LookupEnv         func(string) (string, bool)
	HasWorkProvider   bool
	WorkProvider      provider.Config
	ExecRoot          string
	Expert1Paths      expertRolePaths
	Expert2Paths      expertRolePaths
	SofaRORoot        string
	SofaRWRoot        string
	BaseSHA           string
	WorkspaceDir      string
	ArtifactsDir      string
	ImportsDir        string
	QCReprosDir       string
	DualRoot          bool
	NodeContainer     *NodeContainerTarget
}

func (p duoReviewArbitrationParams) expertPathsFor(role string) expertRolePaths {
	var paths expertRolePaths
	switch role {
	case NodeExpert1Role:
		paths = p.Expert1Paths
	case NodeExpert2Role:
		paths = p.Expert2Paths
	}
	if paths != (expertRolePaths{}) {
		return paths
	}
	if strings.TrimSpace(p.SofaRORoot) != "" && strings.TrimSpace(p.SofaRWRoot) != "" {
		return expertRolePathsForDualRoot(p.SofaRORoot, p.SofaRWRoot, role)
	}
	return expertRolePathsFor(p.ExecRoot, role)
}

// duoReviewArbitrationResult bundles the deterministic route with the durable payload.
type duoReviewArbitrationResult struct {
	Outcome  session.DuoReviewOutcome
	Payload  *ArbitrationDecisionPayload
	Expert1  session.ArbitratorOpinion
	Expert2  session.ArbitratorOpinion
	BaseSHA  string
	HeadSHA  string
	Diff     string
	DiffTrim bool
}

type resolvedDuoReviewExpert struct {
	Role            string
	Config          arbitratorspec.ExpertConfig
	Harness         harnessspec.HarnessConfig
	Provider        provider.Config
	HasProvider     bool
	Model           string
	Profile         string
	ReasoningEffort string
	Permission      string
	Retry           provider.RetryPolicy
	Bindings        []toolruntime.ToolBinding
	GoTools         []plan.ToolSpec
	Skills          preparedSessionSkills
	Paths           expertRolePaths
}

// runDuoReviewArbitration runs both read-only experts concurrently. Guard capture, process reaping
// and tamper verification all live OUTSIDE errgroup.Wait: a finishing expert must never reap the
// sibling's processes, and two goroutines must never race on the same .git/index.
func (r *WorkerRunner) runDuoReviewArbitration(ctx context.Context, p duoReviewArbitrationParams) (*duoReviewArbitrationResult, error) {
	duo := duoReviewConfig(p.Req.Worker.QC)
	if duo == nil {
		return nil, errors.New("worker runner: duo_review arbitration is not configured")
	}
	if p.Ledger == nil {
		return nil, errors.New("worker runner: duo_review arbitration requires a QC ledger")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	experts, err := r.resolveDuoReviewExperts(p, duo)
	if err != nil {
		return nil, err
	}
	hostQC, containerQC, err := r.prepareDuoReviewWorkspaces(ctx, p, experts)
	if err != nil {
		return nil, err
	}
	opinions, waitErr := r.runDuoReviewExperts(ctx, p, experts, hostQC, containerQC)
	if waitErr != nil {
		return nil, waitErr
	}

	outcome, err := session.EvaluateDuoReview(session.DuoReviewInput{
		GatekeepersPassed:             true,
		RequireHumanConfirmOnOverride: duo.RequireHumanConfirmOnOverride,
		Expert1:                       opinions[0],
		Expert2:                       opinions[1],
	})
	if err != nil {
		return nil, fmt.Errorf("worker runner: evaluate duo_review: %w", err)
	}
	payload := buildArbitrationDecisionPayload(p, outcome, opinions)
	result := &duoReviewArbitrationResult{
		Outcome: outcome,
		Payload: payload,
		Expert1: opinions[0],
		Expert2: opinions[1],
	}
	// The BaseSHA..HEAD diff is captured once, now, while the arbitrated workspace is still the
	// final rework snapshot. The fresh QC prompt later consumes this snapshot instead of racing a
	// second Git process after the pause/route decision.
	if strings.TrimSpace(p.BaseSHA) != "" {
		if err := r.captureDuoReviewDiff(ctx, p, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (r *WorkerRunner) resolveDuoReviewExperts(
	p duoReviewArbitrationParams,
	duo *arbitratorspec.DuoReviewConfig,
) ([2]resolvedDuoReviewExpert, error) {
	var experts [2]resolvedDuoReviewExpert
	expert1, err := r.resolveDuoReviewExpert(p, NodeExpert1Role, duo.Expert1)
	if err != nil {
		return experts, err
	}
	expert2, err := r.resolveDuoReviewExpert(p, NodeExpert2Role, duo.Expert2)
	if err != nil {
		return experts, err
	}
	experts[0], experts[1] = expert1, expert2
	return experts, nil
}

func (r *WorkerRunner) prepareDuoReviewWorkspaces(
	ctx context.Context,
	p duoReviewArbitrationParams,
	experts [2]resolvedDuoReviewExpert,
) (map[string]*hostQCWorkspace, *containerQCWorkspace, error) {
	hostQC := map[string]*hostQCWorkspace{}
	if sandboxspec.HostRuntime == p.QCSandbox.Runtime {
		for _, resolved := range experts {
			clone, err := r.prepareHostQCWorkspace(ctx, p.ExecRoot, resolved.Role, p.WorkspaceDir, hostQCStateDirs{
				ArtifactsDir: p.ArtifactsDir,
				ImportsDir:   p.ImportsDir,
			}, p.Round)
			if err != nil {
				return nil, nil, fmt.Errorf("worker runner: prepare %s read-only workspace: %w", resolved.Role, err)
			}
			hostQC[resolved.Role] = clone
		}
		return hostQC, nil, nil
	}
	containerQC, err := captureContainerQCGuard(p.NodeContainer, p.WorkspaceDir, hostQCStateDirs{
		ArtifactsDir: p.ArtifactsDir,
		ImportsDir:   p.ImportsDir,
		QCReprosDir:  p.QCReprosDir,
	}, p.Round, qcWorkspaceRestorerFor(r.deps.GitAdapter))
	if err != nil {
		return nil, nil, err
	}
	if strictErr := containerQC.captureStrictWorkspace(); strictErr != nil {
		return nil, nil, strictErr
	}
	return hostQC, containerQC, nil
}

func duoReviewBlockingIssues(ledger *session.QCLedger) []session.QCIssue {
	if ledger == nil {
		return nil
	}
	return ledger.OpenBlockerIssuesSnapshot()
}

func (r *WorkerRunner) runDuoReviewExperts(
	ctx context.Context,
	p duoReviewArbitrationParams,
	experts [2]resolvedDuoReviewExpert,
	hostQC map[string]*hostQCWorkspace,
	containerQC *containerQCWorkspace,
) ([2]session.ArbitratorOpinion, error) {
	gatekeeperSummary := formatGatekeeperPassSummary(p.GatekeeperResults)
	issues := duoReviewBlockingIssues(p.Ledger)

	reprosGuard, reprosGuardErr := captureQCReprosGuard(p.QCReprosDir, "duo_review experts")
	if reprosGuardErr != nil {
		return [2]session.ArbitratorOpinion{}, reprosGuardErr
	}

	group, groupCtx := errgroup.WithContext(ctx)
	// Indexed slots keep the concurrent writes race-free without a mutex: each goroutine owns
	// exactly one index and the slice is read only after Wait returns.
	var opinions [2]session.ArbitratorOpinion
	for i, resolved := range experts {
		i, resolved := i, resolved
		group.Go(func() error {
			var workDir string
			if clone := hostQC[resolved.Role]; clone != nil {
				workDir = clone.WorkspaceDir
			}
			opinion, runErr := r.runDuoReviewExpert(groupCtx, p, resolved, workDir, gatekeeperSummary, issues)
			if runErr != nil {
				return fmt.Errorf("%s: %w", resolved.Role, runErr)
			}
			opinions[i] = opinion
			return nil
		})
	}
	waitErr := group.Wait()

	// Exactly once, after both experts are done: reap orphans and verify the shared workspace.
	if p.NodeContainer != nil {
		r.reapNodeContainerProcesses(p.Req)
	}
	if tamperErr := containerQC.verifyStrict(); tamperErr != nil {
		return opinions, fmt.Errorf("worker runner: duo_review expert isolation violation: %w", tamperErr)
	}
	roles := make([]string, 0, len(hostQC))
	for role := range hostQC {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	for _, role := range roles {
		clone := hostQC[role]
		if clone == nil {
			continue
		}
		if tamperErr := clone.verifyIsolation(); tamperErr != nil {
			return opinions, fmt.Errorf("worker runner: %s isolation violation: %w", role, tamperErr)
		}
	}
	if tamperErr := reprosGuard.verify(); tamperErr != nil {
		return opinions, fmt.Errorf("worker runner: duo_review expert isolation violation: %w", tamperErr)
	}
	return opinions, waitErr
}

func buildArbitrationDecisionPayload(
	p duoReviewArbitrationParams,
	outcome session.DuoReviewOutcome,
	opinions [2]session.ArbitratorOpinion,
) *ArbitrationDecisionPayload {
	payload := &ArbitrationDecisionPayload{
		TriggerRound:      p.Round,
		RouteReason:       outcome.Reason,
		SplitReason:       outcome.SplitReason,
		IsOverrideConfirm: outcome.Action == session.ArbitrationActionConfirmOverrideHuman,
		FailedCriteria:    unionFailedCriteria(opinions[0], opinions[1]),
		QCSummary:         p.QCSummary,
		ResultJSON:        append(json.RawMessage(nil), p.ResultJSON...),
	}
	for i, role := range []string{NodeExpert1Role, NodeExpert2Role} {
		op := opinions[i]
		op.ExpertRole = role
		if i == 0 {
			payload.Expert1 = &op
		} else {
			payload.Expert2 = &op
		}
	}
	return payload
}

func (r *WorkerRunner) captureDuoReviewDiff(ctx context.Context, p duoReviewArbitrationParams, result *duoReviewArbitrationResult) error {
	diff, headSHA, trimmed, err := r.captureWorkspaceDiff(ctx, p.WorkspaceDir, p.BaseSHA, arbitrationDiffLimitBytes)
	if err != nil {
		return fmt.Errorf("worker runner: capture duo_review workspace diff: %w", err)
	}
	result.BaseSHA = p.BaseSHA
	result.HeadSHA = headSHA
	result.Diff = diff
	result.DiffTrim = trimmed
	return nil
}

// runDuoReviewExpert opens one role-scoped read-only session and drives it to an accepted opinion.
func (r *WorkerRunner) runDuoReviewExpert(ctx context.Context, p duoReviewArbitrationParams, expert resolvedDuoReviewExpert, hostWorkspaceDir, gatekeeperSummary string, issues []session.QCIssue) (session.ArbitratorOpinion, error) {
	isHost := sandboxspec.HostRuntime == p.QCSandbox.Runtime
	workspaceDir := hostWorkspaceDir
	if workspaceDir == "" {
		workspaceDir = p.WorkspaceDir
	}
	expert, err := prepareDuoExpertSkills(p, expert, isHost, workspaceDir)
	if err != nil {
		return session.ArbitratorOpinion{}, err
	}
	matProvider, matHarnessEnv, harnessOpts, err := materializeDuoExpertRuntime(p, expert)
	if err != nil {
		return session.ArbitratorOpinion{}, err
	}
	layout := duoExpertMountLayout(p, expert, workspaceDir)

	sink, _ := newRoundPluginLogSink(p.Req, expert.Role, p.Round)
	defer func() { _ = sink.Close() }()

	handle, err := r.sessionLauncher().Launch(ctx, SessionLaunchRequest{
		Phase:         expert.Role,
		NodeContainer: p.NodeContainer,
		Sandbox:       p.QCSandbox,
		Harness:       expert.Harness,
		MountLayout:   layout,
		GoTools:       expert.GoTools,
		Platform:      p.Platform,
		ResolveOpts:   p.Req.PluginResolveOpts,
		PluginLogger:  sink.Logger(),
		PluginStderr:  sink.StderrWriter(),
	})
	if err != nil {
		return session.ArbitratorOpinion{}, err
	}
	// The handle is closed on every path, but the shared container is reaped only after both
	// experts finish, outside errgroup.Wait.
	defer func() { _ = handle.Close() }()

	toolExec, err := r.buildDuoExpertToolExecutor(ctx, p, expert, handle, workspaceDir, isHost)
	if err != nil {
		return session.ArbitratorOpinion{}, err
	}
	workingDir, sessionStoreDir := duoExpertWorkingDirs(expert, workspaceDir, isHost)
	prompt := session.FormatArbitratorExpertPrompt(session.ArbitratorExpertPromptInput{
		ExpertRole:        expert.Role,
		Round:             p.Round,
		SpecPrompt:        firstNonBlank(p.Req.QCPrompt, resolveOptionalStringOrCty(p.Req.Prompt, p.Req.Worker.Prompt)),
		Criteria:          p.Criteria,
		GatekeeperSummary: gatekeeperSummary,
		QCIssues:          issues,
	})
	baseSession := duoExpertBaseSession(p, expert, workspaceDir, isHost, workingDir, sessionStoreDir, matProvider, matHarnessEnv, harnessOpts)
	result, err := session.RunArbitratorPhase(ctx, session.ArbitratorSessionConfig{
		Opener:                handle.Opener(),
		BaseSession:           baseSession,
		Prompt:                prompt,
		Criteria:              p.Criteria,
		ExpertRole:            expert.Role,
		ToolExecutor:          toolExec,
		ToolBindings:          expert.Bindings,
		MaxProtocolAttempts:   p.Req.Worker.MaxProtocolAttempts,
		ToolCallQuota:         expert.Config.ToolCallQuota,
		RetryPolicy:           expert.Retry,
		StallTimeout:          p.Req.StallTimeout,
		WatchdogCheckInterval: p.Req.WatchdogCheckInterval,
		OnEvent:               p.Req.OnEvent,
		SessionRole:           expert.Role,
		Round:                 p.Round,
		Model:                 expert.Model,
		Sleep:                 p.Req.Sleep,
		Jitter:                p.Req.Jitter,
		Hooks:                 qcControlHooks{cp: r.deps.ControlPlane},
	})
	if err != nil {
		return session.ArbitratorOpinion{}, err
	}
	return result.Opinion, nil
}

func prepareDuoExpertSkills(
	p duoReviewArbitrationParams,
	expert resolvedDuoReviewExpert,
	isHost bool,
	workspaceDir string,
) (resolvedDuoReviewExpert, error) {
	containerSkillsRoot := ""
	if !isHost {
		containerSkillsRoot = dirJoin(sandboxruntime.ContainerROSkillsDir, expert.Role)
	}
	skills, err := prepareSessionSkills(sessionSkillsInput{
		SkillDirectories:    expert.Config.SkillDirectories,
		Skills:              expert.Config.Skills,
		DisabledSkills:      expert.Config.DisabledSkills,
		BundleDir:           p.Req.BundleDir,
		WorkspaceDir:        workspaceDir,
		ImportsDir:          p.ImportsDir,
		SandboxMounts:       p.QCSandbox.Mounts,
		StageRootDir:        expert.Paths.SkillsDir,
		ContainerSkillsRoot: containerSkillsRoot,
		HostMode:            isHost,
	})
	if err != nil {
		return expert, err
	}
	expert.Skills = skills
	return expert, nil
}

func materializeDuoExpertRuntime(
	p duoReviewArbitrationParams,
	expert resolvedDuoReviewExpert,
) (*harnessruntime.ProviderConfig, map[string]string, []byte, error) {
	var matProvider *harnessruntime.ProviderConfig
	if expert.HasProvider {
		mat, err := materializeHarnessProviderConfig(expert.Provider, expert.Model, effectiveModelID(expert.Model, expert.Profile), p.LookupEnv)
		if err != nil {
			return nil, nil, nil, err
		}
		matProvider = &mat
	}
	matHarnessEnv, err := harnessruntime.MaterializeHarnessEnv(expert.Harness.EnvRefs, p.LookupEnv)
	if err != nil {
		return nil, nil, nil, err
	}
	harnessOpts, err := internalharness.MarshalHarnessOptions(expert.Harness.Options)
	if err != nil {
		return nil, nil, nil, err
	}
	return matProvider, matHarnessEnv, harnessOpts, nil
}

func duoExpertMountLayout(p duoReviewArbitrationParams, expert resolvedDuoReviewExpert, workspaceDir string) sandboxruntime.SessionMountLayout {
	return sandboxruntime.SessionMountLayout{
		Brand:                brand.DefaultSofa(),
		Sandbox:              p.QCSandbox,
		HostOS:               p.HostOS,
		ContainerRoot:        brand.DefaultSofa().ContainerRootDir,
		ForAgentSession:      true,
		Entrypoint:           "/.sofa/harness/sofa-harness-" + expert.Harness.Name,
		WorkingDir:           ".",
		HostWorkspaceDir:     workspaceDir,
		ReadOnlyWorkspace:    true,
		BundleDir:            p.Req.BundleDir,
		SkillsDir:            expert.Skills.HostSkillsDir,
		ImportsDir:           p.ImportsDir,
		ArtifactsDir:         p.ArtifactsDir,
		ReadOnlyArtifacts:    true,
		ToolsDir:             expert.Paths.ToolsDir,
		SessionStoreDir:      expert.Paths.StoreDir,
		ToolIPCDir:           expert.Paths.ToolIPCDir,
		ExtraMounts:          qcReprosExtraMountsFor(p.QCReprosDir, true, p.DualRoot),
		NestingStorageVolume: "",
		AllocatedDevices:     p.Req.AllocatedDevices,
	}
}

func (r *WorkerRunner) buildDuoExpertToolExecutor(
	ctx context.Context,
	p duoReviewArbitrationParams,
	expert resolvedDuoReviewExpert,
	handle SessionHandle,
	workspaceDir string,
	isHost bool,
) (*toolruntime.Executor, error) {
	if len(expert.Bindings) == 0 {
		return nil, nil
	}
	if err := toolruntime.ScrubToolIPCDir(expert.Paths.ToolIPCDir, isHost); err != nil {
		return nil, err
	}
	containerIPCDir := ""
	switch {
	case isHost:
		containerIPCDir = ""
	default:
		containerIPCDir = dirJoin(sandboxruntime.ContainerRWToolIPCDir, expert.Role)
	}
	return toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:            ctyvalidator.New(),
		WorkspaceDir:         workspaceDir,
		ImportsDir:           p.ImportsDir,
		BundleDir:            p.Req.BundleDir,
		ContainerBundleRoot:  sandboxruntime.ContainerROBundleDir,
		ContainerImportsRoot: sandboxruntime.ContainerROImportsDir,
		Exec:                 r.toolExecForContainer(handle.ContainerID(), p.Req.AllocatedDevices),
		LookupEnv:            p.LookupEnv,
		HostMode:             isHost,
		HostToolsDir:         expert.Paths.ToolsDir,
		ContainerToolsDir:    dirJoin(sandboxruntime.ContainerROToolsDir, expert.Role),
		SkillDirs:            absoluteSkillDirs(expert.Skills.SkillDirectories),
		HostToolIPCDir:       expert.Paths.ToolIPCDir,
		ContainerToolIPCDir:  containerIPCDir,
		Redactor:             SecretRedactorFromContext(ctx),
	}), nil
}

func duoExpertWorkingDirs(expert resolvedDuoReviewExpert, workspaceDir string, isHost bool) (string, string) {
	workingDir := sandboxruntime.DefaultContainerWorkingDir
	sessionStoreDir := dirJoin(sandboxruntime.ContainerRWSessionStoreDir, expert.Role)
	if isHost {
		workingDir = workspaceDir
		sessionStoreDir = expert.Paths.StoreDir
	}
	return workingDir, sessionStoreDir
}

func duoExpertBaseSession(
	p duoReviewArbitrationParams,
	expert resolvedDuoReviewExpert,
	workspaceDir string,
	isHost bool,
	workingDir, sessionStoreDir string,
	matProvider *harnessruntime.ProviderConfig,
	matHarnessEnv map[string]string,
	harnessOpts []byte,
) harnessruntime.SessionConfig {
	return harnessruntime.SessionConfig{
		Model:                 expert.Model,
		Profile:               expert.Profile,
		ReasoningEffort:       expert.ReasoningEffort,
		SystemPrompt:          buildDuoReviewExpertSystemPrompt(expert.Role, workspaceDir, expert, isHost),
		WorkingDirectory:      workingDir,
		SessionStoreDirectory: sessionStoreDir,
		PermissionMode:        expert.Permission,
		Provider:              matProvider,
		HarnessEnv:            withQCReprosEnv(matHarnessEnv, qcReprosPromptRootFor(p.QCSandbox.Runtime, p.QCReprosDir, p.DualRoot)),
		HarnessOptionsJSON:    harnessOpts,
		AvailableTools:        toToolFilter(expert.Config.AllowedTools),
		ExcludedTools:         toToolFilter(expert.Config.DisallowedTools),
		SkillDirectories:      expert.Skills.SkillDirectories,
		Skills:                expert.Skills.Skills,
		DisabledSkills:        expert.Skills.DisabledSkills,
	}
}
func (r *WorkerRunner) resolveDuoReviewExpert(p duoReviewArbitrationParams, role string, raw arbitratorspec.ExpertConfig) (resolvedDuoReviewExpert, error) {
	expert := resolvedDuoReviewExpert{
		Role:            role,
		Config:          raw.Clone(),
		Model:           strings.TrimSpace(raw.Model),
		Profile:         strings.TrimSpace(raw.Profile),
		ReasoningEffort: strings.TrimSpace(raw.ReasoningEffort),
		Permission:      strings.TrimSpace(raw.Permission),
		Paths:           p.expertPathsFor(role),
	}
	if expert.Model == "" {
		expert.Model = p.Req.Worker.Model
	}
	if expert.Profile == "" {
		expert.Profile = p.Req.Worker.Profile
	}
	if expert.ReasoningEffort == "" {
		expert.ReasoningEffort = p.Req.Worker.ReasoningEffort
	}
	if expert.Permission == "" {
		expert.Permission = effectivePermission(p.Req.Worker.Permission)
	}
	harnessRef := raw.Harness
	if extractBlockAddress(harnessRef) == "" {
		name := strings.TrimSpace(raw.HarnessName)
		if name == "" {
			return expert, fmt.Errorf("worker runner: %s harness is required", role)
		}
		harnessRef = cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal(name)})
	}
	harness, err := lookupHarness(p.Req.Harnesses, harnessRef, role+" harness")
	if err != nil {
		return expert, err
	}
	expert.Harness = harness

	expert.Provider = p.WorkProvider
	expert.HasProvider = p.HasWorkProvider
	if raw.ModelProviderSet {
		expert.Provider, expert.HasProvider, err = lookupOptionalProvider(p.Req.ModelProviders, raw.ModelProvider, role+" model_provider")
		if err != nil {
			return expert, err
		}
	} else if extractBlockAddress(raw.ModelProvider) != "" {
		expert.Provider, expert.HasProvider, err = lookupOptionalProvider(p.Req.ModelProviders, raw.ModelProvider, role+" model_provider")
		if err != nil {
			return expert, err
		}
	}
	expert.Retry, err = computeRetryPolicy(expert.HasProvider, expert.Provider, p.Req.Worker.Retry, &expert.Config.Retry)
	if err != nil {
		return expert, err
	}
	expert.Bindings, expert.GoTools, err = resolveToolBindings(raw.ToolIDs, "", nil, p.Req.Tools, p.Req.ToolEnvs)
	if err != nil {
		return expert, err
	}
	return expert, nil
}

func buildDuoReviewExpertSystemPrompt(role, workspaceDir string, expert resolvedDuoReviewExpert, host bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are %s, an independent read-only arbitration expert.\n\n", role)
	b.WriteString("Audit the disputed QC verdict against the specification and criteria. You must never modify the workspace, artifacts, imports, or Git state. Read-only commands such as git diff, git log, and grep are allowed.\n\n")
	b.WriteString("## Read-Only Audit Environment\n\n")
	if host {
		fmt.Fprintf(&b, "- Working directory: %s\n", workspaceDir)
	} else {
		fmt.Fprintf(&b, "- Working directory: %s\n", sandboxruntime.DefaultContainerWorkingDir)
	}
	fmt.Fprintf(&b, "- Harness: %s\n", expert.Harness.Name)
	b.WriteString("- The workspace is a disposable read-only snapshot; any write fails the node.\n")
	b.WriteString("- Finish by calling sofa_arbitrator_submit_opinion with your verdict, summary and required evidence.\n")
	return b.String()
}

func formatGatekeeperPassSummary(results []GatekeeperRunResult) string {
	if len(results) == 0 {
		return ""
	}
	var b strings.Builder
	for _, result := range results {
		name := strings.TrimSpace(result.Name)
		if name == "" {
			name = "gatekeeper"
		}
		fmt.Fprintf(&b, "### %s (exit %d)\n\n", name, result.ExitCode)
		if tail := strings.TrimSpace(result.OutputTail); tail != "" {
			b.WriteString("```text\n")
			b.WriteString(tail)
			if !strings.HasSuffix(tail, "\n") {
				b.WriteString("\n")
			}
			b.WriteString("```\n\n")
		}
	}
	return strings.TrimSpace(b.String())
}

func unionFailedCriteria(opinions ...session.ArbitratorOpinion) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, opinion := range opinions {
		for _, criterion := range opinion.FailedCriteria {
			criterion = strings.TrimSpace(criterion)
			if criterion == "" {
				continue
			}
			if _, ok := seen[criterion]; ok {
				continue
			}
			seen[criterion] = struct{}{}
			out = append(out, criterion)
		}
	}
	sortStrings(out)
	return out
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

// workspaceGitDiffRunner is overridable so Tier 1 tests can drive the 64 KiB cap without a real
// repository. Production always shells out to Git with a validated base/head pair.
var workspaceGitDiffRunner = runWorkspaceGitDiff

func runWorkspaceGitDiff(ctx context.Context, workspaceDir, baseSHA, headSHA string, limit int) (string, bool, error) {
	diffCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(diffCtx, "git", "-C", workspaceDir, "-c", "core.quotepath=false", "diff", "--no-color", "--no-ext-diff", baseSHA, headSHA, "--") //nolint:gosec // G204: vetted git subprocess with validated SHA arguments
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", false, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", false, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(stdout, int64(limit+1)))
	if len(raw) > limit || readErr != nil {
		_ = stdout.Close()
		cancel()
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return "", false, readErr
	}
	if waitErr != nil && len(raw) <= limit {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = waitErr.Error()
		}
		return "", false, fmt.Errorf("git diff: %s", msg)
	}
	if len(raw) > limit {
		clean := strings.ToValidUTF8(string(raw[:limit+1]), "\uFFFD")
		if len(clean) <= limit {
			missing := limit + 1 - len(clean)
			clean += strings.Repeat("\uFFFD", (missing+2)/3)
		}
		return clean, true, nil
	}
	return strings.ToValidUTF8(string(raw), "\uFFFD"), false, nil
}

// captureWorkspaceDiff validates the SHA pair, resolves HEAD when needed and returns at most
// limit+1 bytes so the prompt formatter can report an accurate "truncated at N of M" footer.
func (r *WorkerRunner) captureWorkspaceDiff(ctx context.Context, workspaceDir, baseSHA string, limit int) (string, string, bool, error) {
	if limit <= 0 {
		limit = arbitrationDiffLimitBytes
	}
	workspaceDir = strings.TrimSpace(workspaceDir)
	baseSHA = strings.TrimSpace(baseSHA)
	if workspaceDir == "" || !git.IsValidCommitSHA(baseSHA) {
		return "", "", false, nil
	}
	headSHA, err := r.deps.GitAdapter.HeadSHA(ctx, workspaceDir)
	if err != nil {
		return "", "", false, fmt.Errorf("read workspace head for fresh QC diff: %w", err)
	}
	headSHA = strings.TrimSpace(headSHA)
	if !git.IsValidCommitSHA(headSHA) {
		return "", headSHA, false, nil
	}
	diff, truncated, err := workspaceGitDiffRunner(ctx, workspaceDir, baseSHA, headSHA, limit)
	if err != nil {
		// The diff is supporting evidence, not a gate: a workspace whose Git metadata is not
		// readable by the host still gets a fresh audit, and the prompt tells the model to run
		// `git diff BaseSHA..HEAD` itself.
		return "", headSHA, false, nil //nolint:nilerr // diff is supporting evidence; unreadable Git degrades to a prompt-only audit
	}
	return diff, headSHA, truncated, nil
}

// arbitrationResumeDecision renders the authoritative human decision line for both post-arbitration
// prompts. It never derives anything from the QC ledger: the human ruling is the only new input.
func arbitrationResumeDecision(d *ArbitrationResumeDirective) string {
	if d == nil {
		return ""
	}
	switch d.Action {
	case ArbitrationDirectiveAdoptExpert1:
		return "The human operator adopted the expert1 remediation plan."
	case ArbitrationDirectiveAdoptExpert2:
		return "The human operator adopted the expert2 remediation plan."
	case ArbitrationDirectiveClarifyAndRework:
		return "The human operator provided a clarification and requested a rework."
	default:
		return ""
	}
}

// arbitrationSelectedRole reports which expert the human adopted, if any.
func arbitrationSelectedRole(d *ArbitrationResumeDirective) string {
	if d == nil {
		return ""
	}
	switch d.Action {
	case ArbitrationDirectiveAdoptExpert1:
		return "expert1"
	case ArbitrationDirectiveAdoptExpert2:
		return "expert2"
	default:
		return ""
	}
}

// arbitrationFreshQCHumanNotice returns the (decision, plan) pair injected into the stateless fresh
// QC notice so the auditor judges the work against the human-approved plan instead of its own.
func arbitrationFreshQCHumanNotice(d *ArbitrationResumeDirective) (string, string) {
	decision := arbitrationResumeDecision(d)
	if decision == "" {
		return "", ""
	}
	return decision, d.Plan()
}

// formatArbitrationResumeWorkPromptWithReprosRoot builds the e3 Work prompt for an arbitration
// resume. The unmet criteria come from the persisted ledger (RepairHint included in the issue
// struct but physically dropped by the formatter), and the adopted plan is rendered as the winning
// expert plan.
func formatArbitrationResumeWorkPromptWithReprosRoot(
	req NodeExecutionRequest,
	criteria map[string]string,
	ledger *session.QCLedger,
	directive *ArbitrationResumeDirective,
	qcReprosRoot string,
) string {
	if directive == nil {
		return ""
	}
	var expert1, expert2 *session.ArbitratorOpinion
	plan := directive.Plan()
	switch arbitrationSelectedRole(directive) {
	case "expert1":
		expert1 = &session.ArbitratorOpinion{
			ExpertRole:      "expert1",
			Verdict:         session.ArbitratorVerdictUpholdQC,
			RemediationPlan: plan,
			Summary:         "Remediation plan adopted by the human operator.",
		}
	case "expert2":
		expert2 = &session.ArbitratorOpinion{
			ExpertRole:      "expert2",
			Verdict:         session.ArbitratorVerdictUpholdQC,
			RemediationPlan: plan,
			Summary:         "Remediation plan adopted by the human operator.",
		}
	}
	var unmet []session.QCIssue
	if ledger != nil {
		unmet = ledger.OpenBlockerIssuesSnapshot()
	}
	decision := arbitrationResumeDecision(directive)
	clarification := ""
	if directive.Action == ArbitrationDirectiveClarifyAndRework {
		clarification = plan
	}
	return appendQCListIssuesRecoveryHint(session.FormatArbitrationReworkPrompt(session.ArbitrationReworkPromptInput{
		SpecPrompt:         req.QCPrompt,
		Criteria:           criteria,
		UnmetIssues:        unmet,
		Expert1:            expert1,
		Expert2:            expert2,
		HumanDecision:      decision,
		HumanClarification: clarification,
		QCReprosRoot:       qcReprosRoot,
	}))
}

// verifyApproveE2Checkpoint locates the exact record the card fingerprinted and enforces the
// base/final/remote-branch/artifact invariants before any workspace or artifact mutation. It never
// falls back to another Seq.
func (r *WorkerRunner) verifyApproveE2Checkpoint(ctx context.Context, req NodeExecutionRequest, directive *ArbitrationResumeDirective) (checkpoint.CheckpointRecord, error) {
	records, err := r.deps.ControlPlane.ListCheckpoints(ctx)
	if err != nil {
		return checkpoint.CheckpointRecord{}, fmt.Errorf("worker runner: list checkpoints for approve_e2: %w", err)
	}
	var rec checkpoint.CheckpointRecord
	found := false
	for _, candidate := range records {
		if candidate.Seq == directive.CheckpointSeq {
			rec = candidate
			found = true
			break
		}
	}
	if !found {
		return checkpoint.CheckpointRecord{}, fmt.Errorf("worker runner: approve_e2 checkpoint seq %d is missing", directive.CheckpointSeq)
	}
	if rec.Status != checkpoint.StatusComplete {
		return checkpoint.CheckpointRecord{}, fmt.Errorf("worker runner: approve_e2 checkpoint seq %d is %s, not %s", rec.Seq, rec.Status, checkpoint.StatusComplete)
	}

	recBaseSHA := strings.TrimSpace(rec.BaseSHA)
	currentBaseSHA := strings.TrimSpace(req.BaseSHA)
	if currentBaseSHA == "" {
		currentBaseSHA = recBaseSHA
	}
	// A node that started from a deterministic migration binds the checkpoint branch with R1 as its
	// pinned base, so the approved pause checkpoint legitimately records R1 instead of the clean M1
	// dispatch base. Similarly, a resumed checkpoint whose BaseSHA was pinned to an earlier pause
	// checkpoint SHA is valid when the checkpoint branch still descends from currentBaseSHA.
	if recBaseSHA != currentBaseSHA &&
		!r.migrationStartMatchesApproveE2Base(ctx, req, recBaseSHA) &&
		!r.approveE2BranchContainsCurrentBase(ctx, req, rec, currentBaseSHA) {
		return checkpoint.CheckpointRecord{}, fmt.Errorf("worker runner: approve_e2 checkpoint seq %d base_sha %q does not match current base %q",
			rec.Seq, rec.BaseSHA, currentBaseSHA)
	}
	if rec.FinalSHA != directive.FinalSHA {
		return checkpoint.CheckpointRecord{}, fmt.Errorf("worker runner: approve_e2 checkpoint seq %d final_sha %q does not match fingerprint %q",
			rec.Seq, rec.FinalSHA, directive.FinalSHA)
	}

	if !directive.HasArtifacts {
		if rec.ArtifactsSnapshot != nil {
			return checkpoint.CheckpointRecord{}, fmt.Errorf("worker runner: approve_e2 checkpoint seq %d unexpectedly carries an artifacts snapshot", rec.Seq)
		}
	} else {
		if rec.ArtifactsSnapshot == nil {
			return checkpoint.CheckpointRecord{}, fmt.Errorf("worker runner: approve_e2 checkpoint seq %d is missing its artifacts snapshot", rec.Seq)
		}
		if rec.ArtifactsSnapshot.SHA256 != directive.ArtifactsSHA256 {
			return checkpoint.CheckpointRecord{}, fmt.Errorf("worker runner: approve_e2 checkpoint seq %d artifacts_sha256 %q does not match fingerprint %q",
				rec.Seq, rec.ArtifactsSnapshot.SHA256, directive.ArtifactsSHA256)
		}
	}

	_, contains, err := r.deps.GitAdapter.BranchContainsSHA(ctx, req.RepoURL, rec.Branch, rec.FinalSHA, req.Auth)
	if err != nil {
		return checkpoint.CheckpointRecord{}, fmt.Errorf("worker runner: verify approve_e2 remote branch %q: %w", rec.Branch, err)
	}
	if !contains {
		return checkpoint.CheckpointRecord{}, fmt.Errorf("worker runner: approve_e2 remote branch %q does not contain final SHA %s", rec.Branch, rec.FinalSHA)
	}
	return rec, nil
}

// migrationStartMatchesApproveE2Base reports whether recBaseSHA is the epoch's atomically bound
// migration start, which is the checkpoint branch's pinned base for a migrated execution.
func (r *WorkerRunner) migrationStartMatchesApproveE2Base(ctx context.Context, req NodeExecutionRequest, recBaseSHA string) bool {
	if strings.TrimSpace(recBaseSHA) == "" {
		return false
	}
	binder, ok := r.deps.ControlPlane.(MigrationStartBinder)
	if !ok {
		return false
	}
	bound, has, err := binder.GetMigrationStart(ctx, req.Epoch)
	if err != nil || !has {
		return false
	}
	return bound == recBaseSHA
}

// approveE2BranchContainsCurrentBase reports whether rec's remote checkpoint branch still descends
// from currentBaseSHA (for example, when rec was written after a cooperative pause/resume attempt
// that pinned the checkpoint branch at the resumed commit SHA rather than the node's original base).
func (r *WorkerRunner) approveE2BranchContainsCurrentBase(ctx context.Context, req NodeExecutionRequest, rec checkpoint.CheckpointRecord, currentBaseSHA string) bool {
	if r == nil || r.deps.GitAdapter == nil || !git.IsValidCommitSHA(currentBaseSHA) || strings.TrimSpace(rec.Branch) == "" {
		return false
	}
	_, contains, err := r.deps.GitAdapter.BranchContainsSHA(ctx, req.RepoURL, rec.Branch, currentBaseSHA, req.Auth)
	return err == nil && contains
}

// publishApprovedE2 is the approve_e2 fast path: the human approved the frozen e2 tree verbatim, so
// the restored workspace is checkpointed, its artifacts are published and the work_branch is pushed
// without creating a nesting workspace, staging imports, starting a container or running a session.
func (r *WorkerRunner) publishApprovedE2(
	ctx context.Context,
	req NodeExecutionRequest,
	ckptMgr *checkpoint.Manager,
	artSvc *artifact.Service,
	basedSource, baseSHA string,
	restoredCheckpointSeq uint64,
	workspaceDir, artifactsDir, artifactsRoot string,
	artifactDecls []workerspec.Artifact,
	resultJSON json.RawMessage,
) (NodeOutcome, error) {
	finalDiary := scrubDiaryInput(SecretRedactorFromContext(ctx), effectiveCheckpointDiary(nil, "verified worker completion", "publish work branch"))
	finalRec, err := ckptMgr.SaveCheckpoint(ctx, req.Epoch, workspaceDir, artifactsDir, req.Worker.WritablePaths, finalDiary)
	if err != nil {
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	if finalRec.Seq <= restoredCheckpointSeq {
		err := fmt.Errorf(
			"worker runner: approve_e2 final checkpoint seq %d did not advance past the restored seq %d",
			finalRec.Seq, restoredCheckpointSeq,
		)
		return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}

	var publishedArts []artifact.PublishedArtifact
	if len(artifactDecls) > 0 {
		validDecls, issues, valErr := artifact.ValidateWithOptions(artifactsDir, artifactDecls, artifact.ValidationOptions{ArtifactsRoot: artifactsRoot})
		if valErr != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: valErr.Error()}, valErr
		}
		if len(issues) > 0 {
			return NodeOutcome{Status: StatusFailed, FailureReason: formatArtifactIssuesPromptWithRoot(issues, artifactsRoot)}, nil
		}
		sort.Slice(validDecls, func(i, j int) bool { return validDecls[i].Name < validDecls[j].Name })
		publishedArts, err = artSvc.Publish(ctx, req.RunID, artifactsDir, validDecls)
		if err != nil {
			return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
		}
	}
	return r.publishWorkBranch(
		ctx, req, basedSource, baseSHA, workspaceDir,
		finalRec.FinalSHA, publishedArts, resultJSON,
	)
}
