package runner

import (
	"context"
	"encoding/json"
	"fmt"
	ctyvalidator "github.com/lonegunmanb/sofa/internal/tool/ctyvalidator"
	"path/filepath"
	"strings"

	internalharness "github.com/lonegunmanb/sofa/internal/harness"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/brand"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

func (s *runState) buildWorkTurn() (*workAttemptParams, error) {
	if len(s.req.Worker.EphemeralWritablePaths) > 0 {
		if err := validateSofaEphemeralRoots(s.workWorkspaceDir, s.req.Worker.EphemeralWritablePaths); err != nil {
			return nil, err
		}
	}
	effectiveSysPrompt, turnPrompt := s.workTurnPrompts()
	stageRoot, containerRoot := s.workSkillsRoots()
	skills, err := prepareSessionSkills(sessionSkillsInput{
		SkillDirectories:    s.req.Worker.SkillDirectories,
		Skills:              s.req.Worker.Skills,
		DisabledSkills:      s.req.Worker.DisabledSkills,
		BundleDir:           s.req.BundleDir,
		WorkspaceDir:        s.workWorkspaceDir,
		ImportsDir:          s.roots.importsDir,
		SandboxMounts:       s.cfg.workSandbox.Mounts,
		StageRootDir:        stageRoot,
		ContainerSkillsRoot: containerRoot,
		HostMode:            sandboxspec.HostRuntime == s.cfg.workSandbox.Runtime,
	})
	if err != nil {
		return nil, err
	}
	layout := s.workMountLayout(skills)
	base := s.workBaseSession(effectiveSysPrompt, skills)
	s.lastWorkBase = base
	params := s.workAttemptParams(turnPrompt, layout, base, skills)
	params.Req.BaseSHA = s.baseSHA
	return &params, nil
}

func (s *runState) workTurnPrompts() (string, string) {
	effectiveSysPrompt := s.cfg.systemPrompt
	var turnPrompt string
	switch {
	case s.lastWorkSessionID != "":
		turnPrompt = s.reworkPrompt
	default:
		turnPrompt = appendPromptSection(appendPromptSection(appendPromptSection(s.cfg.initialPrompt, s.currentRecoveredQCPrompt()), s.diaryContext), s.migrationContext)
	}
	effectiveSysPrompt = composeWorkSystemPrompt(effectiveSysPrompt, "", buildWorkRuntimeContractPrompt(workRuntimeContractInput{
		SandboxRuntime:   s.cfg.workSandbox.Runtime,
		WorkingDir:       s.workWorkspaceDir,
		WritablePaths:    s.req.Worker.WritablePaths,
		Artifacts:        s.req.Worker.Artifacts,
		Imports:          mergeImportArtifacts(s.req.Worker.Imports, s.req.Imports),
		TerminateTool:    terminateToolName(s.workBindings),
		Fallbacks:        s.req.Worker.Fallbacks,
		ContainerNesting: s.cfg.workSandbox.ContainerNesting,
		QCLedger:         s.qcLedger,
		QCReprosDir:      s.roots.qcReprosDir,
		DualRoot:         s.usesDualRootNodeContainer(),
	}))
	return effectiveSysPrompt, turnPrompt
}

func (s *runState) workSkillsRoots() (string, string) {
	stageRoot := filepath.Join(s.roots.execRoot, fmt.Sprintf("work-skills-r%d", s.workAttempt))
	containerRoot := ""
	if s.nodeContainer != nil {
		stageRoot = s.roots.workSkillsRoot
		containerRoot = dirJoin(sandboxruntime.ContainerROSkillsDir, NodeWorkRole)
	}
	return stageRoot, containerRoot
}

func (s *runState) workMountLayout(skills preparedSessionSkills) sandboxruntime.SessionMountLayout {
	return sandboxruntime.SessionMountLayout{
		Brand:                  brand.DefaultSofa(),
		Sandbox:                s.cfg.workSandbox,
		HostOS:                 s.cfg.hostOS,
		ContainerRoot:          brand.DefaultSofa().ContainerRootDir,
		ForAgentSession:        true,
		Entrypoint:             "/.sofa/harness/sofa-harness-" + s.cfg.workHarness.Name,
		WorkingDir:             ".",
		HostWorkspaceDir:       s.workWorkspaceDir,
		ReadOnlyWorkspace:      false,
		WritablePaths:          append([]string(nil), s.req.Worker.WritablePaths...),
		EphemeralWritablePaths: append([]string(nil), s.req.Worker.EphemeralWritablePaths...),
		BundleDir:              s.req.BundleDir,
		SkillsDir:              skills.HostSkillsDir,
		ImportsDir:             s.roots.importsDir,
		ArtifactsDir:           s.roots.artifactsDir,
		ReadOnlyArtifacts:      false,
		ToolsDir:               s.roots.workToolsDir,
		SessionStoreDir:        s.roots.workStoreDir,
		ToolIPCDir:             s.roots.workToolIPCDir,
		ExtraMounts:            qcReprosExtraMountsFor(s.roots.qcReprosDir, true, s.usesDualRootNodeContainer()),
		AllocatedDevices:       s.req.AllocatedDevices,
	}
}

func (s *runState) workBaseSession(effectiveSysPrompt string, skills preparedSessionSkills) harnessruntime.SessionConfig {
	workingDir := sandboxruntime.DefaultContainerWorkingDir
	sessionStoreDir := sandboxruntime.ContainerSessionStoreDir
	if s.nodeContainer != nil {
		sessionStoreDir = dirJoin(sandboxruntime.ContainerRWSessionStoreDir, NodeWorkRole)
	}
	if s.cfg.workIsHost {
		workingDir = s.workWorkspaceDir
		sessionStoreDir = s.roots.workStoreDir
	}
	return harnessruntime.SessionConfig{
		SessionID:             s.lastWorkSessionID,
		ResumeSessionID:       s.lastWorkSessionID,
		Model:                 s.req.Worker.Model,
		Profile:               s.req.Worker.Profile,
		ReasoningEffort:       s.req.Worker.ReasoningEffort,
		SystemPrompt:          effectiveSysPrompt,
		WorkingDirectory:      workingDir,
		SessionStoreDirectory: sessionStoreDir,
		PermissionMode:        effectivePermission(s.req.Worker.Permission),
		ContextWindowTokens:   s.req.Worker.ContextWindow,
		AutoCompactTokenLimit: s.req.Worker.AutoCompactTokenLimit,
		Provider:              s.matWorkProvider,
		HarnessEnv:            withQCReprosEnv(s.matWorkHarnessEnv, s.qcReprosPromptRoot()),
		HarnessOptionsJSON:    s.workHarnessOpts,
		AvailableTools:        toToolFilter(s.req.Worker.AllowedTools),
		ExcludedTools:         toToolFilter(s.req.Worker.DisallowedTools),
		SkillDirectories:      skills.SkillDirectories,
		Skills:                skills.Skills,
		DisabledSkills:        skills.DisabledSkills,
		MCPServers:            s.workMCPServers,
	}
}

func (s *runState) workAttemptParams(turnPrompt string, layout sandboxruntime.SessionMountLayout, base harnessruntime.SessionConfig, skills preparedSessionSkills) workAttemptParams {
	s.workLayout = layout
	return workAttemptParams{
		Req:                        s.req,
		Sandbox:                    s.cfg.workSandbox,
		Harness:                    s.cfg.workHarness,
		MountLayout:                layout,
		GoTools:                    s.workGoTools,
		Platform:                   s.workPlatform,
		BaseSession:                base,
		Prompt:                     turnPrompt,
		DiarySummary:               "",
		InitialRecentDiaries:       s.copyRecentDiaries(),
		Ledger:                     s.qcLedger,
		InitialUnrepliedHumanCount: s.boardUnreplied,
		ControlPlane:               s.runner.deps.ControlPlane,
		ToolBindings:               s.workBindings,
		MCPResources:               s.workMCPResources,
		RetryPolicy:                s.cfg.workRetry,
		WorkspaceDir:               s.workWorkspaceDir,
		VerdictDir:                 s.roots.workspaceDir,
		SyncVerdictState:           s.nesting.SyncWorktree,
		RecoverUnauthorized:        s.handoffRecover,
		NestingStorageVolume:       s.workStoreVolume,
		ImportsDir:                 s.roots.importsDir,
		ArtifactsDir:               s.roots.artifactsDir,
		ForbiddenPrefixes:          s.cfg.forbiddenPrefixes,
		HostMode:                   s.cfg.workIsHost,
		HostToolsDir:               s.roots.workToolsDir,
		ContainerToolsDir:          s.workContainerToolsDir,
		SkillDirs:                  absoluteSkillDirs(skills.SkillDirectories),
		ToolIPCDir:                 s.roots.workToolIPCDir,
		ExecRoot:                   s.roots.execRoot,
		Round:                      s.workAttempt,
		CheckpointFn:               s.saveCheckpoint,
		OnSessionOpened: func(sessionID string, _ harnessruntime.Capabilities) {
			if sessionID != "" {
				s.lastWorkSessionID = sessionID
			}
		},
	}
}

func (r *WorkerRunner) launchWorkSession(ctx context.Context, p workAttemptParams, sink *pluginLogSink) (SessionHandle, error) {
	return r.sessionLauncher().Launch(ctx, SessionLaunchRequest{
		Phase:                "work",
		NodeContainer:        p.Req.NodeContainer,
		Sandbox:              p.Sandbox,
		Harness:              p.Harness,
		MountLayout:          p.MountLayout,
		GoTools:              p.GoTools,
		Platform:             p.Platform,
		ResolveOpts:          p.Req.PluginResolveOpts,
		PluginLogger:         sink.Logger(),
		PluginStderr:         sink.StderrWriter(),
		NestingStorageVolume: p.NestingStorageVolume,
	})
}

func (r *WorkerRunner) launchQCSession(ctx context.Context, req NodeExecutionRequest, p qcRoundParams, harness harnessspec.HarnessConfig, layout sandboxruntime.SessionMountLayout, goTools []plan.ToolSpec, sink *pluginLogSink) (SessionHandle, error) {
	return r.sessionLauncher().Launch(ctx, SessionLaunchRequest{
		Phase:         "qc",
		NodeContainer: p.Req.NodeContainer,
		Sandbox:       p.QCSandbox,
		Harness:       harness,
		MountLayout:   layout,
		GoTools:       goTools,
		Platform:      p.Platform,
		ResolveOpts:   req.PluginResolveOpts,
		PluginLogger:  sink.Logger(),
		PluginStderr:  sink.StderrWriter(),
	})
}

func (r *WorkerRunner) buildWorkAttemptSessionConfig(ctx context.Context, p workAttemptParams, handle SessionHandle) (session.WorkSessionConfig, error) {
	verdictDir := p.VerdictDir
	if verdictDir == "" {
		verdictDir = p.WorkspaceDir
	}
	hostGitWorkspaceDir := ""
	if p.HostMode {
		hostGitWorkspaceDir = verdictDir
	}
	toolExec, err := r.workAttemptToolExecutor(ctx, p, handle.ContainerID())
	if err != nil {
		return session.WorkSessionConfig{}, err
	}
	liveReg := liveSessionRegistration{
		Registry:    p.Req.LiveSessions,
		Role:        SidecarRoleWork,
		Layout:      p.MountLayout,
		Base:        p.BaseSession,
		Harness:     p.Harness,
		Platform:    p.Platform,
		ResolveOpts: p.Req.PluginResolveOpts,
		ExecRoot:    p.ExecRoot,
	}.callback()
	return workAttemptPhaseConfig(r, p, verdictDir, hostGitWorkspaceDir, handle, toolExec, liveReg), nil
}

func (r *WorkerRunner) workAttemptToolExecutor(ctx context.Context, p workAttemptParams, containerID string) (*toolruntime.Executor, error) {
	if len(p.ToolBindings) == 0 {
		return nil, nil
	}
	if scrubErr := toolruntime.ScrubToolIPCDir(p.ToolIPCDir, p.HostMode); scrubErr != nil {
		return nil, scrubErr
	}
	containerIPCDir := dirJoin(sandboxruntime.ContainerRWToolIPCDir, NodeWorkRole)
	if p.HostMode {
		containerIPCDir = ""
	}
	return toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:            ctyvalidator.New(),
		WorkspaceDir:         p.WorkspaceDir,
		ImportsDir:           p.ImportsDir,
		BundleDir:            p.Req.BundleDir,
		ContainerBundleRoot:  sandboxruntime.ContainerROBundleDir,
		ContainerImportsRoot: sandboxruntime.ContainerROImportsDir,
		Exec:                 r.toolExecForContainer(containerID, p.Req.AllocatedDevices),
		LookupEnv:            p.Req.LookupEnv,
		HostMode:             p.HostMode,
		HostToolsDir:         p.HostToolsDir,
		ContainerToolsDir:    p.ContainerToolsDir,
		SkillDirs:            p.SkillDirs,
		HostToolIPCDir:       p.ToolIPCDir,
		ContainerToolIPCDir:  containerIPCDir,
		Redactor:             SecretRedactorFromContext(ctx),
	}), nil
}

