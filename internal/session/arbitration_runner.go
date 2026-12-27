package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
	turngatedomain "github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
)

// ArbitratorSessionConfig configures one read-only duo-review expert arbitration session.
type ArbitratorSessionConfig struct {
	Opener      runtime.Opener
	BaseSession runtime.SessionConfig
	Prompt      string
	Criteria    map[string]string
	// ExpertRole is the host-assigned role ("expert1" or "expert2"); it always overrides the
	// model-reported expert_role and defaults to "arbitrator" when empty.
	ExpertRole   string
	ToolExecutor *toolruntime.Executor
	ToolBindings []toolruntime.ToolBinding
	MCPResources []toolruntime.MCPResourceSpec
	// WorkspaceProbe supplies an optional read-only physical fingerprint for snapshot dedup.
	WorkspaceProbe        nibsession.WorkspaceProbe
	MaxProtocolAttempts   int
	MaxTurns              int
	ToolCallQuota         map[string]int
	RetryPolicy           provider.RetryPolicy
	StallTimeout          time.Duration
	WatchdogCheckInterval time.Duration
	Hooks                 ControlHooks
	OnEvent               func(runtime.Event)
	SessionRole           string
	Round                 int
	Model                 string
	Sleep                 func(ctx context.Context, d time.Duration) error
	Jitter                func(d time.Duration) time.Duration
	Now                   func() time.Time
	SessionCloseTimeout   time.Duration
}

// ArbitratorResult summarizes the accepted expert opinion of one arbitration session.
type ArbitratorResult struct {
	SessionID      string
	Opinion        ArbitratorOpinion
	Outcome        PhaseOutcome
	QuotaRemaining map[string]int
}

// RunArbitratorPhase executes one read-only expert arbitration session and drives it until
// sofa_arbitrator_submit_opinion is accepted.
func RunArbitratorPhase(ctx context.Context, cfg ArbitratorSessionConfig) (ArbitratorResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Opener == nil {
		return ArbitratorResult{}, errors.New("arbitrator session opener is required")
	}
	role := cfg.ExpertRole
	if role == "" {
		role = "arbitrator"
	}
	gateRole := cfg.SessionRole
	if !sofaBaseSessionPolicy().IsReadOnlyRole(gateRole) {
		gateRole = role
	}
	var state *ArbitratorOpinionState
	res, err := nibsession.RunGenericPhase(ctx, nibsession.GenericPhaseConfig{
		Opener:                 cfg.Opener,
		BaseSession:            cfg.BaseSession,
		Prompt:                 cfg.Prompt,
		ToolExecutor:           cfg.ToolExecutor,
		ToolBindings:           cfg.ToolBindings,
		MCPResources:           cfg.MCPResources,
		WorkspaceProbe:         cfg.WorkspaceProbe,
		MaxProtocolAttempts:    cfg.MaxProtocolAttempts,
		MaxTurns:               cfg.MaxTurns,
		ToolCallQuota:          cfg.ToolCallQuota,
		RetryPolicy:            cfg.RetryPolicy,
		StallTimeout:           cfg.StallTimeout,
		WatchdogCheckInterval:  cfg.WatchdogCheckInterval,
		Hooks:                  cfg.Hooks,
		OnEvent:                cfg.OnEvent,
		SessionRole:            gateRole,
		Round:                  cfg.Round,
		Model:                  cfg.Model,
		Sleep:                  cfg.Sleep,
		Jitter:                 cfg.Jitter,
		Now:                    cfg.Now,
		SessionCloseTimeout:    cfg.SessionCloseTimeout,
		Policy:                 sofaArbitratorSessionPolicy(),
		ToolNames:              SofaProtocolToolNames(),
		ReadOnlyCheckpointRole: true,
		ReadOnlyBudgetExempt:   true,
		ExemptProtocolTools:    []string{ArbitratorOpinionToolName},
		InterjectionPolicy:     nibsession.InterjectionPolicy{SuppressWaitForConfirmation: true},
		SuppressHumanBoardGate: true,
		ReadOnly:               true,
		ReadOnlyExecMode:       turngatedomain.ReadOnlyExecAllow,
		EnableRecovery:         true,
		RecoveryRole:           role,
		ProtocolReminder:       arbitratorProtocolReminderPrompt(role),
		NativeTerminalTool:     ArbitratorOpinionToolName,
		BuildProtocolTools: func(gates *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
			specs, handlers, opinionState := ArbitratorProtocolTools(gates, cfg.Criteria, role)
			state = opinionState
			return specs, handlers
		},
	})
	result := ArbitratorResult{
		SessionID:      res.SessionID,
		Outcome:        res.Outcome,
		QuotaRemaining: res.QuotaRemaining,
	}
	if state != nil {
		if opinion, ok := state.Opinion(); ok {
			result.Opinion = opinion
		}
	}
	if err != nil {
		return result, err
	}
	if state == nil || !state.TurnDone() {
		return result, errors.New("arbitrator session ended without an accepted sofa_arbitrator_submit_opinion turn")
	}
	return result, nil
}

func arbitratorProtocolReminderPrompt(role string) string {
	role = strings.TrimSpace(role)
	if role == "" {
		role = "arbitrator"
	}
	return fmt.Sprintf("Protocol reminder: as the read-only %s you must finish this turn by calling %s exactly once with a valid JSON opinion (verdict, summary, and the verdict-specific evidence or failed_criteria plus remediation_plan). Do not end the turn without it.", role, ArbitratorOpinionToolName)
}
