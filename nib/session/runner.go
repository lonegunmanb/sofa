package session

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
	turngatedomain "github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
	nibspec "github.com/lonegunmanb/sofa/nib/spec"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
)

const (
	defaultMaxTurnsSafetyLimit      = 1000
	defaultSessionCloseTimeout      = 10 * time.Second
	maxConsecutiveOutputTruncations = 3
	maxOutputTruncationsPerPhase    = 8
)

// WorkSessionConfig configures a single Work session execution loop.
type WorkSessionConfig struct {
	Opener       runtime.Opener
	BaseSession  runtime.SessionConfig
	Prompt       string
	DiarySummary string
	// InitialRecentDiaries seeds the bounded recent checkpoint diary window restored from persisted
	// checkpoints. It is ignored for read-only session roles.
	InitialRecentDiaries []TimelineCheckpoint
	ToolExecutor         *toolruntime.Executor
	ToolBindings         []toolruntime.ToolBinding
	MCPResources         []toolruntime.MCPResourceSpec
	WritablePaths        []string
	// WorkspaceProbe supplies physical workspace fingerprints for read-budget settlement.
	WorkspaceProbe WorkspaceProbe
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
	// Ledger mounts the read-only sofa_qc_list_issues tool when non-nil.
	Ledger QCLedger
	// StripRepairHints omits repair_hint from sofa_qc_list_issues during post-arbitration rework.
	StripRepairHints      bool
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
	Opener      runtime.Opener
	BaseSession runtime.SessionConfig
	Prompt      string
	Ledger      QCLedger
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
	QCReprosDir   string
	ToolExecutor  *toolruntime.Executor
	ToolBindings  []toolruntime.ToolBinding
	MCPResources  []toolruntime.MCPResourceSpec
	// WorkspaceProbe supplies an optional read-only physical fingerprint for snapshot dedup.
	WorkspaceProbe WorkspaceProbe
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
	Ledger                QCLedger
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
	Ledger                QCLedger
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
type eventRelay struct {
	mu   sync.Mutex
	sink func(runtime.Event)
}

func (r *eventRelay) forward(ev runtime.Event) {
	r.mu.Lock()
	sink := r.sink
	r.mu.Unlock()
	if sink != nil {
		sink(ev)
	}
}

func (r *eventRelay) set(sink func(runtime.Event)) {
	r.mu.Lock()
	r.sink = sink
	r.mu.Unlock()
}

type sessionHolder struct {
	mu      sync.RWMutex
	session runtime.Session
	id      string
}

func (h *sessionHolder) set(sess runtime.Session) {
	h.mu.Lock()
	h.session = sess
	h.id = ""
	if sess != nil {
		h.id = sess.ID()
	}
	h.mu.Unlock()
}

func (h *sessionHolder) current() runtime.Session {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.session
}

func (h *sessionHolder) sessionID() string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.id
}

func (h *sessionHolder) readMCP(ctx context.Context, serverName, uri string) ([]runtime.MCPResourceContent, error) {
	sess := h.current()
	if sess == nil {
		return nil, errors.New("session is not open")
	}
	return sess.ReadMCPResource(ctx, serverName, uri)
}

type workPhaseSetup struct {
	quota        *QuotaTracker
	gates        *GateController
	retryExec    *RetryExecutor
	sessionCfg   runtime.SessionConfig
	hasTerminate bool
	relay        *eventRelay
}

type openedPhaseSession struct {
	session                    runtime.Session
	emit                       func(runtime.Event)
	closeCurrent               func(runtime.Session)
	recover                    func(context.Context, runtime.Session, error, int) (runtime.Session, bool, error)
	reopen                     func(context.Context, string) (runtime.Session, error)
	holder                     *sessionHolder
	maxProtocol                int
	maxTurns                   int
	terminalTool               string
	diarySummaryInSystemPrompt bool
}

func resolvePhaseTurnLimits(maxProtocol, maxTurns int) (int, int) {
	if maxProtocol <= 0 {
		maxProtocol = nibspec.DefaultMaxProtocolAttempts
	}
	if maxTurns <= 0 {
		maxTurns = defaultMaxTurnsSafetyLimit
	}
	return maxProtocol, maxTurns
}

func RunWorkPhase(ctx context.Context, cfg WorkSessionConfig) (WorkResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Opener == nil {
		return WorkResult{}, errors.New("work session opener is required")
	}
	holder := &sessionHolder{}
	setup, err := prepareWorkPhase(cfg, holder)
	if err != nil {
		return WorkResult{}, err
	}
	opened, err := openWorkPhaseSession(ctx, cfg, setup, holder)
	if err != nil {
		return WorkResult{}, err
	}
	defer func() { opened.closeCurrent(holder.current()) }()
	outcome, err := driveWorkPhase(ctx, cfg, setup, opened)
	return workPhaseResult(holder, setup, outcome, err)
}

func driveWorkPhase(
	ctx context.Context,
	cfg WorkSessionConfig,
	setup *workPhaseSetup,
	opened *openedPhaseSession,
) (PhaseOutcome, error) {
	return driveTurnLoop(ctx, turnLoopParams{
		Session:                    opened.session,
		RecoverSession:             opened.recover,
		ReopenSession:              opened.reopen,
		CloseSession:               opened.closeCurrent,
		Gates:                      setup.gates,
		RetryExec:                  setup.retryExec,
		InitialPrompt:              cfg.Prompt,
		MaxProtocolAttempts:        opened.maxProtocol,
		MaxTurns:                   opened.maxTurns,
		StallTimeout:               cfg.StallTimeout,
		CheckInterval:              cfg.WatchdogCheckInterval,
		OnEvent:                    opened.emit,
		AllowHumanPause:            true,
		HasCustomTerminate:         setup.hasTerminate,
		IsQC:                       false,
		NativeTerminalTool:         opened.terminalTool,
		DiarySummaryInSystemPrompt: opened.diarySummaryInSystemPrompt,
		RotateForContextHandoff: func(rctx context.Context) (runtime.Session, func(runtime.Event), string, error) {
			return rotateSessionForContextHandoff(rctx, cfg, setup, opened)
		},
	})
}

func prepareWorkPhase(cfg WorkSessionConfig, holder *sessionHolder) (*workPhaseSetup, error) {
	quota, err := NewQuotaTracker(cfg.ToolCallQuota)
	if err != nil {
		return nil, err
	}
	relay := &eventRelay{}
	gates := NewGateController(GateControllerConfig{
		Hooks:                           cfg.Hooks,
		Quota:                           quota,
		CheckpointEveryRounds:           cfg.CheckpointEveryRounds,
		CheckpointToolCalls:             cfg.CheckpointToolCalls,
		CheckpointInterval:              cfg.CheckpointInterval,
		NoChangeCheckpointSoftThreshold: cfg.NoChangeCheckpointSoftThreshold,
		NoChangeCheckpointHardThreshold: cfg.NoChangeCheckpointHardThreshold,
		WorkspaceProbe:                  cfg.WorkspaceProbe,
		PermissionMode:                  cfg.BaseSession.PermissionMode,
		ReadOnlyCallCap:                 cfg.ReadOnlyCallCap,
		PostCommitStallSoftThreshold:    cfg.PostCommitStallSoftThreshold,
		PostCommitStallHardThreshold:    cfg.PostCommitStallHardThreshold,
		Now:                             cfg.Now,
		WritablePaths:                   cfg.WritablePaths,
		SessionRole:                     cfg.SessionRole,
		InitialRecentDiaries:            cfg.InitialRecentDiaries,
		InitialUnrepliedHumanCount:      cfg.InitialUnrepliedHumanCount,
		BoardHooks:                      cfg.BoardHooks,
		PauseRequested:                  cfg.PauseRequested,
		OnEvent:                         relay.forward,
	})
	retryExec, err := buildRetryExecutor(cfg.RetryPolicy, cfg.Sleep, cfg.Jitter)
	if err != nil {
		return nil, err
	}
	hasTerminate, customSpecs, customHandlers, err := buildCustomAndMCPTools(
		gates, cfg.ToolExecutor, cfg.ToolBindings, cfg.MCPResources, cfg.ToolCallQuota, cfg.WritablePaths, holder.readMCP,
	)
	if err != nil {
		return nil, err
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
		Ledger:                  cfg.Ledger,
		StripRepairHints:        cfg.StripRepairHints,
	})
	sessionCfg := assembleSessionConfig(cfg.BaseSession, gates, protoSpecs, protoHandlers, customSpecs, customHandlers)
	return &workPhaseSetup{
		quota:        quota,
		gates:        gates,
		retryExec:    retryExec,
		sessionCfg:   sessionCfg,
		hasTerminate: hasTerminate,
		relay:        relay,
	}, nil
}

