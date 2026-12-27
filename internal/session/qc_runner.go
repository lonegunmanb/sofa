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

// QCSessionConfig configures a single QC audit session execution loop.
type QCSessionConfig struct {
	Opener      runtime.Opener
	BaseSession runtime.SessionConfig
	Prompt      string
	Ledger      QCLedgerStore
	Criteria    map[string]string
	// WritablePaths is the Worker's configured workspace-relative writable allowlist passed to
	// the QC protocol tools so out-of-scope blocker paths are rejected. Nil means unrestricted.
	WritablePaths []string
	// WorkspaceRoot and ArtifactsRoot are the absolute roots reported QC paths may reference.
	// Empty values fall back to the standard container mount roots.
	WorkspaceRoot string
	ArtifactsRoot string
	// QCReprosDir is the host directory backing /.sofa/qc-repros for validating optional
	// repro_file references in sofa_qc_open_issues / sofa_qc_update_issue_hint.
	QCReprosDir string
	// Frozen switches the QC session into frozen verification mode (relRound > F).
	Frozen bool
	// DeltaSpans is the incremental diff line window for Round 2..F.
	DeltaSpans DeltaLineSet
	// MaxNonHostToolCalls caps admitted non-host tool calls for this QC session (0 = uncapped).
	MaxNonHostToolCalls int
	ToolExecutor        *toolruntime.Executor
	ToolBindings        []toolruntime.ToolBinding
	MCPResources        []toolruntime.MCPResourceSpec
	// WorkspaceProbe supplies an optional read-only physical fingerprint for snapshot dedup.
	WorkspaceProbe nibsession.WorkspaceProbe
	// Scrub redacts secrets from recorded QC handoff summaries and continuation prompts. Nil
	// disables scrubbing.
	Scrub                 func(string) string
	MaxProtocolAttempts   int
	MaxTurns              int
	ToolCallQuota         map[string]int
	RetryPolicy           provider.RetryPolicy
	StallTimeout          time.Duration
	WatchdogCheckInterval time.Duration
	Hooks                 ControlHooks
	OnEvent               func(runtime.Event)
	// OnSessionOpened reports each successfully opened session, including a replacement opened
	// after corrupted conversation history is discarded.
	OnSessionOpened func(sessionID string, caps runtime.Capabilities)
	// SessionRole/Round/Model attribute every forwarded event to its emitting session. Zero values
	// preserve legacy unattributed events.
	SessionRole string
	Round       int
	Model       string
	Sleep       func(ctx context.Context, d time.Duration) error
	Jitter      func(d time.Duration) time.Duration
	// Now supplies the clock used by the gate watchdog; nil falls back to time.Now.
	Now func() time.Time
	// SessionCloseTimeout bounds the deferred session Close at the end of the phase.
	// Values <= 0 fall back to defaultSessionCloseTimeout.
	SessionCloseTimeout time.Duration
}

// QCResult summarizes the completed QC phase verdict and ledger state.
type QCResult struct {
	SessionID      string
	Verdict        QCVerdict
	OpenIssues     []QCIssue
	AllIssues      []QCIssue
	Outcome        PhaseOutcome
	QuotaRemaining map[string]int
}

// WorkNegotiationConfig configures one negotiation-only Worker turn.
type WorkNegotiationConfig struct {
	Opener                runtime.Opener
	BaseSession           runtime.SessionConfig
	Prompt                string
	Ledger                QCLedgerStore
	PendingIssueIDs       []string
	NegotiationRound      int
	MaxProtocolAttempts   int
	MaxTurns              int
	RetryPolicy           provider.RetryPolicy
	StallTimeout          time.Duration
	WatchdogCheckInterval time.Duration
	Hooks                 ControlHooks
	OnEvent               func(runtime.Event)
	SessionRole           string
	Model                 string
	Sleep                 func(ctx context.Context, d time.Duration) error
	Jitter                func(d time.Duration) time.Duration
	SessionCloseTimeout   time.Duration
}