func workAttemptPhaseConfig(r *WorkerRunner, p workAttemptParams, verdictDir, hostGitWorkspaceDir string, handle SessionHandle, toolExec *toolruntime.Executor, liveReg func(string, harnessruntime.Capabilities)) session.WorkSessionConfig {
	cfg := session.WorkSessionConfig{
		Opener:                handle.Opener(),
		BaseSession:           p.BaseSession,
		Prompt:                p.Prompt,
		DiarySummary:          p.DiarySummary,
		InitialRecentDiaries:  p.InitialRecentDiaries,
		ToolExecutor:          toolExec,
		ToolBindings:          p.ToolBindings,
		MCPResources:          p.MCPResources,
		WritablePaths:         p.Req.Worker.WritablePaths,
		WorkspaceProbe:        newWorkWorkspaceProbe(p),
		ReadOnlyCallCap:       p.Req.Worker.ReadOnlyCallCap,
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
			if liveReg != nil {
				liveReg(sessionID, caps)
			}
		},
		SessionRole:                "worker",
		Policy:                     session.SofaSessionPolicy(),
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
			ephemeralPaths:      p.Req.Worker.EphemeralWritablePaths,
			forbiddenPrefixes:   p.ForbiddenPrefixes,
			onCheckpoint:        p.CheckpointFn,
		},
	}
	if p.Ledger != nil {
		cfg.ExtraTools = session.QCListIssuesWorkExtraTools(p.Ledger)
	}
	return cfg
}