func openWorkPhaseSession(
	ctx context.Context,
	cfg WorkSessionConfig,
	setup *workPhaseSetup,
	holder *sessionHolder,
) (*openedPhaseSession, error) {
	initialDiarySummary := effectiveWorkDiarySummary(setup.gates, cfg.SessionRole, cfg.DiarySummary)
	sess, effectiveCfg, err := setup.retryExec.OpenWithRetry(ctx, cfg.Opener, setup.sessionCfg, initialDiarySummary)
	if err != nil {
		return nil, err
	}
	namespace := effectiveHostToolNamespace(effectiveCfg.HostToolNamespace, setup.sessionCfg.HostToolNamespace)
	if err := bindOpenedSessionGates(ctx, cfg.Opener, setup.gates, sess, namespace); err != nil {
		closeSessionBounded(sess, cfg.SessionCloseTimeout, nil, cfg.SessionRole, cfg.Round, cfg.Model)
		return nil, err
	}
	diaryInSystemPrompt := initialDiarySummary != "" && strings.Contains(effectiveCfg.SystemPrompt, initialDiarySummary)
	holder.set(sess)
	emit := newWorkSessionEmitter(cfg, setup, holder, setup.gates.SessionGeneration())
	setup.relay.set(emit)
	setup.gates.SeedWorkspaceBaseline(ctx)
	notifySessionOpened(ctx, cfg.Opener, cfg.OnSessionOpened, sess.ID())
	relayEmit := setup.relay.forward
	closeCurrent := func(current runtime.Session) {
		closeSessionBounded(current, cfg.SessionCloseTimeout, relayEmit, cfg.SessionRole, cfg.Round, cfg.Model)
	}
	recovery := newSessionRecovery(
		cfg.Opener, setup.sessionCfg, initialDiarySummary, setup.retryExec, setup.gates,
		strings.TrimSpace(cfg.BaseSession.ResumeSessionID) != "", relayEmit, cfg.OnSessionOpened,
	)
	recovery.sessionRole = cfg.SessionRole
	recoverSession := func(rctx context.Context, current runtime.Session, cause error, completedTurns int) (runtime.Session, bool, error) {
		fresh, recovered, recoverErr := recovery.recover(rctx, current, cause, completedTurns, closeCurrent)
		if recovered && recoverErr == nil {
			if bindErr := bindOpenedSessionGates(rctx, cfg.Opener, setup.gates, fresh, namespace); bindErr != nil {
				closeCurrent(fresh)
				return nil, true, bindErr
			}
			holder.set(fresh)
		}
		return fresh, recovered, recoverErr
	}
	setActive := func(next runtime.Session) error {
		if err := bindOpenedSessionGates(ctx, cfg.Opener, setup.gates, next, namespace); err != nil {
			return err
		}
		holder.set(next)
		return nil
	}
	reopenSession := newSessionReopenerWithSummary(
		setup.retryExec, cfg.Opener, setup.sessionCfg,
		func() string { return effectiveWorkDiarySummary(setup.gates, cfg.SessionRole, cfg.DiarySummary) },
		cfg.OnSessionOpened, setActive,
	)
	maxProto, maxTurns := resolvePhaseTurnLimits(cfg.MaxProtocolAttempts, cfg.MaxTurns)
	terminalTool := ToolSofaCompleteWork
	if setup.hasTerminate {
		terminalTool = customTerminateToolName(cfg.ToolBindings)
	}
	return &openedPhaseSession{
		session:                    sess,
		emit:                       emit,
		closeCurrent:               closeCurrent,
		recover:                    recoverSession,
		reopen:                     reopenSession,
		holder:                     holder,
		maxProtocol:                maxProto,
		maxTurns:                   maxTurns,
		terminalTool:               terminalTool,
		diarySummaryInSystemPrompt: diaryInSystemPrompt,
	}, nil
}

func newWorkSessionEmitter(
	cfg WorkSessionConfig,
	setup *workPhaseSetup,
	holder *sessionHolder,
	gen uint64,
) func(runtime.Event) {
	return func(ev runtime.Event) {
		if setup.gates != nil && setup.gates.ObserveSessionEvent(gen, ev) {
			setup.gates.EnqueueCompactionRecoverySnapshot()
		}
		if stamped := stampSessionEvent(cfg.OnEvent, cfg.SessionRole, cfg.Round, holder.sessionID(), cfg.Model); stamped != nil {
			stamped(ev)
		}
	}
}

func rotateSessionForContextHandoff(
	ctx context.Context,
	cfg WorkSessionConfig,
	setup *workPhaseSetup,
	opened *openedPhaseSession,
) (runtime.Session, func(runtime.Event), string, error) {
	if opened.holder == nil || opened.holder.current() == nil {
		return nil, nil, "", errors.New("context handoff rotation requires an active session holder")
	}
	forcedLedgerHandoff := setup.gates.ForcedLedgerHandoff()
	opened.closeCurrent(opened.holder.current())
	setup.gates.AdvanceGeneration()
	nextEmit := newWorkSessionEmitter(cfg, setup, opened.holder, setup.gates.SessionGeneration())
	setup.relay.set(nextEmit)
	snap := setup.gates.SampleHandoffWorkspaceSnapshot(ctx)
	fresh, err := openFreshHandoffSession(ctx, cfg, setup)
	if err != nil {
		return nil, nil, "", err
	}
	opened.holder.set(fresh)
	notifySessionOpened(ctx, cfg.Opener, cfg.OnSessionOpened, fresh.ID())
	prompt := buildWatermarkHandoffPrompt(cfg.Prompt, setup.gates, snap, forcedLedgerHandoff)
	opened.session = fresh
	opened.emit = nextEmit
	return fresh, nextEmit, prompt, nil
}

func openFreshHandoffSession(
	ctx context.Context,
	cfg WorkSessionConfig,
	setup *workPhaseSetup,
) (runtime.Session, error) {
	freshCfg := setup.sessionCfg
	freshCfg.SessionID = ""
	freshCfg.ResumeSessionID = ""
	fresh, effectiveCfg, err := setup.retryExec.OpenWithRetry(ctx, cfg.Opener, freshCfg, "")
	if err != nil {
		return nil, fmt.Errorf("open fresh session after context handoff: %w", err)
	}
	namespace := effectiveHostToolNamespace(effectiveCfg.HostToolNamespace, setup.sessionCfg.HostToolNamespace)
	if err := bindOpenedSessionGates(ctx, cfg.Opener, setup.gates, fresh, namespace); err != nil {
		closeSessionBounded(fresh, 0, nil, "", 0, "")
		return nil, fmt.Errorf("bind fresh session after context handoff: %w", err)
	}
	return fresh, nil
}

func buildWatermarkHandoffPrompt(
	initialPrompt string,
	gates *GateController,
	snap WorkspaceSnapshot,
	forcedLedgerHandoff bool,
) string {
	sections := make([]string, 0, 5)
	sections = append(sections,
		"[HARNESS CONTEXT HANDOFF]\nA fresh 0%-load session continues after the 80% context watermark checkpoint. Use the persisted facts below before re-reading files.",
		"## 1. Original Task Goal\n"+strings.TrimSpace(initialPrompt),
		"## 2. Persisted Handoff Facts\n"+handoffFactsSection(gates, forcedLedgerHandoff),
		"## 3. Workspace Diff & Recent Commits\n"+handoffWorkspaceChangesSection(snap),
		"## 4. Workspace Status & Pending Human Messages\n"+handoffStatusSection(gates, snap),
	)
	return strings.Join(sections, "\n\n")
}

func handoffFactsSection(gates *GateController, forcedLedgerHandoff bool) string {
	if gates == nil {
		return "(no persisted facts available)"
	}
	if forcedLedgerHandoff {
		if ledger := strings.TrimSpace(gates.FactLedgerSnapshot()); ledger != "" {
			return ledger
		}
		return "(no execution fact ledger recorded; inspect only targeted files as needed)"
	}
	if diary := strings.TrimSpace(FormatHandoffDiarySummary(gates.RecentDiaries())); diary != "" {
		return diary
	}
	if ledger := strings.TrimSpace(gates.FactLedgerSnapshot()); ledger != "" {
		return ledger
	}
	return "(no diary or fact ledger recorded; inspect only targeted files as needed)"
}