// QCNegotiationConfig configures one read-only QC dispute-adjudication turn.
type QCNegotiationConfig struct {
	Opener                runtime.Opener
	BaseSession           runtime.SessionConfig
	Prompt                string
	Ledger                QCLedgerStore
	DisputedIssueIDs      []string
	NegotiationRound      int
	MaxProtocolAttempts   int
	MaxTurns              int
	RetryPolicy           provider.RetryPolicy
	StallTimeout          time.Duration
	WatchdogCheckInterval time.Duration
	Hooks                 ControlHooks
	OnEvent               func(runtime.Event)
	SessionRole           string
	Model                 string
	Sleep                 func(ctx context.Context, d time.Duration) error
	Jitter                func(d time.Duration) time.Duration
	SessionCloseTimeout   time.Duration
}

// NegotiationResult summarizes one successfully completed negotiation turn.
type NegotiationResult struct {
	SessionID     string
	Outcome       PhaseOutcome
	AcceptedIDs   []string
	DisputedIDs   []string
	UpheldIDs     []string
	WithdrawnIDs  []string
	DowngradedIDs []string
}

// RunQCPhase executes the QC audit session lifecycle backed by the host-owned QCLedger.
func RunQCPhase(ctx context.Context, cfg QCSessionConfig) (QCResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Opener == nil {
		return QCResult{}, errors.New("qc session opener is required")
	}
	ledger := cfg.Ledger
	if ledger == nil {
		var err error
		ledger, err = NewQCLedger(cfg.Criteria)
		if err != nil {
			return QCResult{}, err
		}
	}
	res, err := nibsession.RunGenericPhase(ctx, buildQCGenericPhaseConfig(cfg, ledger))
	result := QCResult{
		SessionID:      res.SessionID,
		OpenIssues:     ledger.OpenIssuesSnapshot(),
		AllIssues:      ledger.AllIssues(),
		QuotaRemaining: res.QuotaRemaining,
	}
	if err != nil {
		return result, err
	}
	if verdict, ok := res.Outcome.Payload.(*QCVerdict); ok && verdict != nil {
		result.Verdict = *verdict
	}
	result.Outcome = res.Outcome
	return result, nil
}

func buildQCGenericPhaseConfig(cfg QCSessionConfig, ledger QCLedgerStore) nibsession.GenericPhaseConfig {
	gateRole := cfg.SessionRole
	if !IsReadOnlyQCSessionRole(gateRole) {
		gateRole = "qc"
	}
	baseSession := cfg.BaseSession
	baseSession.SystemPrompt = normalizeQCVerdictContract(baseSession.SystemPrompt)
	initialPrompt := cfg.Prompt
	if !cfg.Frozen {
		initialPrompt = cfg.Prompt + qcSeverityAndRealisticTriggerPrompt
	}
	return nibsession.GenericPhaseConfig{
		Opener:                   cfg.Opener,
		BaseSession:              baseSession,
		Prompt:                   initialPrompt,
		ToolExecutor:             cfg.ToolExecutor,
		ToolBindings:             cfg.ToolBindings,
		MCPResources:             cfg.MCPResources,
		WorkspaceProbe:           cfg.WorkspaceProbe,
		Scrub:                    cfg.Scrub,
		MaxProtocolAttempts:      cfg.MaxProtocolAttempts,
		MaxTurns:                 cfg.MaxTurns,
		MaxNonHostToolCalls:      cfg.MaxNonHostToolCalls,
		ToolCallQuota:            cfg.ToolCallQuota,
		RetryPolicy:              cfg.RetryPolicy,
		StallTimeout:             cfg.StallTimeout,
		WatchdogCheckInterval:    cfg.WatchdogCheckInterval,
		Hooks:                    cfg.Hooks,
		OnEvent:                  cfg.OnEvent,
		OnSessionOpened:          cfg.OnSessionOpened,
		SessionRole:              gateRole,
		Round:                    cfg.Round,
		Model:                    cfg.Model,
		Sleep:                    cfg.Sleep,
		Jitter:                   cfg.Jitter,
		Now:                      cfg.Now,
		SessionCloseTimeout:      cfg.SessionCloseTimeout,
		SuppressHumanBoardGate:   true,
		ReadOnly:                 true,
		ReadOnlyExecMode:         turngatedomain.ReadOnlyExecAllow,
		EnableRecovery:           true,
		RecoveryRole:             "qc",
		Policy:                   sofaQCSessionPolicy(),
		ToolNames:                SofaProtocolToolNames(),
		HandoffPolicy:            SofaQCHandoffPolicy(),
		ReadOnlyBudgetExempt:     true,
		ExemptProtocolTools:      SofaQCExemptProtocolTools(),
		ForbiddenControlDirs:     SofaForbiddenControlDirs,
		ReadOnlyCheckpointRole:   true,
		InterjectionPolicy:       nibsession.InterjectionPolicy{SuppressWaitForConfirmation: true, ScopeGuidance: qcReviewOnlyBoardGuidance},
		PreTurnPrompt:            qcPreTurnPrompt,
		OutputTruncationGuidance: qcOutputTruncationGuidance(ToolSofaQCSubmitVerdict),
		ProtocolReminder:         qcProtocolReminderPrompt(cfg.Frozen),
		NativeTerminalTool:       ToolSofaQCSubmitVerdict,
		BuildProtocolTools: func(gates *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
			return QCProtocolToolsWithOptions(gates, ledger, QCProtocolOptions{
				WritablePaths: cfg.WritablePaths,
				WorkspaceRoot: cfg.WorkspaceRoot,
				ArtifactsRoot: cfg.ArtifactsRoot,
				QCReprosDir:   cfg.QCReprosDir,
				Frozen:        cfg.Frozen,
				DeltaSpans:    cfg.DeltaSpans,
			})
		},
		BuildHandoffPrompt: func(gates *GateController, prompt string, forcedLedgerHandoff bool) string {
			var summary QCHandoffSummary
			hasSummary := false
			if payload, ok := gates.ConsumeHandoffPayload(); ok {
				if s, ok := payload.(QCHandoffSummary); ok {
					summary = s
					hasSummary = true
				}
			}
			return buildQCHandoffPrompt(prompt, summary, hasSummary, forcedLedgerHandoff, ledger.AllIssues(), gates.ScrubText)
		},
	}
}