type qcRoundSettings struct {
	Harness               harnessspec.HarnessConfig
	Provider              provider.Config
	HasProvider           bool
	Retry                 provider.RetryPolicy
	Model                 string
	Profile               string
	Effort                string
	Permission            string
	ContextWindow         int64
	AutoCompactTokenLimit int64
}

type qcMaterializedSettings struct {
	Provider       *harnessruntime.ProviderConfig
	HarnessEnv     map[string]string
	HarnessOptions []byte
}

func resolveQCRoundSettings(req NodeExecutionRequest, p qcRoundParams) (qcRoundSettings, error) {
	qc := req.Worker.QC
	effective := workerspec.EffectiveQCSettings(req.Worker)
	settings := qcRoundSettings{
		Harness:               p.WorkHarness,
		Provider:              p.WorkProvider,
		HasProvider:           p.HasWorkProvider,
		Model:                 effective.Model,
		Profile:               effective.Profile,
		Effort:                effective.ReasoningEffort,
		Permission:            qc.Permission,
		ContextWindow:         effective.ContextWindow,
		AutoCompactTokenLimit: effective.AutoCompactTokenLimit,
	}
	if effective.HarnessOverridden {
		harness, err := lookupHarness(req.Harnesses, qc.Harness, "qc harness")
		if err != nil {
			return settings, err
		}
		settings.Harness = harness
	}
	if qc.ModelProviderSet {
		prov, hasProv, err := lookupOptionalProvider(req.ModelProviders, qc.ModelProvider, "qc model_provider")
		if err != nil {
			return settings, err
		}
		settings.Provider = prov
		settings.HasProvider = hasProv
	}
	if strings.TrimSpace(settings.Permission) == "" {
		settings.Permission = effectivePermission(req.Worker.Permission)
	}
	retry, err := computeRetryPolicy(settings.HasProvider, settings.Provider, req.Worker.Retry, &qc.Retry)
	if err != nil {
		return settings, err
	}
	settings.Retry = retry
	return settings, nil
}