func handoffWorkspaceChangesSection(snap WorkspaceSnapshot) string {
	var b strings.Builder
	if diff := strings.TrimSpace(snap.DiffStat); diff != "" {
		b.WriteString("### DiffStat\n")
		b.WriteString(diff)
		b.WriteString("\n")
	}
	if commits := strings.TrimSpace(snap.RecentCommits); commits != "" {
		b.WriteString("### Recent Commits\n")
		b.WriteString(commits)
		b.WriteString("\n")
	}
	if b.Len() == 0 {
		return "(workspace diff and recent commits unavailable)"
	}
	return strings.TrimSpace(b.String())
}

func handoffStatusSection(gates *GateController, snap WorkspaceSnapshot) string {
	var b strings.Builder
	status := strings.TrimSpace(snap.StatusShort)
	if status == "" {
		b.WriteString("(working tree clean or status unavailable)")
	} else {
		b.WriteString("```\n")
		b.WriteString(status)
		b.WriteString("\n```")
	}
	if gates != nil {
		if pending := gates.PendingTurnInterjections(); len(pending) > 0 {
			b.WriteString("\n\n")
			b.WriteString(formatInterjectionsContext(pending))
		}
		gates.MarkRecoveryInterjectionsDelivered()
	}
	return b.String()
}

func buildBlindDenyFeedbackPrompt(reasons []string) string {
	var b strings.Builder
	b.WriteString("[HARNESS GATE FEEDBACK]\n")
	b.WriteString("The host interrupted the previous turn because PreToolUse deny reasons cannot be surfaced inline. Apply these gate decisions in the next turn:")
	seen := make(map[string]struct{}, len(reasons))
	for _, reason := range reasons {
		reason = strings.TrimSpace(reason)
		if reason == "" {
			continue
		}
		if _, ok := seen[reason]; ok {
			continue
		}
		seen[reason] = struct{}{}
		b.WriteString("\n- ")
		b.WriteString(reason)
	}
	return b.String()
}

func effectiveWorkDiarySummary(gates *GateController, role, fallback string) string {
	if isReadOnlyCheckpointRole(role) || gates.isReadOnlyRole() {
		return ""
	}
	if gates != nil {
		if summary := gates.RecentDiarySummary(); summary != "" {
			return summary
		}
	}
	return strings.TrimSpace(fallback)
}

func workPhaseResult(holder *sessionHolder, setup *workPhaseSetup, outcome PhaseOutcome, err error) (WorkResult, error) {
	result := WorkResult{
		SessionID:      holder.sessionID(),
		Diaries:        setup.gates.Diaries(),
		QuotaRemaining: setup.quota.Snapshot(),
	}
	if err != nil {
		return result, err
	}
	result.Outcome = outcome
	return result, nil
}

// RunQCPhase executes the QC audit session lifecycle backed by the host-owned QCLedger.
func RunQCPhase(ctx context.Context, cfg QCSessionConfig) (QCResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Opener == nil {
		return QCResult{}, errors.New("qc session opener is required")
	}
	holder := &sessionHolder{}
	setup, err := prepareQCPhase(cfg, holder)
	if err != nil {
		return QCResult{}, err
	}
	opened, err := openQCPhaseSession(ctx, cfg, setup, holder)
	if err != nil {
		return QCResult{}, err
	}
	defer func() { opened.closeCurrent(holder.current()) }()
	initialPrompt := cfg.Prompt + qcSeverityAndRealisticTriggerPrompt
	outcome, err := driveTurnLoop(ctx, turnLoopParams{
		Session:             opened.session,
		RecoverSession:      opened.recover,
		ReopenSession:       opened.reopen,
		CloseSession:        opened.closeCurrent,
		Gates:               setup.gates,
		RetryExec:           setup.retryExec,
		InitialPrompt:       initialPrompt,
		MaxProtocolAttempts: opened.maxProtocol,
		MaxTurns:            opened.maxTurns,
		StallTimeout:        cfg.StallTimeout,
		CheckInterval:       cfg.WatchdogCheckInterval,
		OnEvent:             opened.emit,
		AllowHumanPause:     false,
		IsQC:                true,
		NativeTerminalTool:  ToolSofaQCSubmitVerdict,
		RotateForContextHandoff: func(rctx context.Context) (runtime.Session, func(runtime.Event), string, error) {
			return rotateQCSessionForContextHandoff(rctx, cfg, setup, opened, initialPrompt)
		},
	})
	return qcPhaseResult(holder, setup, outcome, err)
}

type qcPhaseSetup struct {
	ledger     QCLedger
	quota      *QuotaTracker
	gates      *GateController
	retryExec  *RetryExecutor
	sessionCfg runtime.SessionConfig
	relay      *eventRelay
}

func prepareQCPhase(cfg QCSessionConfig, holder *sessionHolder) (*qcPhaseSetup, error) {
	ledger := cfg.Ledger
	if ledger == nil {
		var err error
		ledger, err = newQCLedger(cfg.Criteria)
		if err != nil {
			return nil, err
		}
	}
	quota, err := NewQuotaTracker(cfg.ToolCallQuota)
	if err != nil {
		return nil, err
	}
	relay := &eventRelay{}
	gateRole := cfg.SessionRole
	if !isReadOnlyCheckpointRole(gateRole) {
		gateRole = "qc"
	}
	gates := NewGateController(GateControllerConfig{
		Hooks:                  cfg.Hooks,
		Quota:                  quota,
		Now:                    cfg.Now,
		OnEvent:                relay.forward,
		SuppressHumanBoardGate: true,
		SessionRole:            gateRole,
		WorkspaceProbe:         cfg.WorkspaceProbe,
		Scrub:                  cfg.Scrub,
		PermissionMode:         readOnlyPermissionMode,
		ReadOnlyExecMode:       turngatedomain.ReadOnlyExecAllow,
	})
	retryExec, err := buildRetryExecutor(cfg.RetryPolicy, cfg.Sleep, cfg.Jitter)
	if err != nil {
		return nil, err
	}
	_, customSpecs, customHandlers, err := buildCustomAndMCPTools(
		gates, cfg.ToolExecutor, cfg.ToolBindings, cfg.MCPResources, cfg.ToolCallQuota, nil, holder.readMCP,
	)
	if err != nil {
		return nil, err
	}
	protoSpecs, protoHandlers := QCProtocolToolsWithOptions(gates, ledger, QCProtocolOptions{
		WritablePaths: cfg.WritablePaths,
		WorkspaceRoot: cfg.WorkspaceRoot,
		ArtifactsRoot: cfg.ArtifactsRoot,
		QCReprosDir:   cfg.QCReprosDir,
	})
	sessionCfg := assembleSessionConfig(cfg.BaseSession, gates, protoSpecs, protoHandlers, customSpecs, customHandlers)
	sessionCfg.SystemPrompt = normalizeQCVerdictContract(sessionCfg.SystemPrompt)
	return &qcPhaseSetup{
		ledger: ledger, quota: quota, gates: gates, retryExec: retryExec, sessionCfg: sessionCfg, relay: relay,
	}, nil
}

func openQCPhaseSession(
	ctx context.Context,
	cfg QCSessionConfig,
	setup *qcPhaseSetup,
	holder *sessionHolder,
) (*openedPhaseSession, error) {
	sess, effectiveCfg, err := setup.retryExec.OpenWithRetry(ctx, cfg.Opener, setup.sessionCfg, "")
	if err != nil {
		return nil, err
	}
	namespace := effectiveHostToolNamespace(effectiveCfg.HostToolNamespace, setup.sessionCfg.HostToolNamespace)
	if err := bindOpenedSessionGates(ctx, cfg.Opener, setup.gates, sess, namespace); err != nil {
		closeSessionBounded(sess, cfg.SessionCloseTimeout, nil, cfg.SessionRole, cfg.Round, cfg.Model)
		return nil, err
	}
	holder.set(sess)
	notifySessionOpened(ctx, cfg.Opener, cfg.OnSessionOpened, sess.ID())
	emit := newPhaseSessionEmitter(
		cfg.OnEvent, setup.gates, setup.gates.SessionGeneration(),
		cfg.SessionRole, cfg.Round, holder, cfg.Model,
	)
	setup.relay.set(emit)
	relayEmit := setup.relay.forward
	closeCurrent := func(current runtime.Session) {
		closeSessionBounded(current, cfg.SessionCloseTimeout, relayEmit, cfg.SessionRole, cfg.Round, cfg.Model)
	}
	recovery := newSessionRecovery(
		cfg.Opener, setup.sessionCfg, "", setup.retryExec, setup.gates,
		strings.TrimSpace(cfg.BaseSession.ResumeSessionID) != "", relayEmit, cfg.OnSessionOpened,
	)
	recovery.sessionRole = "qc"
	recoverSession := func(rctx context.Context, current runtime.Session, cause error, completedTurns int) (runtime.Session, bool, error) {
		fresh, recovered, recoverErr := recovery.recover(rctx, current, cause, completedTurns, closeCurrent)
		if recovered && recoverErr == nil {
			if bindErr := bindOpenedSessionGates(rctx, cfg.Opener, setup.gates, fresh, namespace); bindErr != nil {
				closeCurrent(fresh)
				return nil, true, bindErr
			}
			holder.set(fresh)
		}
		return fresh, recovered, recoverErr
	}
	setActive := func(next runtime.Session) error {
		if err := bindOpenedSessionGates(ctx, cfg.Opener, setup.gates, next, namespace); err != nil {
			return err
		}
		holder.set(next)
		return nil
	}
	reopenSession := newSessionReopener(setup.retryExec, cfg.Opener, setup.sessionCfg, "", cfg.OnSessionOpened, setActive)
	maxProto, maxTurns := resolvePhaseTurnLimits(cfg.MaxProtocolAttempts, cfg.MaxTurns)
	return &openedPhaseSession{
		session: sess, emit: emit, closeCurrent: closeCurrent, recover: recoverSession,
		reopen: reopenSession, holder: holder, maxProtocol: maxProto, maxTurns: maxTurns,
	}, nil
}

