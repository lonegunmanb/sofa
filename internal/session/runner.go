package session

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/provider"
	toolruntime "github.com/lonegunmanb/sofa/internal/tool/runtime"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
)

const (
	defaultMaxTurnsSafetyLimit = 1000
	defaultSessionCloseTimeout = 10 * time.Second
)

// WorkSessionConfig configures a single Work session execution loop.
type WorkSessionConfig struct {
	Opener        runtime.Opener
	BaseSession   runtime.SessionConfig
	Prompt        string
	DiarySummary  string
	ToolExecutor  *toolruntime.Executor
	ToolBindings  []toolruntime.ToolBinding
	MCPResources  []toolruntime.MCPResourceSpec
	WritablePaths []string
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
	PreviousEpoch         *PreviousEpochReference
	CheckpointEveryRounds int
	CheckpointToolCalls   int
	CheckpointInterval    time.Duration
	Now                   func() time.Time
	MaxProtocolAttempts   int
	MaxTurns              int
	ToolCallQuota         map[string]int
	Fallbacks             []workerspec.FallbackConfig
	RetryPolicy           provider.RetryPolicy
	StallTimeout          time.Duration
	WatchdogCheckInterval time.Duration
	Hooks                 ControlHooks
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
	Round       int
	Model       string
	Sleep       func(ctx context.Context, d time.Duration) error
	Jitter      func(d time.Duration) time.Duration
	// SessionCloseTimeout bounds the deferred session Close at the end of the phase.
	// Values <= 0 fall back to defaultSessionCloseTimeout.
	SessionCloseTimeout time.Duration
}

// WorkResult summarizes the completed Work phase outcome, diaries, and quota state.
type WorkResult struct {
	SessionID      string
	Outcome        PhaseOutcome
	Diaries        []DiaryInput
	QuotaRemaining map[string]int
}