func qcPreTurnPrompt(gates *GateController, prompt string) string {
	if gates == nil {
		return prompt
	}
	guidance := gates.HandoffPromptGuidance()
	if strings.TrimSpace(guidance) == "" {
		return prompt
	}
	if strings.TrimSpace(prompt) == "" {
		return guidance
	}
	return prompt + "\n\n" + guidance
}

// RunWorkNegotiationTurn resumes a Worker session inside the strict negotiation-only
// tool gate and drives it until sofa_qc_respond_review is accepted.
func RunWorkNegotiationTurn(ctx context.Context, cfg WorkNegotiationConfig) (NegotiationResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Opener == nil {
		return NegotiationResult{}, errors.New("work negotiation opener is required")
	}
	if cfg.NegotiationRound <= 0 {
		return NegotiationResult{}, errors.New("work negotiation round must be positive")
	}
	role := cfg.SessionRole
	if role == "" {
		role = "worker-negotiation"
	}
	var state *NegotiationTurnState
	res, err := nibsession.RunGenericPhase(ctx, nibsession.GenericPhaseConfig{
		Opener:                cfg.Opener,
		BaseSession:           cfg.BaseSession,
		Prompt:                cfg.Prompt,
		MaxProtocolAttempts:   cfg.MaxProtocolAttempts,
		MaxTurns:              cfg.MaxTurns,
		RetryPolicy:           cfg.RetryPolicy,
		StallTimeout:          cfg.StallTimeout,
		WatchdogCheckInterval: cfg.WatchdogCheckInterval,
		Hooks:                 cfg.Hooks,
		OnEvent:               cfg.OnEvent,
		SessionRole:           role,
		Round:                 cfg.NegotiationRound,
		Model:                 cfg.Model,
		Sleep:                 cfg.Sleep,
		Jitter:                cfg.Jitter,
		SessionCloseTimeout:   cfg.SessionCloseTimeout,
		Policy:                SofaSessionPolicy(),
		ToolNames:             SofaProtocolToolNames(),
		LockedPhasePolicy:     SofaWorkNegotiationPolicy(),
		ForbiddenControlDirs:  SofaForbiddenControlDirs,
		ProtocolReminder:      workNegotiationReminderPrompt(),
		NativeTerminalTool:    ToolSofaQCRespondReview,
		BuildProtocolTools: func(gates *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
			var specs []runtime.HostToolSpec
			var handlers map[string]runtime.ToolHandler
			specs, handlers, state = WorkNegotiationProtocolTools(gates, cfg.Ledger, cfg.PendingIssueIDs, cfg.NegotiationRound)
			return specs, handlers
		},
	})
	result := negotiationResultFromState(res.SessionID, res.Outcome, state)
	if err != nil {
		return result, err
	}
	if res.Outcome.Status == OutcomeWaitingHuman {
		return result, nil
	}
	if state == nil || !state.TurnDone() {
		return result, errors.New("work negotiation ended without an accepted sofa_qc_respond_review turn")
	}
	return result, nil
}