func rotateQCSessionForContextHandoff(
	ctx context.Context,
	cfg QCSessionConfig,
	setup *qcPhaseSetup,
	opened *openedPhaseSession,
	initialPrompt string,
) (runtime.Session, func(runtime.Event), string, error) {
	if opened.holder == nil || opened.holder.current() == nil {
		return nil, nil, "", errors.New("qc context handoff rotation requires an active session holder")
	}
	forcedLedgerHandoff := setup.gates.ForcedLedgerHandoff()
	opened.closeCurrent(opened.holder.current())
	setup.gates.AdvanceGeneration()
	nextEmit := newPhaseSessionEmitter(
		cfg.OnEvent, setup.gates, setup.gates.SessionGeneration(),
		cfg.SessionRole, cfg.Round, opened.holder, cfg.Model,
	)
	setup.relay.set(nextEmit)
	freshCfg := setup.sessionCfg
	freshCfg.SessionID = ""
	freshCfg.ResumeSessionID = ""
	fresh, effectiveCfg, err := setup.retryExec.OpenWithRetry(ctx, cfg.Opener, freshCfg, "")
	if err != nil {
		return nil, nil, "", fmt.Errorf("open fresh QC session after context handoff: %w", err)
	}
	namespace := effectiveHostToolNamespace(effectiveCfg.HostToolNamespace, setup.sessionCfg.HostToolNamespace)
	if err := bindOpenedSessionGates(ctx, cfg.Opener, setup.gates, fresh, namespace); err != nil {
		closeSessionBounded(fresh, cfg.SessionCloseTimeout, nil, cfg.SessionRole, cfg.Round, cfg.Model)
		return nil, nil, "", fmt.Errorf("bind fresh QC session after context handoff: %w", err)
	}
	opened.holder.set(fresh)
	notifySessionOpened(ctx, cfg.Opener, cfg.OnSessionOpened, fresh.ID())
	summary, hasSummary := setup.gates.ConsumeQCHandoffSummary()
	prompt := buildQCHandoffPrompt(initialPrompt, summary, hasSummary, forcedLedgerHandoff, setup.ledger.AllIssues(), setup.gates.scrubQCHandoffText)
	if scrub := setup.gates.scrub; scrub != nil {
		prompt = scrub(prompt)
	}
	opened.session = fresh
	opened.emit = nextEmit
	return fresh, nextEmit, prompt, nil
}

func qcPhaseResult(
	holder *sessionHolder,
	setup *qcPhaseSetup,
	outcome PhaseOutcome,
	err error,
) (QCResult, error) {
	result := QCResult{
		SessionID:      holder.sessionID(),
		OpenIssues:     setup.ledger.OpenIssuesSnapshot(),
		AllIssues:      setup.ledger.AllIssues(),
		QuotaRemaining: setup.quota.Snapshot(),
	}
	if err != nil {
		return result, err
	}
	if outcome.QCVerdict != nil {
		result.Verdict = *outcome.QCVerdict
	}
	result.Outcome = outcome
	return result, nil
}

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
	WorkspaceProbe        WorkspaceProbe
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
	holder := &sessionHolder{}
	setup, err := prepareArbitratorPhase(cfg, holder)
	if err != nil {
		return ArbitratorResult{}, err
	}
	opened, err := openArbitratorPhaseSession(ctx, cfg, setup, holder)
	if err != nil {
		return ArbitratorResult{}, err
	}
	defer func() { opened.closeCurrent(holder.current()) }()
	outcome, err := driveTurnLoop(ctx, turnLoopParams{
		Session:             opened.session,
		RecoverSession:      opened.recover,
		ReopenSession:       opened.reopen,
		CloseSession:        opened.closeCurrent,
		Gates:               setup.gates,
		RetryExec:           setup.retryExec,
		InitialPrompt:       cfg.Prompt,
		MaxProtocolAttempts: opened.maxProtocol,
		MaxTurns:            opened.maxTurns,
		StallTimeout:        cfg.StallTimeout,
		CheckInterval:       cfg.WatchdogCheckInterval,
		OnEvent:             opened.emit,
		AllowHumanPause:     false,
		ProtocolReminder:    arbitratorProtocolReminderPrompt(setup.role),
		NativeTerminalTool:  ArbitratorOpinionToolName,
	})
	return finishArbitratorPhase(holder, setup, outcome, err)
}

type arbitratorPhaseSetup struct {
	quota      *QuotaTracker
	gates      *GateController
	retryExec  *RetryExecutor
	sessionCfg runtime.SessionConfig
	role       string
	state      *ArbitratorOpinionState
	relay      *eventRelay
}

func prepareArbitratorPhase(cfg ArbitratorSessionConfig, holder *sessionHolder) (*arbitratorPhaseSetup, error) {
	quota, err := NewQuotaTracker(cfg.ToolCallQuota)
	if err != nil {
		return nil, err
	}
	relay := &eventRelay{}
	role := cfg.ExpertRole
	if role == "" {
		role = "arbitrator"
	}
	gateRole := cfg.SessionRole
	if !isReadOnlyCheckpointRole(gateRole) {
		gateRole = role
	}
	gates := NewGateController(GateControllerConfig{
		Hooks:                  cfg.Hooks,
		Quota:                  quota,
		Now:                    cfg.Now,
		OnEvent:                relay.forward,
		SuppressHumanBoardGate: true,
		SessionRole:            gateRole,
		WorkspaceProbe:         cfg.WorkspaceProbe,
		PermissionMode:         readOnlyPermissionMode,
		ReadOnlyExecMode:       turngatedomain.ReadOnlyExecAllow,
	})
	retryExec, err := buildRetryExecutor(cfg.RetryPolicy, cfg.Sleep, cfg.Jitter)
	if err != nil {
		return nil, err
	}
	_, customSpecs, customHandlers, err := buildCustomAndMCPTools(
		gates, cfg.ToolExecutor, cfg.ToolBindings, cfg.MCPResources, cfg.ToolCallQuota, nil, holder.readMCP,
	)
	if err != nil {
		return nil, err
	}
	protoSpecs, protoHandlers, state := ArbitratorProtocolTools(gates, cfg.Criteria, role)
	sessionCfg := assembleSessionConfig(cfg.BaseSession, gates, protoSpecs, protoHandlers, customSpecs, customHandlers)
	return &arbitratorPhaseSetup{
		quota: quota, gates: gates, retryExec: retryExec, sessionCfg: sessionCfg, role: role, state: state, relay: relay,
	}, nil
}

