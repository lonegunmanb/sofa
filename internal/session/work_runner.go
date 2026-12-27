package session

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
	nibspec "github.com/lonegunmanb/sofa/nib/spec"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
)

// WorkSessionConfig configures a single Work session execution loop.
type WorkSessionConfig struct {
	Opener       runtime.Opener
	BaseSession  runtime.SessionConfig
	Prompt       string
	DiarySummary string
	// InitialRecentDiaries seeds the bounded recent checkpoint diary window restored from persisted
	// checkpoints. It is ignored for read-only session roles.
	InitialRecentDiaries []nibsession.TimelineCheckpoint
	ToolExecutor         *toolruntime.Executor
	ToolBindings         []toolruntime.ToolBinding
	MCPResources         []toolruntime.MCPResourceSpec
	WritablePaths        []string
	// WorkspaceProbe supplies physical workspace fingerprints for read-budget settlement.
	WorkspaceProbe nibsession.WorkspaceProbe
	// ReadOnlyCallCap bounds read-only exploration without a workspace change.
	ReadOnlyCallCap int
	// PostCommitStallSoftThreshold and PostCommitStallHardThreshold configure the post-commit
	// stall watchdog. Values <= 0 use the package defaults.
	PostCommitStallSoftThreshold int
	PostCommitStallHardThreshold int
	// HostWorkspaceDir is the host-side Git workspace used by the Windows-only sofa_git_chmod tool.
	// It is empty for container sessions, which disables the tool.
	HostWorkspaceDir string
	// HostOS overrides runtime.GOOS when resolving the sofa_git_chmod host-platform gate in tests.
	HostOS func() string
	// GitExecutableMode records executable bits in the host Git index. Nil disables sofa_git_chmod.
	GitExecutableMode GitExecutableModeSetter
	// GitignoreHost edits the workspace .gitignore on the host side. Nil disables sofa_gitignore.
	GitignoreHost GitignoreHost
	// GitignoreWorkspaceDir is the host-side workspace whose .gitignore may be edited.
	GitignoreWorkspaceDir string
	// PreviousEpoch mounts the read-only previous-baseline inspection tools when non-nil.
	PreviousEpoch *PreviousEpochReference
	// ExtraTools optionally mounts domain-specific host tools into the Work session.
	ExtraTools            func(gates *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler)
	CheckpointEveryRounds int
	CheckpointToolCalls   int
	CheckpointInterval    time.Duration
	// NoChangeCheckpointSoftThreshold and NoChangeCheckpointHardThreshold configure the consecutive
	// no-change checkpoint watchdog. Values <= 0 use the package defaults.
	NoChangeCheckpointSoftThreshold int
	NoChangeCheckpointHardThreshold int
	Now                             func() time.Time
	MaxProtocolAttempts             int
	MaxTurns                        int
	ToolCallQuota                   map[string]int
	Fallbacks                       []nibspec.FallbackConfig
	RetryPolicy                     provider.RetryPolicy
	StallTimeout                    time.Duration
	WatchdogCheckInterval           time.Duration
	Hooks                           ControlHooks
	// BoardHooks persists Agent replies posted with sofa_post_message. When nil the session falls
	// back to Hooks (if it implements BoardMessageHooks) and then to a no-op implementation.
	BoardHooks BoardMessageHooks
	// InitialUnrepliedHumanCount seeds the hard gate that blocks completion while human board
	// messages remain unanswered, so a restarted epoch cannot silently skip them.
	InitialUnrepliedHumanCount int
	// PauseRequested reports whether the run controller is waiting for this session to hand its
	// progress back through sofa_pause. It is polled, so the controller can request a pause while a
	// turn is already in flight.
	PauseRequested func() bool
	OnEvent        func(runtime.Event)
	// OnSessionOpened reports each successfully opened session, including a replacement opened
	// after corrupted conversation history is discarded.
	OnSessionOpened func(sessionID string, caps runtime.Capabilities)
	// SessionRole/Round/Model attribute every forwarded event to its emitting session. Zero values
	// preserve legacy unattributed events.
	SessionRole string
	// Policy injects domain-specific roles, protocol tools, handoff, and locked-phase behavior.
	Policy nibsession.SessionPolicy
	Round  int
	Model  string
	Sleep  func(ctx context.Context, d time.Duration) error
	Jitter func(d time.Duration) time.Duration
	// SessionCloseTimeout bounds the deferred session Close at the end of the phase.
	// Values <= 0 fall back to defaultSessionCloseTimeout.
	SessionCloseTimeout time.Duration
}

// WorkResult summarizes the completed Work phase outcome, diaries, and quota state.
type WorkResult struct {
	SessionID      string
	Outcome        nibsession.PhaseOutcome
	Diaries        []nibsession.DiaryInput
	QuotaRemaining map[string]int
}

// RunWorkPhase executes the full Work session lifecycle with protocol tools, four host gates,
// quota tracking/rollback, retry policy, and dual-barrier stall watchdog.
func RunWorkPhase(ctx context.Context, cfg WorkSessionConfig) (WorkResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Opener == nil {
		return WorkResult{}, errors.New("work session opener is required")
	}
	cfg.Policy = withSofaPolicy(cfg.Policy)
	res, err := nibsession.RunGenericPhase(ctx, buildWorkGenericPhaseConfig(cfg))
	result := WorkResult{
		SessionID:      res.SessionID,
		Diaries:        res.Diaries,
		QuotaRemaining: res.QuotaRemaining,
	}
	if err != nil {
		return result, err
	}
	result.Outcome = res.Outcome
	return result, nil
}