func materializeQCRoundSettings(settings qcRoundSettings, p qcRoundParams) (qcMaterializedSettings, error) {
	var materialized qcMaterializedSettings
	if settings.HasProvider {
		mat, err := materializeHarnessProviderConfig(settings.Provider, settings.Model, effectiveModelID(settings.Model, settings.Profile), p.LookupEnv)
		if err != nil {
			return materialized, err
		}
		materialized.Provider = &mat
	}
	harnessEnv, err := harnessruntime.MaterializeHarnessEnv(settings.Harness.EnvRefs, p.LookupEnv)
	if err != nil {
		return materialized, err
	}
	materialized.HarnessEnv = harnessEnv
	harnessOpts, err := internalharness.MarshalHarnessOptions(settings.Harness.Options)
	if err != nil {
		return materialized, err
	}
	materialized.HarnessOptions = harnessOpts
	return materialized, nil
}

func prepareQCRoundSkills(req NodeExecutionRequest, p qcRoundParams, qc *workerspec.QCConfig, qcSandbox sandboxspec.SandboxConfig) (preparedSessionSkills, error) {
	stageRoot := filepath.Join(p.ExecRoot, fmt.Sprintf("qc-skills-r%d", p.Round))
	switch {
	case strings.TrimSpace(p.QCSkillsRoot) != "":
		stageRoot = p.QCSkillsRoot
	case strings.TrimSpace(p.ContainerSkillsRoot) != "":
		stageRoot = dirJoin(p.ExecRoot, "skills", NodeQCRole)
	}
	return prepareSessionSkills(sessionSkillsInput{
		SkillDirectories:    qc.SkillDirectories,
		Skills:              qc.Skills,
		DisabledSkills:      qc.DisabledSkills,
		BundleDir:           req.BundleDir,
		WorkspaceDir:        p.WorkspaceDir,
		ImportsDir:          p.ImportsDir,
		SandboxMounts:       qcSandbox.Mounts,
		StageRootDir:        stageRoot,
		ContainerSkillsRoot: p.ContainerSkillsRoot,
		HostMode:            sandboxspec.HostRuntime == qcSandbox.Runtime,
	})
}