func openArbitratorPhaseSession(
	ctx context.Context,
	cfg ArbitratorSessionConfig,
	setup *arbitratorPhaseSetup,
	holder *sessionHolder,
) (*openedPhaseSession, error) {
	sess, effectiveCfg, err := setup.retryExec.OpenWithRetry(ctx, cfg.Opener, setup.sessionCfg, "")
	if err != nil {
		return nil, err
	}
	namespace := effectiveHostToolNamespace(effectiveCfg.HostToolNamespace, setup.sessionCfg.HostToolNamespace)
	if err := bindOpenedSessionGates(ctx, cfg.Opener, setup.gates, sess, namespace); err != nil {
		closeSessionBounded(sess, cfg.SessionCloseTimeout, nil, cfg.SessionRole, cfg.Round, cfg.Model)
		return nil, err
	}
	holder.set(sess)
	emit := newPhaseSessionEmitter(
		cfg.OnEvent, setup.gates, setup.gates.SessionGeneration(),
		cfg.SessionRole, cfg.Round, holder, cfg.Model,
	)
	setup.relay.set(emit)
	closeCurrent := func(current runtime.Session) {
		closeSessionBounded(current, cfg.SessionCloseTimeout, emit, cfg.SessionRole, cfg.Round, cfg.Model)
	}
	recovery := newSessionRecovery(
		cfg.Opener, setup.sessionCfg, "", setup.retryExec, setup.gates,
		strings.TrimSpace(cfg.BaseSession.ResumeSessionID) != "", emit, nil,
	)
	recovery.sessionRole = setup.role
	recoverSession := func(rctx context.Context, current runtime.Session, cause error, completedTurns int) (runtime.Session, bool, error) {
		fresh, recovered, recoverErr := recovery.recover(rctx, current, cause, completedTurns, closeCurrent)
		if recovered && recoverErr == nil {
			if bindErr := bindOpenedSessionGates(rctx, cfg.Opener, setup.gates, fresh, namespace); bindErr != nil {
				closeCurrent(fresh)
				return nil, true, bindErr
			}
			holder.set(fresh)
		}
		return fresh, recovered, recoverErr
	}
	setActive := func(next runtime.Session) error {
		if err := bindOpenedSessionGates(ctx, cfg.Opener, setup.gates, next, namespace); err != nil {
			return err
		}
		holder.set(next)
		return nil
	}
	reopenSession := newSessionReopener(setup.retryExec, cfg.Opener, setup.sessionCfg, "", nil, setActive)
	maxProto, maxTurns := resolvePhaseTurnLimits(cfg.MaxProtocolAttempts, cfg.MaxTurns)
	return &openedPhaseSession{
		session: sess, emit: emit, closeCurrent: closeCurrent, recover: recoverSession,
		reopen: reopenSession, maxProtocol: maxProto, maxTurns: maxTurns,
	}, nil
}