// QCSessionConfig configures a single QC audit session execution loop.
type QCSessionConfig struct {
	Opener                runtime.Opener
	BaseSession           runtime.SessionConfig
	Prompt                string
	Ledger                *QCLedger
	Criteria              map[string]string
	ToolExecutor          *toolruntime.Executor
	ToolBindings          []toolruntime.ToolBinding
	MCPResources          []toolruntime.MCPResourceSpec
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
	Ledger                *QCLedger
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
	Ledger                *QCLedger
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

// RunWorkPhase executes the full Work session lifecycle with protocol tools, four host gates,
// quota tracking/rollback, retry policy, and dual-barrier stall watchdog.
func RunWorkPhase(ctx context.Context, cfg WorkSessionConfig) (WorkResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Opener == nil {
		return WorkResult{}, errors.New("work session opener is required")
	}

	quota, err := NewQuotaTracker(cfg.ToolCallQuota)
	if err != nil {
		return WorkResult{}, err
	}
	// Host-emitted events (board messages, human interjections) are produced before the session is
	// open, so the sink is published once emit exists.
	var (
		eventMu   sync.Mutex
		eventSink func(runtime.Event)
	)
	forwardEvent := func(ev runtime.Event) {
		eventMu.Lock()
		sink := eventSink
		eventMu.Unlock()
		if sink != nil {
			sink(ev)
		}
	}

	gates := NewGateController(GateControllerConfig{
		Hooks:                      cfg.Hooks,
		Quota:                      quota,
		CheckpointEveryRounds:      cfg.CheckpointEveryRounds,
		CheckpointToolCalls:        cfg.CheckpointToolCalls,
		CheckpointInterval:         cfg.CheckpointInterval,
		Now:                        cfg.Now,
		WritablePaths:              cfg.WritablePaths,
		InitialUnrepliedHumanCount: cfg.InitialUnrepliedHumanCount,
		BoardHooks:                 cfg.BoardHooks,
		PauseRequested:             cfg.PauseRequested,
		OnEvent:                    forwardEvent,
	})

	retryExec, err := buildRetryExecutor(cfg.RetryPolicy, cfg.Sleep, cfg.Jitter)
	if err != nil {
		return WorkResult{}, err
	}

	var (
		sessionMu       sync.RWMutex
		activeSession   runtime.Session
		activeSessionID string
	)
	readMCP := func(rctx context.Context, serverName, uri string) ([]runtime.MCPResourceContent, error) {
		sessionMu.RLock()
		s := activeSession
		sessionMu.RUnlock()
		if s == nil {
			return nil, errors.New("session is not open")
		}
		return s.ReadMCPResource(rctx, serverName, uri)
	}

	hasTerminate, customSpecs, customHandlers, err := buildCustomAndMCPTools(gates, cfg.ToolExecutor, cfg.ToolBindings, cfg.MCPResources, cfg.ToolCallQuota, cfg.WritablePaths, readMCP)
	if err != nil {
		return WorkResult{}, err
	}

	protoSpecs, protoHandlers := WorkProtocolTools(gates, WorkProtocolOptions{
		HasCustomTerminate:      hasTerminate,
		AgentEscalatedFallbacks: collectAgentEscalatedFallbacks(cfg.Fallbacks),
		WritablePaths:           cfg.WritablePaths,
		HostWorkspaceDir:        cfg.HostWorkspaceDir,
		SessionRole:             cfg.SessionRole,
		HostOS:                  cfg.HostOS,
		GitExecutableMode:       cfg.GitExecutableMode,
		GitignoreHost:           cfg.GitignoreHost,
		GitignoreWorkspaceDir:   cfg.GitignoreWorkspaceDir,
		PreviousEpoch:           cfg.PreviousEpoch,
	})

	sessionCfg := assembleSessionConfig(cfg.BaseSession, gates, protoSpecs, protoHandlers, customSpecs, customHandlers)

	sess, _, err := retryExec.OpenWithRetry(ctx, cfg.Opener, sessionCfg, cfg.DiarySummary)
	if err != nil {
		return WorkResult{}, err
	}
	sessionMu.Lock()
	activeSession = sess
	activeSessionID = sess.ID()
	sessionMu.Unlock()
	notifySessionOpened(ctx, cfg.Opener, cfg.OnSessionOpened, sess.ID())
	emit := func(ev runtime.Event) {
		sessionMu.RLock()
		sessionID := activeSessionID
		sessionMu.RUnlock()
		if stamped := stampSessionEvent(cfg.OnEvent, cfg.SessionRole, cfg.Round, sessionID, cfg.Model); stamped != nil {
			stamped(ev)
		}
	}
	eventMu.Lock()
	eventSink = emit
	eventMu.Unlock()
	closeCurrent := func(current runtime.Session) {
		closeSessionBounded(current, cfg.SessionCloseTimeout, emit, cfg.SessionRole, cfg.Round, cfg.Model)
	}
	defer func() {
		sessionMu.RLock()
		current := activeSession
		sessionMu.RUnlock()
		closeCurrent(current)
	}()
	recovery := newSessionRecovery(
		cfg.Opener,
		sessionCfg,
		cfg.DiarySummary,
		retryExec,
		gates,
		strings.TrimSpace(cfg.BaseSession.ResumeSessionID) != "",
		emit,
		cfg.OnSessionOpened,
	)
	recoverSession := func(rctx context.Context, current runtime.Session, cause error, completedTurns int) (runtime.Session, bool, error) {
		fresh, recovered, recoverErr := recovery.recover(rctx, current, cause, completedTurns, closeCurrent)
		if recovered {
			sessionMu.Lock()
			activeSession = fresh
			activeSessionID = ""
			if fresh != nil {
				activeSessionID = fresh.ID()
			}
			sessionMu.Unlock()
		}
		return fresh, recovered, recoverErr
	}
	reopenSession := newSessionReopener(retryExec, cfg.Opener, sessionCfg, cfg.DiarySummary, cfg.OnSessionOpened, func(fresh runtime.Session) {
		sessionMu.Lock()
		activeSession = fresh
		activeSessionID = fresh.ID()
		sessionMu.Unlock()
	})

	maxProto := cfg.MaxProtocolAttempts
	if maxProto <= 0 {
		maxProto = workerspec.DefaultMaxProtocolAttempts
	}
	maxTurns := cfg.MaxTurns
	if maxTurns <= 0 {
		maxTurns = defaultMaxTurnsSafetyLimit
	}

	terminalTool := ToolSofaCompleteWork
	if hasTerminate {
		terminalTool = customTerminateToolName(cfg.ToolBindings)
	}

	outcome, err := driveTurnLoop(ctx, turnLoopParams{
		Session:             sess,
		RecoverSession:      recoverSession,
		ReopenSession:       reopenSession,
		CloseSession:        closeCurrent,
		Gates:               gates,
		RetryExec:           retryExec,
		InitialPrompt:       cfg.Prompt,
		MaxProtocolAttempts: maxProto,
		MaxTurns:            maxTurns,
		StallTimeout:        cfg.StallTimeout,
		CheckInterval:       cfg.WatchdogCheckInterval,
		OnEvent:             emit,
		AllowHumanPause:     true,
		HasCustomTerminate:  hasTerminate,
		IsQC:                false,
		NativeTerminalTool:  terminalTool,
	})
	if err != nil {
		sessionMu.RLock()
		sessionID := activeSessionID
		sessionMu.RUnlock()
		return WorkResult{
			SessionID:      sessionID,
			Diaries:        gates.Diaries(),
			QuotaRemaining: quota.Snapshot(),
		}, err
	}

	sessionMu.RLock()
	sessionID := activeSessionID
	sessionMu.RUnlock()
	return WorkResult{
		SessionID:      sessionID,
		Outcome:        outcome,
		Diaries:        gates.Diaries(),
		QuotaRemaining: quota.Snapshot(),
	}, nil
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

	quota, err := NewQuotaTracker(cfg.ToolCallQuota)
	if err != nil {
		return QCResult{}, err
	}
	// Custom-tool stdio is produced before the session is open, so the attributed sink is published
	// once emit exists, mirroring RunWorkPhase.
	var (
		qcEventMu   sync.Mutex
		qcEventSink func(runtime.Event)
	)
	qcForwardEvent := func(ev runtime.Event) {
		qcEventMu.Lock()
		sink := qcEventSink
		qcEventMu.Unlock()
		if sink != nil {
			sink(ev)
		}
	}
	gates := NewGateController(GateControllerConfig{
		Hooks:   cfg.Hooks,
		Quota:   quota,
		Now:     cfg.Now,
		OnEvent: qcForwardEvent,
		// QC guidance is review input only: the review session owns no board reply and cannot pause.
		SuppressHumanBoardGate: true,
	})

	retryExec, err := buildRetryExecutor(cfg.RetryPolicy, cfg.Sleep, cfg.Jitter)
	if err != nil {
		return QCResult{}, err
	}

	var (
		sessionMu       sync.RWMutex
		activeSession   runtime.Session
		activeSessionID string
	)
	readMCP := func(rctx context.Context, serverName, uri string) ([]runtime.MCPResourceContent, error) {
		sessionMu.RLock()
		s := activeSession
		sessionMu.RUnlock()
		if s == nil {
			return nil, errors.New("session is not open")
		}
		return s.ReadMCPResource(rctx, serverName, uri)
	}

	_, customSpecs, customHandlers, err := buildCustomAndMCPTools(gates, cfg.ToolExecutor, cfg.ToolBindings, cfg.MCPResources, cfg.ToolCallQuota, nil, readMCP)
	if err != nil {
		return QCResult{}, err
	}

	protoSpecs, protoHandlers := QCProtocolTools(gates, ledger)
	sessionCfg := assembleSessionConfig(cfg.BaseSession, gates, protoSpecs, protoHandlers, customSpecs, customHandlers)

	sess, _, err := retryExec.OpenWithRetry(ctx, cfg.Opener, sessionCfg, "")
	if err != nil {
		return QCResult{}, err
	}
	sessionMu.Lock()
	activeSession = sess
	activeSessionID = sess.ID()
	sessionMu.Unlock()
	notifySessionOpened(ctx, cfg.Opener, cfg.OnSessionOpened, sess.ID())
	emit := func(ev runtime.Event) {
		sessionMu.RLock()
		sessionID := activeSessionID
		sessionMu.RUnlock()
		if stamped := stampSessionEvent(cfg.OnEvent, cfg.SessionRole, cfg.Round, sessionID, cfg.Model); stamped != nil {
			stamped(ev)
		}
	}
	qcEventMu.Lock()
	qcEventSink = emit
	qcEventMu.Unlock()
	closeCurrent := func(current runtime.Session) {
		closeSessionBounded(current, cfg.SessionCloseTimeout, emit, cfg.SessionRole, cfg.Round, cfg.Model)
	}
	defer func() {
		sessionMu.RLock()
		current := activeSession
		sessionMu.RUnlock()
		closeCurrent(current)
	}()
	recovery := newSessionRecovery(
		cfg.Opener,
		sessionCfg,
		"",
		retryExec,
		gates,
		strings.TrimSpace(cfg.BaseSession.ResumeSessionID) != "",
		emit,
		cfg.OnSessionOpened,
	)
	recoverSession := func(rctx context.Context, current runtime.Session, cause error, completedTurns int) (runtime.Session, bool, error) {
		fresh, recovered, recoverErr := recovery.recover(rctx, current, cause, completedTurns, closeCurrent)
		if recovered {
			sessionMu.Lock()
			activeSession = fresh
			activeSessionID = ""
			if fresh != nil {
				activeSessionID = fresh.ID()
			}
			sessionMu.Unlock()
		}
		return fresh, recovered, recoverErr
	}
	reopenSession := newSessionReopener(retryExec, cfg.Opener, sessionCfg, "", cfg.OnSessionOpened, func(fresh runtime.Session) {
		sessionMu.Lock()
		activeSession = fresh
		activeSessionID = fresh.ID()
		sessionMu.Unlock()
	})

	maxProto := cfg.MaxProtocolAttempts
	if maxProto <= 0 {
		maxProto = workerspec.DefaultMaxProtocolAttempts
	}
	maxTurns := cfg.MaxTurns
	if maxTurns <= 0 {
		maxTurns = defaultMaxTurnsSafetyLimit
	}

	outcome, err := driveTurnLoop(ctx, turnLoopParams{
		Session:             sess,
		RecoverSession:      recoverSession,
		ReopenSession:       reopenSession,
		CloseSession:        closeCurrent,
		Gates:               gates,
		RetryExec:           retryExec,
		InitialPrompt:       cfg.Prompt,
		MaxProtocolAttempts: maxProto,
		MaxTurns:            maxTurns,
		StallTimeout:        cfg.StallTimeout,
		CheckInterval:       cfg.WatchdogCheckInterval,
		OnEvent:             emit,
		AllowHumanPause:     false,
		IsQC:                true,
		NativeTerminalTool:  ToolSofaQCSubmitVerdict,
	})
	if err != nil {
		sessionMu.RLock()
		sessionID := activeSessionID
		sessionMu.RUnlock()
		return QCResult{
			SessionID:      sessionID,
			OpenIssues:     ledger.OpenIssuesSnapshot(),
			AllIssues:      ledger.AllIssues(),
			QuotaRemaining: quota.Snapshot(),
		}, err
	}

	var verdict QCVerdict
	if outcome.QCVerdict != nil {
		verdict = *outcome.QCVerdict
	}

	sessionMu.RLock()
	sessionID := activeSessionID
	sessionMu.RUnlock()
	return QCResult{
		SessionID:      sessionID,
		Verdict:        verdict,
		OpenIssues:     ledger.OpenIssuesSnapshot(),
		AllIssues:      ledger.AllIssues(),
		Outcome:        outcome,
		QuotaRemaining: quota.Snapshot(),
	}, nil
}

// ArbitratorSessionConfig configures one read-only duo-review expert arbitration session.
type ArbitratorSessionConfig struct {
	Opener      runtime.Opener
	BaseSession runtime.SessionConfig
	Prompt      string
	Criteria    map[string]string
	// ExpertRole is the host-assigned role ("expert1" or "expert2"); it always overrides the
	// model-reported expert_role and defaults to "arbitrator" when empty.
	ExpertRole            string
	ToolExecutor          *toolruntime.Executor
	ToolBindings          []toolruntime.ToolBinding
	MCPResources          []toolruntime.MCPResourceSpec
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

	criteria := cfg.Criteria
	quota, err := NewQuotaTracker(cfg.ToolCallQuota)
	if err != nil {
		return ArbitratorResult{}, err
	}
	var (
		eventMu   sync.Mutex
		eventSink func(runtime.Event)
	)
	forwardEvent := func(ev runtime.Event) {
		eventMu.Lock()
		sink := eventSink
		eventMu.Unlock()
		if sink != nil {
			sink(ev)
		}
	}
	gates := NewGateController(GateControllerConfig{
		Hooks:   cfg.Hooks,
		Quota:   quota,
		Now:     cfg.Now,
		OnEvent: forwardEvent,
		// Expert arbitration is read-only review input: it owns no board reply and cannot pause.
		SuppressHumanBoardGate: true,
	})

	retryExec, err := buildRetryExecutor(cfg.RetryPolicy, cfg.Sleep, cfg.Jitter)
	if err != nil {
		return ArbitratorResult{}, err
	}

	role := cfg.ExpertRole
	if role == "" {
		role = "arbitrator"
	}

	var (
		sessionMu     sync.RWMutex
		activeSession runtime.Session
	)
	readMCP := func(rctx context.Context, serverName, uri string) ([]runtime.MCPResourceContent, error) {
		sessionMu.RLock()
		s := activeSession
		sessionMu.RUnlock()
		if s == nil {
			return nil, errors.New("session is not open")
		}
		return s.ReadMCPResource(rctx, serverName, uri)
	}

	_, customSpecs, customHandlers, err := buildCustomAndMCPTools(gates, cfg.ToolExecutor, cfg.ToolBindings, cfg.MCPResources, cfg.ToolCallQuota, nil, readMCP)
	if err != nil {
		return ArbitratorResult{}, err
	}

	protoSpecs, protoHandlers, state := ArbitratorProtocolTools(gates, criteria, role)
	sessionCfg := assembleSessionConfig(cfg.BaseSession, gates, protoSpecs, protoHandlers, customSpecs, customHandlers)

	sess, _, err := retryExec.OpenWithRetry(ctx, cfg.Opener, sessionCfg, "")
	if err != nil {
		return ArbitratorResult{}, err
	}
	sessionMu.Lock()
	activeSession = sess
	sessionMu.Unlock()
	emit := stampSessionEvent(cfg.OnEvent, cfg.SessionRole, cfg.Round, sess.ID(), cfg.Model)
	eventMu.Lock()
	eventSink = emit
	eventMu.Unlock()
	closeCurrent := func(current runtime.Session) {
		closeSessionBounded(current, cfg.SessionCloseTimeout, emit, cfg.SessionRole, cfg.Round, cfg.Model)
	}
	defer func() {
		sessionMu.RLock()
		current := activeSession
		sessionMu.RUnlock()
		closeCurrent(current)
	}()
	reopenSession := newSessionReopener(retryExec, cfg.Opener, sessionCfg, "", nil, func(fresh runtime.Session) {
		sessionMu.Lock()
		activeSession = fresh
		sessionMu.Unlock()
	})

	maxProto := cfg.MaxProtocolAttempts
	if maxProto <= 0 {
		maxProto = workerspec.DefaultMaxProtocolAttempts
	}
	maxTurns := cfg.MaxTurns
	if maxTurns <= 0 {
		maxTurns = defaultMaxTurnsSafetyLimit
	}

	outcome, err := driveTurnLoop(ctx, turnLoopParams{
		Session:             sess,
		ReopenSession:       reopenSession,
		CloseSession:        closeCurrent,
		Gates:               gates,
		RetryExec:           retryExec,
		InitialPrompt:       cfg.Prompt,
		MaxProtocolAttempts: maxProto,
		MaxTurns:            maxTurns,
		StallTimeout:        cfg.StallTimeout,
		CheckInterval:       cfg.WatchdogCheckInterval,
		OnEvent:             emit,
		AllowHumanPause:     false,
		ProtocolReminder:    arbitratorProtocolReminderPrompt(role),
		NativeTerminalTool:  ArbitratorOpinionToolName,
	})
	sessionMu.RLock()
	activeSessionID := activeSession.ID()
	sessionMu.RUnlock()
	result := ArbitratorResult{
		SessionID:      activeSessionID,
		Outcome:        outcome,
		QuotaRemaining: quota.Snapshot(),
	}
	if opinion, ok := state.Opinion(); ok {
		result.Opinion = opinion
	}
	if err != nil {
		return result, err
	}
	if !state.TurnDone() {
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

	gates := NewGateController(GateControllerConfig{
		Hooks:           cfg.Hooks,
		NegotiationOnly: true,
	})
	specs, handlers, state := WorkNegotiationProtocolTools(
		gates,
		cfg.Ledger,
		cfg.PendingIssueIDs,
		cfg.NegotiationRound,
	)
	sessionCfg := assembleNegotiationSessionConfig(cfg.BaseSession, gates, specs, handlers)

	retryExec, err := buildRetryExecutor(cfg.RetryPolicy, cfg.Sleep, cfg.Jitter)
	if err != nil {
		return NegotiationResult{}, err
	}
	sess, _, err := retryExec.OpenWithRetry(ctx, cfg.Opener, sessionCfg, "")
	if err != nil {
		return NegotiationResult{}, err
	}
	role := cfg.SessionRole
	if role == "" {
		role = "worker-negotiation"
	}
	var (
		activeMu      sync.Mutex
		activeSession = sess
	)
	emit := func(ev runtime.Event) {
		activeMu.Lock()
		sessionID := activeSession.ID()
		activeMu.Unlock()
		if stamped := stampSessionEvent(cfg.OnEvent, role, cfg.NegotiationRound, sessionID, cfg.Model); stamped != nil {
			stamped(ev)
		}
	}
	closeCurrent := func(current runtime.Session) {
		closeSessionBounded(current, cfg.SessionCloseTimeout, emit, role, cfg.NegotiationRound, cfg.Model)
	}
	defer func() {
		activeMu.Lock()
		current := activeSession
		activeMu.Unlock()
		closeCurrent(current)
	}()
	reopenSession := newSessionReopener(retryExec, cfg.Opener, sessionCfg, "", nil, func(fresh runtime.Session) {
		activeMu.Lock()
		activeSession = fresh
		activeMu.Unlock()
	})

	maxProto := cfg.MaxProtocolAttempts
	if maxProto <= 0 {
		maxProto = workerspec.DefaultMaxProtocolAttempts
	}
	maxTurns := cfg.MaxTurns
	if maxTurns <= 0 {
		maxTurns = defaultMaxTurnsSafetyLimit
	}
	outcome, err := driveTurnLoop(ctx, turnLoopParams{
		Session:             sess,
		ReopenSession:       reopenSession,
		CloseSession:        closeCurrent,
		Gates:               gates,
		RetryExec:           retryExec,
		InitialPrompt:       cfg.Prompt,
		MaxProtocolAttempts: maxProto,
		MaxTurns:            maxTurns,
		StallTimeout:        cfg.StallTimeout,
		CheckInterval:       cfg.WatchdogCheckInterval,
		OnEvent:             emit,
		ProtocolReminder:    workNegotiationReminderPrompt(),
		NativeTerminalTool:  ToolSofaQCRespondReview,
	})
	activeMu.Lock()
	activeSessionID := activeSession.ID()
	activeMu.Unlock()
	result := negotiationResultFromState(activeSessionID, outcome, state)
	if err != nil {
		return result, err
	}
	if !state.TurnDone() {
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

	gates := NewGateController(GateControllerConfig{Hooks: cfg.Hooks})
	specs, handlers, state := QCNegotiationProtocolTools(
		gates,
		cfg.Ledger,
		cfg.DisputedIssueIDs,
		cfg.NegotiationRound,
	)
	sessionCfg := assembleNegotiationSessionConfig(cfg.BaseSession, gates, specs, handlers)

	retryExec, err := buildRetryExecutor(cfg.RetryPolicy, cfg.Sleep, cfg.Jitter)
	if err != nil {
		return NegotiationResult{}, err
	}
	sess, _, err := retryExec.OpenWithRetry(ctx, cfg.Opener, sessionCfg, "")
	if err != nil {
		return NegotiationResult{}, err
	}
	role := cfg.SessionRole
	if role == "" {
		role = "qc-negotiation"
	}
	var (
		activeMu      sync.Mutex
		activeSession = sess
	)
	emit := func(ev runtime.Event) {
		activeMu.Lock()
		sessionID := activeSession.ID()
		activeMu.Unlock()
		if stamped := stampSessionEvent(cfg.OnEvent, role, cfg.NegotiationRound, sessionID, cfg.Model); stamped != nil {
			stamped(ev)
		}
	}
	closeCurrent := func(current runtime.Session) {
		closeSessionBounded(current, cfg.SessionCloseTimeout, emit, role, cfg.NegotiationRound, cfg.Model)
	}
	defer func() {
		activeMu.Lock()
		current := activeSession
		activeMu.Unlock()
		closeCurrent(current)
	}()
	reopenSession := newSessionReopener(retryExec, cfg.Opener, sessionCfg, "", nil, func(fresh runtime.Session) {
		activeMu.Lock()
		activeSession = fresh
		activeMu.Unlock()
	})

	maxProto := cfg.MaxProtocolAttempts
	if maxProto <= 0 {
		maxProto = workerspec.DefaultMaxProtocolAttempts
	}
	maxTurns := cfg.MaxTurns
	if maxTurns <= 0 {
		maxTurns = defaultMaxTurnsSafetyLimit
	}
	outcome, err := driveTurnLoop(ctx, turnLoopParams{
		Session:             sess,
		ReopenSession:       reopenSession,
		CloseSession:        closeCurrent,
		Gates:               gates,
		RetryExec:           retryExec,
		InitialPrompt:       cfg.Prompt,
		MaxProtocolAttempts: maxProto,
		MaxTurns:            maxTurns,
		StallTimeout:        cfg.StallTimeout,
		CheckInterval:       cfg.WatchdogCheckInterval,
		OnEvent:             emit,
		ProtocolReminder:    qcNegotiationReminderPrompt(cfg.DisputedIssueIDs),
		NativeTerminalTool:  ToolSofaQCResolveDisputes,
	})
	result := negotiationResultFromState(sess.ID(), outcome, state)
	if err != nil {
		return result, err
	}
	if !state.TurnDone() {
		return result, errors.New("qc negotiation ended without an accepted sofa_qc_resolve_disputes turn")
	}
	return result, nil
}

type turnLoopParams struct {
	Session             runtime.Session
	RecoverSession      func(ctx context.Context, current runtime.Session, cause error, completedTurns int) (runtime.Session, bool, error)
	ReopenSession       func(ctx context.Context, resumeSessionID string) (runtime.Session, error)
	CloseSession        func(runtime.Session)
	Gates               *GateController
	RetryExec           *RetryExecutor
	InitialPrompt       string
	MaxProtocolAttempts int
	MaxTurns            int
	StallTimeout        time.Duration
	CheckInterval       time.Duration
	OnEvent             func(runtime.Event)
	AllowHumanPause     bool
	HasCustomTerminate  bool
	IsQC                bool
	ProtocolReminder    string
	// NativeTerminalTool names the phase's native terminal tool so the
	// pseudo-XML corrective nudge can point at the real call.
	NativeTerminalTool string
}

func driveTurnLoop(ctx context.Context, p turnLoopParams) (PhaseOutcome, error) {
	scheduledSent := false
	nextPrompt := p.InitialPrompt
	protocolAttempts := 0
	turns := 0

	// Collect the assistant's plain text so a model that prints pseudo tool-call
	// XML (or mentions ToolSearch) instead of calling a native tool can be nudged
	// before it burns the whole max_protocol_attempts budget.
	var turnText strings.Builder
	forwardEvent := p.OnEvent
	p.OnEvent = func(ev runtime.Event) {
		switch ev.Kind {
		case runtime.EventAssistantMessage, runtime.EventAssistantMessageDelta:
			turnText.WriteString(ev.Text)
		}
		if forwardEvent != nil {
			forwardEvent(ev)
		}
	}

	for turns < p.MaxTurns {
		// Pre-turn interjections are merged into the single first prompt so a human message before the
		// first turn never consumes a dedicated turn nor causes InitialPrompt to be sent twice.
		if !scheduledSent {
			drained, err := p.Gates.DrainTurnInterjections(ctx)
			if err != nil {
				return PhaseOutcome{}, fmt.Errorf("drain pre-turn interjections: %w", err)
			}
			if len(drained) > 0 {
				nextPrompt = mergePreTurnInterjections(p.InitialPrompt, drained, p.Gates.MustPauseForHuman(), p.IsQC)
			}
			// A pause requested before the first turn still needs the task prompt, so the reminder is
			// appended instead of replacing it.
			if p.Gates.PauseRequested() {
				nextPrompt = appendPromptSection(nextPrompt, pauseReminderPrompt)
			}
			scheduledSent = true
		}

		wasCheckpointPending := p.Gates.CheckpointPending()
		wasMustPause := p.Gates.MustPauseForHuman()
		wasPauseRequested := p.Gates.PauseRequested()

		turnText.Reset()
		summary, err := runOneTurn(ctx, p, nextPrompt)
		if err != nil {
			if p.RecoverSession != nil {
				next, recovered, recoverErr := p.RecoverSession(ctx, p.Session, err, turns)
				if recoverErr != nil {
					return PhaseOutcome{}, recoverErr
				}
				if recovered {
					p.Session = next
					continue
				}
			}
			return PhaseOutcome{}, err
		}
		turns++

		if out, ok := p.Gates.Outcome(); ok {
			return out, nil
		}

		acc := p.Gates.EndTurn()
		pseudoTrigger := detectPseudoToolCall(turnAssistantText(summary.FinalContent, turnText.String()))

		switch {
		case p.Gates.PauseRequested():
			// The reminder is a protocol instruction, so repeating it without a hand-off burns the
			// protocol budget instead of looping until the max-turn ceiling.
			if wasPauseRequested {
				protocolAttempts++
			}
			nextPrompt = pauseReminderPrompt
		case p.Gates.CheckpointPending():
			if wasCheckpointPending && acc.CheckpointCalls == 0 {
				protocolAttempts++
			}
			nextPrompt = checkpointReminderPrompt()
		case p.Gates.MustPauseForHuman():
			if wasMustPause && acc.BusinessToolCalls == 0 && acc.CheckpointCalls == 0 {
				protocolAttempts++
			}
			nextPrompt = humanPauseReminderPrompt()
		default:
			if acc.RejectedHandoffs > 0 || (acc.BusinessToolCalls == 0 && acc.CheckpointCalls == 0) {
				protocolAttempts++
			}
			if p.ProtocolReminder != "" {
				nextPrompt = p.ProtocolReminder
			} else if p.IsQC {
				nextPrompt = qcProtocolReminderPrompt()
			} else {
				nextPrompt = workContinuationPrompt(p.HasCustomTerminate, acc.RejectedHandoffs > 0)
			}
		}

		// A turn that emitted no structured tool call but printed pseudo tool-call
		// syntax gets a targeted correction instead of the generic continuation
		// reminder, while still consuming a protocol attempt.
		if pseudoTrigger != pseudoToolCallNone && acc.BusinessToolCalls == 0 && acc.CheckpointCalls == 0 {
			nextPrompt = pseudoToolCallNudgePrompt(pseudoTrigger, p.NativeTerminalTool)
		}

		if protocolAttempts > p.MaxProtocolAttempts {
			return PhaseOutcome{}, fmt.Errorf("%w (attempts=%d, max=%d)", ErrProtocolAttemptsExhausted, protocolAttempts, p.MaxProtocolAttempts)
		}
	}

	return PhaseOutcome{}, fmt.Errorf("%w: exceeded max turn safety ceiling (%d)", ErrProtocolAttemptsExhausted, p.MaxTurns)
}

func assembleNegotiationSessionConfig(
	base runtime.SessionConfig,
	gates *GateController,
	protoSpecs []runtime.HostToolSpec,
	protoHandlers map[string]runtime.ToolHandler,
) runtime.SessionConfig {
	cfg := base
	cfg.HostTools = slices.Clone(protoSpecs)
	cfg.ToolHandlers = make(map[string]runtime.ToolHandler, len(protoHandlers))
	for name, handler := range protoHandlers {
		cfg.ToolHandlers[name] = handler
	}
	cfg.PreToolUseHook = gates.PreToolUse
	cfg.PostToolUseHook = gates.PostToolUse
	return cfg
}

func negotiationResultFromState(sessionID string, outcome PhaseOutcome, state *NegotiationTurnState) NegotiationResult {
	return NegotiationResult{
		SessionID:     sessionID,
		Outcome:       outcome,
		AcceptedIDs:   state.AcceptedIDs(),
		DisputedIDs:   state.DisputedIDs(),
		UpheldIDs:     state.UpheldIDs(),
		WithdrawnIDs:  state.WithdrawnIDs(),
		DowngradedIDs: state.DowngradedIDs(),
	}
}

// stampSessionEvent wraps a forwarded-event callback so every event carries the emitting session's
// role, round, id, and model. It returns the callback untouched when no attribution is configured so
// legacy behavior stays byte-identical.
func stampSessionEvent(fn func(runtime.Event), role string, round int, sessionID, model string) func(runtime.Event) {
	if fn == nil {
		return nil
	}
	if role == "" && round <= 0 && model == "" {
		return fn
	}
	return func(ev runtime.Event) {
		ev.SessionRole = role
		ev.Round = round
		ev.SessionID = sessionID
		ev.Model = model
		fn(ev)
	}
}

// closeSessionBounded closes sess with a hard deadline so a wedged harness can never block the
// phase from returning. The Close call runs in its own goroutine because a blocking gRPC client or
// mock may ignore context cancellation entirely; the caller only waits until the deadline. A
// timeout or close error is reported through onEvent as a single warning event and never overwrites
// an already-successful phase result.
func closeSessionBounded(sess runtime.Session, timeout time.Duration, onEvent func(runtime.Event), role string, round int, model string) {
	if sess == nil {
		return
	}
	effective := timeout
	if effective <= 0 {
		effective = defaultSessionCloseTimeout
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), effective)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- sess.Close(closeCtx)
	}()

	select {
	case err := <-done:
		if err != nil {
			emitSessionWarning(onEvent, role, round, model, fmt.Sprintf("session close failed: %v", err))
		}
	case <-closeCtx.Done():
		emitSessionWarning(onEvent, role, round, model, fmt.Sprintf("session close timed out after %s: %v", effective, closeCtx.Err()))
	}
}

func emitSessionWarning(onEvent func(runtime.Event), role string, round int, model, text string) {
	if onEvent == nil {
		return
	}
	onEvent(runtime.Event{
		Kind:        runtime.EventSessionWarning,
		SessionRole: role,
		Round:       round,
		Model:       model,
		Text:        text,
	})
}

func runOneTurn(ctx context.Context, p turnLoopParams, prompt string) (runtime.TurnSummary, error) {
	p.Gates.BeginTurn()
	return p.RetryExec.RunTurnWithRetryAndWatchdog(ctx, p.Session, prompt, WatchdogTurnOptions{
		Gates:         p.Gates,
		StallTimeout:  p.StallTimeout,
		CheckInterval: p.CheckInterval,
		OnEvent:       p.OnEvent,
		Reopen:        p.ReopenSession,
		CloseSession:  p.CloseSession,
	})
}

// newSessionReopener reopens a dead harness session through the phase Opener. The latest session ID
// is passed as ResumeSessionID; a changed ID updates the caller's active pointer and reports
// OnSessionOpened.
func newSessionReopener(
	retryExec *RetryExecutor,
	opener runtime.Opener,
	base runtime.SessionConfig,
	diarySummary string,
	onSessionOpened func(sessionID string, caps runtime.Capabilities),
	setActive func(runtime.Session),
) func(ctx context.Context, resumeSessionID string) (runtime.Session, error) {
	return func(ctx context.Context, resumeSessionID string) (runtime.Session, error) {
		cfg := base
		cfg.SessionID = ""
		cfg.ResumeSessionID = resumeSessionID
		fresh, _, err := retryExec.OpenWithRetry(ctx, opener, cfg, diarySummary)
		if err != nil {
			return nil, err
		}
		if setActive != nil {
			setActive(fresh)
		}
		if fresh.ID() != resumeSessionID {
			notifySessionOpened(ctx, opener, onSessionOpened, fresh.ID())
		}
		return fresh, nil
	}
}

func buildRetryExecutor(policy provider.RetryPolicy, sleep func(context.Context, time.Duration) error, jitter func(time.Duration) time.Duration) (*RetryExecutor, error) {
	if policy.Interval == 0 && policy.MaxInterval == 0 && policy.LifecycleRetries == 0 && policy.ModelCallRetries == 0 && len(policy.ErrorMessageRegex) == 0 {
		policy = provider.DefaultRetryPolicy()
	}
	exec, err := NewRetryExecutor(policy)
	if err != nil {
		return nil, err
	}
	if sleep != nil {
		exec.Sleep = sleep
	}
	if jitter != nil {
		exec.Jitter = jitter
	}
	return exec, nil
}

func buildCustomAndMCPTools(
	gates *GateController,
	exec *toolruntime.Executor,
	bindings []toolruntime.ToolBinding,
	mcpResources []toolruntime.MCPResourceSpec,
	quotaLimits map[string]int,
	writablePaths []string,
	readMCP toolruntime.MCPResourceReadFunc,
) (bool, []runtime.HostToolSpec, map[string]runtime.ToolHandler, error) {
	specs := make([]runtime.HostToolSpec, 0, len(bindings)+1)
	handlers := make(map[string]runtime.ToolHandler, len(bindings)+1)
	hasTerminate := false

	for _, b := range bindings {
		spec, err := toolruntime.HostToolSpec(b)
		if err != nil {
			return false, nil, nil, err
		}
		specs = append(specs, spec)
		quotaKey := resolveQuotaKey(b, quotaLimits)
		if b.Terminate {
			hasTerminate = true
			handlers[spec.Name] = WrapCustomTerminateHandler(gates, exec, b, quotaKey, writablePaths)
		} else {
			bindingCopy := b
			handlers[spec.Name] = gates.WrapHostTool(spec.Name, HostToolBusiness, quotaKey, func(ctx context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
				if exec == nil {
					msg := fmt.Sprintf("tool executor is not configured for tool %q", bindingCopy.EffectiveName())
					return runtime.ToolOutput{ResultType: runtime.HostToolResultFailure, TextResultForLLM: msg, HandlerError: msg}, nil
				}
				obsCtx := toolruntime.WithToolOutputObserver(ctx, call.ToolCallID, func(chunk toolruntime.ToolOutputChunk) {
					gates.EmitToolOutput(chunk.CallID, chunk.ToolName, chunk.Text)
				})
				return exec.Handler(bindingCopy)(obsCtx, call)
			})
		}
	}

	if mcpTool, ok := toolruntime.NewMCPResourceReader(mcpResources, readMCP); ok {
		spec := mcpTool.HostToolSpec()
		specs = append(specs, spec)
		handlers[spec.Name] = gates.WrapHostTool(spec.Name, HostToolReadOnly, spec.Name, mcpTool.Handler())
	}

	return hasTerminate, specs, handlers, nil
}

func resolveQuotaKey(b toolruntime.ToolBinding, limits map[string]int) string {
	eff := b.EffectiveName()
	if _, ok := limits[eff]; ok {
		return eff
	}
	if b.Spec.ID != "" {
		if _, ok := limits[b.Spec.ID]; ok {
			return b.Spec.ID
		}
	}
	return eff
}

func assembleSessionConfig(
	base runtime.SessionConfig,
	gates *GateController,
	protoSpecs []runtime.HostToolSpec,
	protoHandlers map[string]runtime.ToolHandler,
	customSpecs []runtime.HostToolSpec,
	customHandlers map[string]runtime.ToolHandler,
) runtime.SessionConfig {
	cfg := base
	cfg.HostTools = make([]runtime.HostToolSpec, 0, len(base.HostTools)+len(protoSpecs)+len(customSpecs))
	cfg.HostTools = append(cfg.HostTools, base.HostTools...)
	cfg.HostTools = append(cfg.HostTools, customSpecs...)
	cfg.HostTools = append(cfg.HostTools, protoSpecs...)

	cfg.ToolHandlers = make(map[string]runtime.ToolHandler, len(base.ToolHandlers)+len(protoHandlers)+len(customHandlers))
	for k, h := range base.ToolHandlers {
		cfg.ToolHandlers[k] = h
	}
	for k, h := range customHandlers {
		cfg.ToolHandlers[k] = h
	}
	for k, h := range protoHandlers {
		cfg.ToolHandlers[k] = h
	}

	cfg.PreToolUseHook = gates.PreToolUse
	cfg.PostToolUseHook = gates.PostToolUse
	return cfg
}

func customTerminateToolName(bindings []toolruntime.ToolBinding) string {
	for _, b := range bindings {
		if b.Terminate {
			if name := b.EffectiveName(); name != "" {
				return name
			}
		}
	}
	return ToolSofaCompleteWork
}

func collectAgentEscalatedFallbacks(fallbacks []workerspec.FallbackConfig) []string {
	var names []string
	for _, fb := range fallbacks {
		if slices.Contains(fb.On, "agent_escalated") {
			names = append(names, fb.Name)
		}
	}
	return names
}

// mergePreTurnInterjections appends every drained board message to the scheduled prompt and
// adds the confirmation instruction when the human is still waiting for an answer. MCP-authored
// messages are fenced and switch the section header to the neutral board wording. A QC session never
// posts to the board and never parks for a human, so its guidance is worded as review input only.
func mergePreTurnInterjections(initialPrompt string, items []HumanInterjection, waitForConfirmation, qc bool) string {
	header := "## Latest Human Board Messages"
	for _, item := range items {
		if item.Source.EffectiveKind() == CallerKindMCP {
			header = "## Latest Board Messages"
			break
		}
	}
	var b strings.Builder
	b.WriteString(initialPrompt)
	b.WriteString("\n\n")
	b.WriteString(header)
	b.WriteString("\n")
	for _, item := range items {
		b.WriteString("- ")
		if item.ID != "" {
			fmt.Fprintf(&b, "(%s) ", item.ID)
		}
		b.WriteString(FormatInterjectionForLLM(item))
		if item.WaitForConfirmation && !qc {
			b.WriteString(" [WAIT_FOR_CONFIRMATION: answer the human and call sofa_pause_for_human]")
		}
		b.WriteString("\n")
	}
	if qc {
		b.WriteString("\nThe messages above are scoped to this review session: factor them into the audit. The QC session cannot post to the node board or pause for a human.")
	} else if waitForConfirmation {
		b.WriteString("\nConfirmation is required: answer the human using read-only inspection only and then call sofa_pause_for_human. Do not modify files or complete work yet.")
	} else {
		b.WriteString("\nRespond to each message with sofa_post_message before completing work.")
	}
	return b.String()
}

// pauseReminderPrompt is the single instruction repeated while the controller waits for the pause
// hand-off. It forbids every other tool so the Agent cannot keep editing the workspace with tools the
// pause gate would deny anyway.
const pauseReminderPrompt = "The run controller has requested a pause. Do not call any other tool. " +
	"Call " + ToolSofaPause + " now with a structured diary entry (completed and next_steps) so your progress " +
	"is saved and control returns to the controller. If you have not started yet, pass an empty completed " +
	"array and describe your planned first steps in next_steps."

// appendPromptSection appends a protocol instruction to a prompt without dropping the original task.
func appendPromptSection(prompt, section string) string {
	if strings.TrimSpace(section) == "" {
		return prompt
	}
	if strings.TrimSpace(prompt) == "" {
		return section
	}
	return prompt + "\n\n" + section
}

func checkpointReminderPrompt() string {
	return "A periodic checkpoint is required before any further tool calls. Call sofa_checkpoint with a structured diary entry (completed, next_steps, and relevant evidence) now."
}

func humanPauseReminderPrompt() string {
	return "Human confirmation is required before proceeding. Provide your answer to the operator and call sofa_pause_for_human with a clear reason."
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

func qcProtocolReminderPrompt() string {
	return "Continue your QC audit. Record any defects with sofa_qc_open_issues, verify and close fixed issues with sofa_qc_resolve_issues, and conclude by calling sofa_qc_submit_verdict."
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