func qcRoundMountLayout(req NodeExecutionRequest, p qcRoundParams, harness harnessspec.HarnessConfig, skills preparedSessionSkills) sandboxruntime.SessionMountLayout {
	return sandboxruntime.SessionMountLayout{
		Brand:                brand.DefaultSofa(),
		Sandbox:              p.QCSandbox,
		HostOS:               p.HostOS,
		ContainerRoot:        brand.DefaultSofa().ContainerRootDir,
		ForAgentSession:      true,
		Entrypoint:           "/.sofa/harness/sofa-harness-" + harness.Name,
		WorkingDir:           ".",
		HostWorkspaceDir:     p.WorkspaceDir,
		ReadOnlyWorkspace:    true,
		WritablePaths:        nil,
		BundleDir:            req.BundleDir,
		SkillsDir:            skills.HostSkillsDir,
		ImportsDir:           p.ImportsDir,
		ArtifactsDir:         p.ArtifactsDir,
		ReadOnlyArtifacts:    true,
		ToolsDir:             p.ToolsDir,
		SessionStoreDir:      p.SessionStoreDir,
		ToolIPCDir:           p.ToolIPCDir,
		ExtraMounts:          qcReprosExtraMountsFor(p.QCReprosDir, false, p.DualRoot),
		NestingStorageVolume: "",
		AllocatedDevices:     req.AllocatedDevices,
	}
}

