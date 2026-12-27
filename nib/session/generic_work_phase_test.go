package session

import (
	"context"
	"fmt"
	"strings"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
)

// genericWorkPhaseConfig configures the full Domain-neutral lifecycle parity used
// by tests migrated from the former Work phase driver.
func genericWorkPhaseConfig(cfg GenericPhaseConfig) GenericPhaseConfig {
	cfg.AllowHumanPause = true
	cfg.EnableRecovery = true
	if strings.TrimSpace(cfg.RecoveryRole) == "" {
		cfg.RecoveryRole = cfg.SessionRole
	}
	cfg.SeedWorkspaceBaseline = true
	cfg.EnablePassiveCompactionRecovery = true
	if cfg.NativeTerminalTool == "" {
		cfg.NativeTerminalTool = DefaultProtocolToolNames().Complete
	}
	if cfg.BuildProtocolTools == nil && cfg.BuildProtocolToolsWithContext == nil {
		cfg.BuildProtocolToolsWithContext = func(gates *GateController, ptCtx ProtocolToolsContext) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
			return genericWorkProtocolTools(gates, cfg.SessionRole, cfg.WritablePaths, ptCtx.HasCustomTerminate)
		}
	}
	if cfg.BuildContinuationPrompt == nil {
		cfg.BuildContinuationPrompt = genericWorkContinuationPrompt
	}
	if cfg.BuildHandoffPromptWithContext == nil && cfg.BuildHandoffPrompt == nil {
		cfg.BuildHandoffPromptWithContext = func(ctx context.Context, gates *GateController, forcedLedgerHandoff bool) string {
			snap := gates.SampleHandoffWorkspaceSnapshot(ctx)
			return BuildWatermarkHandoffPrompt(cfg.Prompt, gates, snap, forcedLedgerHandoff)
		}
	}
	return cfg
}

func genericWorkProtocolTools(
	gates *GateController,
	role string,
	writablePaths []string,
	hasCustomTerminate bool,
) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
	if gates != nil && strings.TrimSpace(role) != "" {
		gates.SetSessionRole(role)
	}
	specs := make([]runtime.HostToolSpec, 0, 6)
	handlers := make(map[string]runtime.ToolHandler, 6)
	add := func(spec runtime.HostToolSpec, handler runtime.ToolHandler) {
		specs = append(specs, spec)
		handlers[spec.Name] = handler
	}
	spec, handler := NewCheckpointTool(DefaultProtocolToolNames().Checkpoint, "", gates, writablePaths)
	add(spec, handler)
	spec, handler = NewPauseTool(DefaultProtocolToolNames().Pause, "", gates, writablePaths)
	add(spec, handler)
	if !hasCustomTerminate {
		spec, handler = NewCompleteTool(DefaultProtocolToolNames().Complete, "", gates, writablePaths)
		add(spec, handler)
	}
	spec, handler = NewRequestDecisionTool(DefaultProtocolToolNames().RequestDecision, "", gates)
	add(spec, handler)
	spec, handler = NewPauseForHumanTool(DefaultProtocolToolNames().PauseForHuman, "", gates)
	add(spec, handler)
	spec, handler = NewPostMessageTool(DefaultProtocolToolNames().PostMessage, "", gates)
	add(spec, handler)
	return specs, handlers
}

func genericWorkContinuationPrompt(_ *GateController, acc TurnAccounting, hasCustomTerminate bool) string {
	completeTool := DefaultProtocolToolNames().Complete
	if hasCustomTerminate {
		completeTool = "your configured terminate tool"
	}
	if acc.RejectedHandoffs > 0 {
		return fmt.Sprintf("Your previous handoff attempt was rejected. Resolve all reported issues and call %s (or sofa_request_decision / sofa_pause_for_human / sofa_escalate if applicable).", completeTool)
	}
	return fmt.Sprintf("Continue working on the task. When all work is verified and ready, call %s (or sofa_request_decision / sofa_pause_for_human if human input is required).", completeTool)
}

func runGenericWorkPhase(ctx context.Context, cfg GenericPhaseConfig) (GenericPhaseResult, error) {
	return RunGenericPhase(ctx, genericWorkPhaseConfig(cfg))
}

func runGenericPhaseWithGates(ctx context.Context, cfg GenericPhaseConfig) (GenericPhaseResult, *GateController, error) {
	cfg = genericWorkPhaseConfig(cfg)
	holder := &sessionHolder{}
	setup, err := prepareGenericPhase(cfg, holder)
	if err != nil {
		return GenericPhaseResult{}, nil, err
	}
	opened, err := openGenericPhaseSession(ctx, cfg, setup, holder)
	if err != nil {
		return GenericPhaseResult{}, setup.gates, err
	}
	defer func() { opened.closeCurrent(holder.current()) }()
	outcome, err := driveTurnLoop(ctx, buildGenericTurnLoopParams(cfg, setup, opened))
	res := GenericPhaseResult{
		SessionID:      holder.sessionID(),
		Diaries:        setup.gates.Diaries(),
		QuotaRemaining: setup.quota.Snapshot(),
	}
	if err != nil {
		return res, setup.gates, err
	}
	res.Outcome = outcome
	return res, setup.gates, nil
}