// RunQCNegotiationTurn resumes the read-only QC session, exposes only the dispute
// adjudication tool, and drives it until sofa_qc_resolve_disputes is accepted.
func RunQCNegotiationTurn(ctx context.Context, cfg QCNegotiationConfig) (NegotiationResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Opener == nil {
		return NegotiationResult{}, errors.New("qc negotiation opener is required")
	}
	if cfg.NegotiationRound <= 0 {
		return NegotiationResult{}, errors.New("qc negotiation round must be positive")
	}
	role := cfg.SessionRole
	if role == "" {
		role = "qc-negotiation"
	}
	var state *NegotiationTurnState
	res, err := nibsession.RunGenericPhase(ctx, nibsession.GenericPhaseConfig{
		Opener:                 cfg.Opener,
		BaseSession:            cfg.BaseSession,
		Prompt:                 cfg.Prompt,
		MaxProtocolAttempts:    cfg.MaxProtocolAttempts,
		MaxTurns:               cfg.MaxTurns,
		RetryPolicy:            cfg.RetryPolicy,
		StallTimeout:           cfg.StallTimeout,
		WatchdogCheckInterval:  cfg.WatchdogCheckInterval,
		Hooks:                  cfg.Hooks,
		OnEvent:                cfg.OnEvent,
		SessionRole:            role,
		Round:                  cfg.NegotiationRound,
		Model:                  cfg.Model,
		Sleep:                  cfg.Sleep,
		Jitter:                 cfg.Jitter,
		SessionCloseTimeout:    cfg.SessionCloseTimeout,
		ReadOnly:               true,
		ReadOnlyExecMode:       turngatedomain.ReadOnlyExecAllow,
		Policy:                 sofaQCNegotiationPolicy(),
		ToolNames:              SofaProtocolToolNames(),
		ReadOnlyCheckpointRole: true,
		ReadOnlyBudgetExempt:   true,
		ExemptProtocolTools:    SofaQCExemptProtocolTools(),
		ForbiddenControlDirs:   SofaForbiddenControlDirs,
		InterjectionPolicy:     nibsession.InterjectionPolicy{SuppressWaitForConfirmation: true},
		ProtocolReminder:       qcNegotiationReminderPrompt(cfg.DisputedIssueIDs),
		NativeTerminalTool:     ToolSofaQCResolveDisputes,
		BuildProtocolTools: func(gates *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
			var specs []runtime.HostToolSpec
			var handlers map[string]runtime.ToolHandler
			specs, handlers, state = QCNegotiationProtocolTools(gates, cfg.Ledger, cfg.DisputedIssueIDs, cfg.NegotiationRound)
			return specs, handlers
		},
	})
	result := negotiationResultFromState(res.SessionID, res.Outcome, state)
	if err != nil {
		return result, err
	}
	if state == nil || !state.TurnDone() {
		return result, errors.New("qc negotiation ended without an accepted sofa_qc_resolve_disputes turn")
	}
	return result, nil
}

func negotiationResultFromState(sessionID string, outcome PhaseOutcome, state *NegotiationTurnState) NegotiationResult {
	res := NegotiationResult{
		SessionID: sessionID,
		Outcome:   outcome,
	}
	if state == nil {
		return res
	}
	res.AcceptedIDs = state.AcceptedIDs()
	res.DisputedIDs = state.DisputedIDs()
	res.UpheldIDs = state.UpheldIDs()
	res.WithdrawnIDs = state.WithdrawnIDs()
	res.DowngradedIDs = state.DowngradedIDs()
	return res
}