func finishArbitratorPhase(
	holder *sessionHolder,
	setup *arbitratorPhaseSetup,
	outcome PhaseOutcome,
	err error,
) (ArbitratorResult, error) {
	result := ArbitratorResult{
		SessionID:      holder.sessionID(),
		Outcome:        outcome,
		QuotaRemaining: setup.quota.Snapshot(),
	}
	if opinion, ok := setup.state.Opinion(); ok {
		result.Opinion = opinion
	}
	if err != nil {
		return result, err
	}
	if !setup.state.TurnDone() {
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
	setup, err := prepareWorkNegotiation(cfg)
	if err != nil {
		return NegotiationResult{}, err
	}
	role := cfg.SessionRole
	if role == "" {
		role = "worker-negotiation"
	}
	holder := &sessionHolder{}
	opened, err := openNegotiationSession(
		ctx, cfg.Opener, setup, holder, role, cfg.NegotiationRound, cfg.Model,
		cfg.OnEvent, cfg.SessionCloseTimeout, cfg.MaxProtocolAttempts, cfg.MaxTurns,
	)
	if err != nil {
		return NegotiationResult{}, err
	}
	defer func() { opened.closeCurrent(holder.current()) }()
	outcome, err := driveTurnLoop(ctx, turnLoopParams{
		Session:             opened.session,
		ReopenSession:       opened.reopen,
		CloseSession:        opened.closeCurrent,
		Gates:               setup.gates,
		RetryExec:           setup.retryExec,
		InitialPrompt:       cfg.Prompt,
		MaxProtocolAttempts: opened.maxProtocol,
		MaxTurns:            opened.maxTurns,
		StallTimeout:        cfg.StallTimeout,
		CheckInterval:       cfg.WatchdogCheckInterval,
		OnEvent:             opened.emit,
		ProtocolReminder:    workNegotiationReminderPrompt(),
		NativeTerminalTool:  ToolSofaQCRespondReview,
	})
	result := negotiationResultFromState(holder.sessionID(), outcome, setup.state)
	if err != nil {
		return result, err
	}
	if outcome.Status == OutcomeWaitingHuman {
		return result, nil
	}
	if !setup.state.TurnDone() {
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
	setup, err := prepareQCNegotiation(cfg)
	if err != nil {
		return NegotiationResult{}, err
	}
	role := cfg.SessionRole
	if role == "" {
		role = "qc-negotiation"
	}
	holder := &sessionHolder{}
	opened, err := openNegotiationSession(
		ctx, cfg.Opener, setup, holder, role, cfg.NegotiationRound, cfg.Model,
		cfg.OnEvent, cfg.SessionCloseTimeout, cfg.MaxProtocolAttempts, cfg.MaxTurns,
	)
	if err != nil {
		return NegotiationResult{}, err
	}
	defer func() { opened.closeCurrent(holder.current()) }()
	outcome, err := driveTurnLoop(ctx, turnLoopParams{
		Session:             opened.session,
		ReopenSession:       opened.reopen,
		CloseSession:        opened.closeCurrent,
		Gates:               setup.gates,
		RetryExec:           setup.retryExec,
		InitialPrompt:       cfg.Prompt,
		MaxProtocolAttempts: opened.maxProtocol,
		MaxTurns:            opened.maxTurns,
		StallTimeout:        cfg.StallTimeout,
		CheckInterval:       cfg.WatchdogCheckInterval,
		OnEvent:             opened.emit,
		ProtocolReminder:    qcNegotiationReminderPrompt(cfg.DisputedIssueIDs),
		NativeTerminalTool:  ToolSofaQCResolveDisputes,
	})
	result := negotiationResultFromState(opened.session.ID(), outcome, setup.state)
	if err != nil {
		return result, err
	}
	if !setup.state.TurnDone() {
		return result, errors.New("qc negotiation ended without an accepted sofa_qc_resolve_disputes turn")
	}
	return result, nil
}

type negotiationPhaseSetup struct {
	gates      *GateController
	retryExec  *RetryExecutor
	sessionCfg runtime.SessionConfig
	state      *NegotiationTurnState
	relay      *eventRelay
}

func prepareWorkNegotiation(cfg WorkNegotiationConfig) (*negotiationPhaseSetup, error) {
	relay := &eventRelay{}
	gates := NewGateController(GateControllerConfig{Hooks: cfg.Hooks, NegotiationOnly: true, OnEvent: relay.forward})
	specs, handlers, state := WorkNegotiationProtocolTools(gates, cfg.Ledger, cfg.PendingIssueIDs, cfg.NegotiationRound)
	sessionCfg := assembleNegotiationSessionConfig(cfg.BaseSession, gates, specs, handlers)
	retryExec, err := buildRetryExecutor(cfg.RetryPolicy, cfg.Sleep, cfg.Jitter)
	if err != nil {
		return nil, err
	}
	return &negotiationPhaseSetup{gates: gates, retryExec: retryExec, sessionCfg: sessionCfg, state: state, relay: relay}, nil
}

func prepareQCNegotiation(cfg QCNegotiationConfig) (*negotiationPhaseSetup, error) {
	gateRole := cfg.SessionRole
	if !isReadOnlyCheckpointRole(gateRole) && !strings.EqualFold(strings.TrimSpace(gateRole), "qc-negotiation") {
		gateRole = "qc-negotiation"
	}
	relay := &eventRelay{}
	gates := NewGateController(GateControllerConfig{
		Hooks:            cfg.Hooks,
		OnEvent:          relay.forward,
		SessionRole:      gateRole,
		PermissionMode:   readOnlyPermissionMode,
		ReadOnlyExecMode: turngatedomain.ReadOnlyExecAllow,
	})
	specs, handlers, state := QCNegotiationProtocolTools(gates, cfg.Ledger, cfg.DisputedIssueIDs, cfg.NegotiationRound)
	sessionCfg := assembleNegotiationSessionConfig(cfg.BaseSession, gates, specs, handlers)
	retryExec, err := buildRetryExecutor(cfg.RetryPolicy, cfg.Sleep, cfg.Jitter)
	if err != nil {
		return nil, err
	}
	return &negotiationPhaseSetup{gates: gates, retryExec: retryExec, sessionCfg: sessionCfg, state: state, relay: relay}, nil
}

func openNegotiationSession(
	ctx context.Context,
	opener runtime.Opener,
	setup *negotiationPhaseSetup,
	holder *sessionHolder,
	role string,
	round int,
	model string,
	onEvent func(runtime.Event),
	closeTimeout time.Duration,
	maxProtocolAttempts, maxTurns int,
) (*openedPhaseSession, error) {
	sess, effectiveCfg, err := setup.retryExec.OpenWithRetry(ctx, opener, setup.sessionCfg, "")
	if err != nil {
		return nil, err
	}
	namespace := effectiveHostToolNamespace(effectiveCfg.HostToolNamespace, setup.sessionCfg.HostToolNamespace)
	if err := bindOpenedSessionGates(ctx, opener, setup.gates, sess, namespace); err != nil {
		closeSessionBounded(sess, closeTimeout, nil, role, round, model)
		return nil, err
	}
	holder.set(sess)
	emit := newPhaseSessionEmitter(
		onEvent, setup.gates, setup.gates.SessionGeneration(),
		role, round, holder, model,
	)
	if setup.relay != nil {
		setup.relay.set(emit)
	}
	closeCurrent := func(current runtime.Session) {
		closeSessionBounded(current, closeTimeout, emit, role, round, model)
	}
	setActive := func(next runtime.Session) error {
		if err := bindOpenedSessionGates(ctx, opener, setup.gates, next, namespace); err != nil {
			return err
		}
		holder.set(next)
		return nil
	}
	reopenSession := newSessionReopener(setup.retryExec, opener, setup.sessionCfg, "", nil, setActive)
	maxProto, maxTurns := resolvePhaseTurnLimits(maxProtocolAttempts, maxTurns)
	return &openedPhaseSession{
		session: sess, emit: emit, closeCurrent: closeCurrent, reopen: reopenSession,
		maxProtocol: maxProto, maxTurns: maxTurns,
	}, nil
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
	// DiarySummaryInSystemPrompt records that the first opened session already received the recent
	// diary summary in its SystemPrompt (SESSION_NOT_FOUND fallback), so the first turn must not
	// append it again.
	DiarySummaryInSystemPrompt bool
	// NativeTerminalTool names the phase's native terminal tool so the
	// pseudo-XML corrective nudge can point at the real call.
	NativeTerminalTool string
	// RotateForContextHandoff is set by Work phases to perform the serialized
	// CloseSession -> AdvanceGeneration -> WorkspaceProbe -> OpenFreshSession handoff.
	RotateForContextHandoff func(ctx context.Context) (runtime.Session, func(runtime.Event), string, error)
	// seedPrompt retains the first fresh QC handoff prompt so a transport retry before delivery
	// replays the full handoff seed rather than the generic stall continuation prompt.
	seedPrompt string
}

func driveTurnLoop(ctx context.Context, p turnLoopParams) (PhaseOutcome, error) {
	scheduledSent := false
	nextPrompt := p.InitialPrompt
	initialTaskPrompt := p.InitialPrompt
	protocolAttempts := 0
	turns := 0
	var truncation outputTruncationState

	// Collect the assistant's plain text so a model that prints pseudo tool-call
	// XML (or mentions ToolSearch) instead of calling a native tool can be nudged
	// before it burns the whole max_protocol_attempts budget.
	var turnText strings.Builder
	for turns < p.MaxTurns {
		// Pre-turn interjections are merged into the single first prompt so a human message before the
		// first turn never consumes a dedicated turn nor causes InitialPrompt to be sent twice.
		if !scheduledSent {
			var err error
			nextPrompt, initialTaskPrompt, err = firstTurnPrompt(ctx, p)
			if err != nil {
				return PhaseOutcome{}, err
			}
			scheduledSent = true
		}

		before := turnGateFlags{
			checkpointPending: p.Gates.CheckpointPending(),
			mustPause:         p.Gates.MustPauseForHuman(),
			pauseRequested:    p.Gates.PauseRequested(),
		}
		turnText.Reset()
		observer := turnEventObserver(&turnText, p.OnEvent)
		turnPrompt := qcTurnPrompt(&p, nextPrompt)
		summary, preemptReason, err := runOneTurn(ctx, &p, turnPrompt, observer)
		if out, ok := p.Gates.Outcome(); ok {
			return out, nil
		}
		if err != nil {
			retry, handleErr := applyLoopTurnError(ctx, &p, &nextPrompt, err, turns, initialTaskPrompt, &truncation)
			if handleErr != nil {
				return PhaseOutcome{}, handleErr
			}
			if !retry {
				return PhaseOutcome{}, err
			}
			scheduledSent = true
			continue
		}
		p.seedPrompt = ""
		turns++
		truncation.consecutive = 0
		handled, prompt, preemptErr := maybeHandleTurnPreemption(ctx, &p, preemptReason)
		if preemptErr != nil {
			return PhaseOutcome{}, preemptErr
		}
		if out, ok := p.Gates.Outcome(); ok {
			return out, nil
		}
		if handled {
			nextPrompt = prompt
			scheduledSent = true
			continue
		}
		nextPrompt, protocolAttempts, err = nextTurnPromptAfterResult(p, summary, turnText.String(), before, protocolAttempts)
		if err != nil {
			return PhaseOutcome{}, err
		}
		if protocolAttempts > p.MaxProtocolAttempts {
			return PhaseOutcome{}, fmt.Errorf("%w (attempts=%d, max=%d)", ErrProtocolAttemptsExhausted, protocolAttempts, p.MaxProtocolAttempts)
		}
	}

	return PhaseOutcome{}, fmt.Errorf("%w: exceeded max turn safety ceiling (%d)", ErrProtocolAttemptsExhausted, p.MaxTurns)
}

func applyLoopTurnError(
	ctx context.Context,
	p *turnLoopParams,
	nextPrompt *string,
	turnErr error,
	turns int,
	initialTaskPrompt string,
	state *outputTruncationState,
) (bool, error) {
	action, err := handleTurnExecutionError(ctx, p, turnErr, turns, initialTaskPrompt, state)
	if err != nil {
		return false, err
	}
	if !action.retry {
		return false, nil
	}
	if action.session != nil {
		p.Session = action.session
	}
	if action.promptSet {
		*nextPrompt = action.nextPrompt
	}
	return true, nil
}

type outputTruncationState struct {
	consecutive int
	total       int
	atTurnZero  bool
}

type turnErrorAction struct {
	retry      bool
	session    runtime.Session
	nextPrompt string
	promptSet  bool
}

func handleTurnExecutionError(
	ctx context.Context,
	p *turnLoopParams,
	turnErr error,
	turns int,
	initialTaskPrompt string,
	state *outputTruncationState,
) (turnErrorAction, error) {
	if isOutputTruncatedError(turnErr) {
		return handleOutputTruncatedError(ctx, p, turnErr, turns, state)
	}
	next, recovered, recoverErr := recoverTurnAfterError(ctx, *p, turns, turnErr)
	if recoverErr != nil {
		return turnErrorAction{}, recoverErr
	}
	if !recovered {
		return turnErrorAction{}, nil
	}
	action := turnErrorAction{retry: true, session: next}
	if turns == 0 && state.atTurnZero {
		p.seedPrompt = ""
		action.nextPrompt = rebuildPromptAfterTurnZeroTruncation(*p, initialTaskPrompt)
		action.promptSet = true
		state.atTurnZero = false
	}
	return action, nil
}

func handleOutputTruncatedError(
	ctx context.Context,
	p *turnLoopParams,
	turnErr error,
	turns int,
	state *outputTruncationState,
) (turnErrorAction, error) {
	state.consecutive++
	state.total++
	if state.consecutive > maxConsecutiveOutputTruncations || state.total > maxOutputTruncationsPerPhase {
		return turnErrorAction{}, turnErr
	}
	if p.Gates != nil && p.Gates.PendingTurnPreempt() == TurnPreemptContextHandoff {
		handled, prompt, preemptErr := maybeHandleTurnPreemption(ctx, p, TurnPreemptContextHandoff)
		if preemptErr != nil {
			return turnErrorAction{}, preemptErr
		}
		if handled {
			return turnErrorAction{retry: true, nextPrompt: prompt, promptSet: true}, nil
		}
	}
	if turns == 0 {
		state.atTurnZero = true
	}
	p.seedPrompt = ""
	return turnErrorAction{
		retry:      true,
		nextPrompt: outputTruncationContinuationPrompt(*p, state.consecutive, turnErr),
		promptSet:  true,
	}, nil
}

func outputTruncationContinuationPrompt(p turnLoopParams, consecutive int, cause error) string {
	if p.OnEvent != nil {
		p.OnEvent(runtime.Event{
			Kind:         runtime.EventSessionWarning,
			Text:         fmt.Sprintf("model output truncated; continuing in smaller steps (%d/%d): %v", consecutive, maxConsecutiveOutputTruncations, cause),
			ErrorMessage: cause.Error(),
		})
	}
	prompt := "Your previous response hit the model's per-turn output token limit (max_output_tokens) and was truncated. " +
		outputTruncationPhaseGuidance(p)
	prompt = appendOutputTruncationGateReminders(prompt, p.Gates)
	if p.Gates != nil {
		if deferred := p.Gates.DrainDeferredInterjections(); len(deferred) > 0 {
			prompt = mergePreTurnInterjections(prompt, deferred, p.Gates.MustPauseForHuman(), p.IsQC)
		}
	}
	return prompt
}

func outputTruncationPhaseGuidance(p turnLoopParams) string {
	switch {
	case (p.Gates != nil && p.Gates.NegotiationOnly()) || p.ProtocolReminder != "":
		tool := p.NativeTerminalTool
		if tool == "" {
			tool = "the required terminal tool"
		}
		return fmt.Sprintf("Keep your response and tool arguments concise in this turn, and invoke %s with the complete required payload instead of producing a long single-turn response.", tool)
	case p.IsQC:
		return fmt.Sprintf("Continue the read-only audit in smaller inspection steps, keep your output concise, record minor non-blocking observations as severity nit or suggestion, include realistic_trigger for any blocker, and finish the audit by calling %s (pass requires zero open blockers; revise requires at least one open blocker).", ToolSofaQCSubmitVerdict)
	default:
		return "Do not emit oversized patches, full-file rewrites, or lengthy responses in a single turn. Break the remaining edits into smaller incremental steps and check the current workspace state before continuing."
	}
}

func appendOutputTruncationGateReminders(prompt string, gates *GateController) string {
	if gates == nil {
		return prompt
	}
	if gates.PauseRequested() {
		prompt = appendPromptSection(prompt, pauseReminderPrompt)
	}
	if gates.CheckpointPending() {
		prompt = appendPromptSection(prompt, checkpointReminderPrompt())
	}
	if gates.MustPauseForHuman() {
		prompt = appendPromptSection(prompt, humanPauseReminderPrompt())
	}
	return prompt
}

func rebuildPromptAfterTurnZeroTruncation(p turnLoopParams, initialTaskPrompt string) string {
	note := "The previous attempt hit the model's per-turn output token limit (max_output_tokens) and was truncated. " +
		outputTruncationPhaseGuidance(p)
	prompt := appendPromptSection(initialTaskPrompt, note)
	if p.Gates == nil {
		return prompt
	}
	if p.Gates.PauseRequested() {
		prompt = appendPromptSection(prompt, pauseReminderPrompt)
	}
	if p.Gates.MustPauseForHuman() {
		prompt = appendPromptSection(prompt, humanPauseReminderPrompt())
	}
	return prompt
}

func recoverTurnAfterError(
	ctx context.Context,
	p turnLoopParams,
	turns int,
	turnErr error,
) (runtime.Session, bool, error) {
	if p.RecoverSession == nil {
		return nil, false, nil
	}
	next, recovered, recoverErr := p.RecoverSession(ctx, p.Session, turnErr, turns)
	if recoverErr != nil {
		return nil, false, recoverErr
	}
	return next, recovered, nil
}

func maybeHandleTurnPreemption(
	ctx context.Context,
	p *turnLoopParams,
	reason TurnPreemptReason,
) (bool, string, error) {
	if reason == TurnPreemptNone && p.Gates != nil {
		reason = p.Gates.PendingTurnPreempt()
	}
	if reason == TurnPreemptNone {
		return false, "", nil
	}
	if p.Gates != nil {
		if err := p.Gates.WaitForZeroActiveTools(ctx); err != nil {
			return false, "", err
		}
		if reason == TurnPreemptBlindGateDeny && p.Gates.PendingTurnPreempt() == TurnPreemptContextHandoff {
			reason = TurnPreemptContextHandoff
		}
	}
	return handleTurnPreemption(ctx, p, reason)
}

func handleTurnPreemption(
	ctx context.Context,
	p *turnLoopParams,
	reason TurnPreemptReason,
) (bool, string, error) {
	switch reason {
	case TurnPreemptContextHandoff:
		if p.RotateForContextHandoff == nil {
			return false, "", errors.New("context handoff preemption has no rotation handler")
		}
		fresh, freshEmit, prompt, err := p.RotateForContextHandoff(ctx)
		if err != nil {
			return false, "", err
		}
		p.Session = fresh
		p.OnEvent = freshEmit
		if p.IsQC {
			p.seedPrompt = prompt
		}
		return true, prompt, nil
	case TurnPreemptBlindGateDeny:
		reasons := p.Gates.DrainBlindDenyReasons()
		if len(reasons) == 0 {
			return false, "", nil
		}
		return true, buildBlindDenyFeedbackPrompt(reasons), nil
	default:
		return false, "", nil
	}
}

type turnGateFlags struct {
	checkpointPending bool
	mustPause         bool
	pauseRequested    bool
}

func firstTurnPrompt(ctx context.Context, p turnLoopParams) (string, string, error) {
	drained, err := p.Gates.DrainTurnInterjections(ctx)
	if err != nil {
		return "", "", fmt.Errorf("drain pre-turn interjections: %w", err)
	}
	initialTaskPrompt := p.InitialPrompt
	if len(drained) > 0 {
		initialTaskPrompt = mergePreTurnInterjections(p.InitialPrompt, drained, p.Gates.MustPauseForHuman(), p.IsQC)
	}
	prompt := initialTaskPrompt
	// A pause requested before the first turn still needs the task prompt, so the reminder is
	// appended instead of replacing it.
	if p.Gates.PauseRequested() {
		prompt = appendPromptSection(prompt, pauseReminderPrompt)
	}
	if !p.IsQC && !p.DiarySummaryInSystemPrompt {
		prompt = appendGateRecentDiarySummary(prompt, p.Gates)
	}
	return prompt, initialTaskPrompt, nil
}

func nextTurnPromptAfterResult(
	p turnLoopParams,
	summary runtime.TurnSummary,
	turnText string,
	before turnGateFlags,
	protocolAttempts int,
) (string, int, error) {
	acc := p.Gates.EndTurn()
	pseudoTrigger := detectPseudoToolCall(turnAssistantText(summary.FinalContent, turnText))
	nextPrompt, attempts := continuationPromptForGateState(p, acc, before, protocolAttempts)
	// A turn that printed pseudo tool-call syntax without a native call gets a targeted correction
	// while still consuming a protocol attempt.
	if pseudoTrigger != pseudoToolCallNone && acc.BusinessToolCalls == 0 && acc.CheckpointCalls == 0 {
		nextPrompt = pseudoToolCallNudgePrompt(pseudoTrigger, p.NativeTerminalTool)
	}
	if len(acc.DeferredInterjections) > 0 {
		nextPrompt = mergePreTurnInterjections(nextPrompt, acc.DeferredInterjections, p.Gates.MustPauseForHuman(), p.IsQC)
	}
	return nextPrompt, attempts, nil
}

func continuationPromptForGateState(
	p turnLoopParams,
	acc TurnAccounting,
	before turnGateFlags,
	protocolAttempts int,
) (string, int) {
	switch {
	case p.Gates.PauseRequested():
		// Repeating a pause reminder without a hand-off burns protocol budget rather than looping.
		if before.pauseRequested {
			protocolAttempts++
		}
		return pauseReminderPrompt, protocolAttempts
	case p.Gates.CheckpointPending():
		if before.checkpointPending && acc.CheckpointCalls == 0 {
			protocolAttempts++
		}
		prompt := checkpointReminderPrompt()
		if !p.IsQC {
			prompt = appendGateRecentDiarySummary(prompt, p.Gates)
		}
		return prompt, protocolAttempts
	case p.Gates.MustPauseForHuman():
		if before.mustPause && acc.BusinessToolCalls == 0 && acc.CheckpointCalls == 0 {
			protocolAttempts++
		}
		return humanPauseReminderPrompt(), protocolAttempts
	default:
		if acc.RejectedHandoffs > 0 || (acc.BusinessToolCalls == 0 && acc.CheckpointCalls == 0) {
			protocolAttempts++
		}
		return defaultContinuationPromptForTurn(p, acc), protocolAttempts
	}
}

func defaultContinuationPromptForTurn(p turnLoopParams, acc TurnAccounting) string {
	if p.ProtocolReminder != "" {
		return p.ProtocolReminder
	}
	if p.IsQC {
		return qcProtocolReminderPrompt()
	}
	return appendGateRecentDiarySummary(workContinuationPrompt(p.HasCustomTerminate, acc.RejectedHandoffs > 0), p.Gates)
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
	cfg.PreToolUseRewriteHook = gates.BindModifiedPreToolArguments
	cfg.PostToolUseHook = gates.PostToolUse
	cfg.PostToolUseContextHook = gates.PostToolUseContext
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

// effectiveHostToolNamespace prefers the opener-effective namespace and falls back
// to the configured base session namespace.
func effectiveHostToolNamespace(
	effective, fallback runtime.HostToolNamespace,
) runtime.HostToolNamespace {
	if strings.TrimSpace(string(effective)) != "" {
		return effective
	}
	return fallback
}

// bindOpenedSessionGates injects the opened session's capabilities, builtin tool
// manifest, dynamic host-tool namespace, and Flush hook into the gate controller.
// A session whose capabilities cannot be validated is not admitted.
func bindOpenedSessionGates(
	ctx context.Context,
	opener runtime.Opener,
	gates *GateController,
	sess runtime.Session,
	namespace runtime.HostToolNamespace,
) error {
	if gates == nil || sess == nil {
		return nil
	}
	if opener == nil {
		return errors.New("bind harness session: opener is nil")
	}
	caps, err := opener.Capabilities(ctx)
	if err != nil {
		return fmt.Errorf("bind harness session: %w", err)
	}
	if caps.ProtocolVersion != 2 {
		return fmt.Errorf(
			"bind harness session: unsupported harness protocol_version %d (want 2)",
			caps.ProtocolVersion,
		)
	}
	if len(caps.BuiltinTools) == 0 {
		return errors.New("bind harness session: harness capabilities must declare at least one builtin tool")
	}
	gates.BindSession(sess, caps, namespace)
	return nil
}

// newPhaseSessionEmitter forwards real-time session events into the TurnGate
// controller and stamps them for external observers.
func newPhaseSessionEmitter(
	onEvent func(runtime.Event),
	gates *GateController,
	gen uint64,
	role string,
	round int,
	holder *sessionHolder,
	model string,
) func(runtime.Event) {
	return func(ev runtime.Event) {
		if gates != nil {
			gates.ObserveSessionEvent(gen, ev)
		}
		if stamped := stampSessionEvent(onEvent, role, round, holder.sessionID(), model); stamped != nil {
			stamped(ev)
		}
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

func runOneTurn(
	ctx context.Context,
	p *turnLoopParams,
	prompt string,
	onEvent func(runtime.Event),
) (runtime.TurnSummary, TurnPreemptReason, error) {
	if p.Gates != nil {
		p.Gates.BeginTurn()
		defer p.Gates.FinishTurnWatch()
	}
	var preemptCh <-chan TurnPreemptReason
	if p.Gates != nil {
		preemptCh = p.Gates.PreemptCh()
	}
	var reopen func(ctx context.Context, resumeSessionID string) (runtime.Session, error)
	if p.ReopenSession != nil {
		reopen = func(rctx context.Context, resumeSessionID string) (runtime.Session, error) {
			fresh, err := p.ReopenSession(rctx, resumeSessionID)
			if err == nil && fresh != nil {
				p.Session = fresh
			}
			return fresh, err
		}
	}
	return p.RetryExec.RunTurnWithPreemption(ctx, p.Session, prompt, WatchdogTurnOptions{
		Gates:              p.Gates,
		StallTimeout:       p.StallTimeout,
		CheckInterval:      p.CheckInterval,
		OnEvent:            onEvent,
		Reopen:             reopen,
		CloseSession:       p.CloseSession,
		PreemptCh:          preemptCh,
		ContinuationPrompt: p.seedPrompt,
	})
}

func qcTurnPrompt(p *turnLoopParams, nextPrompt string) string {
	if p.seedPrompt != "" {
		return p.seedPrompt
	}
	if !p.IsQC {
		return nextPrompt
	}
	return appendQCHandoffPromptGuidance(nextPrompt, p.Gates)
}

func appendQCHandoffPromptGuidance(prompt string, gates *GateController) string {
	guidance := gates.QCHandoffPromptGuidance()
	if guidance == "" {
		return prompt
	}
	return appendPromptSection(prompt, guidance)
}

func turnEventObserver(turnText *strings.Builder, emitter func(runtime.Event)) func(runtime.Event) {
	return func(ev runtime.Event) {
		switch ev.Kind {
		case runtime.EventAssistantMessage, runtime.EventAssistantMessageDelta:
			turnText.WriteString(ev.Text)
		}
		if emitter != nil {
			emitter(ev)
		}
	}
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
	setActive func(runtime.Session) error,
) func(ctx context.Context, resumeSessionID string) (runtime.Session, error) {
	return newSessionReopenerWithSummary(
		retryExec, opener, base,
		func() string { return diarySummary },
		onSessionOpened, setActive,
	)
}

func newSessionReopenerWithSummary(
	retryExec *RetryExecutor,
	opener runtime.Opener,
	base runtime.SessionConfig,
	diarySummary func() string,
	onSessionOpened func(sessionID string, caps runtime.Capabilities),
	setActive func(runtime.Session) error,
) func(ctx context.Context, resumeSessionID string) (runtime.Session, error) {
	return func(ctx context.Context, resumeSessionID string) (runtime.Session, error) {
		failedGeneration, hasGeneration := runtime.FailedGenerationFromContext(ctx)
		if !hasGeneration {
			if lookup, ok := opener.(runtime.SessionGenerationLookup); ok {
				failedGeneration, hasGeneration = lookup.SessionGenerationByID(resumeSessionID)
			}
		}
		if generationRelauncher, ok := opener.(runtime.GenerationRelauncher); ok {
			if !hasGeneration {
				failedGeneration = 0
			}
			if err := generationRelauncher.RelaunchGeneration(ctx, failedGeneration); err != nil && !errors.Is(err, runtime.ErrRelaunchUnsupported) {
				return nil, err
			}
		} else if relauncher, ok := opener.(runtime.Relauncher); ok {
			if err := relauncher.Relaunch(ctx); err != nil && !errors.Is(err, runtime.ErrRelaunchUnsupported) {
				return nil, err
			}
		}
		cfg := base
		cfg.SessionID = ""
		cfg.ResumeSessionID = resumeSessionID
		summary := ""
		if diarySummary != nil {
			summary = diarySummary()
		}
		fresh, _, err := retryExec.OpenWithRetryOnce(ctx, opener, cfg, summary)
		if err != nil {
			return nil, err
		}
		if setActive != nil {
			if err := setActive(fresh); err != nil {
				closeSessionBounded(fresh, 0, nil, "", 0, "")
				return nil, err
			}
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
	cfg.PreToolUseRewriteHook = gates.BindModifiedPreToolArguments
	cfg.PostToolUseHook = gates.PostToolUse
	cfg.PostToolUseContextHook = gates.PostToolUseContext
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

func collectAgentEscalatedFallbacks(fallbacks []nibspec.FallbackConfig) []string {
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
	switch {
	case qc:
		b.WriteString("\nThe messages above are scoped to this review session: factor them into the audit. The QC session cannot post to the node board or pause for a human.")
	case waitForConfirmation:
		b.WriteString("\nConfirmation is required: answer the human using read-only inspection only and then call sofa_pause_for_human. Do not modify files or complete work yet.")
	default:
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

const (
	legacyQCVerdictClause      = "`pass` requires zero open issues; `revise` requires at least one open issue."
	blockerOnlyQCVerdictClause = "`pass` requires zero open blockers (open nits and suggestions do not block `pass`); `revise` requires at least one open blocker"
)

// normalizeQCVerdictContract aligns the delivered QC system prompt with the
// blocker-only ledger verdict contract regardless of the inherited host clause.
func normalizeQCVerdictContract(systemPrompt string) string {
	if strings.Contains(systemPrompt, legacyQCVerdictClause) {
		systemPrompt = strings.ReplaceAll(systemPrompt, legacyQCVerdictClause, blockerOnlyQCVerdictClause+".")
	}
	if !strings.Contains(systemPrompt, "zero open blockers") {
		systemPrompt = appendPromptSection(systemPrompt, "## QC verdict contract\n\n- "+blockerOnlyQCVerdictClause+".")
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

func qcProtocolReminderPrompt() string {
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