func buildWorkGenericPhaseConfig(cfg WorkSessionConfig) nibsession.GenericPhaseConfig {
	return nibsession.GenericPhaseConfig{
		Opener:                          cfg.Opener,
		BaseSession:                     cfg.BaseSession,
		Prompt:                          cfg.Prompt,
		DiarySummary:                    cfg.DiarySummary,
		InitialRecentDiaries:            cfg.InitialRecentDiaries,
		ToolExecutor:                    cfg.ToolExecutor,
		ToolBindings:                    cfg.ToolBindings,
		MCPResources:                    cfg.MCPResources,
		WritablePaths:                   cfg.WritablePaths,
		WorkspaceProbe:                  cfg.WorkspaceProbe,
		ReadOnlyCallCap:                 cfg.ReadOnlyCallCap,
		PostCommitStallSoftThreshold:    cfg.PostCommitStallSoftThreshold,
		PostCommitStallHardThreshold:    cfg.PostCommitStallHardThreshold,
		CheckpointEveryRounds:           cfg.CheckpointEveryRounds,
		CheckpointToolCalls:             cfg.CheckpointToolCalls,
		CheckpointInterval:              cfg.CheckpointInterval,
		NoChangeCheckpointSoftThreshold: cfg.NoChangeCheckpointSoftThreshold,
		NoChangeCheckpointHardThreshold: cfg.NoChangeCheckpointHardThreshold,
		MaxProtocolAttempts:             cfg.MaxProtocolAttempts,
		MaxTurns:                        cfg.MaxTurns,
		ToolCallQuota:                   cfg.ToolCallQuota,
		RetryPolicy:                     cfg.RetryPolicy,
		StallTimeout:                    cfg.StallTimeout,
		WatchdogCheckInterval:           cfg.WatchdogCheckInterval,
		Hooks:                           cfg.Hooks,
		BoardHooks:                      cfg.BoardHooks,
		InitialUnrepliedHumanCount:      cfg.InitialUnrepliedHumanCount,
		PauseRequested:                  cfg.PauseRequested,
		OnEvent:                         cfg.OnEvent,
		OnSessionOpened:                 cfg.OnSessionOpened,
		SessionRole:                     cfg.SessionRole,
		Policy:                          cfg.Policy,
		ToolNames:                       SofaProtocolToolNames(),
		HandoffPolicy:                   resolveWorkHandoffPolicy(cfg.Policy, cfg.SessionRole),
		ForbiddenControlDirs:            SofaForbiddenControlDirs,
		Round:                           cfg.Round,
		Model:                           cfg.Model,
		Sleep:                           cfg.Sleep,
		Jitter:                          cfg.Jitter,
		Now:                             cfg.Now,
		SessionCloseTimeout:             cfg.SessionCloseTimeout,
		AllowHumanPause:                 true,
		EnableRecovery:                  true,
		RecoveryRole:                    cfg.SessionRole,
		SeedWorkspaceBaseline:           true,
		EnablePassiveCompactionRecovery: true,
		NativeTerminalTool:              ToolSofaCompleteWork,
		BuildProtocolToolsWithContext: func(gates *GateController, ptCtx nibsession.ProtocolToolsContext) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
			return WorkProtocolTools(gates, WorkProtocolOptions{
				HasCustomTerminate:      ptCtx.HasCustomTerminate,
				AgentEscalatedFallbacks: collectAgentEscalatedFallbacks(cfg.Fallbacks),
				WritablePaths:           cfg.WritablePaths,
				HostWorkspaceDir:        cfg.HostWorkspaceDir,
				SessionRole:             cfg.SessionRole,
				HostOS:                  cfg.HostOS,
				GitExecutableMode:       cfg.GitExecutableMode,
				GitignoreHost:           cfg.GitignoreHost,
				GitignoreWorkspaceDir:   cfg.GitignoreWorkspaceDir,
				PreviousEpoch:           cfg.PreviousEpoch,
				ExtraTools:              cfg.ExtraTools,
			})
		},
		BuildContinuationPrompt: func(_ *GateController, acc nibsession.TurnAccounting, hasCustomTerminate bool) string {
			return workContinuationPrompt(hasCustomTerminate, acc.RejectedHandoffs > 0)
		},
		BuildHandoffPromptWithContext: func(hctx context.Context, gates *GateController, forcedLedgerHandoff bool) string {
			snap := gates.SampleHandoffWorkspaceSnapshot(hctx)
			return nibsession.BuildWatermarkHandoffPrompt(cfg.Prompt, gates, snap, forcedLedgerHandoff)
		},
	}
}

func resolveWorkHandoffPolicy(policy nibsession.SessionPolicy, role string) nibsession.HandoffPolicy {
	if policy.Handoff != nil || policy.HandoffForRole != nil {
		return policy.HandoffFor(role)
	}
	return SofaWorkHandoffPolicy()
}

func collectAgentEscalatedFallbacks(fallbacks []nibspec.FallbackConfig) []string {
	var names []string
	for _, fb := range fallbacks {
		if slices.Contains(fb.On, "agent_escalated") {
			names = append(names, fb.Name)
		}
	}
	return names
}

func workContinuationPrompt(hasCustomTerminate, rejectedHandoff bool) string {
	completeTool := ToolSofaCompleteWork
	if hasCustomTerminate {
		completeTool = "your configured terminate tool"
	}
	if rejectedHandoff {
		return fmt.Sprintf("Your previous handoff attempt was rejected. Resolve all reported issues and call %s (or sofa_request_decision / sofa_pause_for_human / sofa_escalate if applicable).", completeTool)
	}
	return fmt.Sprintf("Continue working on the task. When all work is verified and ready, call %s (or sofa_request_decision / sofa_pause_for_human if human input is required).", completeTool)
}