const (
	legacyQCVerdictClause      = "`pass` requires zero open issues; `revise` requires at least one open issue."
	blockerOnlyQCVerdictClause = "`pass` requires zero open blockers (open nits and suggestions do not block `pass`); `revise` requires at least one open blocker"
)

func normalizeQCVerdictContract(systemPrompt string) string {
	if strings.Contains(systemPrompt, legacyQCVerdictClause) {
		systemPrompt = strings.ReplaceAll(systemPrompt, legacyQCVerdictClause, blockerOnlyQCVerdictClause+".")
	}
	if !strings.Contains(systemPrompt, "zero open blockers") {
		if strings.TrimSpace(systemPrompt) == "" {
			return "## QC verdict contract\n\n- " + blockerOnlyQCVerdictClause + "."
		}
		systemPrompt += "\n\n## QC verdict contract\n\n- " + blockerOnlyQCVerdictClause + "."
	}
	return systemPrompt
}

const qcSeverityAndRealisticTriggerPrompt = "\n\n## QC severity and realistic counterexample rules\n\n" +
	"- Before opening any blocker, construct a realistic production/caller/protocol-contract counterexample and describe it in the issue's realistic_trigger field. Artificially contrived mocks that violate upstream contract guarantees (for example permanently hanging an active RPC stream while concurrently queuing new calls and closing, or forcibly reusing random temp socket paths) are not valid blockers.\n" +
	"- Each blocker (including one with omitted severity, which defaults to blocker) MUST include a non-empty realistic_trigger, a non-empty repro_snippet, and an actionable repair_hint; otherwise sofa_qc_open_issues rejects the batch. repair_hint MUST state (a) the verifiable closure condition (what behavior or invariant closes the issue), (b) one minimal viable fix without locking out equivalent or better implementations, and (c) a concise 'Regression test:' block with concrete regression test case(s) (exact setup, input, boundary/interaction condition, and expected assertion) that the Worker MUST add to lock in the fix and prevent follow-up regressions.\n" +
	"- If the worker's writable_paths scope is narrower than universal [\"**\"], a blocker whose path lies outside writable_paths is rejected because the Worker cannot edit it; record such an observation as nit or suggestion instead.\n" +
	"- In Round 2+, when a blocker remains open, call sofa_qc_update_issue_hint to record the exact per-issue residual gap the Worker must close next round instead of relying on a wall-of-text summary.\n" +
	"- QC verdicts are blocker-only: call sofa_qc_submit_verdict with decision pass only when zero open blockers remain (open nits and suggestions do not block pass), and with decision revise only when at least one open blocker exists. Leave nits and suggestions open when appropriate; do not block work over non-blocking nits.\n" +
	"- Record minor non-blocking observations (small shutdown latency jitter, ephemeral temp/PID files, style or wording preferences, documentation nits) as severity nit or suggestion.\n"

func qcProtocolReminderPrompt(frozen bool) string {
	if frozen {
		return "Frozen verification round: verify previously opened blockers against their locked /.sofa/rw/qc-repros/* tests, resolve fixed blockers via sofa_qc_resolve_issues, and finish by calling sofa_qc_submit_verdict (pass requires zero open blockers; revise requires at least one open blocker)."
	}
	return "Continue your QC audit. Record any defects with sofa_qc_open_issues (blockers require a realistic production trigger in realistic_trigger, a repro_snippet, and an actionable repair_hint stating the verifiable closure condition, one minimal viable fix, and a concise 'Regression test:' block with concrete regression test case(s); minor non-blocking observations must use nit or suggestion and must not block pass), update residual blocker hints with sofa_qc_update_issue_hint when still open in Round 2+, verify and close fixed issues with sofa_qc_resolve_issues, and conclude by calling sofa_qc_submit_verdict (pass requires zero open blockers; revise requires at least one open blocker)."
}

func workNegotiationReminderPrompt() string {
	return "Negotiation phase active. Workspace and shell tools are locked. Call sofa_qc_respond_review once with an accept or dispute decision and concrete rationale for every pending open blocker."
}

func qcNegotiationReminderPrompt(disputedIDs []string) string {
	return fmt.Sprintf(
		"QC dispute adjudication is active. Call sofa_qc_resolve_disputes once with withdraw, downgrade, or uphold plus rationale for every disputed blocker (%s).",
		strings.Join(disputedIDs, ", "),
	)
}