func (r *WorkerRunner) qcRoundToolExecutor(ctx context.Context, req NodeExecutionRequest, p qcRoundParams, containerID string, bindings []toolruntime.ToolBinding, skills preparedSessionSkills) (*toolruntime.Executor, error) {
	if len(bindings) == 0 {
		return nil, nil
	}
	qcIsHost := sandboxspec.HostRuntime == p.QCSandbox.Runtime
	if scrubErr := toolruntime.ScrubToolIPCDir(p.ToolIPCDir, qcIsHost); scrubErr != nil {
		return nil, scrubErr
	}
	containerIPCDir := dirJoin(sandboxruntime.ContainerRWToolIPCDir, NodeQCRole)
	if qcIsHost {
		containerIPCDir = ""
	}
	return toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:            ctyvalidator.New(),
		WorkspaceDir:         p.WorkspaceDir,
		ImportsDir:           p.ImportsDir,
		BundleDir:            req.BundleDir,
		ContainerBundleRoot:  sandboxruntime.ContainerROBundleDir,
		ContainerImportsRoot: sandboxruntime.ContainerROImportsDir,
		Exec:                 r.toolExecForContainer(containerID, p.Req.AllocatedDevices),
		LookupEnv:            p.LookupEnv,
		HostMode:             qcIsHost,
		HostToolsDir:         p.ToolsDir,
		ContainerToolsDir:    p.ContainerToolsDir,
		SkillDirs:            absoluteSkillDirs(skills.SkillDirectories),
		HostToolIPCDir:       p.ToolIPCDir,
		ContainerToolIPCDir:  containerIPCDir,
		Redactor:             SecretRedactorFromContext(ctx),
	}), nil
}

// clonePathList copies a writable_paths list while preserving the nil (unrestricted) vs
// non-nil empty (read-only) distinction.
func clonePathList(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func qcRoundBaseSession(req NodeExecutionRequest, p qcRoundParams, qc *workerspec.QCConfig, settings qcRoundSettings, materialized qcMaterializedSettings, skills preparedSessionSkills) harnessruntime.SessionConfig {
	qcWorkingDir := sandboxruntime.DefaultContainerWorkingDir
	qcSessionStoreDir := sandboxruntime.ContainerSessionStoreDir
	if strings.TrimSpace(p.ContainerSkillsRoot) != "" {
		qcSessionStoreDir = dirJoin(sandboxruntime.ContainerRWSessionStoreDir, NodeQCRole)
	}
	if sandboxspec.HostRuntime == p.QCSandbox.Runtime {
		qcWorkingDir = p.WorkspaceDir
		qcSessionStoreDir = p.SessionStoreDir
	}
	// Fresh QC session per round: ResumeSessionID is intentionally left empty so Round 2+
	// starts with clean context while keeping QCLedger, /.sofa/qc-repros/, and prevQCRoundSHA.
	return harnessruntime.SessionConfig{
		Model:           settings.Model,
		Profile:         settings.Profile,
		ReasoningEffort: settings.Effort,
		SystemPrompt: buildQCSystemPrompt(qcRuntimeContractInput{
			SandboxRuntime:         p.QCSandbox.Runtime,
			WorkingDir:             p.WorkspaceDir,
			WritablePaths:          clonePathList(req.Worker.WritablePaths),
			Artifacts:              req.Worker.Artifacts,
			ContainerNesting:       p.QCSandbox.ContainerNesting,
			QCLedger:               p.Ledger,
			BoardConversation:      session.FilterConversationForRole(p.BoardConversation, session.InterjectionTargetQC),
			QCReprosDir:            p.QCReprosDir,
			DualRoot:               p.DualRoot,
			Frozen:                 p.Frozen,
			PriorTriageCalibration: p.PriorTriageCalibration,
		}),
		WorkingDirectory:      qcWorkingDir,
		SessionStoreDirectory: qcSessionStoreDir,
		PermissionMode:        settings.Permission,
		ContextWindowTokens:   settings.ContextWindow,
		AutoCompactTokenLimit: settings.AutoCompactTokenLimit,
		Provider:              materialized.Provider,
		HarnessEnv:            withQCReprosEnv(materialized.HarnessEnv, qcReprosPromptRootFor(p.QCSandbox.Runtime, p.QCReprosDir, p.DualRoot)),
		HarnessOptionsJSON:    materialized.HarnessOptions,
		AvailableTools:        toToolFilter(qc.AllowedTools),
		ExcludedTools:         toToolFilter(qc.DisallowedTools),
		SkillDirectories:      skills.SkillDirectories,
		Skills:                skills.Skills,
		DisabledSkills:        skills.DisabledSkills,
	}
}

func qcRoundPhaseConfig(r *WorkerRunner, req NodeExecutionRequest, p qcRoundParams, qc *workerspec.QCConfig, settings qcRoundSettings, handle SessionHandle, bindings []toolruntime.ToolBinding, toolExec *toolruntime.Executor, base harnessruntime.SessionConfig, prompt string, liveReg func(string, harnessruntime.Capabilities)) session.QCSessionConfig {
	workspaceRoot := sandboxruntime.DefaultContainerWorkingDir
	artifactsRoot := workerspec.ContainerArtifactsRoot
	if sandboxspec.HostRuntime == p.QCSandbox.Runtime {
		workspaceRoot = p.WorkspaceDir
		artifactsRoot = p.ArtifactsDir
	}
	cfg := session.QCSessionConfig{
		Opener:                handle.Opener(),
		BaseSession:           base,
		Prompt:                prompt,
		Criteria:              p.Criteria,
		WritablePaths:         clonePathList(req.Worker.WritablePaths),
		WorkspaceRoot:         workspaceRoot,
		ArtifactsRoot:         artifactsRoot,
		QCReprosDir:           p.QCReprosDir,
		Frozen:                p.Frozen,
		DeltaSpans:            qcDeltaLineSet(p.DeltaSpans),
		MaxNonHostToolCalls:   p.MaxNonHostToolCalls,
		ToolExecutor:          toolExec,
		ToolBindings:          bindings,
		WorkspaceProbe:        newQCWorkspaceProbe(req, p),
		MaxProtocolAttempts:   req.Worker.MaxProtocolAttempts,
		ToolCallQuota:         qc.ToolCallQuota,
		RetryPolicy:           settings.Retry,
		StallTimeout:          req.StallTimeout,
		WatchdogCheckInterval: req.WatchdogCheckInterval,
		OnEvent:               req.OnEvent,
		OnSessionOpened: func(sessionID string, caps harnessruntime.Capabilities) {
			if p.OnSessionOpened != nil {
				p.OnSessionOpened(sessionID, caps)
			}
			if liveReg != nil {
				liveReg(sessionID, caps)
			}
		},
		SessionRole: "qc",
		Round:       p.Round,
		Model:       settings.Model,
		Sleep:       req.Sleep,
		Jitter:      req.Jitter,
		Hooks:       qcControlHooks{cp: r.deps.ControlPlane},
	}
	if p.Ledger != nil {
		cfg.Ledger = p.Ledger
	}
	return cfg
}

func qcNegotiationMountLayout(p qcNegotiationParams) sandboxruntime.SessionMountLayout {
	return sandboxruntime.SessionMountLayout{
		Brand:             brand.DefaultSofa(),
		Sandbox:           p.Sandbox,
		HostOS:            p.HostOS,
		ContainerRoot:     brand.DefaultSofa().ContainerRootDir,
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
		ExtraMounts:       qcReprosExtraMountsFor(p.QCReprosDir, true, p.DualRoot),
		AllocatedDevices:  p.Req.AllocatedDevices,
	}
}

func qcReprosPromptRootFor(sandboxRuntime, hostQCReprosDir string, dualRoot bool) string {
	if strings.EqualFold(strings.TrimSpace(sandboxRuntime), HostSandboxRuntime) {
		return strings.TrimSpace(hostQCReprosDir)
	}
	if dualRoot {
		return ContainerDualRootQCReprosDir
	}
	return ContainerQCReprosDir
}

func withQCReprosEnv(env map[string]string, reprosDir string) map[string]string {
	dir := strings.TrimSpace(reprosDir)
	if dir == "" {
		return env
	}
	cloned := make(map[string]string, len(env)+1)
	for k, v := range env {
		cloned[k] = v
	}
	cloned[QCReprosEnvVar] = dir
	return cloned
}

func qcReprosExtraMounts(hostDir string, readOnly bool) []sandboxruntime.BindMount {
	trimmed := strings.TrimSpace(hostDir)
	if trimmed == "" {
		return nil
	}
	return []sandboxruntime.BindMount{{
		Source:   trimmed,
		Target:   ContainerQCReprosDir,
		ReadOnly: readOnly,
	}}
}

func qcReprosExtraMountsFor(hostDir string, readOnly, dualRoot bool) []sandboxruntime.BindMount {
	if dualRoot {
		return nil
	}
	return qcReprosExtraMounts(hostDir, readOnly)
}

func (r *WorkerRunner) executeQCNegotiationTurn(ctx context.Context, p qcNegotiationParams, layout sandboxruntime.SessionMountLayout) (session.NegotiationResult, error) {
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
	negotiationCfg := session.QCNegotiationConfig{
		Opener:                handle.Opener(),
		BaseSession:           base,
		Prompt:                p.Prompt,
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
	}
	if p.Ledger != nil {
		negotiationCfg.Ledger = p.Ledger
	}
	res, runErr := session.RunQCNegotiationTurn(ctx, negotiationCfg)
	closed = true
	closeErr := handle.Close()
	_ = sink.Close()
	if p.Req.NodeContainer != nil {
		r.reapNodeContainerProcesses(p.Req)
	}
	if closeErr != nil && runErr == nil {
		return res, closeErr
	}
	return res, runErr
}

func materializeHarnessProviderConfig(
	cfg provider.Config,
	wireModel, modelID string,
	lookupEnv func(string) (string, bool),
) (harnessruntime.ProviderConfig, error) {
	in, err := internalharness.ProviderInputFromConfig(cfg)
	if err != nil {
		return harnessruntime.ProviderConfig{}, err
	}
	return harnessruntime.MaterializeProviderConfig(in, wireModel, modelID, lookupEnv)
}

func marshalPresetInputJSON(preset cty.Value) (json.RawMessage, error) {
	if preset == cty.NilVal {
		return nil, nil
	}
	unmarked, _ := preset.UnmarkDeep()
	if unmarked.IsNull() {
		return nil, nil
	}
	if !unmarked.IsWhollyKnown() {
		return nil, fmt.Errorf("preset input must be wholly known")
	}
	return ctyjson.Marshal(unmarked, unmarked.Type())
}
